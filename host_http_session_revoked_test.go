package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

func TestDirectClientBlocksPreviouslyRevokedSession(t *testing.T) {
	oldGate := sharedAuth401Gate
	sharedAuth401Gate = wbexecutor.NewAuth401Gate()
	t.Cleanup(func() { sharedAuth401Gate = oldGate })
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", error_description="Session has been revoked, please login again"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	client, err := newDirectControlClient()
	if err != nil {
		t.Fatal(err)
	}
	request := func(wantBlocked bool) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer revoked-token")
		resp, err := client.Do(req)
		if wantBlocked && err == nil {
			resp.Body.Close()
			t.Fatal("previously revoked session unexpectedly reached upstream")
		}
		if wantBlocked && !errors.Is(err, errSessionRevoked) {
			t.Fatalf("error=%v, want session revoked", err)
		}
		if !wantBlocked && (err != nil || resp.StatusCode != http.StatusUnauthorized) {
			t.Fatalf("initial upstream response=%v, err=%v; want HTTP 401", resp, err)
		}
		if resp != nil {
			resp.Body.Close()
		}
	}
	request(false)
	request(true)
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls=%d, want 1", got)
	}
}
