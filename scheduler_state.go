package main

import (
	"math"
	"strings"
	"sync"
	"time"
)

const (
	creditsTTL             = 30 * time.Minute
	creditsRefreshInterval = 15 * time.Minute
	creditsDiscoveryRetry  = time.Minute
	creditsActiveWindow    = 30 * time.Minute
	maxQuotaWeightRatio    = 3.0
)

// cooldownTTL is how long a model-scoped cooldown entry stays valid.
const cooldownTTL = 10 * time.Minute

// stickyMax is the maximum number of sticky key→authID bindings.
const stickyMax = 1024

// schedulerState holds all mutable state for the scheduler.
// All fields are goroutine-safe via mu.
type schedulerState struct {
	mu       sync.RWMutex
	credits  map[string]creditsSnapshot
	cooldown map[string]time.Time
	sticky   *lruMap
	last     map[rotationKey]string
	weighted map[rotationKey]weightedRotation
	active   map[string]time.Time
	refresh  map[string]time.Time // 正在刷新或失败时允许下次尝试的时刻
	now      func() time.Time
}

type creditsSnapshot struct {
	credits  float64
	obtained time.Time
}

type rotationKey struct {
	priority     int
	candidateIDs string
}

type weightedRotation struct {
	current map[string]float64
	weights map[string]float64
}

func newSchedulerState() *schedulerState {
	return &schedulerState{
		credits:  make(map[string]creditsSnapshot),
		cooldown: make(map[string]time.Time),
		sticky:   newLRUMap(stickyMax),
		last:     make(map[rotationKey]string),
		weighted: make(map[rotationKey]weightedRotation),
		active:   make(map[string]time.Time),
		refresh:  make(map[string]time.Time),
	}
}

func (s *schedulerState) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *schedulerState) selectAuth(priority int, stickyKey string, availableIDs, candidateIDs []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stickyKey != "" {
		if authID, ok := s.sticky.get(stickyKey); ok {
			for _, candidateID := range availableIDs {
				if authID == candidateID {
					return authID
				}
			}
		}
	}
	key := rotationKey{priority: priority, candidateIDs: strings.Join(candidateIDs, "\x00")}
	weights := make(map[string]float64, len(candidateIDs))
	minWeight := math.MaxFloat64
	now := s.clock()
	for _, candidateID := range candidateIDs {
		snapshot, ok := s.credits[candidateID]
		if !ok || now.Sub(snapshot.obtained) >= creditsTTL {
			delete(s.weighted, key)
			chosen := s.rotateAuth(key, candidateIDs)
			if stickyKey != "" {
				s.sticky.set(stickyKey, chosen)
			}
			return chosen
		}
		weight := math.Max(snapshot.credits, 0) + 0.1
		weights[candidateID] = weight
		minWeight = math.Min(minWeight, weight)
	}
	for authID, weight := range weights {
		weights[authID] = math.Min(weight, minWeight*maxQuotaWeightRatio)
	}
	chosen := s.weightedAuth(key, candidateIDs, weights)
	if stickyKey != "" {
		s.sticky.set(stickyKey, chosen)
	}
	return chosen
}

func (s *schedulerState) setCredits(authID string, credits float64) {
	if authID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credits[authID] = creditsSnapshot{credits: credits, obtained: s.clock()}
	delete(s.refresh, authID)
}

func (s *schedulerState) finishCreditsRefresh(authID string, remain int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 手动查询、签到或每日快照已写入时，旧的后台请求不能覆盖新结果。
	if _, pending := s.refresh[authID]; !pending {
		return
	}
	if err != nil {
		s.refresh[authID] = s.clock().Add(creditsRefreshInterval)
		return
	}
	s.credits[authID] = creditsSnapshot{credits: float64(remain), obtained: s.clock()}
	delete(s.refresh, authID)
}

func (s *schedulerState) markActive(authIDs []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	wake := false
	for _, authID := range authIDs {
		if _, seen := s.active[authID]; !seen {
			wake = true
		}
		s.active[authID] = now
	}
	return wake
}

func (s *schedulerState) dueActiveCreditsRefresh() (map[string]bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	wait := creditsActiveWindow
	due := make(map[string]bool)
	for authID, lastActive := range s.active {
		activeFor := lastActive.Add(creditsActiveWindow).Sub(now)
		if activeFor <= 0 {
			delete(s.active, authID)
			delete(s.refresh, authID)
			continue
		}
		wait = min(wait, activeFor)
		next, pending := s.refresh[authID]
		if !pending {
			next = s.credits[authID].obtained.Add(creditsRefreshInterval)
		}
		if next.After(now) {
			wait = min(wait, next.Sub(now))
			continue
		}
		// 单个 worker 串行领取，宿主暂不可用时短退避，真正发出查询后才按 15 分钟计。
		s.refresh[authID] = now.Add(creditsDiscoveryRetry)
		due[authID] = true
	}
	return due, wait
}

func (s *schedulerState) rotateAuth(key rotationKey, candidateIDs []string) string {
	index := 0
	if lastID := s.last[key]; lastID != "" {
		for i, candidateID := range candidateIDs {
			if candidateID == lastID {
				index = (i + 1) % len(candidateIDs)
				break
			}
		}
	}
	authID := candidateIDs[index]
	s.last[key] = authID
	return authID
}

func (s *schedulerState) weightedAuth(key rotationKey, candidateIDs []string, weights map[string]float64) string {
	state := s.weighted[key]
	reset := len(state.weights) != len(weights)
	for authID, weight := range weights {
		if state.weights[authID] != weight {
			reset = true
			break
		}
	}
	if reset {
		state = weightedRotation{
			current: make(map[string]float64, len(candidateIDs)),
			weights: make(map[string]float64, len(weights)),
		}
		for authID, weight := range weights {
			state.weights[authID] = weight
		}
	}
	totalWeight := 0.0
	chosen := candidateIDs[0]
	for _, authID := range candidateIDs {
		state.current[authID] += weights[authID]
		totalWeight += weights[authID]
		if state.current[authID] > state.current[chosen] {
			chosen = authID
		}
	}
	state.current[chosen] -= totalWeight
	s.weighted[key] = state
	s.last[key] = chosen
	return chosen
}

// setCooldown records a model-scoped cooldown for (authID, model).
func (s *schedulerState) setCooldown(authID, model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cooldown[cooldownKey(authID, model)] = s.clock().Add(cooldownTTL)
}

// isCoolingDown reports whether (authID, model) is in cooldown.
func (s *schedulerState) isCoolingDown(authID, model string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	exp, ok := s.cooldown[cooldownKey(authID, model)]
	if !ok {
		return false
	}
	if s.clock().After(exp) {
		return false // expired; entry is harmless and bounded (auth×model)
	}
	return true
}

func cooldownKey(authID, model string) string {
	return authID + ":" + model
}

// lruMap is a simple LRU: map + ring of keys for eviction order.
type lruMap struct {
	cap   int
	m     map[string]string
	order []string // insertion/update order; index of key tracked separately
	idx   map[string]int
}

func newLRUMap(cap int) *lruMap {
	return &lruMap{
		cap:   cap,
		m:     make(map[string]string),
		order: make([]string, 0, cap),
		idx:   make(map[string]int),
	}
}

func (l *lruMap) get(key string) (string, bool) {
	v, ok := l.m[key]
	if ok {
		l.touch(key)
	}
	return v, ok
}

func (l *lruMap) set(key, val string) {
	if _, exists := l.m[key]; exists {
		l.m[key] = val
		l.touch(key)
		return
	}
	if len(l.m) >= l.cap {
		l.evictOldest()
	}
	l.m[key] = val
	idx := len(l.order)
	l.order = append(l.order, key)
	l.idx[key] = idx
}

func (l *lruMap) touch(key string) {
	i, ok := l.idx[key]
	if !ok || i >= len(l.order)-1 {
		return // already at end
	}
	// Remove from current position and append.
	l.order = append(l.order[:i], l.order[i+1:]...)
	// Rebuild index for moved keys.
	for j := i; j < len(l.order); j++ {
		l.idx[l.order[j]] = j
	}
	l.order = append(l.order, key)
	l.idx[key] = len(l.order) - 1
}

func (l *lruMap) evictOldest() {
	if len(l.order) == 0 {
		return
	}
	oldest := l.order[0]
	l.order = l.order[1:]
	delete(l.m, oldest)
	delete(l.idx, oldest)
	// Rebuild index.
	for j := 0; j < len(l.order); j++ {
		l.idx[l.order[j]] = j
	}
}
