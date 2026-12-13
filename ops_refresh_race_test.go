package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// 共享 auth 视图：模拟宿主记录，refresh 写回后 auth.get 必须见到新 refresh_token。
type sharedAuthView struct {
	mu  sync.Mutex
	raw []byte
}

func (v *sharedAuthView) get() []byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]byte(nil), v.raw...)
}

func (v *sharedAuthView) set(raw []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.raw = append([]byte(nil), raw...)
}

func rtStorage(rt string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"type": "workbuddy",
		"auth": map[string]any{
			"accessToken":  "at0",
			"refreshToken": rt,
			"expiresAt":    time.Now().Add(time.Hour).Unix(),
			"domain":       "codebuddy.cn",
			"realm":        "cn",
		},
		"account": map[string]any{"uid": "u1"},
	})
	return raw
}

func raceAcct() accountInfo {
	return accountInfo{
		authIndex:  "cn1",
		callbackID: "cn1",
		realm:      wbauth.RealmCN,
		fileName:   "cn1.json",
		authID:     "auth-cn1",
	}
}

// B3（ref refresh_race_test 同款前置检查）：无 refresh_token 的账号不发 refresh。
func TestRunKeepalive_SkipsWithoutRefreshToken(t *testing.T) {
	var refreshCalls atomic.Int32
	view := &sharedAuthView{raw: rtStorage("")}
	baseCall := mockCallHost(t)
	ticker := &opsTicker{
		callHostFn: func(method string, payload any) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodHostAuthGet:
				return json.Marshal(pluginapi.HostAuthGetResponse{AuthIndex: "cn1", JSON: view.get()})
			case pluginabi.MethodHostAuthSave:
				t.Error("must not save without refresh_token")
			}
			return baseCall(method, payload)
		},
		hostHTTPFn: func(string) (*http.Client, error) {
			return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
				refreshCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"code":0,"msg":"ok","data":{"accessToken":"at1","refreshToken":"rt1","expiresIn":3600}}`))
			}}}, nil
		},
		tickHook: func(id string, err error) {
			if err != nil {
				t.Errorf("keepalive hook err: %v", err)
			}
		},
	}
	ticker.runKeepalive(raceAcct())
	if n := refreshCalls.Load(); n != 0 {
		t.Fatalf("refresh calls=%d, want 0 (no refresh_token)", n)
	}
}

// E6① singleflight：并发保活同 key 合并为一次上游刷新，后到者复用结果。
// 旧锁语义：4 路串行各刷一次（rt_0→rt_1→rt_2→rt_3，每路锁内重读）。
// 新语义：4 路并发只打 1 次上游（执行方重读用 rt_0），等待方复用结果零上游调用——
// 合并本身消灭了"并发复用已轮换 RT"的风险面（wbauth 层有确定性合并红测兜底）。
func TestRunKeepalive_ConcurrentRefreshUsesFreshToken(t *testing.T) {
	var (
		recMu sync.Mutex
		rts   []string
	)
	view := &sharedAuthView{raw: rtStorage("rt_0")}
	baseCall := mockCallHost(t)
	var hookErrs atomic.Int32
	ticker := &opsTicker{
		callHostFn: func(method string, payload any) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodHostAuthGet:
				// 放大并发读重叠窗：让旧实现的多路读都落在首个写回之前。
				time.Sleep(30 * time.Millisecond)
				return json.Marshal(pluginapi.HostAuthGetResponse{AuthIndex: "cn1", JSON: view.get()})
			case pluginabi.MethodHostAuthSave:
				var req pluginapi.HostAuthSaveRequest
				raw, _ := json.Marshal(payload)
				if err := json.Unmarshal(raw, &req); err != nil {
					return nil, err
				}
				view.set(req.JSON)
				return json.Marshal(map[string]bool{"ok": true})
			}
			return baseCall(method, payload)
		},
		hostHTTPFn: func(string) (*http.Client, error) {
			return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh") {
					t.Errorf("unexpected path %q", r.URL.Path)
				}
				recMu.Lock()
				rts = append(rts, r.Header.Get("X-Refresh-Token"))
				n := len(rts)
				recMu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"accessToken":"at_%d","refreshToken":"rt_%d","expiresIn":3600}}`, n, n)
			}}}, nil
		},
		tickHook: func(id string, err error) {
			if err != nil {
				hookErrs.Add(1)
			}
		},
	}

	const workers = 4
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker.runKeepalive(raceAcct())
		}()
	}
	wg.Wait()

	if len(rts) != 1 {
		t.Fatalf("refresh calls=%d, want 1 (singleflight merged concurrent keepalives): %v", len(rts), rts)
	}
	if rts[0] != "rt_0" {
		t.Fatalf("merged refresh must use rt_0, got %v", rts)
	}
	if n := hookErrs.Load(); n != 0 {
		t.Fatalf("hook errors=%d, want 0 (all callers reuse shared result)", n)
	}
}

func TestRunKeepaliveDropsResultAfterRelogin(t *testing.T) {
	view := &sharedAuthView{raw: rtStorage("old-refresh")}
	var saves int
	var outcome error
	ticker := &opsTicker{
		now: time.Now,
		callHostFn: func(method string, payload any) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodHostAuthGet:
				return json.Marshal(pluginapi.HostAuthGetResponse{JSON: view.get()})
			case pluginabi.MethodHostAuthSave:
				saves++
			}
			return nil, errUnexpectedMethod
		},
		hostHTTPFn: func(string) (*http.Client, error) {
			return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, _ *http.Request) {
				view.set(rtStorage("relogin-refresh"))
				w.Write([]byte(`{"code":0,"data":{"accessToken":"late-access","refreshToken":"late-refresh","expiresIn":3600}}`))
			}}}, nil
		},
		tickHook: func(_ string, err error) { outcome = err },
	}
	ticker.runKeepalive(raceAcct())
	if saves != 0 || outcome == nil {
		t.Fatalf("saves=%d outcome=%v; old refresh must be discarded after same-UID relogin", saves, outcome)
	}
	cred, err := wbauth.Parse(view.get())
	if err != nil || cred.RefreshToken != "relogin-refresh" {
		t.Fatal("late refresh replaced the saved relogin credential")
	}
}

func TestRunKeepaliveDropsLateRejectionAfterRelogin(t *testing.T) {
	d := swapDeadCounter(t)
	d.note("cn1")
	d.note("cn1")
	view := &sharedAuthView{raw: rtStorage("old-refresh")}
	var saves int
	var outcome error
	ticker := &opsTicker{
		now: time.Now,
		callHostFn: func(method string, _ any) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodHostAuthGet:
				return json.Marshal(pluginapi.HostAuthGetResponse{JSON: view.get()})
			case pluginabi.MethodHostAuthSave:
				saves++
			}
			return nil, errUnexpectedMethod
		},
		hostHTTPFn: func(string) (*http.Client, error) {
			return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, _ *http.Request) {
				view.set(rtStorage("relogin-refresh"))
				w.Write([]byte(`{"code":12153,"msg":"old refresh rejected"}`))
			}}}, nil
		},
		tickHook: func(_ string, err error) { outcome = err },
	}
	ticker.runKeepalive(raceAcct())
	if saves != 0 || outcome == nil || d.isDisabled("cn1") || d.count("cn1") != 2 {
		t.Fatalf("saves=%d outcome=%v disabled=%t count=%d", saves, outcome, d.isDisabled("cn1"), d.count("cn1"))
	}
}
