package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
)

type checkinRoundTripper func(*http.Request) (*http.Response, error)

func (f checkinRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRunCheckinTransientFailuresDoNotDisableOrWriteQuota(t *testing.T) {
	swapDeadCounter(t)
	previousState := globalSchedulerState
	globalSchedulerState = newSchedulerState()
	t.Cleanup(func() { globalSchedulerState = previousState })

	for _, tc := range []struct {
		name string
		trip checkinRoundTripper
	}{
		{
			name: "network timeout",
			trip: func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded },
		},
		{
			name: "http 403",
			trip: func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"code":0,"msg":"permission denied"}`)),
					Request:    req,
				}, nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const authID = "transient-checkin"
			var checkErr error
			ticker := &opsTicker{
				now:        time.Now,
				callHostFn: savedCredentialHost(t, wbauth.Credential{AccessToken: "synthetic-access-token", Realm: wbauth.RealmCN}),
				hostHTTPFn: func(string) (*http.Client, error) { return &http.Client{Transport: tc.trip}, nil },
				tickHook:   func(_ string, err error) { checkErr = err },
			}
			ticker.runCheckin(accountInfo{
				authIndex:  authID,
				callbackID: authID,
				realm:      wbauth.RealmCN,
				cred:       wbauth.Credential{AccessToken: "synthetic-access-token"},
			})
			if checkErr == nil || checkinStatus(checkErr) != "FAIL" || isSessionDead(checkErr) {
				t.Fatalf("checkin error=%v status=%q session_dead=%v", checkErr, checkinStatus(checkErr), isSessionDead(checkErr))
			}
			if deadSessions.isDisabled(authID) || deadSessions.count(authID) != 0 {
				t.Fatalf("transient failure changed dead-session state: disabled=%v count=%d", deadSessions.isDisabled(authID), deadSessions.count(authID))
			}
			globalSchedulerState.mu.RLock()
			_, hasSnapshot := globalSchedulerState.credits[authID]
			globalSchedulerState.mu.RUnlock()
			if hasSnapshot {
				t.Fatal("failed check-in wrote a quota snapshot")
			}
			if tc.name == "http 403" {
				var upstream *upstreamError
				if !asUpstreamError(checkErr, &upstream) || upstream.status != http.StatusForbidden {
					t.Fatalf("HTTP 403 changed classification: %v", checkErr)
				}
			}
		})
	}
}
