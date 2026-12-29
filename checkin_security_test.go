package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
)

func TestCheckinSecurityBlockSharedByManualAndAutomaticPaths(t *testing.T) {
	resetCheckinSecurityBlocks()
	t.Cleanup(resetCheckinSecurityBlocks)
	blocked := checkinResult{
		Status:          "failed",
		Message:         "This check-in was blocked for security reasons.",
		Code:            ptrInt64(4003),
		SecurityBlocked: true,
	}
	rememberCheckinSecurityBlockAt("cn1", blocked, time.Now())

	var manualHTTP int
	var violations []string
	manual := &managementService{
		hostCall: benefitHostCall(&violations, benefitTestFiles()[:1], map[string][]byte{"cn1": controlTestCredential()}),
		newHTTPClient: func() (*http.Client, error) {
			manualHTTP++
			return nil, nil
		},
	}
	resp, err := manual.checkinHandler([]byte(`{"auth_index":"cn1"}`))
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Results []struct {
			Status string `json:"status"`
			Code   *int64 `json:"code"`
		} `json:"results"`
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Results) != 1 || body.Results[0].Status != "FAIL" || body.Results[0].Code == nil || *body.Results[0].Code != 4003 {
		t.Fatalf("manual result=%s, want FAIL code=4003", resp.Body)
	}
	if manualHTTP != 0 {
		t.Fatalf("manual path sent %d HTTP requests after security block", manualHTTP)
	}

	var automaticHTTP int
	var automaticErr error
	ticker := &opsTicker{
		now:        time.Now,
		callHostFn: savedCredentialHost(t, wbauth.Credential{AccessToken: "token", Realm: wbauth.RealmCN}),
		hostHTTPFn: func(string) (*http.Client, error) {
			automaticHTTP++
			return nil, nil
		},
		tickHook: func(_ string, err error) { automaticErr = err },
	}
	ticker.runCheckin(accountInfo{authIndex: "cn1", callbackID: "cn1", realm: wbauth.RealmCN})
	if automaticHTTP != 0 || automaticErr == nil {
		t.Fatalf("automatic path sent=%d err=%v, want no HTTP and blocked error", automaticHTTP, automaticErr)
	}
}
