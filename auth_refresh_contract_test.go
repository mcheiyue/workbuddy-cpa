package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const contractStorageJSON = `{"type":"workbuddy","auth":{"accessToken":"at_secret_value_12345","refreshToken":"rt_secret_value_67890","expiresAt":1893456000,"realm":"cn"},"account":{"uid":"u1"}}`

// runAuthRefresh 以宿主 HTTP 回调桩执行一次 auth.refresh RPC，返回信封。
func runAuthRefresh(t *testing.T, status int, body string, storage ...string) pluginabi.Envelope {
	t.Helper()
	oldCall, oldOps := hostJSONCall, ops
	ops = &opsTicker{now: time.Now, listAccountsFn: func() []accountInfo { return nil }}
	t.Cleanup(func() {
		ops.stop()
		hostJSONCall, ops = oldCall, oldOps
	})
	hostJSONCall = func(method string, payload any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			t.Fatalf("unexpected host method %s", method)
		}
		return json.Marshal(hostHTTPResponse{
			StatusCode: status,
			Headers:    http.Header{"Content-Type": {"application/json"}},
			Body:       []byte(body),
		})
	}
	storageJSON := contractStorageJSON
	if len(storage) > 0 {
		storageJSON = storage[0]
	}
	raw, err := json.Marshal(rpcAuthRefreshRequest{
		AuthRefreshRequest: pluginapi.AuthRefreshRequest{
			AuthID:      "u1",
			StorageJSON: []byte(storageJSON),
		},
		HostCallbackID: "cb-contract",
	})
	if err != nil {
		t.Fatal(err)
	}
	envelopeRaw, err := handleMethod(pluginabi.MethodAuthRefresh, raw)
	if err != nil {
		t.Fatal(err)
	}
	var env pluginabi.Envelope
	if err := json.Unmarshal(envelopeRaw, &env); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, envelopeRaw)
	}
	return env
}

func TestAuthRefreshSuccessSchedulesKnownAndUnknownExpiry(t *testing.T) {
	cases := []struct {
		name          string
		storage       string
		body          string
		wantExpiry    bool
		wantImmediate bool
	}{
		{
			name:       "known-expiry-from-response",
			storage:    `{"type":"workbuddy","auth":{"accessToken":"old-at","refreshToken":"old-rt","expiresAt":1893456000,"realm":"cn"},"account":{"uid":"u1"}}`,
			body:       `{"code":0,"data":{"accessToken":"new-at","refreshToken":"new-rt","expiresIn":3600}}`,
			wantExpiry: true,
		},
		{
			name:       "known-expiry-from-saved-credential",
			storage:    `{"type":"workbuddy","auth":{"accessToken":"old-at","refreshToken":"old-rt","expiresAt":1893456000,"realm":"cn"},"account":{"uid":"u1"}}`,
			body:       `{"code":0,"data":{"accessToken":"new-at","refreshToken":"new-rt"}}`,
			wantExpiry: true,
		},
		{
			name:          "unknown-expiry",
			storage:       `{"type":"workbuddy","auth":{"accessToken":"old-at","refreshToken":"old-rt","realm":"cn"},"account":{"uid":"u1"}}`,
			body:          `{"code":0,"data":{"accessToken":"new-at","refreshToken":"new-rt"}}`,
			wantImmediate: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			started := time.Now()
			env := runAuthRefresh(t, http.StatusOK, tc.body, tc.storage)
			if !env.OK || env.Error != nil {
				t.Fatalf("expected successful envelope, got %+v", env)
			}
			var result pluginapi.AuthRefreshResponse
			if err := json.Unmarshal(env.Result, &result); err != nil {
				t.Fatalf("decode result: %v (%s)", err, env.Result)
			}
			var stored struct {
				Auth struct {
					AccessToken  string `json:"accessToken"`
					RefreshToken string `json:"refreshToken"`
					ExpiresAt    int64  `json:"expiresAt"`
				} `json:"auth"`
			}
			if err := json.Unmarshal(result.Auth.StorageJSON, &stored); err != nil {
				t.Fatalf("decode stored auth: %v", err)
			}
			if stored.Auth.AccessToken != "new-at" || stored.Auth.RefreshToken != "new-rt" {
				t.Fatalf("rotated tokens not persisted: %+v", stored.Auth)
			}
			if result.Auth.Metadata["access_token"] != "new-at" || result.Auth.Metadata["refresh_token"] != "new-rt" {
				t.Fatalf("rotated token metadata incorrect: %v", result.Auth.Metadata)
			}
			if tc.wantExpiry {
				if _, ok := result.Auth.Metadata["expires_at"]; !ok {
					t.Fatalf("known expiry metadata missing: %v", result.Auth.Metadata)
				}
			} else if _, ok := result.Auth.Metadata["expires_at"]; ok {
				t.Fatalf("unknown expiry metadata unexpectedly present: %v", result.Auth.Metadata)
			}
			if tc.wantExpiry && stored.Auth.ExpiresAt <= 0 {
				t.Fatalf("known expiry missing: %+v", stored.Auth)
			}
			if !tc.wantExpiry && stored.Auth.ExpiresAt != 0 {
				t.Fatalf("unknown expiry changed: %+v", stored.Auth)
			}
			if tc.wantImmediate && !result.NextRefreshAfter.Before(started) {
				t.Fatalf("expected immediate refresh, got %v", result.NextRefreshAfter)
			}
			if !tc.wantImmediate && result.NextRefreshAfter.Before(started) {
				t.Fatalf("unexpected immediate refresh: %v", result.NextRefreshAfter)
			}
			if tc.wantExpiry {
				var saved struct {
					Auth struct {
						ExpiresAt int64 `json:"expiresAt"`
					} `json:"auth"`
				}
				if err := json.Unmarshal(result.Auth.StorageJSON, &saved); err != nil {
					t.Fatal(err)
				}
				want := time.Unix(saved.Auth.ExpiresAt, 0).Add(-5 * time.Minute)
				if delta := result.NextRefreshAfter.Sub(want); delta > time.Second || delta < -time.Second {
					t.Fatalf("NextRefreshAfter=%v, want ~%v", result.NextRefreshAfter, want)
				}
			} else if result.NextRefreshAfter.Year() != 9999 || result.NextRefreshAfter.Month() != time.December || result.NextRefreshAfter.Day() != 31 {
				t.Fatalf("unknown expiry NextRefreshAfter=%v, want finite far-future time", result.NextRefreshAfter)
			}
		})
	}
}

// 真拒绝必须在 RPC 边界映射成宿主认识的终止码 + 401；这是宿主保留未过期 AT、
// 置 RequiresSignIn 的唯一入口。
func TestAuthRefreshMapsRejectionToTerminalEnvelope(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"business-code-12153-invalid-grant", http.StatusOK, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := runAuthRefresh(t, tc.status, tc.body)
			if env.OK {
				t.Fatal("expected ok=false")
			}
			if env.Error == nil {
				t.Fatal("missing error")
			}
			if env.Error.Code != "refresh_token_invalidated" {
				t.Errorf("code=%q, want refresh_token_invalidated", env.Error.Code)
			}
			if env.Error.HTTPStatus != http.StatusUnauthorized {
				t.Errorf("http_status=%d, want 401", env.Error.HTTPStatus)
			}
			if msg := env.Error.Message; msg == "" ||
				strings.Contains(msg, "at_secret_value_12345") || strings.Contains(msg, "rt_secret_value_67890") {
				t.Errorf("message not sanitized: %q", msg)
			}
		})
	}
}

func TestAuthRefreshSessionRevocationIsNotRefreshTokenInvalidation(t *testing.T) {
	oldGate := sharedAuth401Gate
	sharedAuth401Gate = wbexecutor.NewAuth401Gate()
	t.Cleanup(func() { sharedAuth401Gate = oldGate })
	oldOps, oldCall := ops, hostJSONCall
	ops = &opsTicker{now: time.Now, listAccountsFn: func() []accountInfo { return nil }}
	t.Cleanup(func() { ops.stop(); ops = oldOps; hostJSONCall = oldCall })
	var calls int
	hostJSONCall = func(method string, _ any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			return nil, errUnexpectedMethod
		}
		calls++
		return json.Marshal(hostHTTPResponse{
			StatusCode: http.StatusUnauthorized,
			Headers:    http.Header{"WWW-Authenticate": {`Bearer error="invalid_token", error_description="Session has been revoked, please login again"`}},
		})
	}
	raw, err := json.Marshal(rpcAuthRefreshRequest{
		AuthRefreshRequest: pluginapi.AuthRefreshRequest{AuthID: "revoked-session", StorageJSON: []byte(contractStorageJSON)},
		HostCallbackID:     "cb-contract",
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := handleAuthMethod(pluginabi.MethodAuthRefresh, raw)
	if err != nil {
		t.Fatal(err)
	}
	var env pluginabi.Envelope
	if err := json.Unmarshal(result, &env); err != nil {
		t.Fatal(err)
	}
	if env.OK || env.Error == nil || env.Error.Code != "session_revoked" || env.Error.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("envelope=%+v, want non-retryable session_revoked 502", env)
	}
	if calls != 1 {
		t.Fatalf("upstream refresh calls=%d, want 1", calls)
	}
}

// 403/5xx/非法 JSON 必须保持普通 auth_error 且无 HTTP 状态，宿主据此走可重试分支。
func TestAuthRefreshNonTerminalStaysAuthError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"http403", http.StatusForbidden, `{"code":12153,"msg":"forbidden"}`},
		{"http401-gateway-html", http.StatusUnauthorized, `<html><title>401 Authorization Required</title><hr>openresty Powered by APISIX</html>`},
		{"http401-generic", http.StatusUnauthorized, `{"code":401,"msg":"unauthorized"}`},
		{"http500", http.StatusInternalServerError, `oops`},
		{"invalid-json", http.StatusOK, `not json`},
		{"12153-without-terminal-verdict", http.StatusOK, `{"code":12153,"msg":"refresh temporarily rejected"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := runAuthRefresh(t, tc.status, tc.body)
			if env.OK || env.Error == nil {
				t.Fatalf("expected error envelope, got %+v", env)
			}
			if env.Error.Code != "auth_error" {
				t.Errorf("code=%q, want auth_error", env.Error.Code)
			}
			if env.Error.HTTPStatus != 0 {
				t.Errorf("http_status=%d, want 0 (must stay nonterminal)", env.Error.HTTPStatus)
			}
		})
	}
}

// parse 必须把宿主状态补进投影 Metadata，而不是整体替换掉 token 投影。
func TestAuthParseMergesHostStateIntoProjectedMetadata(t *testing.T) {
	raw, err := json.Marshal(pluginapi.AuthParseRequest{
		Provider: "workbuddy",
		FileName: "u1.json",
		RawJSON:  []byte(`{"type":"workbuddy","auth":{"accessToken":"at1","refreshToken":"rt1","expiresAt":1893456000,"realm":"cn"},"account":{"uid":"u1","nickname":"n"},"disabled":true,"note":"restricted"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	parsed, err := handleAuthParse(raw)
	if err != nil {
		t.Fatal(err)
	}
	md := parsed.Auth.Metadata
	if md["access_token"] != "at1" || md["refresh_token"] != "rt1" {
		t.Fatalf("token projection lost after parse: %v", md)
	}
	if got, ok := md["expires_at"]; !ok || got == nil {
		t.Fatalf("expires_at lost after parse: %v", md)
	}
	if md["disabled"] != true || md["note"] != "restricted" {
		t.Fatalf("host state lost after parse: %v", md)
	}
}
