package wbexecutor_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"runtime"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

func TestBuildChatHeadersPassesUIDToDynamicDeviceWorker(t *testing.T) {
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
		if got := r.Header.Get("X-WorkBuddy-Account-UID"); got != "uid-chat" {
			t.Errorf("X-WorkBuddy-Account-UID=%q, want uid-chat", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "v3:from-worker"})
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	t.Setenv("CODEBUDDY_TURING_TOKEN_SOCKET", path)
	t.Setenv("CODEBUDDY_TURING_TOKEN_REQUIRED", "1")

	req, err := http.NewRequest(http.MethodPost, "https://www.workbuddy.cn/chat", nil)
	if err != nil {
		t.Fatal(err)
	}
	cred := wbexecutor.Credential{Realm: "cn", UID: "uid-chat", AccessToken: "token"}
	if err := wbexecutor.BuildChatHeadersWithContext(context.Background(), req, cred, "conv", "0123456789abcdef0123456789abcdef", ""); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("X-Device-Token"); got != "v3:from-worker" {
		t.Fatalf("X-Device-Token=%q", got)
	}
	if got := req.Header.Get("X-Client-Product"); got != "workbuddy-desktop" {
		t.Fatalf("X-Client-Product=%q, want workbuddy-desktop", got)
	}
	if got := req.Header.Get("X-Product"); got != "SaaS" {
		t.Fatalf("X-Product=%q, want SaaS", got)
	}
	if got := req.Header.Get("X-Root-Request-ID"); got != "" {
		t.Fatalf("X-Root-Request-ID=%q, want absent", got)
	}
	if got := req.Header.Get("X-Machine-ID"); got != "" {
		t.Fatalf("dynamic X-Machine-ID=%q, want absent", got)
	}
	if got := req.Header.Get("X-Session-ID"); got != "" {
		t.Fatalf("dynamic X-Session-ID=%q, want absent", got)
	}
}
