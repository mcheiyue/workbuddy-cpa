package wbdevice

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"runtime"
	"testing"
)

func TestResolveDisabledKeepsStaticToken(t *testing.T) {
	t.Setenv("CODEBUDDY_TURING_TOKEN_SOCKET", "")
	t.Setenv("CODEBUDDY_TURING_TOKEN_REQUIRED", "1")
	got, err := Resolve(context.Background(), "cn", "", "static-token")
	if err != nil || got.Value != "static-token" || got.Dynamic {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

func TestResolveEnterpriseSkipsHostWorker(t *testing.T) {
	t.Setenv("CODEBUDDY_TURING_TOKEN_SOCKET", t.TempDir()+"/missing.sock")
	t.Setenv("CODEBUDDY_TURING_TOKEN_REQUIRED", "1")
	got, err := Resolve(context.Background(), "cn", "enterprise-1", "static-token")
	if err != nil || got.Value != "static-token" || got.Dynamic {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

func TestApplyDynamicTokenUsesOfficialIdentityAndClearsSyntheticIDs(t *testing.T) {
	h := make(http.Header)
	h.Set("X-Machine-ID", "machine")
	h.Set("X-Session-ID", "session")
	Apply(h, Token{Value: "v3:device", Dynamic: true})
	if h.Get("X-Device-Token") != "v3:device" || h.Get("X-Machine-ID") != "" || h.Get("X-Session-ID") != "" {
		t.Fatalf("headers=%v", h)
	}
	if h.Get("X-Client-Version") != "5.13.2" || h.Get("X-Client-Platform") != "windows" ||
		h.Get("X-Client-Product") != "workbuddy-desktop" || h.Get("X-Custom-Channel-Id") != "109144" ||
		h.Get("X-Product") != "SaaS" {
		t.Fatalf("official headers=%v", h)
	}
}

func TestResolveUnixWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket is not available on Windows")
	}
	path := t.TempDir() + "/token.sock"
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/token" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "v3:from-worker"})
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	t.Setenv("CODEBUDDY_TURING_TOKEN_SOCKET", path)
	t.Setenv("CODEBUDDY_TURING_TOKEN_REQUIRED", "1")
	got, err := Resolve(context.Background(), "cn", "", "static-token")
	if err != nil || got.Value != "v3:from-worker" || !got.Dynamic {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

func TestResolveWorkerErrorDoesNotExposeRawDetails(t *testing.T) {
	t.Setenv("CODEBUDDY_TURING_TOKEN_SOCKET", t.TempDir()+"/missing.sock")
	t.Setenv("CODEBUDDY_TURING_TOKEN_REQUIRED", "1")
	_, err := Resolve(context.Background(), "cn", "", "static-token")
	if err == nil || ErrorCode(err) != "worker_unavailable" {
		t.Fatalf("err=%v code=%q", err, ErrorCode(err))
	}
}
