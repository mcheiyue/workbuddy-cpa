package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
)

// --- isAlreadyCheckin 幂等判定 ---

func TestIsAlreadyCheckin_BusinessCodes(t *testing.T) {
	for _, code := range []string{"10001", "14001"} {
		err := fmt.Errorf("upstream 200 code=%s: 今天已签到", code)
		if !isAlreadyCheckin(err) {
			t.Fatalf("code=%s: expected already", code)
		}
	}
}

func TestIsAlreadyCheckin_BareChineseMarkers(t *testing.T) {
	for _, marker := range []string{"今天已签到", "今日已签到", "已签到"} {
		err := fmt.Errorf("%s", marker)
		if !isAlreadyCheckin(err) {
			t.Fatalf("bare %q: expected already", marker)
		}
	}
}

func TestCheckinFailureMarkersTakePriorityOverAlready(t *testing.T) {
	for _, marker := range []string{"签到失败，已签到天数不足 7 天", "fail: already checked in", "not started; already", "未开启，已签到", "不支持已签到"} {
		if isAlreadyCheckin(fmt.Errorf("%s", marker)) {
			t.Fatalf("failure marker %q must not be classified as already", marker)
		}
	}
}

func TestIsAlreadyCheckin_StructuredEnglishMarkers(t *testing.T) {
	// 结构化错误（含 upstream + code=）里，英文 already 应匹配；inactive 是待开启状态。
	err := fmt.Errorf("upstream 200 code=10001: already today")
	if !isAlreadyCheckin(err) {
		t.Fatal("structured already: expected already")
	}
	if isAlreadyCheckin(fmt.Errorf("upstream 200 code=10002: inactive")) {
		t.Fatal("inactive should not be already")
	}
}

func TestIsAlreadyCheckin_BareEnglishNotMatched(t *testing.T) {
	// 裸错误（无 upstream + code=）不应匹配英文短词或业务码。
	for _, message := range []string{"address already in use: connection refused", "request failed with code=10001"} {
		if isAlreadyCheckin(fmt.Errorf("%s", message)) {
			t.Fatalf("bare error %q should not match", message)
		}
	}
}

func TestIsAlreadyCheckin_NilError(t *testing.T) {
	if isAlreadyCheckin(nil) {
		t.Fatal("nil should not be already")
	}
}

func TestIsAlreadyCheckin_UnrelatedError(t *testing.T) {
	err := fmt.Errorf("network timeout")
	if isAlreadyCheckin(err) {
		t.Fatal("timeout should not be already")
	}
}

// --- isSessionDead 12153 ---

func TestIsSessionDead_12153(t *testing.T) {
	err := fmt.Errorf("upstream 200 code=12153: session expired")
	if !isSessionDead(err) {
		t.Fatal("expected session dead for 12153")
	}
}

func TestIsSessionDead_OtherCode(t *testing.T) {
	err := fmt.Errorf("upstream 200 code=10001: today checked")
	if isSessionDead(err) {
		t.Fatal("10001 should not be session dead")
	}
}

func TestIsSessionDead_Nil(t *testing.T) {
	if isSessionDead(nil) {
		t.Fatal("nil should not be session dead")
	}
}

// --- checkinStatus 归一化 ---

func TestCheckinStatus_OK(t *testing.T) {
	if s := checkinStatus(nil); s != "OK" {
		t.Fatalf("status=%q, want OK", s)
	}
}

func TestCheckinStatus_Already(t *testing.T) {
	err := fmt.Errorf("今天已签到")
	if s := checkinStatus(err); s != "ALREADY" {
		t.Fatalf("status=%q, want ALREADY", s)
	}
}

func TestCheckinStatus_AuthInvalid(t *testing.T) {
	err := fmt.Errorf("upstream 200 code=12153")
	if s := checkinStatus(err); s != "AUTH_INVALID" {
		t.Fatalf("status=%q, want AUTH_INVALID", s)
	}
}

func TestCheckinStatus_Fail(t *testing.T) {
	err := fmt.Errorf("network timeout")
	if s := checkinStatus(err); s != "FAIL" {
		t.Fatalf("status=%q, want FAIL", s)
	}
}

func TestCheckinResultPreservesBusinessCodeAndSecurityClassification(t *testing.T) {
	const token = "security-access-token"
	err := &upstreamError{status: http.StatusForbidden, code: 4003, msg: "This check-in was blocked for security reasons. Bearer " + token}
	got := checkinResultForError(err)
	if got.Status != "failed" || got.Code == nil || *got.Code != 4003 || !got.SecurityBlocked {
		t.Fatalf("result=%+v, want failed code=4003 security=true", got)
	}
	if strings.Contains(got.Message, token) {
		t.Fatalf("security message leaked token: %q", got.Message)
	}
	ordinary := checkinResultForError(&upstreamError{status: http.StatusForbidden, code: 4003, msg: "forbidden"})
	if ordinary.SecurityBlocked {
		t.Fatal("ordinary 403/code=4003 without security marker must not block the day")
	}
	transient := checkinResultForError(&upstreamError{status: http.StatusServiceUnavailable, code: 10000, msg: "This check-in was blocked for security reasons."})
	if transient.SecurityBlocked {
		t.Fatal("503 code=10000 must remain transient, even with the same text")
	}
	ordinary401 := checkinResultForError(&upstreamError{status: http.StatusUnauthorized, msg: "unauthorized"})
	if ordinary401.SecurityBlocked {
		t.Fatal("ordinary 401 must not block the day")
	}
	network := checkinResultForError(fmt.Errorf("dial tcp: connection reset"))
	if network.SecurityBlocked {
		t.Fatal("network errors must not block the day")
	}
}

func TestCheckinSecurityBlockIsPerAccountAndBeijingDay(t *testing.T) {
	resetCheckinSecurityBlocks()
	at := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC) // 23:00 Beijing
	result := checkinResult{Status: "failed", Message: "blocked for security", Code: ptrInt64(4003), SecurityBlocked: true}
	rememberCheckinSecurityBlockAt("account-a", result, at)
	if _, ok := checkinSecurityBlockForAt("account-a", at.Add(30*time.Minute)); !ok {
		t.Fatal("same account must remain blocked before Beijing midnight")
	}
	if _, ok := checkinSecurityBlockForAt("account-b", at.Add(30*time.Minute)); ok {
		t.Fatal("another account must not inherit the security block")
	}
	if _, ok := checkinSecurityBlockForAt("account-a", at.Add(9*time.Hour)); ok {
		t.Fatal("security block must clear after the next Beijing day starts")
	}
}

func TestCheckinResultClassifiesReplyStates(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  string
		message string
	}{
		{name: "checked", status: "checked"},
		{name: "already", err: &upstreamError{status: http.StatusBadRequest, code: 10001, msg: "今天已签到，请明天再来"}, status: "already", message: "今天已签到，请明天再来"},
		{name: "pending", err: fmt.Errorf("活动未开启，已签到"), status: "pending", message: "活动未开启，已签到"},
		{name: "failed", err: fmt.Errorf("签到失败，已签到天数不足 7 天"), status: "failed", message: "签到失败，已签到天数不足 7 天"},
		{name: "auth invalid", err: fmt.Errorf("upstream 200 code=12153: session expired"), status: "auth_invalid", message: "upstream 200 code=12153: session expired"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkinResultForError(tc.err)
			if got.Status != tc.status || got.Message != tc.message {
				t.Fatalf("result=%+v, want status=%q message=%q", got, tc.status, tc.message)
			}
		})
	}
}

func TestDoCheckinResultActivityGateAndResponse(t *testing.T) {
	cases := []struct {
		name       string
		activity   string
		daily      string
		wantStatus string
		wantCredit *int64
		wantStreak *int64
		wantPaths  []string
	}{
		{name: "already", activity: `{"code":0,"data":{"active":true,"today_checked_in":true,"today_credit":30,"streak_days":4}}`, wantStatus: "already", wantCredit: ptrInt64(30), wantStreak: ptrInt64(4), wantPaths: []string{"/v2/billing/meter/checkin-activity-status"}},
		{name: "inactive", activity: `{"code":0,"data":{"active":false,"streak_days":2}}`, wantStatus: "pending", wantStreak: ptrInt64(2), wantPaths: []string{"/v2/billing/meter/checkin-activity-status"}},
		{name: "claim", activity: `{"code":0,"data":{"active":true,"today_checked_in":false}}`, daily: `{"code":0,"data":{"credit":25,"streak_days":5}}`, wantStatus: "checked", wantCredit: ptrInt64(25), wantStreak: ptrInt64(5), wantPaths: []string{"/v2/billing/meter/checkin-activity-status", "/v2/billing/meter/daily-checkin"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			client := checkinRoutesClient(tc.activity, tc.daily, &paths)
			got := doCheckinResult(client, wbauth.RealmCN, wbauth.Credential{AccessToken: "token"})
			if got.Status != tc.wantStatus || !sameOptionalInt(got.Credit, tc.wantCredit) || !sameOptionalInt(got.StreakDays, tc.wantStreak) {
				t.Fatalf("result=%+v, want status=%q credit=%v streak=%v", got, tc.wantStatus, tc.wantCredit, tc.wantStreak)
			}
			if strings.Join(paths, ",") != strings.Join(tc.wantPaths, ",") {
				t.Fatalf("paths=%v, want %v", paths, tc.wantPaths)
			}
		})
	}
}

func TestDoCheckinResultActivityErrorDoesNotClaim(t *testing.T) {
	var paths []string
	got := doCheckinResult(checkinRoutesClient(`{"code":500,"msg":"activity unavailable"}`, `{"code":0,"data":{"credit":25}}`, &paths), wbauth.RealmCN, wbauth.Credential{AccessToken: "token"})
	if got.Status != "failed" || len(paths) != 1 || paths[0] != "/v2/billing/meter/checkin-activity-status" {
		t.Fatalf("result=%+v paths=%v, want failed with activity only", got, paths)
	}
}

func TestCheckinActivityMeterPaths(t *testing.T) {
	if got := checkinActivityMeterPaths(wbauth.RealmCN); len(got) != 1 || got[0] != "/v2/billing/meter/checkin-activity-status" {
		t.Fatalf("CN activity paths=%v", got)
	}
	got := checkinActivityMeterPaths(wbauth.RealmGlobal)
	if len(got) != 2 || got[0] != "/billing/meter/checkin-activity-status" || got[1] != "/v2/billing/meter/checkin-activity-status" {
		t.Fatalf("global activity paths=%v", got)
	}
}

func checkinRoutesClient(activity, daily string, paths *[]string) *http.Client {
	return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
		*paths = append(*paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "checkin-activity-status") {
			_, _ = w.Write([]byte(activity))
			return
		}
		_, _ = w.Write([]byte(daily))
	}}}
}

func sameOptionalInt(got, want *int64) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

// --- billing 路径 realm 路由 ---

func TestBillingMeterPaths_Global(t *testing.T) {
	paths := billingMeterPaths(wbauth.RealmGlobal)
	if len(paths) != 2 {
		t.Fatalf("global paths=%d, want 2", len(paths))
	}
	if paths[0] != "/billing/meter/get-user-resource" {
		t.Fatalf("first path=%q", paths[0])
	}
	if paths[1] != "/v2/billing/meter/get-user-resource" {
		t.Fatalf("second path=%q", paths[1])
	}
}

func TestBillingMeterPaths_CN(t *testing.T) {
	paths := billingMeterPaths(wbauth.RealmCN)
	if len(paths) != 1 {
		t.Fatalf("cn paths=%d, want 1", len(paths))
	}
	if paths[0] != "/v2/billing/meter/get-user-resource" {
		t.Fatalf("cn path=%q", paths[0])
	}
}

func TestCheckinMeterPaths_Global(t *testing.T) {
	paths := checkinMeterPaths(wbauth.RealmGlobal)
	if len(paths) != 2 {
		t.Fatalf("global checkin paths=%d, want 2", len(paths))
	}
	if paths[0] != "/billing/meter/daily-checkin" {
		t.Fatalf("first path=%q", paths[0])
	}
	if paths[1] != "/v2/billing/meter/daily-checkin" {
		t.Fatalf("second path=%q", paths[1])
	}
}

func TestCheckinMeterPaths_CN(t *testing.T) {
	paths := checkinMeterPaths(wbauth.RealmCN)
	if len(paths) != 1 {
		t.Fatalf("cn checkin paths=%d, want 1", len(paths))
	}
	if paths[0] != "/v2/billing/meter/daily-checkin" {
		t.Fatalf("cn path=%q", paths[0])
	}
}

// --- billingMeterJSON 404 回落 ---

func TestBillingMeterJSONFallbackOn404(t *testing.T) {
	callCount := 0
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if strings.Contains(r.URL.Path, "/billing/meter/") && !strings.Contains(r.URL.Path, "/v2/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": json.RawMessage(`{"ok":true}`)})
	})

	client := &http.Client{Transport: &mockTransport{handler: mockHandler}}
	paths := []string{"/billing/meter/get-user-resource", "/v2/billing/meter/get-user-resource"}
	_, err := billingMeterJSON(client, "global", wbauth.Credential{AccessToken: "tok"}, http.MethodPost, paths, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if callCount != 2 {
		t.Fatalf("callCount=%d, want 2 (fallback from /billing → /v2/billing)", callCount)
	}
}

// --- uidTail 脱敏 ---

func TestUidTail(t *testing.T) {
	if got := uidTail("12345678"); got != "...5678" {
		t.Fatalf("uidTail=%q, want ...5678", got)
	}
	if got := uidTail("123"); got != "123" {
		t.Fatalf("uidTail short=%q, want 123", got)
	}
	if got := uidTail(""); got != "" {
		t.Fatalf("uidTail empty=%q", got)
	}
}
