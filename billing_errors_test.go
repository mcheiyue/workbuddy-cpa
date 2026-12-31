package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestDoBillingJSONExtractsAndRedactsFailureReason(t *testing.T) {
	const access = "access-token-secret-123456"
	const refresh = "refresh-token-secret-123456"
	const device = "device-token-secret-123456"
	cred := wbauth.Credential{AccessToken: access, RefreshToken: refresh, DeviceToken: device}
	businessBody, err := json.Marshal(map[string]any{
		"code": 12153,
		"msg":  "session expired; " + access + " " + refresh + " " + device,
		"data": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		status   int
		body     string
		want     string
		code     int
		notWants []string
	}{
		{"msg priority", http.StatusBadGateway, `{"code":429,"msg":"quota busy","message":"other","error":{"message":"nested"}}`, "quota busy", 429, []string{"other", "nested"}},
		{"message fallback", http.StatusBadRequest, `{"message":"invalid request","error":{"message":"nested"}}`, "invalid request", 0, []string{"nested"}},
		{"nested message", http.StatusUnauthorized, `{"error":{"message":"session denied"}}`, "session denied", 0, nil},
		{"business envelope", http.StatusOK, string(businessBody), "session expired", 12153, nil},
		{"html plain text", http.StatusBadGateway, `<html><script>Bearer ` + access + `</script><style>secret</style><body>Quota refused</body></html>`, "Quota refused", 0, []string{"secret"}},
		{"empty json detail", http.StatusBadGateway, `{"code":500,"data":{}}`, "upstream request failed", 500, nil},
		{"empty body", http.StatusBadGateway, "", "upstream request failed", 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := billingErrorClient(tc.status, tc.body)
			_, err := doBillingJSON(client, wbauth.RealmCN, cred, http.MethodPost, "/billing/test", map[string]any{})
			if err == nil {
				t.Fatal("expected billing error")
			}
			message := err.Error()
			if !strings.Contains(message, tc.want) {
				t.Fatalf("error=%q, want reason %q", message, tc.want)
			}
			var upstream *upstreamError
			if tc.code != 0 && (!asUpstreamError(err, &upstream) || upstream.code != tc.code) {
				t.Fatalf("error=%T %v, want upstream code %d", err, err, tc.code)
			}
			for _, secret := range []string{access, refresh, device, "<script", "<style"} {
				if strings.Contains(message, secret) {
					t.Fatalf("error leaks %q: %q", secret, message)
				}
			}
			for _, unwanted := range tc.notWants {
				if strings.Contains(message, unwanted) {
					t.Fatalf("error=%q includes lower-priority detail %q", message, unwanted)
				}
			}
			if !utf8.ValidString(message) {
				t.Fatalf("error is not valid UTF-8: %q", message)
			}
		})
	}
}

func TestBillingFailureSanitizerRedactsJWTAndBoundsUTF8(t *testing.T) {
	jwt := "abcdefghijklmno.pqrstuvwxyz12345.9876543210abcdef"
	got := quotaErrorMask(errors.New("upstream failed: " + jwt))
	if strings.Contains(got, jwt) {
		t.Fatalf("JWT leaked: %q", got)
	}
	long := strings.Repeat("额度不足", 80)
	got = quotaErrorMask(errors.New(long))
	if len(got) > 120 || !utf8.ValidString(got) {
		t.Fatalf("reason truncation is not UTF-8 safe: bytes=%d valid=%v", len(got), utf8.ValidString(got))
	}
	got = quotaErrorMask(errors.New(`upstream detail: {"access_token":"embedded-secret-value"}`))
	if strings.Contains(got, "embedded-secret-value") {
		t.Fatalf("quoted token field leaked: %q", got)
	}
	partial := "access-token-secret"
	got = quotaErrorMask(errors.New(`upstream detail: Refresh_Token="` + partial + `..."`))
	if strings.Contains(got, partial) {
		t.Fatalf("partial token field leaked: %q", got)
	}
	got = quotaErrorMask(errors.New("upstream detail: bEaReR " + partial))
	if strings.Contains(got, partial) {
		t.Fatalf("mixed-case bearer token leaked: %q", got)
	}
}

func TestDoGrowthJSONSanitizesFailureBody(t *testing.T) {
	const token = "growth-access-secret-123456"
	body := `{"code":409,"msg":"duplicate, Bearer ` + token + `"}`
	_, err := doGrowthJSON(billingErrorClient(http.StatusConflict, body), wbauth.RealmCN, wbauth.Credential{AccessToken: token}, http.MethodPost, "/activity/growth/redeem", map[string]any{})
	if err == nil {
		t.Fatal("expected growth API error")
	}
	var upstream *upstreamError
	if !asUpstreamError(err, &upstream) || upstream.code != http.StatusConflict || upstream.msg != "duplicate, Bearer [REDACTED]" {
		t.Fatalf("growth error=%v, want safe code/message", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("growth error leaks token: %v", err)
	}
}

func TestCheckinHandlerSurfacesSafeFailureReason(t *testing.T) {
	var violations []string
	svc := &managementService{
		hostCall: benefitHostCall(&violations, benefitTestFiles()[:1], map[string][]byte{"cn1": controlTestCredential()}),
		newHTTPClient: func() (*http.Client, error) {
			return billingErrorClient(http.StatusBadGateway, `{"code":500,"msg":"daily quota refused; Bearer cp-token; refreshToken=cp-ref; abcdefghijklmno.pqrstuvwxyz12345.9876543210abcdef"}`), nil
		},
	}
	previous := defaultManagementService
	defaultManagementService = svc
	t.Cleanup(func() { defaultManagementService = previous })
	resp := decodeLikeHost(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/workbuddy/checkin",
		Body:   []byte(`{"auth_index":"cn1"}`),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("management status=%d, want %d", resp.StatusCode, http.StatusOK)
	}
	var body struct {
		Results []managementCheckinResp `json:"results"`
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Results) != 1 || body.Results[0].Status != "FAIL" || !strings.Contains(body.Results[0].Message, "daily quota refused") {
		t.Fatalf("checkin result=%s, want FAIL with safe reason", resp.Body)
	}
	for _, secret := range []string{"cp-token", "cp-refresh", "cp-ref", "abcdefghijklmno.pqrstuvwxyz12345.9876543210abcdef"} {
		if strings.Contains(string(resp.Body), secret) {
			t.Fatalf("response leaks %q: %s", secret, resp.Body)
		}
	}
	if len(violations) != 0 {
		t.Fatalf("used host bridge: %v", violations)
	}
	t.Logf("management checkin status=%d safe_reason_present=true credentials_absent=true", resp.StatusCode)
}

func TestCheckinHandlerPreservesOptionalCredit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		checkin     string
		wantStatus  string
		wantMessage string
		wantCredit  *int64
		wantStreak  *int64
		wantJSON    bool
	}{
		{name: "credit zero is real", checkin: `{"code":0,"msg":"ok","data":{"credit":0,"streak_days":1}}`, wantStatus: "OK", wantMessage: "签到成功", wantCredit: ptrInt64(0), wantStreak: ptrInt64(1), wantJSON: true},
		{name: "missing credit is omitted", checkin: `{"code":0,"msg":"ok","data":{}}`, wantStatus: "OK", wantMessage: "签到成功", wantJSON: false},
		{name: "already keeps activity result", checkin: `{"code":10001,"msg":"今天已签到，请明天再来"}`, wantStatus: "ALREADY", wantMessage: "今天已签到", wantCredit: ptrInt64(0), wantStreak: ptrInt64(0), wantJSON: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var violations []string
			svc := &managementService{
				hostCall: benefitHostCall(&violations, benefitTestFiles()[:1], map[string][]byte{"cn1": controlTestCredential()}),
				newHTTPClient: func() (*http.Client, error) {
					return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						if strings.Contains(r.URL.Path, "checkin-activity-status") {
							if tc.wantStatus == "ALREADY" {
								_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"active":true,"today_checked_in":true,"today_credit":0,"streak_days":0}}`))
							} else {
								_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"active":true,"today_checked_in":false}}`))
							}
							return
						}
						if strings.Contains(r.URL.Path, "daily-checkin") {
							_, _ = w.Write([]byte(tc.checkin))
							return
						}
						_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"Response":{"Data":{"Accounts":[]}}}}`))
					}}}, nil
				},
			}
			resp, err := svc.checkinHandler([]byte(`{"auth_index":"cn1"}`))
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Results []struct {
					Status     string `json:"status"`
					Message    string `json:"message"`
					Credit     *int64 `json:"credit"`
					StreakDays *int64 `json:"streak_days"`
				} `json:"results"`
			}
			if err := json.Unmarshal(resp.Body, &body); err != nil {
				t.Fatal(err)
			}
			if len(body.Results) != 1 || body.Results[0].Status != tc.wantStatus || body.Results[0].Message != tc.wantMessage {
				t.Fatalf("response=%s, want status=%q message=%q", resp.Body, tc.wantStatus, tc.wantMessage)
			}
			if (body.Results[0].Credit == nil) != (tc.wantCredit == nil) || (body.Results[0].StreakDays == nil) != (tc.wantStreak == nil) {
				t.Fatalf("response=%s, want credit=%v streak=%v", resp.Body, tc.wantCredit, tc.wantStreak)
			}
			if tc.wantCredit != nil && *body.Results[0].Credit != *tc.wantCredit {
				t.Fatalf("credit=%d, want %d", *body.Results[0].Credit, *tc.wantCredit)
			}
			if tc.wantStreak != nil && *body.Results[0].StreakDays != *tc.wantStreak {
				t.Fatalf("streak_days=%d, want %d", *body.Results[0].StreakDays, *tc.wantStreak)
			}
			if strings.Contains(string(resp.Body), `"credit":`) != tc.wantJSON {
				t.Fatalf("response=%s, want credit field=%v", resp.Body, tc.wantJSON)
			}
			if len(violations) != 0 {
				t.Fatalf("used host bridge: %v", violations)
			}
		})
	}
}

func ptrInt64(value int64) *int64 { return &value }

func TestCheckinHandlerIncludesBusinessCodeWithoutToken(t *testing.T) {
	var violations []string
	const secret = "checkin-secret-token"
	svc := &managementService{
		hostCall: benefitHostCall(&violations, benefitTestFiles()[:1], map[string][]byte{"cn1": controlTestCredential()}),
		newHTTPClient: func() (*http.Client, error) {
			return billingErrorClient(http.StatusForbidden, `{"code":4003,"msg":"This check-in was blocked for security reasons. Bearer `+secret+`"}`), nil
		},
	}
	previous := defaultManagementService
	defaultManagementService = svc
	t.Cleanup(func() { defaultManagementService = previous })
	resetCheckinSecurityBlocks()
	t.Cleanup(resetCheckinSecurityBlocks)
	resp := decodeLikeHost(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/workbuddy/checkin",
		Body:   []byte(`{"auth_index":"cn1"}`),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("management status=%d, want %d", resp.StatusCode, http.StatusOK)
	}
	var body struct {
		Results []struct {
			Status  string `json:"status"`
			Code    *int64 `json:"code"`
			Message string `json:"message"`
		} `json:"results"`
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Results) != 1 || body.Results[0].Status != "FAIL" || body.Results[0].Code == nil || *body.Results[0].Code != 4003 {
		t.Fatalf("checkin result=%s, want FAIL code=4003", resp.Body)
	}
	if strings.Contains(string(resp.Body), secret) || !strings.Contains(body.Results[0].Message, "blocked for security") {
		t.Fatalf("message was not safely preserved: %s", resp.Body)
	}
}

func TestBenefitsHandlerSurfacesCheckinStatusError(t *testing.T) {
	var violations []string
	svc := &managementService{
		hostCall: benefitHostCall(&violations, benefitTestFiles()[:1], map[string][]byte{"cn1": controlTestCredential()}),
		newHTTPClient: func() (*http.Client, error) {
			return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "checkin-activity-status") {
					w.WriteHeader(http.StatusBadGateway)
					w.Write([]byte(`{"message":"activity status unavailable; Bearer cp-token; refreshToken=cp-ref; abcdefghijklmno.pqrstuvwxyz12345.9876543210abcdef"}`))
					return
				}
				w.Write([]byte(`{"code":0,"msg":"","data":{"claimed":false,"active":false,"credit_num":0}}`))
			}}}, nil
		},
	}
	previous := defaultManagementService
	defaultManagementService = svc
	t.Cleanup(func() { defaultManagementService = previous })
	resp := decodeLikeHost(t, pluginapi.ManagementRequest{
		Method: http.MethodPost,
		Path:   "/v0/management/workbuddy/benefits",
		Body:   []byte(`{"auth_index":"cn1"}`),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("management status=%d, want %d", resp.StatusCode, http.StatusOK)
	}
	if !strings.Contains(string(resp.Body), "activity status unavailable") {
		t.Fatalf("checkin query failure was hidden: %s", resp.Body)
	}
	for _, secret := range []string{"cp-token", "cp-refresh", "cp-ref", "abcdefghijklmno.pqrstuvwxyz12345.9876543210abcdef"} {
		if strings.Contains(string(resp.Body), secret) {
			t.Fatalf("response leaks %q: %s", secret, resp.Body)
		}
	}
	t.Logf("management benefits status=%d safe_reason_present=true credentials_absent=true", resp.StatusCode)
}

func TestFinishTaskSanitizesStoredAndLoggedError(t *testing.T) {
	previousTaskLog := globalTaskLog
	globalTaskLog = newTaskRing(200)
	t.Cleanup(func() { globalTaskLog = previousTaskLog })
	const access = "access-token-secret-123456"
	jwt := "abcdefghijklmno.pqrstuvwxyz12345.9876543210abcdef"
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })

	before := len(globalTaskLog.snapshot())
	(&opsTicker{now: time.Now}).finishTask("checkin", "auth-safe", errors.New("failure: Bearer "+access+" "+jwt))
	entries := globalTaskLog.snapshot()
	if len(entries) != before+1 {
		t.Fatalf("task entries=%d, want %d", len(entries), before+1)
	}
	if strings.Contains(entries[len(entries)-1].Err, access) || strings.Contains(entries[len(entries)-1].Err, jwt) || strings.Contains(output.String(), access) || strings.Contains(output.String(), jwt) {
		t.Fatalf("ops error leaked credentials: entry=%q log=%q", entries[len(entries)-1].Err, output.String())
	}
	t.Logf("task log=%q process log=%q", entries[len(entries)-1].Err, output.String())
}

func billingErrorClient(status int, body string) *http.Client {
	return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}}}
}
