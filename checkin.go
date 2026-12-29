package main

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
)

// idempotentCodes 幂等业务码（逐字对照 reference signin/main.go）。
var idempotentCodes = []string{"10001", "14001"}

// idempotentMarkers 仅匹配明确的「已签到」文案；活动状态文案不能算幂等成功。
var idempotentMarkers = []string{"今天已签到", "今日已签到", "已签到", "already"}

// pendingMarkers 表示活动尚未开始、已结束或暂不可签到。
var pendingMarkers = []string{"not started", "未开启", "未开放", "已过期", "inactive", "签到活动尚未开启"}

// failureMarkers 表示明确失败或不支持；分类时优先于 already。
var failureMarkers = []string{"失败", "fail", "不支持"}

// hardNonAlreadyMarkers 防止签到状态文案被宽泛判为 already。
var hardNonAlreadyMarkers = append(append([]string{}, pendingMarkers...), failureMarkers...)

// bareMarkers 裸错误回退匹配用的中文文案子集（英文短词不在裸错误上生效）。
var bareMarkers = []string{"今天已签到", "今日已签到", "已签到"}

// checkinResult 签到结果。
type checkinResult struct {
	Status          string `json:"status"`
	Message         string `json:"message,omitempty"`
	UID             string `json:"uid,omitempty"`
	Remain          *int64 `json:"remain,omitempty"`
	Credit          *int64 `json:"credit,omitempty"`
	StreakDays      *int64 `json:"streak_days,omitempty"`
	Code            *int64 `json:"-"`
	SecurityBlocked bool   `json:"-"`
}

const checkinSecurityMarker = "blocked for security"

type checkinSecurityBlock struct {
	result checkinResult
	until  time.Time
}

var checkinSecurityBlocks = struct {
	sync.Mutex
	entries map[string]checkinSecurityBlock
}{entries: make(map[string]checkinSecurityBlock)}

func isCheckinSecurityBlocked(err error) bool {
	var upstream *upstreamError
	if !asUpstreamError(err, &upstream) || upstream.status >= http.StatusInternalServerError {
		return false
	}
	return strings.Contains(strings.ToLower(upstream.msg), checkinSecurityMarker)
}

func checkinSecurityBlockUntil(now time.Time) time.Time {
	beijing := time.FixedZone("Asia/Shanghai", 8*60*60)
	local := now.In(beijing)
	next := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, beijing)
	return next.UTC()
}

func rememberCheckinSecurityBlockAt(key string, result checkinResult, now time.Time) {
	if key == "" || !result.SecurityBlocked {
		return
	}
	checkinSecurityBlocks.Lock()
	checkinSecurityBlocks.entries[key] = checkinSecurityBlock{result: result, until: checkinSecurityBlockUntil(now)}
	checkinSecurityBlocks.Unlock()
}

func checkinSecurityBlockForAt(key string, now time.Time) (checkinResult, bool) {
	if key == "" {
		return checkinResult{}, false
	}
	checkinSecurityBlocks.Lock()
	defer checkinSecurityBlocks.Unlock()
	block, ok := checkinSecurityBlocks.entries[key]
	if !ok {
		return checkinResult{}, false
	}
	if !now.Before(block.until) {
		delete(checkinSecurityBlocks.entries, key)
		return checkinResult{}, false
	}
	return block.result, true
}

func checkinSecurityBlockFor(key string) (checkinResult, bool) {
	return checkinSecurityBlockForAt(key, time.Now())
}

func resetCheckinSecurityBlocks() {
	checkinSecurityBlocks.Lock()
	checkinSecurityBlocks.entries = make(map[string]checkinSecurityBlock)
	checkinSecurityBlocks.Unlock()
}

// doCheckin 对单个账号执行签到，保留原有 error-only 调用兼容性。
// realm 由 caller 解析后传入，确保打对 base。
func doCheckin(client *http.Client, realm string, cred wbauth.Credential) error {
	return dailyCheckin(client, realm, cred)
}

// doCheckinResult 执行签到并保留结构化回执，供管理接口展示。
func doCheckinResult(client *http.Client, realm string, cred wbauth.Credential) checkinResult {
	result, err := dailyCheckinWithResult(client, realm, cred)
	if err != nil {
		return checkinResultForError(err)
	}
	return result
}

func containsCheckinMarker(err error, markers []string) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range markers {
		if strings.Contains(msg, strings.ToLower(marker)) {
			return true
		}
	}
	return false
}

// isAlreadyCheckin 报告错误是否表示「已签到」。
// 失败/未开启/不支持等硬词优先，避免把真实失败误报成幂等成功。
func isAlreadyCheckin(err error) bool {
	if err == nil || containsCheckinMarker(err, hardNonAlreadyMarkers) {
		return false
	}
	msg := err.Error()
	low := strings.ToLower(msg)
	// 业务码只在结构化上游错误中生效，避免裸网络错误中的数字误判。
	structured := strings.Contains(low, "upstream") && (strings.Contains(low, "code=") || strings.Contains(low, "\"code\":"))
	if structured {
		for _, code := range idempotentCodes {
			if strings.Contains(low, code) {
				return true
			}
		}
		for _, marker := range idempotentMarkers {
			if strings.Contains(low, strings.ToLower(marker)) {
				return true
			}
		}
	}
	// 裸错误只认中文专属文案（英文短词太常见，如 address already in use）。
	for _, marker := range bareMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// checkinResultForError 将 error-only 回执归一化为管理接口内部状态。
func checkinResultForError(err error) checkinResult {
	if err == nil {
		return checkinResult{Status: "checked"}
	}
	result := checkinResult{
		Status:          "failed",
		Message:         checkinErrorMessage(err),
		Code:            checkinBusinessCode(err),
		SecurityBlocked: isCheckinSecurityBlocked(err),
	}
	if isSessionDead(err) {
		result.Status = "auth_invalid"
	} else if containsCheckinMarker(err, failureMarkers) {
		result.Status = "failed"
	} else if containsCheckinMarker(err, pendingMarkers) {
		result.Status = "pending"
	} else if isAlreadyCheckin(err) {
		result.Status = "already"
	}
	return result
}

func checkinBusinessCode(err error) *int64 {
	var upstream *upstreamError
	if !asUpstreamError(err, &upstream) || upstream.code == 0 {
		return nil
	}
	code := int64(upstream.code)
	return &code
}

// checkinErrorMessage 保留上游原始 msg，同时沿用现有脱敏链路。
func checkinErrorMessage(err error) string {
	var upstream *upstreamError
	if asUpstreamError(err, &upstream) && upstream.msg != "" {
		return quotaErrorMask(fmt.Errorf("%s", upstream.msg))
	}
	return checkinErrorMask(err)
}

// isSessionDead 报告错误是否为 12153 会话失效。
func isSessionDead(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "12153")
}

// checkinStatus 保留现有调度器/状态输出的状态名。
func checkinStatus(err error) string {
	switch checkinResultForError(err).Status {
	case "checked":
		return "OK"
	case "already":
		return "ALREADY"
	case "pending":
		return "PENDING"
	case "auth_invalid":
		return "AUTH_INVALID"
	default:
		return "FAIL"
	}
}

// checkinErrorMask 对签到错误脱敏。
func checkinErrorMask(err error) string {
	return quotaErrorMask(err)
}

// fmtCheckinResult 格式化签到结果消息。
func fmtCheckinResult(status string) string {
	switch status {
	case "OK":
		return "签到成功"
	case "ALREADY":
		return "今天已签到"
	case "AUTH_INVALID":
		return "会话已失效，需重新登录"
	case "PENDING":
		return "签到活动尚未开启或已结束"
	case "SKIP":
		return "国际版无签到体系（防风控），已跳过"
	default:
		return fmt.Sprintf("签到失败: %s", status)
	}
}
