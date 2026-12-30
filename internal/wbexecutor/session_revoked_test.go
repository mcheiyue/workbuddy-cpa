package wbexecutor_test

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

const sessionRevokedDescription = "Session has been revoked, please login again"

func sessionRevokedHeaders(values ...string) http.Header {
	return http.Header{"WWW-Authenticate": values}
}

func sessionRevokedResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header:     sessionRevokedHeaders(`Basic realm="gateway,auth", Bearer error="invalid_token", error_description="` + sessionRevokedDescription + `"`),
		Body:       io.NopCloser(strings.NewReader(`<html><title>401 Authorization Required</title><hr>openresty Powered by APISIX</html>`)),
	}
}

func TestIsSessionRevokedRequiresOneBearerChallenge(t *testing.T) {
	tests := []struct {
		name   string
		status int
		header http.Header
		want   bool
	}{
		{
			name:   "exact challenge",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`Bearer error="invalid_token", error_description="` + sessionRevokedDescription + `"`),
			want:   true,
		},
		{
			name:   "case insensitive names and scheme",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`bEaReR ERROR="invalid_token", ERROR_DESCRIPTION="` + sessionRevokedDescription + `"`),
			want:   true,
		},
		{
			name:   "multiple header values and comma in another challenge",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`Basic realm="gateway,auth"`, `Bearer error="invalid_token", error_description="`+sessionRevokedDescription+`"`),
			want:   true,
		},
		{
			name:   "wrong status",
			status: http.StatusOK,
			header: sessionRevokedHeaders(`Bearer error="invalid_token", error_description="` + sessionRevokedDescription + `"`),
			want:   false,
		},
		{
			name:   "missing description",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`Bearer error="invalid_token"`),
			want:   false,
		},
		{
			name:   "description without invalid token",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`Bearer error="expired_token", error_description="` + sessionRevokedDescription + `"`),
			want:   false,
		},
		{
			name:   "different challenges must not combine",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`Bearer error="invalid_token", Basic error_description="` + sessionRevokedDescription + `"`),
			want:   false,
		},
		{
			name:   "conflicting duplicate error is rejected",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`Bearer error="invalid_token", error="expired_token", error_description="` + sessionRevokedDescription + `"`),
			want:   false,
		},
		{
			name:   "conflicting duplicate description is rejected",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`Bearer error="invalid_token", error_description="other", error_description="` + sessionRevokedDescription + `"`),
			want:   false,
		},
		{
			name:   "missing comma between parameters is rejected",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`Bearer error="invalid_token" error_description="` + sessionRevokedDescription + `"`),
			want:   false,
		},
		{
			name:   "empty parameter separator is rejected",
			status: http.StatusUnauthorized,
			header: sessionRevokedHeaders(`Bearer error="invalid_token",, error_description="` + sessionRevokedDescription + `"`),
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := wbexecutor.IsSessionRevoked(tt.status, tt.header); got != tt.want {
				t.Fatalf("IsSessionRevoked(%d, %#v)=%v, want %v", tt.status, tt.header, got, tt.want)
			}
		})
	}
}

func TestClassifySessionRevocationPrecedesBodyCodes(t *testing.T) {
	header := sessionRevokedHeaders(`Bearer error="invalid_token", error_description="` + sessionRevokedDescription + `"`)
	if got := wbexecutor.Classify(http.StatusUnauthorized, `{"code":6004,"msg":"rate limit"}`, header); got != wbexecutor.ErrSessionRevoked {
		t.Fatalf("Classify with explicit revoked challenge=%v, want session_revoked", got)
	}
}

func TestExecuteReadFailurePreservesRevokedChallenge(t *testing.T) {
	gate := wbexecutor.NewAuth401Gate()
	cfg := wbexecutor.Config{
		Auth401Gate: gate,
		Doer: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     sessionRevokedHeaders(`Bearer error="invalid_token", error_description="` + sessionRevokedDescription + `"`),
				Body:       failingReadCloser{},
			}, nil
		},
	}
	req := dummyReq("m")
	req.Cred.AccessToken = "read-failure-revoked"
	_, err := wbexecutor.Execute(context.Background(), cfg, req)
	if err == nil || err.Kind != wbexecutor.ErrSessionRevoked || !gate.IsRevoked(req.Cred.AccessToken) {
		t.Fatalf("error=%v revoked=%v, want session_revoked despite body read failure", err, gate.IsRevoked(req.Cred.AccessToken))
	}
}

type failingReadCloser struct{}

func (failingReadCloser) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (failingReadCloser) Close() error             { return nil }

func TestErrSessionRevokedString(t *testing.T) {
	if got := wbexecutor.ErrSessionRevoked.String(); got != "session_revoked" {
		t.Fatalf("ErrSessionRevoked.String()=%q, want session_revoked", got)
	}
}

func TestExecuteRevokedSessionMarksTokenAndBlocksBothPaths(t *testing.T) {
	gate := wbexecutor.NewAuth401Gate()
	var httpCalls, streamCalls, refreshes atomic.Int32
	cfg := wbexecutor.Config{
		Auth401Gate: gate,
		Refresh: func(context.Context, string, wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshes.Add(1)
			return wbexecutor.Credential{}, nil
		},
		Doer: func(req *http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			if req.Header.Get("Authorization") == "Bearer fresh-login" {
				return okResponse(), nil
			}
			return sessionRevokedResponse(), nil
		},
	}

	req := dummyReq("m")
	req.Cred.AccessToken = "revoked-token"
	_, err := wbexecutor.Execute(context.Background(), cfg, req)
	if err == nil || err.Kind != wbexecutor.ErrSessionRevoked || err.Status != http.StatusUnauthorized {
		t.Fatalf("first error=%v, want session_revoked 401", err)
	}
	if err.Msg != sessionRevokedDescription {
		t.Fatalf("error message=%q, want fixed revoked message", err.Msg)
	}
	if gate.IsRevoked(req.Cred.AccessToken) == false {
		t.Fatal("revoked token was not recorded")
	}
	if strings.Contains(err.Msg, "APISIX") || strings.Contains(err.Msg, "openresty") {
		t.Fatalf("error leaked gateway response: %q", err.Msg)
	}

	streamReq := req
	streamReq.StreamID = "stream-revoked"
	streamCfg := wbexecutor.Config{
		Auth401Gate: gate,
		StreamDoer: func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
			streamCalls.Add(1)
			t.Fatalf("revoked token reached stream upstream")
			return wbexecutor.StreamHandle{}, nil
		},
		StreamEmit:  func(string, []byte) error { return nil },
		StreamClose: func(string, string) {},
	}
	if err := wbexecutor.ExecuteStream(context.Background(), streamCfg, streamReq); err == nil || err.Kind != wbexecutor.ErrSessionRevoked {
		t.Fatalf("stream error=%v, want local session_revoked", err)
	}
	if streamCalls.Load() != 0 || httpCalls.Load() != 1 || refreshes.Load() != 0 {
		t.Fatalf("calls http=%d stream=%d refresh=%d, want 1/0/0", httpCalls.Load(), streamCalls.Load(), refreshes.Load())
	}

	newReq := req
	newReq.Cred.AccessToken = "fresh-login"
	if _, err := wbexecutor.Execute(context.Background(), cfg, newReq); err != nil {
		t.Fatalf("new login token was blocked: %v", err)
	}
	if httpCalls.Load() != 2 {
		t.Fatalf("http calls=%d, want new token to reach upstream once", httpCalls.Load())
	}
}

func TestExecuteRefreshThenRevokedMarksRefreshedToken(t *testing.T) {
	gate := wbexecutor.NewAuth401Gate()
	var requests, refreshes atomic.Int32
	cfg := wbexecutor.Config{
		Auth401Gate: gate,
		Refresh: func(_ context.Context, _ string, cred wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshes.Add(1)
			cred.AccessToken = "refreshed-revoked"
			return cred, nil
		},
		Doer: func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			if req.Header.Get("Authorization") == "Bearer old-token" {
				return unauthorizedResponse(), nil
			}
			return sessionRevokedResponse(), nil
		},
	}
	req := dummyReq("m")
	req.Cred.AccessToken = "old-token"
	_, err := wbexecutor.Execute(context.Background(), cfg, req)
	if err == nil || err.Kind != wbexecutor.ErrSessionRevoked {
		t.Fatalf("error=%v, want session_revoked after refresh", err)
	}
	if !gate.IsRevoked("refreshed-revoked") || gate.IsRevoked("old-token") {
		t.Fatal("revocation fingerprint did not stay on the rejected credential")
	}
	if requests.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("requests=%d refreshes=%d, want 2/1", requests.Load(), refreshes.Load())
	}

	req.Cred.AccessToken = "refreshed-revoked"
	_, err = wbexecutor.Execute(context.Background(), cfg, req)
	if err == nil || err.Kind != wbexecutor.ErrSessionRevoked || requests.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("late revoked credential was not locally blocked: err=%v requests=%d refreshes=%d", err, requests.Load(), refreshes.Load())
	}
}

func TestRefreshFailureAfterOriginalTokenRevokedReturnsSessionRevoked(t *testing.T) {
	gate := wbexecutor.NewAuth401Gate()
	var requests, refreshes atomic.Int32
	cfg := wbexecutor.Config{
		Auth401Gate: gate,
		Refresh: func(context.Context, string, wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshes.Add(1)
			gate.MarkRevoked("refresh-race-old")
			return wbexecutor.Credential{}, io.ErrUnexpectedEOF
		},
		Doer: func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			return unauthorizedResponse(), nil
		},
	}
	req := dummyReq("m")
	req.Cred.AccessToken = "refresh-race-old"
	_, err := wbexecutor.Execute(context.Background(), cfg, req)
	if err == nil || err.Kind != wbexecutor.ErrSessionRevoked || requests.Load() != 1 || refreshes.Load() != 1 {
		t.Fatalf("error=%v requests=%d refreshes=%d, want local session_revoked without retry", err, requests.Load(), refreshes.Load())
	}
}

func TestRefreshReturningPreviouslyRevokedTokenNeverRetries(t *testing.T) {
	gate := wbexecutor.NewAuth401Gate()
	gate.MarkRevoked("refresh-race-returned")
	var requests, refreshes atomic.Int32
	cfg := wbexecutor.Config{
		Auth401Gate: gate,
		Refresh: func(context.Context, string, wbexecutor.Credential) (wbexecutor.Credential, error) {
			refreshes.Add(1)
			return wbexecutor.Credential{AccessToken: "refresh-race-returned"}, nil
		},
		Doer: func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			return unauthorizedResponse(), nil
		},
	}
	req := dummyReq("m")
	req.Cred.AccessToken = "refresh-race-source"
	_, err := wbexecutor.Execute(context.Background(), cfg, req)
	if err == nil || err.Kind != wbexecutor.ErrSessionRevoked || requests.Load() != 1 || refreshes.Load() != 1 {
		t.Fatalf("error=%v requests=%d refreshes=%d, want no retry with revoked refresh output", err, requests.Load(), refreshes.Load())
	}
}

func TestAuth401GateRevokedConcurrentAccess(t *testing.T) {
	gate := wbexecutor.NewAuth401Gate()
	var wg sync.WaitGroup
	for i := 0; i < 128; i++ {
		token := "token-" + strconv.Itoa(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			gate.MarkRevoked(token)
			if !gate.IsRevoked(token) {
				t.Errorf("token %q was not found after MarkRevoked", token)
			}
		}()
	}
	wg.Wait()
	gate.MarkRevoked("")
	if gate.IsRevoked("") {
		t.Fatal("empty token must never be recorded")
	}
}

func TestExecuteStreamRevokedHeadersCrossBlockNonStream(t *testing.T) {
	gate := wbexecutor.NewAuth401Gate()
	var streamCalls, httpCalls atomic.Int32
	streamCfg := wbexecutor.Config{
		Auth401Gate: gate,
		StreamDoer: func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
			streamCalls.Add(1)
			body := `<html><title>401 Authorization Required</title><hr>openresty Powered by APISIX</html>`
			return wbexecutor.StreamHandle{
				StatusCode: http.StatusUnauthorized,
				Headers:    sessionRevokedHeaders(`Bearer error="invalid_token", error_description="` + sessionRevokedDescription + `"`),
				Read:       func() ([]byte, bool, error) { return []byte(body), true, nil },
				Close:      func() {},
			}, nil
		},
		StreamEmit:  func(string, []byte) error { return nil },
		StreamClose: func(string, string) {},
	}
	req := dummyReq("m")
	req.Cred.AccessToken = "stream-revoked"
	if err := wbexecutor.ExecuteStream(context.Background(), streamCfg, req); err == nil || err.Kind != wbexecutor.ErrSessionRevoked {
		t.Fatalf("stream error=%v, want session_revoked", err)
	}

	nonStreamCfg := wbexecutor.Config{
		Auth401Gate: gate,
		Doer: func(*http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			t.Fatalf("stream-revoked token reached non-stream upstream")
			return nil, nil
		},
	}
	if _, err := wbexecutor.Execute(context.Background(), nonStreamCfg, req); err == nil || err.Kind != wbexecutor.ErrSessionRevoked {
		t.Fatalf("non-stream error=%v, want local session_revoked", err)
	}
	if streamCalls.Load() != 1 || httpCalls.Load() != 0 {
		t.Fatalf("calls stream=%d http=%d, want 1/0", streamCalls.Load(), httpCalls.Load())
	}
}
