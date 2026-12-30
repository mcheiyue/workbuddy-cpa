package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRunKeepaliveRenewalRejectionPreservesAccessState(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name         string
		expiresAt    int64
		priorFails   int
		status       int
		body         string
		wantDisabled bool
		wantTerminal bool
	}{
		{"unexpired", now.Add(time.Hour).Unix(), 0, 200, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`, false, true},
		{"expired", now.Add(-time.Second).Unix(), 0, 200, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`, true, true},
		{"unknown", 0, 0, 200, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`, true, true},
		{"prior access rejection", now.Add(time.Hour).Unix(), 1, 200, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`, true, true},
		{"already disabled", now.Add(time.Hour).Unix(), 3, 200, `{"code":12153,"msg":"invalid_grant: refresh token revoked"}`, true, true},
		{"http401", now.Add(time.Hour).Unix(), 0, 401, `{}`, false, false},
		{"ambiguous 12153", now.Add(-time.Second).Unix(), 0, 200, `{"code":12153,"msg":"session dead"}`, false, false},
		{"transient", now.Add(time.Hour).Unix(), 0, 503, `{}`, false, false},
		{"incidental code", 0, 0, 200, `{"code":12000,"msg":"see 12153"}`, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			counter := swapDeadCounter(t)
			for range tc.priorFails {
				counter.note("renewal")
			}
			stored := []byte(fmt.Sprintf(`{"auth":{"accessToken":"test-access","refreshToken":"test-refresh","expiresAt":%d,"realm":"cn"},"account":{"uid":"renewal"},"disabled":true}`, tc.expiresAt))
			var saves, calls int
			var outcomes []error
			ticker := &opsTicker{
				now: func() time.Time { return now },
				callHostFn: func(method string, payload any) (json.RawMessage, error) {
					switch method {
					case pluginabi.MethodHostAuthGet:
						return json.Marshal(pluginapi.HostAuthGetResponse{AuthIndex: "renewal", JSON: stored})
					case pluginabi.MethodHostAuthSave:
						saves++
					}
					return nil, errUnexpectedMethod
				},
				hostHTTPFn: func(string) (*http.Client, error) {
					return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
						calls++
						w.WriteHeader(tc.status)
						if _, err := w.Write([]byte(tc.body)); err != nil {
							t.Errorf("write refresh response: %v", err)
						}
					}}}, nil
				},
				tickHook: func(_ string, err error) { outcomes = append(outcomes, err) },
			}
			acct := accountInfo{authIndex: "renewal", authID: "renewal", fileName: "renewal.json", realm: wbauth.RealmCN}
			// discover 时的旧快照不含到期时间，必须使用锁内重读的凭据。
			for range 3 {
				ticker.runKeepalive(acct)
			}
			if counter.isDisabled("renewal") != tc.wantDisabled {
				t.Errorf("disabled=%v, want %v", counter.isDisabled("renewal"), tc.wantDisabled)
			}
			if !tc.wantDisabled && counter.count("renewal") != 0 {
				t.Errorf("refresh-only failure accumulated %d access rejections", counter.count("renewal"))
			}
			if saves != 0 || calls != 3 || len(outcomes) != 3 {
				t.Fatalf("saves/calls/outcomes=%d/%d/%d, want 0/3/3", saves, calls, len(outcomes))
			}
			for _, err := range outcomes {
				if err == nil {
					t.Fatal("failed refresh was reported as success")
				}
				var rejected *wbauth.RefreshRejectedError
				if errors.As(err, &rejected) != tc.wantTerminal {
					t.Errorf("terminal type=%v, want %v", rejected != nil, tc.wantTerminal)
				}
			}
		})
	}
}
