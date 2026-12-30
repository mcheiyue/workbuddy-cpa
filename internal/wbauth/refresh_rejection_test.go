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

// 裸 HTTP 401（包括网关 HTML/通用 unauthorized）不能证明 refresh token 已失效。
func TestRefreshHTTP401StaysGeneric(t *testing.T) {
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
	if errors.As(err, &rejected) {
		t.Fatalf("generic HTTP 401 mapped to terminal rejection: %v", err)
	}
	if strings.Contains(err.Error(), "at_secret_value_12345") || strings.Contains(err.Error(), "rt_secret_value_67890") {
		t.Errorf("rejection leaks token: %q", err.Error())
	}
}

func TestRefreshExplicitSessionRevocationIsTerminal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("WWW-Authenticate", `Bearer error="invalid_token", error_description="Session has been revoked, please login again"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	_, err := Refresh(context.Background(), srv.Client(), srv.URL, OriginCN, Credential{AccessToken: "at", RefreshToken: "rt"})
	var revoked SessionRevokedError
	if !errors.As(err, &revoked) || !strings.Contains(err.Error(), "Session has been revoked") {
		t.Fatalf("err=%v, want sanitized terminal revocation", err)
	}
}

// 12153 + 明确 invalid_grant 判词才是终止拒绝，且消息仍脱敏。
func TestRefreshBusinessCode12153ReturnsTypedRejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 12153, Msg: "invalid_grant: refresh token revoked rt_secret_value_67890"})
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
		{"12153-without-terminal-verdict", http.StatusOK, `{"code":12153,"msg":"refresh temporarily rejected"}`},
		{"http401-html-gateway", http.StatusUnauthorized, `<html><title>401 Authorization Required</title><hr>openresty Powered by APISIX</html>`},
		{"http401-generic-json", http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`},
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
