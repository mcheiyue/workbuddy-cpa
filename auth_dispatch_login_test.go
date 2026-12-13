package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// startLoginMockHost 拦截宿主 HTTP 回调，记录真实请求 URL，并返回固定的 auth state 响应。
func startLoginMockHost(t *testing.T, gotURL *string) {
	t.Helper()
	orig := hostJSONCall
	t.Cleanup(func() { hostJSONCall = orig })
	hostJSONCall = func(method string, payload any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostHTTPDo {
			t.Fatalf("unexpected host method: %s", method)
		}
		req, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		var call struct {
			Request struct {
				URL string `json:"URL"`
			} `json:"request"`
		}
		if err := json.Unmarshal(req, &call); err != nil {
			t.Fatalf("decode call payload: %v", err)
		}
		*gotURL = call.Request.URL
		resp := hostHTTPResponse{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"Content-Type": {"application/json"}},
			Body:       []byte(`{"code":0,"msg":"OK","data":{"state":"st-1","authUrl":"https://example.com/auth"}}`),
		}
		raw, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("marshal response: %v", err)
		}
		return raw, nil
	}
}

func startLoginRaw(t *testing.T, metadata map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(rpcAuthLoginStartRequest{
		AuthLoginStartRequest: pluginapi.AuthLoginStartRequest{
			Metadata: metadata,
		},
		HostCallbackID: "cb-test",
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return raw
}

// realm=global：state 必须打 workbuddy.ai，且响应回填 realm 供 Poll 使用。
func TestHandleAuthLoginStart_GlobalRealm(t *testing.T) {
	var gotURL string
	startLoginMockHost(t, &gotURL)
	resp, err := handleAuthLoginStart(context.Background(), startLoginRaw(t, map[string]any{"realm": "global"}))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !strings.HasPrefix(gotURL, "https://www.workbuddy.ai/v2/plugin/auth/state") {
		t.Fatalf("state URL=%q, want workbuddy.ai base", gotURL)
	}
	if resp.URL == "" || resp.State == "" {
		t.Fatalf("resp missing url/state: %+v", resp)
	}
	if got, _ := resp.Metadata["realm"].(string); got != "global" {
		t.Fatalf("Metadata.realm=%q, want global (poll must reuse it)", got)
	}
}

// 无 metadata：落默认 CN（copilot 域），回填 cn。
func TestHandleAuthLoginStart_DefaultCNRealm(t *testing.T) {
	var gotURL string
	startLoginMockHost(t, &gotURL)
	resp, err := handleAuthLoginStart(context.Background(), startLoginRaw(t, nil))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !strings.HasPrefix(gotURL, "https://www.workbuddy.cn/v2/plugin/auth/state") {
		t.Fatalf("state URL=%q, want workbuddy.cn CN base", gotURL)
	}
	if got, _ := resp.Metadata["realm"].(string); got != "cn" {
		t.Fatalf("Metadata.realm=%q, want cn", got)
	}
}

func TestHandleAuthLoginPollOwnsUnknownExpiry(t *testing.T) {
	for _, expiresIn := range []int64{3600, 0, -1} {
		t.Run((time.Duration(expiresIn) * time.Second).String(), func(t *testing.T) {
			oldCall, oldOps, oldPending := hostJSONCall, ops, pendingLogins
			ops = &opsTicker{now: time.Now, listAccountsFn: func() []accountInfo { return nil }}
			pendingLogins = newPendingLogins()
			t.Cleanup(func() {
				ops.stop()
				hostJSONCall, ops, pendingLogins = oldCall, oldOps, oldPending
			})
			hostJSONCall = func(method string, input any) (json.RawMessage, error) {
				if method != pluginabi.MethodHostHTTPDo {
					t.Fatalf("unexpected host method %s", method)
				}
				var call struct{ Request pluginapi.HTTPRequest }
				raw, err := json.Marshal(input)
				if err != nil || json.Unmarshal(raw, &call) != nil {
					t.Fatal("invalid HTTP callback request")
				}
				var data any = map[string]any{"accessToken": "new-access", "refreshToken": "new-refresh", "expiresIn": expiresIn}
				if strings.Contains(call.Request.URL, "/login/account") {
					data = map[string]string{"uid": "same-uid", "nickname": "new-name"}
				}
				body, err := json.Marshal(map[string]any{"code": 0, "data": data})
				if err != nil {
					t.Fatal(err)
				}
				return json.Marshal(hostHTTPResponse{StatusCode: http.StatusOK, Body: body})
			}
			raw, err := json.Marshal(rpcAuthLoginPollRequest{AuthLoginPollRequest: pluginapi.AuthLoginPollRequest{State: "opaque-state"}, HostCallbackID: "local-callback"})
			if err != nil {
				t.Fatal(err)
			}
			response, err := handleAuthLoginPoll(context.Background(), raw)
			if err != nil || response.Status != pluginapi.AuthLoginStatusSuccess {
				t.Fatalf("poll failed: %v", err)
			}
			var saved struct {
				Auth struct {
					ExpiresAt int64 `json:"expiresAt"`
				} `json:"auth"`
			}
			if err := json.Unmarshal(response.Auth.StorageJSON, &saved); err != nil {
				t.Fatal(err)
			}
			expiry, present := response.Auth.Metadata["expires_at"]
			if !present {
				t.Fatal("login must explicitly replace the old expiry")
			}
			if expiresIn <= 0 && (saved.Auth.ExpiresAt != 0 || expiry != nil || response.Auth.NextRefreshAfter.Year() != 9999) {
				t.Fatal("missing upstream expiry must remain unknown instead of expiring immediately")
			}
			if expiresIn > 0 && (saved.Auth.ExpiresAt <= time.Now().Unix() || expiry == nil) {
				t.Fatal("known login expiry was lost")
			}
		})
	}
}
