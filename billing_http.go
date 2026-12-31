package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/mcheiyue/workbuddy-cpa/internal/wbdevice"
	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

// billingUA 逐字对照 reference headers.go 的普通 billing UA。
const billingUA = "axios/1.16.1"

const (
	checkinUACN     = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) WorkBuddy/5.13.2 Chrome/138.0.7204.251 Electron/37.10.3 Safari/537.36"
	checkinUAGlobal = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) WorkBuddyAI/5.13.4 workbuddy-ai/5.13.4 Chrome/138.0.7204.251 Electron/37.10.3 Safari/537.36"
)

func billingUserAgent(realm, path string) string {
	if strings.HasSuffix(path, "/billing/meter/daily-checkin") ||
		strings.HasSuffix(path, "/billing/meter/checkin-activity-status") {
		if realm == wbauth.RealmGlobal {
			return checkinUAGlobal
		}
		return checkinUACN
	}
	return billingUA
}

// doBillingJSON 发 billing 域请求并解信封。
// base 与请求头对照 reference client.go.New/BillingHeaders：
// CN 现与 chat 同域 www.workbuddy.cn（2026-09-26 切换，旧 codebuddy.cn 为回退点）。
func doBillingJSON(client *http.Client, realm string, cred wbauth.Credential, method, path string, body any) (json.RawMessage, error) {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, wbauth.BillingBase(realm)+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cred.AccessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CodeBuddy-Request", "1")
	if realm == wbauth.RealmGlobal {
		req.Header.Set("Accept-Language", "en-US")
	} else {
		req.Header.Set("Accept-Language", "zh-CN")
	}
	req.Header.Set("User-Agent", billingUserAgent(realm, path))
	deviceToken, err := wbdevice.Resolve(context.Background(), realm, cred.EnterpriseID, cred.UID, cred.DeviceToken)
	if err != nil {
		return nil, err
	}
	if cred.UID != "" {
		req.Header.Set("X-User-Id", cred.UID)
		if deviceToken.Value == "" || !deviceToken.Dynamic {
			req.Header.Set("X-Machine-ID", wbexecutor.AccountStableID(cred.UID, "machine"))
			req.Header.Set("X-Session-ID", wbexecutor.AccountStableID(cred.UID, "session"))
		}
	}
	if cred.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", cred.EnterpriseID)
		req.Header.Set("X-Tenant-Id", cred.EnterpriseID)
	}
	if cred.Domain != "" {
		req.Header.Set("X-Domain", cred.Domain)
	}
	wbdevice.Apply(req.Header, deviceToken)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		if wbauth.IsSessionRevoked(resp.StatusCode, resp.Header) {
			return nil, &upstreamError{status: resp.StatusCode, msg: "Session has been revoked, please login again"}
		}
		code, message := upstreamFailure(raw, cred)
		return nil, &upstreamError{status: resp.StatusCode, code: code, msg: message}
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse failed: %w", err)
	}
	if env.Code != 0 {
		_, message := upstreamFailure(raw, cred)
		if message == "upstream request failed" && env.Msg != "" {
			message = sanitizeFailureText(env.Msg, cred, 120)
		}
		return nil, &upstreamError{status: resp.StatusCode, code: env.Code, msg: message}
	}
	return env.Data, nil
}
