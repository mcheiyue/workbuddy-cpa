package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// --- 手动签到 realm 路由 ---
// CN 与 global 都通过 activity 门控后执行 daily-checkin；global 的 activity 保留路径回落。
func TestCheckinHandler_ChecksInBothRealms(t *testing.T) {
	files, _ := json.Marshal(map[string]any{
		"files": []any{
			map[string]any{"auth_index": "cn1", "provider": "workbuddy", "name": "cn1"},
			map[string]any{"auth_index": "gl1", "provider": "workbuddy", "name": "gl1"},
		},
	})
	cnCred, _ := json.Marshal(map[string]any{
		"auth": map[string]any{
			"accessToken": "cn-tok", "refreshToken": "cn-rt",
			"expiresAt": time.Now().Add(time.Hour).Unix(),
			"domain":    "www.workbuddy.cn", "realm": "cn",
		},
		"account": map[string]any{"uid": "uid-cn", "nickname": "cn"},
	})
	glCred, _ := json.Marshal(map[string]any{
		"auth": map[string]any{
			"accessToken": "gl-tok", "refreshToken": "gl-rt",
			"expiresAt": time.Now().Add(time.Hour).Unix(),
			"domain":    "www.workbuddy.ai", "realm": "global",
		},
		"account": map[string]any{"uid": "uid-gl", "nickname": "gl"},
	})
	var checkinPaths []string
	svc := &managementService{
		hostCall: func(method string, payload any) (json.RawMessage, error) {
			switch method {
			case pluginabi.MethodHostAuthList:
				return files, nil
			case pluginabi.MethodHostAuthGet:
				req := payload.(pluginapi.HostAuthGetRequest)
				cred := cnCred
				if req.AuthIndex == "gl1" {
					cred = glCred
				}
				return json.Marshal(pluginapi.HostAuthGetResponse{AuthIndex: req.AuthIndex, JSON: cred})
			default:
				return nil, errUnexpectedMethod
			}
		},
		newHTTPClient: func() (*http.Client, error) {
			return &http.Client{Transport: &mockTransport{handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "checkin-activity-status") {
					checkinPaths = append(checkinPaths, r.Host+r.URL.Path)
					if strings.Contains(r.Host, "workbuddy.ai") && r.URL.Path == "/billing/meter/checkin-activity-status" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.Write([]byte(`{"code":0,"msg":"","data":{"active":true,"today_checked_in":false}}`))
					return
				}
				if strings.Contains(r.URL.Path, "daily-checkin") {
					checkinPaths = append(checkinPaths, r.Host+r.URL.Path)
					w.Write([]byte(`{"code":0,"msg":"","data":{}}`))
					return
				}
				w.Write([]byte(`{"code":0,"msg":"","data":{"Response":{"Data":{"TotalDosage":10000,"Accounts":[{"PackageName":"P1","CapacitySize":5000,"CapacityRemain":3000,"CycleCapacitySize":5000,"CycleCapacityRemain":3000}]}}}}`))
			}}}, nil
		},
	}
	resp, err := svc.checkinHandler([]byte(`{"auth_index":""}`))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, resp.Body)
	}
	var payload struct {
		Results []struct {
			UID    string `json:"uid"`
			Status string `json:"status"`
		} `json:"results"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		t.Fatalf("decode: %v body=%s", err, resp.Body)
	}
	if len(payload.Results) != 2 {
		t.Fatalf("results=%d, want 2 (cn+global rows both present)", len(payload.Results))
	}
	for _, r := range payload.Results {
		if r.Status != "OK" {
			t.Fatalf("statuses=%v, want both realms checked", payload.Results)
		}
	}
	if got, want := strings.Join(checkinPaths, "\n"), strings.Join([]string{
		"www.workbuddy.cn/v2/billing/meter/checkin-activity-status",
		"www.workbuddy.cn/v2/billing/meter/daily-checkin",
		"www.workbuddy.ai/billing/meter/checkin-activity-status",
		"www.workbuddy.ai/v2/billing/meter/checkin-activity-status",
		"www.workbuddy.ai/billing/meter/daily-checkin",
	}, "\n"); got != want {
		t.Fatalf("checkin paths=%q, want %q", got, want)
	}
}
