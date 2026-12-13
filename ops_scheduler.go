package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// opsTicker manages per-account daily check-in tickers.
type opsTicker struct {
	mu             sync.Mutex
	started        bool
	spawned        map[string]bool // authIndex → already-spawned loop
	stopCh         chan struct{}
	rescan         chan struct{}
	wg             sync.WaitGroup
	now            func() time.Time
	tickHook       func(authID string, err error)
	hostHTTPFn     func(callbackID string) (*http.Client, error)
	callHostFn     func(string, any) (json.RawMessage, error)
	listAccountsFn func() []accountInfo
}

// EnsureOpsStarted starts per-account tickers for all known accounts.
func EnsureOpsStarted() { ops.start() }

// StopOpsTicker stops all tickers and waits for goroutine exit.
func StopOpsTicker() { ops.stop() }

var ops = &opsTicker{
	now:        time.Now,
	hostHTTPFn: func(string) (*http.Client, error) { return newDirectControlClient() },
	callHostFn: callHostJSON,
}

func (t *opsTicker) start() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started {
		return
	}
	t.started = true
	t.spawned = make(map[string]bool)
	t.stopCh = make(chan struct{})
	t.rescan = make(chan struct{}, 1)
	t.wg.Add(1)
	go t.run()
}

func (t *opsTicker) stop() {
	t.mu.Lock()
	if !t.started {
		t.mu.Unlock()
		return
	}
	close(t.stopCh)
	t.started = false
	t.mu.Unlock()
	t.wg.Wait()
}

func (t *opsTicker) run() {
	defer t.wg.Done()
	select {
	case <-t.stopCh:
		return
	case <-time.After(2 * time.Second):
	}
	t.spawnTickers()
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			t.spawnTickers()
		case <-t.rescan:
			t.spawnTickers()
		}
	}
}

func (t *opsTicker) requestScan() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started && t.rescan != nil {
		select {
		case t.rescan <- struct{}{}:
		default:
		}
	}
}

// spawnTickers starts one loop per not-yet-spawned account. Discovery runs
// outside the lock; spawning is deduped so the hourly re-scan only picks up
// NEW accounts instead of stacking duplicate loops per existing account.
func (t *opsTicker) spawnTickers() {
	accounts := t.discoverAccounts()
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.started || t.spawned == nil {
		return
	}
	for _, acct := range accounts {
		if deadSessions.isDisabled(acct.authIndex) {
			continue // 重登完成确认前不重建禁用账号的循环。
		}
		if t.spawned[acct.authIndex] {
			continue
		}
		t.spawned[acct.authIndex] = true
		t.wg.Add(1)
		go t.accountLoop(acct)
	}
}

type accountInfo struct {
	authIndex  string
	realm      string
	cred       wbauth.Credential
	callbackID string
	fileName   string // 物理 auth 文件名（.json），保活写回用；运行时注入为 ""
	authID     string // 宿主 auth.ID，refresh 互斥键
}

// discoverAccounts 枚举全部 WorkBuddy 账号（CN+Global）。realm 任务分表由
// buildWakes 的 scope 过滤决定，此处不再按 realm 排除（C1b：Global 需要
// activity/keepalive/trial 调度；checkin/claim 由 scope 排除防风控，ref D4）。
func (t *opsTicker) discoverAccounts() []accountInfo {
	if t.listAccountsFn != nil {
		return t.listAccountsFn()
	}
	callFn := t.callHostFn
	if callFn == nil {
		callFn = callHostJSON
	}
	raw, err := callFn(pluginabi.MethodHostAuthList, nil)
	if err != nil {
		return nil
	}
	var result struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil
	}
	var out []accountInfo
	for _, f := range result.Files {
		if !isWorkbuddyProvider(f) || f.AuthIndex == "" {
			continue
		}
		rawAuth, getErr := callFn(pluginabi.MethodHostAuthGet, pluginapi.HostAuthGetRequest{AuthIndex: f.AuthIndex})
		if getErr != nil {
			continue
		}
		var auth pluginapi.HostAuthGetResponse
		if json.Unmarshal(rawAuth, &auth) != nil {
			continue
		}
		var policy struct {
			Disabled bool `json:"disabled"`
		}
		if json.Unmarshal(auth.JSON, &policy) != nil || policy.Disabled || f.Disabled {
			continue
		}
		cred, perr := wbauth.Parse(auth.JSON)
		if perr != nil || cred.AccessToken == "" {
			continue
		}
		realm := wbauth.ResolveRealm(cred.Realm, cred.Domain)
		out = append(out, accountInfo{
			authIndex:  f.AuthIndex,
			realm:      realm,
			cred:       cred,
			callbackID: f.AuthIndex,
			fileName:   f.Name,
			authID:     f.ID,
		})
	}
	return out
}

// finishTask 记录单次运营任务结果：生产打 [wbops] 日志（docker logs cpa 可见），
// tickHook 仅测试注入断言用。成功与失败都记账，避免后台槽位静默失败（2026-09-27 22:00 保活无痕教训）。
func (t *opsTicker) finishTask(task, authID string, err error) {
	entry := taskLogEntry{Ts: time.Now(), Task: task, AuthID: authID, OK: err == nil}
	if err != nil {
		entry.Err = sanitizeFailureText(err.Error(), wbauth.Credential{}, 120)
		log.Printf("[wbops] task=%s auth=%s err=%s", task, authID, entry.Err)
	} else {
		log.Printf("[wbops] task=%s auth=%s ok", task, authID)
	}
	globalTaskLog.append(entry)
	if t.tickHook != nil {
		t.tickHook(authID, err)
	}
}

func (t *opsTicker) runCheckin(acct accountInfo) {
	var checkErr error
	var already bool
	defer func() {
		recover() // ticker never panics
		if already {
			// ref CheckinAlready：幂等重复视为正常（21 点补签档 9 点成功后必现），
			// 单独打 already 行、tickHook 按成功记，不落 err=。
			log.Printf("[wbops] task=checkin auth=%s already", acct.authIndex)
			globalTaskLog.append(taskLogEntry{Ts: time.Now(), Task: "checkin", AuthID: acct.authIndex, OK: true, Err: "already"})
			if t.tickHook != nil {
				t.tickHook(acct.authIndex, nil)
			}
			return
		}
		t.finishTask("checkin", acct.authIndex, checkErr)
	}()
	hostFn := t.hostHTTPFn
	if hostFn == nil {
		hostFn = func(string) (*http.Client, error) { return newDirectControlClient() }
	}
	client, err := hostFn(acct.callbackID)
	if err != nil {
		checkErr = err
		return
	}
	cred, err := t.freshCred(acct)
	if err != nil {
		checkErr = err
		return
	}
	realm := wbauth.ResolveRealm(cred.Realm, cred.Domain)
	checkErr = doCheckin(client, realm, cred)
	already = checkErr != nil && isAlreadyCheckin(checkErr)
	current, readErr := t.freshCred(acct)
	if readErr != nil || credentialDigest(current) != credentialDigest(cred) {
		already = false
		checkErr = fmt.Errorf("credential changed during check-in")
		return
	}
	if isSessionDead(checkErr) {
		deadSessions.note(acct.authIndex) // 连续 3 次 12153 → 禁用（B1/挂起#4）
	} else if checkErr == nil || isAlreadyCheckin(checkErr) {
		deadSessions.clear(acct.authIndex) // 成功证明 session 未死，清计次
		remain, _, _, _, qerr := resourceSummary(client, realm, cred)
		if qerr == nil {
			globalSchedulerState.setCredits(acct.authIndex, float64(remain))
			globalLedger.append(ledgerEntry{
				Ts:      t.now(),
				AuthID:  acct.authIndex,
				Balance: remain,
				Source:  "ticker",
			})
		}
	}
}

func isWorkbuddyProvider(f pluginapi.HostAuthFileEntry) bool {
	return f.Provider == wbauth.Provider || f.Type == wbauth.Provider
}

// RecordManualLedger records a credits observation from a manual quota fetch.
func RecordManualLedger(authID string, balance int64) {
	globalSchedulerState.setCredits(authID, float64(balance))
	globalLedger.append(ledgerEntry{
		Ts:      time.Now(),
		AuthID:  authID,
		Balance: balance,
		Source:  "manual",
	})
}
