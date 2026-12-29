package wbexecutor_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

func unauthorizedResponse() *http.Response {
	return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":401,"msg":"unauthorized"}`))}
}

func okResponse() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"ok","choices":[]}`))}
}

func TestExecute401RefreshesAndRetriesOnce(t *testing.T) {
	var requests, refreshes atomic.Int32
	gate := wbexecutor.NewAuth401Gate()
	cfg := wbexecutor.Config{
		Auth401Gate: gate,
		Refresh: func(_ context.Context, _ string, cred wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshes.Add(1)
			cred.AccessToken = "new-token"
			return cred, nil
		},
		Doer: func(req *http.Request) (*http.Response, error) {
			if n := requests.Add(1); n == 1 {
				if req.Header.Get("Authorization") != "Bearer tok" {
					t.Errorf("initial auth=%q", req.Header.Get("Authorization"))
				}
				return unauthorizedResponse(), nil
			}
			if req.Header.Get("Authorization") != "Bearer new-token" {
				t.Errorf("retry auth=%q", req.Header.Get("Authorization"))
			}
			return okResponse(), nil
		},
	}
	if _, err := wbexecutor.Execute(context.Background(), cfg, dummyReq("m")); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("requests=%d refreshes=%d, want 2/1", requests.Load(), refreshes.Load())
	}
}

func TestExecute401ConcurrentRefreshSingleflight(t *testing.T) {
	const callers = 8
	var requests, refreshes atomic.Int32
	refreshStarted := make(chan struct{})
	release := make(chan struct{})
	var refreshOnce sync.Once
	refreshed := wbexecutor.Credential{AccessToken: "new-token"}
	cfg := wbexecutor.Config{
		Refresh: func(context.Context, string, wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshOnce.Do(func() { refreshes.Add(1); close(refreshStarted); <-release })
			return refreshed, nil
		},
		Doer: func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Authorization") == "Bearer tok" {
				requests.Add(1)
				return unauthorizedResponse(), nil
			}
			requests.Add(1)
			return okResponse(), nil
		},
	}
	var wg sync.WaitGroup
	errs := make([]*wbexecutor.ExecError, callers)
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
		}(i)
	}
	<-refreshStarted
	time.Sleep(30 * time.Millisecond) // let the other 401s join the in-flight refresh
	close(release)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes=%d, want 1", refreshes.Load())
	}
	if requests.Load() != callers*2 {
		t.Fatalf("requests=%d, want %d", requests.Load(), callers*2)
	}
}

func TestExecute401RefreshFailureKeepsOriginalUnauthorized(t *testing.T) {
	refreshErr := errors.New("refresh rejected")
	var requests atomic.Int32
	cfg := wbexecutor.Config{
		Refresh: func(context.Context, string, wbexecutor.Credential) (wbexecutor.Credential, error) {
			return wbexecutor.Credential{}, refreshErr
		},
		Doer: func(*http.Request) (*http.Response, error) { requests.Add(1); return unauthorizedResponse(), nil },
	}
	_, err := wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
	if err == nil || err.Status != http.StatusUnauthorized {
		t.Fatalf("error=%v, want original 401", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests=%d, want 1", requests.Load())
	}
}

func TestExecute401RetryStillUnauthorizedSuppressesAccountForDay(t *testing.T) {
	var requests, refreshes atomic.Int32
	gate := wbexecutor.NewAuth401Gate()
	cfg := wbexecutor.Config{
		Auth401Gate: gate,
		Refresh: func(_ context.Context, _ string, cred wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshes.Add(1)
			cred.AccessToken = "new"
			return cred, nil
		},
		Doer: func(*http.Request) (*http.Response, error) { requests.Add(1); return unauthorizedResponse(), nil },
	}
	_, first := wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
	if first == nil || first.Status == http.StatusUnauthorized {
		t.Fatalf("first error=%v, want guarded non-401", first)
	}
	retryReq := dummyReq("m")
	retryReq.Cred.AccessToken = "new"
	_, second := wbexecutor.Execute(context.Background(), cfg, retryReq)
	if second == nil || requests.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("second=%v requests=%d refreshes=%d", second, requests.Load(), refreshes.Load())
	}
	if second.RetryAfterSec < 1 || second.RetryAfterSec > 86400 {
		t.Fatalf("suppressed error has unbounded retry hint: %+v", second)
	}
	// 宿主仍可能用刷新前的凭据快照发起下一次请求。
	_, stale := wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
	if stale == nil || requests.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("stale=%v requests=%d refreshes=%d, want blocked without upstream traffic", stale, requests.Load(), refreshes.Load())
	}
}

func TestExecute401NewLoginTokenClearsSuppression(t *testing.T) {
	var requests, refreshes atomic.Int32
	cfg := wbexecutor.Config{
		Auth401Gate: wbexecutor.NewAuth401Gate(),
		Refresh: func(_ context.Context, _ string, cred wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshes.Add(1)
			cred.AccessToken = "rejected-refreshed-token"
			return cred, nil
		},
		Doer: func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			if req.Header.Get("Authorization") == "Bearer login-token" {
				return okResponse(), nil
			}
			return unauthorizedResponse(), nil
		},
	}
	_, first := wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
	if first == nil || first.Status == http.StatusUnauthorized {
		t.Fatalf("first error=%v, want guarded non-401", first)
	}
	loginReq := dummyReq("m")
	loginReq.Cred.AccessToken = "login-token"
	if _, err := wbexecutor.Execute(context.Background(), cfg, loginReq); err != nil {
		t.Fatalf("new login token should clear suppression: %v", err)
	}
	if requests.Load() != 3 || refreshes.Load() != 1 {
		t.Fatalf("requests=%d refreshes=%d, want 3/1", requests.Load(), refreshes.Load())
	}
}

func TestExecuteStream401RefreshesAndRetriesOnce(t *testing.T) {
	var requests, refreshes atomic.Int32
	cfg := wbexecutor.Config{
		Auth401Gate: wbexecutor.NewAuth401Gate(),
		Refresh: func(_ context.Context, _ string, cred wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshes.Add(1)
			cred.AccessToken = "new-stream-token"
			return cred, nil
		},
		StreamDoer: func(_ context.Context, _, _ string, header http.Header, _ []byte) (wbexecutor.StreamHandle, error) {
			if requests.Add(1) == 1 {
				return wbexecutor.StreamHandle{StatusCode: http.StatusUnauthorized, Headers: make(http.Header), Read: func() ([]byte, bool, error) { return []byte(`{"code":401}`), true, nil }, Close: func() {}}, nil
			}
			if header.Get("Authorization") != "Bearer new-stream-token" {
				t.Errorf("retry auth=%q", header.Get("Authorization"))
			}
			return streamDoerOf(http.StatusOK, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")(context.Background(), "POST", "", header, nil)
		},
		StreamEmit: func(string, []byte) error { return nil }, StreamClose: func(string, string) {},
	}
	if err := wbexecutor.ExecuteStream(context.Background(), cfg, dummyReq("m")); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("requests=%d refreshes=%d, want 2/1", requests.Load(), refreshes.Load())
	}
}

func TestAuth401GateExpiresAtNextLocalMidnight(t *testing.T) {
	now := time.Date(2026, time.December, 30, 23, 59, 0, 0, time.Local)
	gate := wbexecutor.NewAuth401Gate()
	gate.Now = func() time.Time { return now }
	var requests atomic.Int32
	cfg := wbexecutor.Config{
		Auth401Gate: gate,
		Refresh: func(_ context.Context, _ string, cred wbexecutor.Credential) (wbexecutor.Credential, error) {
			return cred, nil
		},
		Doer: func(*http.Request) (*http.Response, error) { requests.Add(1); return unauthorizedResponse(), nil },
	}
	_, _ = wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
	_, blocked := wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
	if blocked == nil || blocked.RetryAfterSec < 1 || blocked.RetryAfterSec > 60 {
		t.Fatalf("before midnight error=%+v, want bounded <=60s", blocked)
	}
	now = now.Add(time.Minute)
	_, _ = wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
	if requests.Load() != 4 {
		t.Fatalf("requests=%d after midnight, want a fresh 401 + retry", requests.Load())
	}
}

func TestExecuteCanceledAfterUnauthorizedDoesNotRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var requests, refreshes atomic.Int32
	cfg := wbexecutor.Config{
		Refresh: func(context.Context, string, wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshes.Add(1)
			return wbexecutor.Credential{}, nil
		},
		Doer: func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			cancel()
			return unauthorizedResponse(), nil
		},
	}
	_, _ = wbexecutor.Execute(ctx, cfg, dummyReq("m"))
	if requests.Load() != 1 || refreshes.Load() != 0 {
		t.Fatalf("requests=%d refreshes=%d, want 1/0", requests.Load(), refreshes.Load())
	}
}

func TestExecuteNon401AndCanceledDoNotRefresh(t *testing.T) {
	for _, tc := range []struct {
		name string
		doer func(*http.Request) (*http.Response, error)
	}{
		{name: "non401", doer: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("denied"))}, nil
		}},
		{name: "canceled", doer: func(*http.Request) (*http.Response, error) { return nil, context.Canceled }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refreshes atomic.Int32
			cfg := wbexecutor.Config{Refresh: func(context.Context, string, wbexecutor.Credential) (wbexecutor.Credential, error) {
				refreshes.Add(1)
				return wbexecutor.Credential{}, nil
			}, Doer: tc.doer}
			_, _ = wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
			if refreshes.Load() != 0 {
				t.Fatalf("refreshes=%d, want 0", refreshes.Load())
			}
		})
	}
}
