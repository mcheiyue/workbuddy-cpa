package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
)

// billing 路径常量（逐字对照 reference upstream/client.go）。
const (
	billingMeterPath      = "/billing/meter/get-user-resource"
	dailyCheckinPath      = "/billing/meter/daily-checkin"
	billingMeterPathV2    = "/v2/billing/meter/get-user-resource"
	dailyCheckinPathV2    = "/v2/billing/meter/daily-checkin"
	checkinActivityPath   = "/billing/meter/checkin-activity-status"
	checkinActivityPathV2 = "/v2/billing/meter/checkin-activity-status"
)

// billingMeterPaths 按 realm 返回候选路径序列：
// global → [/billing/meter/*, /v2/billing/meter/*]（404 回落）；
// cn → [/v2/billing/meter/*]（现状逐字）。
func billingMeterPaths(realm string) []string {
	if realm == wbauth.RealmGlobal {
		return []string{billingMeterPath, billingMeterPathV2}
	}
	return []string{billingMeterPathV2}
}

// checkinMeterPaths 同上，针对 daily-checkin。
func checkinMeterPaths(realm string) []string {
	if realm == wbauth.RealmGlobal {
		return []string{dailyCheckinPath, dailyCheckinPathV2}
	}
	return []string{dailyCheckinPathV2}
}

// checkinActivityMeterPaths 与 daily-checkin 同口径：CN 只走 /v2，global 保留 404 回落。
func checkinActivityMeterPaths(realm string) []string {
	if realm == wbauth.RealmGlobal {
		return []string{checkinActivityPath, checkinActivityPathV2}
	}
	return []string{checkinActivityPathV2}
}

// apiEnvelope 上游统一信封。
type apiEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// userResourceResp get-user-resource 响应结构（外层 env.Data 解包后）。
type userResourceResp struct {
	Response struct {
		Data struct {
			TotalDosage int64            `json:"TotalDosage"`
			Accounts    []map[string]any `json:"Accounts"`
		} `json:"Data"`
	} `json:"Response"`
}

// packageEndLayout 上游时间格式（墙钟）。
const packageEndLayout = "2006-01-02 15:04:05"

// resourceSummary 查询账号积分套餐聚合口径。
func resourceSummary(client *http.Client, realm string, cred wbauth.Credential) (remain, used, size int64, packs int, err error) {
	resp, err := getUserResourceBody(client, realm, cred)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	for _, acct := range resp.Response.Data.Accounts {
		r, u, s := packageRemainUsed(acct)
		remain += r
		used += u
		size += s
	}
	packs = len(resp.Response.Data.Accounts)
	if size > 0 {
		if derived := size - remain; derived > used {
			used = derived
		}
	}
	if dosage := resp.Response.Data.TotalDosage; dosage > size {
		size = dosage
		if derived := size - remain; derived > used {
			used = derived
		}
	}
	return remain, used, size, packs, nil
}

// getUserResourceBody 发 get-user-resource 请求并解析响应。
func getUserResourceBody(client *http.Client, realm string, cred wbauth.Credential) (*userResourceResp, error) {
	now := time.Now()
	body := map[string]any{
		"PageNumber":               1,
		"PageSize":                 100,
		"ProductCode":              "p_tcaca",
		"Status":                   []int{0, 3},
		"PackageEndTimeRangeBegin": now.Format(packageEndLayout),
		"PackageEndTimeRangeEnd":   now.Add(365 * 101 * 24 * time.Hour).Format(packageEndLayout),
	}
	data, err := billingMeterJSON(client, realm, cred, http.MethodPost, billingMeterPaths(realm), body)
	if err != nil {
		return nil, err
	}
	var resp userResourceResp
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("resource parse: %w", err)
	}
	return &resp, nil
}

// checkinActivityReply 是签到活动状态响应；指针用于区分字段缺失与 false/0。
type checkinActivityReply struct {
	Active         *bool  `json:"active"`
	TodayCheckedIn *bool  `json:"today_checked_in"`
	StreakDays     *int64 `json:"streak_days"`
	TodayCredit    *int64 `json:"today_credit"`
}

// dailyCheckinReply 是 daily-checkin 成功响应中的可选字段。
// 指针用于区分真实的 credit=0 与上游没有返回字段。
type dailyCheckinReply struct {
	Credit     *int64 `json:"credit"`
	StreakDays *int64 `json:"streak_days"`
}

func queryCheckinActivityForCheckin(client *http.Client, realm string, cred wbauth.Credential) (*checkinActivityReply, error) {
	data, err := billingMeterJSON(client, realm, cred, http.MethodPost, checkinActivityMeterPaths(realm), map[string]any{})
	if err != nil {
		return nil, err
	}
	var activity checkinActivityReply
	if len(data) > 0 && string(data) != "null" {
		if err := json.Unmarshal(data, &activity); err != nil {
			return nil, fmt.Errorf("checkin activity parse: %w", err)
		}
	}
	if activity.Active == nil {
		return nil, errors.New("checkin activity missing active")
	}
	return &activity, nil
}

// dailyCheckinWithResult 先读取活动状态，只有 active 且今天未签到才发 claim。
func dailyCheckinWithResult(client *http.Client, realm string, cred wbauth.Credential) (checkinResult, error) {
	activity, err := queryCheckinActivityForCheckin(client, realm, cred)
	if err != nil {
		return checkinResult{}, err
	}
	if !*activity.Active {
		return checkinResult{Status: "pending", Message: "签到活动尚未开启或已结束", StreakDays: activity.StreakDays}, nil
	}
	if activity.TodayCheckedIn == nil {
		return checkinResult{}, errors.New("checkin activity missing today_checked_in")
	}
	if *activity.TodayCheckedIn {
		return checkinResult{
			Status:     "already",
			Message:    "今天已签到",
			Credit:     activity.TodayCredit,
			StreakDays: activity.StreakDays,
		}, nil
	}
	data, err := billingMeterJSON(client, realm, cred, http.MethodPost, checkinMeterPaths(realm), map[string]any{})
	if err != nil {
		return checkinResult{}, err
	}
	var reply dailyCheckinReply
	if len(data) > 0 && string(data) != "null" {
		if err := json.Unmarshal(data, &reply); err != nil {
			return checkinResult{}, fmt.Errorf("checkin parse: %w", err)
		}
	}
	return checkinResult{Status: "checked", Credit: reply.Credit, StreakDays: reply.StreakDays}, nil
}

// dailyCheckin 保留原有 error-only 调用兼容性。
func dailyCheckin(client *http.Client, realm string, cred wbauth.Credential) error {
	result, err := dailyCheckinWithResult(client, realm, cred)
	if err != nil {
		return err
	}
	if result.Status == "already" || result.Status == "pending" {
		return errors.New(result.Message)
	}
	return nil
}

// billingMeterJSON 按 realm 候选路径发请求，404 时回落下一路径。
func billingMeterJSON(client *http.Client, realm string, cred wbauth.Credential, method string, paths []string, body any) (json.RawMessage, error) {
	var lastErr error
	for i, p := range paths {
		data, err := doBillingJSON(client, realm, cred, method, p, body)
		if err != nil {
			lastErr = err
			var ue *upstreamError
			if i < len(paths)-1 && asUpstreamError(err, &ue) && ue.status == http.StatusNotFound {
				continue
			}
			return nil, err
		}
		return data, nil
	}
	return nil, lastErr
}

// upstreamError 带状态码的上游错误。
type upstreamError struct {
	status int
	code   int
	msg    string
}

func (e *upstreamError) Error() string {
	if e.code != 0 {
		return fmt.Sprintf("upstream %d code=%d: %s", e.status, e.code, e.msg)
	}
	return fmt.Sprintf("upstream %d: %s", e.status, e.msg)
}

func asUpstreamError(err error, target **upstreamError) bool {
	if e, ok := err.(*upstreamError); ok {
		*target = e
		return true
	}
	return false
}

// packageRemainUsed 聚合单套餐 remain/used/size（逐字对照 reference）。
func packageRemainUsed(acct map[string]any) (remain, used, size int64) {
	cycleSize := int64(jsonNumber(acct["CycleCapacitySize"]))
	cycleRemain := int64(jsonNumber(acct["CycleCapacityRemain"]))
	cycleUsed := int64(jsonNumber(acct["CycleCapacityUsed"]))
	capSize := int64(jsonNumber(acct["CapacitySize"]))
	capRemain := int64(jsonNumber(acct["CapacityRemain"]))
	capUsed := int64(jsonNumber(acct["CapacityUsed"]))
	if cycleSize > 0 {
		remain = cycleRemain
		size = cycleSize
		if remain < 0 {
			remain = 0
		}
		if remain > size {
			remain = size
		}
		used = size - remain
		if cycleUsed > used {
			used = cycleUsed
			if size >= used {
				remain = size - used
			}
		}
		return remain, used, size
	}
	remain = capRemain
	used = capUsed
	size = capSize
	if used == 0 && size > remain {
		used = size - remain
	}
	return remain, used, size
}

// jsonNumber 辅助从 map 取数字值。
func jsonNumber(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case json.Number:
		f, _ := n.Float64()
		return f
	default:
		return 0
	}
}
