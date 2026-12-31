package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func testState(_ int64) *schedulerState {
	s := newSchedulerState()
	globalSchedulerState = s
	return s
}

func restoreState() { globalSchedulerState = newSchedulerState() }

// (a) delegate-on-empty-candidates
func TestSchedulerPick_DelegateOnEmpty(t *testing.T) {
	resp := schedulerPick(pluginapi.SchedulerPickRequest{})
	if resp.Handled {
		t.Fatal("expected Handled=false")
	}
	if resp.DelegateBuiltin != pluginapi.SchedulerBuiltinRoundRobin {
		t.Fatalf("delegate=%q, want round-robin", resp.DelegateBuiltin)
	}
}

// (b) sticky binding honored when header present
func TestSchedulerPick_StickyHonored(t *testing.T) {
	testState(42)
	defer restoreState()

	req := pluginapi.SchedulerPickRequest{
		Model:   "gpt-5",
		Options: pluginapi.SchedulerOptions{Headers: map[string][]string{"X-Conversation-ID": {"abc"}}},
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-1", Provider: pluginID, Priority: 10}, {ID: "auth-2", Provider: pluginID, Priority: 20},
		},
	}
	resp := schedulerPick(req)
	if !resp.Handled {
		t.Fatal("first pick should be handled")
	}
	first := resp.AuthID
	resp2 := schedulerPick(req)
	if !resp2.Handled || resp2.AuthID != first {
		t.Fatalf("sticky not honored: got %q, want %q", resp2.AuthID, first)
	}
}

// (c) sticky skipped without key
func TestSchedulerPick_StickySkippedWithoutKey(t *testing.T) {
	testState(42)
	defer restoreState()

	resp := schedulerPick(pluginapi.SchedulerPickRequest{
		Model:      "gpt-5",
		Candidates: []pluginapi.SchedulerAuthCandidate{{ID: "auth-1", Provider: pluginID, Priority: 10}},
	})
	if !resp.Handled || resp.AuthID != "auth-1" {
		t.Fatalf("expected auth-1 handled, got %+v", resp)
	}
}

// (d) cooldown excludes candidate
func TestSchedulerPick_CooldownExcludes(t *testing.T) {
	s := testState(42)
	defer restoreState()
	s.setCooldown("auth-1", "gpt-5")

	resp := schedulerPick(pluginapi.SchedulerPickRequest{
		Model: "gpt-5",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-1", Provider: pluginID, Priority: 10}, {ID: "auth-2", Provider: pluginID, Priority: 20},
		},
	})
	if !resp.Handled || resp.AuthID != "auth-2" {
		t.Fatalf("expected auth-2, got %+v", resp)
	}
}

// all-cooldown delegates
func TestSchedulerPick_AllCooldownDelegates(t *testing.T) {
	s := testState(42)
	defer restoreState()
	s.setCooldown("auth-1", "gpt-5")
	s.setCooldown("auth-2", "gpt-5")

	resp := schedulerPick(pluginapi.SchedulerPickRequest{
		Model: "gpt-5",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-1", Provider: pluginID, Priority: 10}, {ID: "auth-2", Provider: pluginID, Priority: 20},
		},
	})
	if resp.Handled {
		t.Fatal("expected delegation")
	}
	if resp.DelegateBuiltin != pluginapi.SchedulerBuiltinRoundRobin {
		t.Fatalf("delegate=%q, want round-robin", resp.DelegateBuiltin)
	}
}

func TestSchedulerPick_CreditsWeighted(t *testing.T) {
	s := testState(42)
	defer restoreState()
	s.setCredits("auth-low", 1)
	s.setCredits("auth-high", 3)
	req := pluginapi.SchedulerPickRequest{
		Model: "gpt-5",
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-low", Provider: pluginID, Priority: 10},
			{ID: "auth-high", Provider: pluginID, Priority: 10},
		},
	}
	counts := map[string]int{}
	for i := range 42 {
		resp := schedulerPick(req)
		if !resp.Handled {
			t.Fatalf("iteration %d: expected handled", i)
		}
		counts[resp.AuthID]++
	}
	if counts["auth-low"] != 11 || counts["auth-high"] != 31 {
		t.Fatalf("42 picks with remaining-credit weights 1:3 yielded %v, want low=11 high=31", counts)
	}
}

func TestSchedulerPick_CapsQuotaWeightRatioAtThreeToOne(t *testing.T) {
	s := testState(42)
	defer restoreState()
	s.setCredits("auth-a", 1000)
	s.setCredits("auth-b", 100)
	s.setCredits("auth-c", 100)
	req := pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{
		{ID: "auth-a", Provider: pluginID},
		{ID: "auth-b", Provider: pluginID},
		{ID: "auth-c", Provider: pluginID},
	}}
	results := make(chan pluginapi.SchedulerPickResponse, 100)
	var wg sync.WaitGroup
	for i := range cap(results) {
		wg.Go(func() {
			r := req
			r.Options.Metadata = map[string]any{"conversation_id": "session-" + strconv.Itoa(i)}
			results <- schedulerPick(r)
		})
	}
	wg.Wait()
	close(results)
	counts := map[string]int{}
	for resp := range results {
		if !resp.Handled {
			t.Fatalf("expected handled pick, got %+v", resp)
		}
		counts[resp.AuthID]++
	}
	if counts["auth-a"] != 60 || counts["auth-b"] != 20 || counts["auth-c"] != 20 {
		t.Fatalf("three-to-one capped weighted rotation=%v, want 60/20/20", counts)
	}
}

func TestSchedulerPickSignalsAsyncRefreshWhenSnapshotMissing(t *testing.T) {
	t.Setenv(backgroundOpsEnabledEnv, "true")
	synctest.Test(t, func(t *testing.T) {
		previousOps, previousState, previousLedger := ops, globalSchedulerState, globalLedger
		defer func() { ops, globalSchedulerState, globalLedger = previousOps, previousState, previousLedger }()
		state := testState(42)
		globalLedger = newCreditsLedger(ledgerCap)
		gate := make(chan struct{})
		var requestsMu sync.Mutex
		requests := 0
		ops = quotaRefreshFixture(func(w http.ResponseWriter, _ *http.Request) {
			requestsMu.Lock()
			requests++
			requestsMu.Unlock()
			<-gate
			w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CapacitySize":500,"CapacityRemain":321}]}}}}`))
		})
		requestCount := func() int {
			requestsMu.Lock()
			defer requestsMu.Unlock()
			return requests
		}
		ops.start()
		defer ops.stop()
		// 模拟首次会话与服务启动错开 37 秒，刷新按快照时间而非整点触发。
		time.Sleep(37 * time.Second)
		request := pluginapi.SchedulerPickRequest{Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "runtime-auth-id", Provider: pluginID, Priority: 10},
			{ID: "standby", Provider: pluginID},
		}}
		picked := make(chan pluginapi.SchedulerPickResponse, 100)
		for range cap(picked) {
			go func() { picked <- schedulerPick(request) }()
		}
		synctest.Wait()
		beforeRelease := len(picked)
		close(gate)
		synctest.Wait()
		if beforeRelease != cap(picked) || requestCount() != 1 {
			t.Fatalf("picks before HTTP completed=%d requests=%d, want 100/1", beforeRelease, requestCount())
		}
		for range cap(picked) {
			if resp := <-picked; !resp.Handled || resp.AuthID != "runtime-auth-id" {
				t.Fatalf("pick=%+v, want top priority", resp)
			}
		}
		state.mu.RLock()
		activeCount := len(state.active)
		snapshot, hasSnapshot := state.credits["runtime-auth-id"]
		state.mu.RUnlock()
		if activeCount != 1 || !hasSnapshot || snapshot.credits != 321 {
			t.Fatalf("active=%d snapshot=%+v", activeCount, snapshot)
		}
		time.Sleep(15*time.Minute - time.Nanosecond)
		synctest.Wait()
		if requestCount() != 1 {
			t.Fatalf("early refresh: requests=%d", requestCount())
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if requestCount() != 2 {
			t.Fatalf("15-minute refresh: requests=%d, want 2", requestCount())
		}
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		state.mu.RLock()
		activeCount = len(state.active)
		state.mu.RUnlock()
		if requestCount() != 2 || activeCount != 0 || len(globalLedger.snapshot()) != 0 {
			t.Fatalf("idle group: requests=%d active=%d ledger=%v", requestCount(), activeCount, globalLedger.snapshot())
		}
	})
}

// (f) concurrent Pick smoke — 100 goroutines, no data race
func TestSchedulerPick_Concurrent(t *testing.T) {
	s := testState(1)
	defer restoreState()
	s.setCooldown("auth-1", "gpt-5")

	req := pluginapi.SchedulerPickRequest{
		Model:   "gpt-5",
		Options: pluginapi.SchedulerOptions{Headers: map[string][]string{"X-Conversation-ID": {"conv-1"}}},
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-1", Provider: pluginID, Priority: 10}, {ID: "auth-2", Provider: pluginID, Priority: 20}, {ID: "auth-3", Provider: pluginID, Priority: 30},
		},
	}
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := schedulerPick(req)
			if !resp.Handled && resp.DelegateBuiltin == "" {
				t.Errorf("expected handled or delegate")
			}
		}()
	}
	wg.Wait()
}

// (g) registration: scheduler must be declared, model_router/request_interceptor forbidden
func TestSchedulerCapabilityDeclared(t *testing.T) {
	raw, err := json.Marshal(registration())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"scheduler":`) {
		t.Fatal("capabilities must contain scheduler")
	}
	for _, forbidden := range []string{"model_router", "request_interceptor"} {
		if strings.Contains(string(raw), `"`+forbidden+`":`) {
			t.Fatalf("capabilities must not contain %q", forbidden)
		}
	}
}

// (h) RPC round-trip
func TestHandleSchedulerMethod_RoundTrip(t *testing.T) {
	testState(42)
	defer restoreState()

	req := pluginapi.SchedulerPickRequest{
		Provider:  "workbuddy",
		Providers: []string{"workbuddy"},
		Model:     "gpt-5",
		Stream:    true,
		Options:   pluginapi.SchedulerOptions{Headers: map[string][]string{"X-Conversation-ID": {"test-conv"}}},
		Candidates: []pluginapi.SchedulerAuthCandidate{
			{ID: "auth-1", Provider: "workbuddy", Priority: 10, Status: "active"},
			{ID: "auth-2", Provider: "workbuddy", Priority: 20, Status: "active"},
		},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := handleSchedulerMethod("scheduler.pick", raw)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(envelope, &env); err != nil {
		t.Fatal(err)
	}
	if !env.OK {
		t.Fatalf("expected ok=true, envelope=%s", envelope)
	}
	var resp pluginapi.SchedulerPickResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Handled || resp.AuthID == "" {
		t.Fatalf("expected handled with AuthID, got %+v", resp)
	}
}

func TestHandleSchedulerMethod_InvalidJSON(t *testing.T) {
	envelope, err := handleSchedulerMethod("scheduler.pick", []byte(`{invalid`))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		OK    bool `json:"ok"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(envelope, &env); err != nil {
		t.Fatal(err)
	}
	if env.OK || env.Error == nil || env.Error.Code != "invalid_request" {
		t.Fatalf("expected invalid_request error, got ok=%v err=%v", env.OK, env.Error)
	}
}
