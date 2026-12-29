package main

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
)

// --- E1a：ref CheckinHours=[9,21] 双档（scheduler.go:78 配置 + scheduler.go:276 两时点无条件都发） ---

// TestBuildWakes_CheckinDualSlotsCN CN 任务表含 09:00 与 21:00 两个签到槽。
func TestBuildWakes_CheckinDualSlotsCN(t *testing.T) {
	now := time.Date(2026, 9, 27, 8, 0, 0, 0, time.Local)
	wakes := buildWakes(now, wbauth.RealmCN)
	var hours []int
	for _, w := range wakes {
		if w.task.name == "checkin" {
			hours = append(hours, w.task.hour)
		}
	}
	if len(hours) != 2 || hours[0] != 9 || hours[1] != 21 {
		t.Fatalf("CN checkin hours=%v, want [9 21]", hours)
	}
}

// TestBuildWakes_CheckinDualSlotsGlobalIncluded Global 账号同样拥有两个签到槽。
func TestBuildWakes_CheckinDualSlotsGlobalIncluded(t *testing.T) {
	now := time.Date(2026, 9, 27, 8, 0, 0, 0, time.Local)
	var hours []int
	for _, w := range buildWakes(now, wbauth.RealmGlobal) {
		if w.task.name == "checkin" {
			hours = append(hours, w.task.hour)
		}
	}
	if len(hours) != 2 || hours[0] != 9 || hours[1] != 21 {
		t.Fatalf("global checkin hours=%v, want [9 21]", hours)
	}
}

// TestRunCheckin_AlreadyIsNotErr 21 点补签档 9 点成功后必回 10001；
// ref CheckinAlready 归「幂等重复视为正常」，tickHook 必须收到 nil（不再打 err= 行）。
func TestRunCheckin_AlreadyIsNotErr(t *testing.T) {
	swapDeadCounter(t)
	var gotErr error
	var hooked atomic.Bool
	ticker := &opsTicker{
		now:        time.Now,
		callHostFn: savedCredentialHost(t, wbauth.Credential{AccessToken: "tok", Realm: wbauth.RealmCN}),
		hostHTTPFn: func(_ string) (*http.Client, error) {
			return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"code":10001,"msg":"今天已签到","data":null}`))
			}}}, nil
		},
		tickHook: func(_ string, err error) {
			gotErr = err
			hooked.Store(true)
		},
	}
	acct := accountInfo{
		authIndex:  "al1",
		callbackID: "al1",
		realm:      wbauth.RealmCN,
		cred:       wbauth.Credential{AccessToken: "tok"},
	}
	ticker.runCheckin(acct)
	if !hooked.Load() {
		t.Fatal("tickHook not fired")
	}
	if gotErr != nil {
		t.Fatalf("already(10001) must count as ok per ref CheckinAlready, got err=%v", gotErr)
	}
}

func TestRunCheckin_StoresQuotaSnapshot(t *testing.T) {
	isolateQuotaObservations(t)
	ticker := &opsTicker{
		now:        time.Now,
		callHostFn: savedCredentialHost(t, wbauth.Credential{AccessToken: "test-token", Realm: wbauth.RealmCN}),
		hostHTTPFn: func(_ string) (*http.Client, error) {
			return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "checkin-activity-status") {
					w.Write([]byte(`{"code":0,"msg":"","data":{"active":true,"today_checked_in":false}}`))
					return
				}
				if strings.Contains(r.URL.Path, "daily-checkin") {
					w.Write([]byte(`{"code":0,"msg":"","data":{}}`))
					return
				}
				w.Write([]byte(`{"code":0,"msg":"","data":{"Response":{"Data":{"TotalDosage":10000,"Accounts":[{"CycleCapacitySize":10000,"CycleCapacityRemain":3000}]}}}}`))
			}}}, nil
		},
	}
	ticker.runCheckin(accountInfo{
		authIndex:  "cn-snapshot",
		authID:     "runtime-cn-snapshot",
		callbackID: "cn-snapshot",
		realm:      wbauth.RealmCN,
		cred:       wbauth.Credential{AccessToken: "test-token"},
	})
	globalSchedulerState.mu.RLock()
	snapshot, ok := globalSchedulerState.credits["runtime-cn-snapshot"]
	_, wrongKey := globalSchedulerState.credits["cn-snapshot"]
	globalSchedulerState.mu.RUnlock()
	if !ok || snapshot.credits != 3000 || wrongKey || len(globalLedger.snapshotByAuth("cn-snapshot")) != 1 {
		t.Fatalf("scheduler snapshot=%+v, present=%v wrongKey=%v ledger=%v", snapshot, ok, wrongKey, globalLedger.snapshot())
	}
}
