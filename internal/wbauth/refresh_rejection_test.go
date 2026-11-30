package wbauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 上游 HTTP 401 是明确拒绝：必须保留类型化错误供 RPC 边界映射终止码。
func TestRefreshHTTP401ReturnsTypedRejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 401, Msg: "unauthorized"})
	}))
	defer srv.Close()

	cred := Credential{AccessToken: "at_secret_value_12345", RefreshToken: "rt_secret_value_67890"}
	_, err := Refresh(context.Background(), srv.Client(), srv.URL, OriginCN, cred)
	if err == nil {
		t.Fatal("expected error")
	}
	var rejected *RefreshRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("err=%T %v, want *RefreshRejectedError", err, err)
	}
	if rejected.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("HTTPStatus=%d, want 401", rejected.HTTPStatus)
	}
	if strings.Contains(err.Error(), "at_secret_value_12345") || strings.Contains(err.Error(), "rt_secret_value_67890") {
		t.Errorf("rejection leaks token: %q", err.Error())
	}
}

// 业务码 12153（refresh token 失效）即使 HTTP 200 也是终止拒绝，且消息仍脱敏。
func TestRefreshBusinessCode12153ReturnsTypedRejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 12153, Msg: "refresh token invalid: rt_secret_value_67890"})
	}))
	defer srv.Close()

	cred := Credential{AccessToken: "at_secret_value_12345", RefreshToken: "rt_secret_value_67890"}
	_, err := Refresh(context.Background(), srv.Client(), srv.URL, OriginCN, cred)
	if err == nil {
		t.Fatal("expected error")
	}
	var rejected *RefreshRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("err=%T %v, want *RefreshRejectedError", err, err)
	}
	if rejected.HTTPStatus != http.StatusUnauthorized {
		t.Errorf("HTTPStatus=%d, want 401", rejected.HTTPStatus)
	}
	if strings.Contains(err.Error(), "rt_secret_value_67890") {
		t.Errorf("rejection leaks refreshToken: %q", err.Error())
	}
	// 保活侧仍按 12153 识别会话失效，错误文本必须保留业务码。
	if !strings.Contains(err.Error(), "12153") {
		t.Errorf("error=%q, want business code preserved", err.Error())
	}
}

// 403/5xx/传输/非法 JSON/未知业务码/消息里恰好出现 12153，都不是终止拒绝。
func TestRefreshNonTerminalFailuresStayGeneric(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"http403-is-not-terminal", http.StatusForbidden, `{"code":12153,"msg":"forbidden"}`},
		{"http500", http.StatusInternalServerError, `{"code":500,"msg":"boom"}`},
		{"invalid-json", http.StatusOK, `not json`},
		{"unknown-business-code", http.StatusOK, `{"code":12000,"msg":"boom"}`},
		{"incidental-12153-in-message", http.StatusOK, `{"code":12000,"msg":"see 12153"}`},
		{"12153-text-without-business-code", http.StatusOK, `{"code":0,"msg":"12153","data":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			cred := Credential{AccessToken: "at_secret_value_12345", RefreshToken: "rt_secret_value_67890"}
			_, err := Refresh(context.Background(), srv.Client(), srv.URL, OriginCN, cred)
			if err == nil {
				t.Fatal("expected error")
			}
			var rejected *RefreshRejectedError
			if errors.As(err, &rejected) {
				t.Fatalf("non-terminal failure mapped to terminal rejection: %v", err)
			}
		})
	}
}

func TestRefreshTransportErrorStaysGeneric(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	cred := Credential{AccessToken: "at_secret_value_12345", RefreshToken: "rt_secret_value_67890"}
	_, err := Refresh(context.Background(), &http.Client{Timeout: 2 * time.Second}, url, OriginCN, cred)
	if err == nil {
		t.Fatal("expected error")
	}
	var rejected *RefreshRejectedError
	if errors.As(err, &rejected) {
		t.Fatalf("transport failure mapped to terminal rejection: %v", err)
	}
}
