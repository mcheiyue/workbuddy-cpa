package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func savedCredentialHost(t *testing.T, cred wbauth.Credential) func(string, any) (json.RawMessage, error) {
	t.Helper()
	return func(method string, _ any) (json.RawMessage, error) {
		if method != pluginabi.MethodHostAuthGet {
			return nil, errUnexpectedMethod
		}
		return json.Marshal(pluginapi.HostAuthGetResponse{JSON: cred.AuthData("").StorageJSON})
	}
}

func TestOpsTasksReadSavedCredentialsAfterRelogin(t *testing.T) {
	for _, name := range []string{"checkin", "quota", "claim", "benefits"} {
		t.Run(name, func(t *testing.T) {
			fresh := wbauth.Credential{AccessToken: "new-access", RefreshToken: "new-refresh", UID: "same-uid", Realm: wbauth.RealmCN}
			var requests int
			var outcome error
			ticker := &opsTicker{
				now: time.Now,
				callHostFn: func(method string, _ any) (json.RawMessage, error) {
					if method != pluginabi.MethodHostAuthGet {
						return nil, errUnexpectedMethod
					}
					return json.Marshal(pluginapi.HostAuthGetResponse{AuthIndex: "same-index", JSON: fresh.AuthData("").StorageJSON})
				},
				hostHTTPFn: func(string) (*http.Client, error) {
					return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
						requests++
						if r.Header.Get("Authorization") != "Bearer new-access" {
							t.Error("background request used the credential captured before relogin")
						}
						w.Header().Set("Content-Type", "application/json")
						if strings.Contains(r.URL.Path, "checkin-activity-status") {
							w.Write([]byte(`{"code":0,"data":{"active":true,"today_checked_in":false}}`))
						} else {
							w.Write([]byte(`{"code":0,"data":{}}`))
						}
					}}}, nil
				},
				tickHook: func(_ string, err error) { outcome = err },
			}
			acct := accountInfo{authIndex: "same-index", realm: wbauth.RealmCN, cred: wbauth.Credential{AccessToken: "old-access"}}
			for _, task := range opsDailyTasks {
				if task.name == name {
					task.run(ticker, acct)
					break
				}
			}
			if requests == 0 || outcome != nil {
				t.Fatalf("requests=%d outcome=%v", requests, outcome)
			}
		})
	}
}

func TestOpsTasksDoNotFallBackToOldCredentials(t *testing.T) {
	for _, name := range []string{"checkin", "quota", "claim", "benefits"} {
		t.Run(name, func(t *testing.T) {
			var requests int
			var outcome error
			readErr := errors.New("saved credential unavailable")
			ticker := &opsTicker{
				now:        time.Now,
				callHostFn: func(string, any) (json.RawMessage, error) { return nil, readErr },
				hostHTTPFn: func(string) (*http.Client, error) {
					return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, _ *http.Request) {
						requests++
						w.Write([]byte(`{"code":0,"data":{}}`))
					}}}, nil
				},
				tickHook: func(_ string, err error) { outcome = err },
			}
			for _, task := range opsDailyTasks {
				if task.name == name {
					task.run(ticker, accountInfo{authIndex: "same-index", realm: wbauth.RealmCN, cred: wbauth.Credential{AccessToken: "old-access"}})
					break
				}
			}
			if requests != 0 || !errors.Is(outcome, readErr) {
				t.Fatalf("requests=%d outcome=%v; want no requests and the read failure", requests, outcome)
			}
		})
	}
}

func TestCheckinLateFailureDoesNotDisableReloggedAccount(t *testing.T) {
	d := swapDeadCounter(t)
	d.note("same-index")
	d.note("same-index")
	cred := wbauth.Credential{AccessToken: "old-access", UID: "same-uid", Realm: wbauth.RealmCN}
	var outcome error
	ticker := &opsTicker{
		now: time.Now,
		callHostFn: func(method string, _ any) (json.RawMessage, error) {
			if method != pluginabi.MethodHostAuthGet {
				return nil, errUnexpectedMethod
			}
			return json.Marshal(pluginapi.HostAuthGetResponse{JSON: cred.AuthData("").StorageJSON})
		},
		hostHTTPFn: func(string) (*http.Client, error) {
			return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, _ *http.Request) {
				cred.AccessToken = "relogin-access"
				w.Write([]byte(`{"code":12153,"msg":"session dead"}`))
			}}}, nil
		},
		tickHook: func(_ string, err error) { outcome = err },
	}
	ticker.runCheckin(accountInfo{authIndex: "same-index", realm: wbauth.RealmCN})
	if d.isDisabled("same-index") || d.count("same-index") != 2 || outcome == nil {
		t.Fatalf("late failure changed new credential state: disabled=%t count=%d outcome=%v", d.isDisabled("same-index"), d.count("same-index"), outcome)
	}
}
