package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// quotaRefreshHandler 处理 POST /workbuddy/quota。
func (s *managementService) quotaRefreshHandler(body []byte) (pluginapi.ManagementResponse, error) {
	var request struct {
		AuthIndex string `json:"auth_index"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return jsonManagementError(http.StatusBadRequest, "invalid JSON body"), nil
	}
	request.AuthIndex = strings.TrimSpace(request.AuthIndex)
	if request.AuthIndex == "" {
		return jsonManagementError(http.StatusBadRequest, "auth_index is required"), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rawAuth, err := s.hostCall(pluginabi.MethodHostAuthGet, pluginapi.HostAuthGetRequest{AuthIndex: request.AuthIndex})
	if err != nil {
		return jsonManagementError(http.StatusNotFound, "account not found"), nil
	}
	var auth pluginapi.HostAuthGetResponse
	if err := json.Unmarshal(rawAuth, &auth); err != nil {
		return jsonManagementError(http.StatusNotFound, "account not found"), nil
	}
	cred, perr := wbauth.Parse(auth.JSON)
	if perr != nil {
		return jsonManagementError(http.StatusBadRequest, "invalid credential"), nil
	}
	client, cerr := s.controlClient()
	if cerr != nil {
		return jsonManagementError(http.StatusBadGateway, "host unavailable"), nil
	}
	realm := wbauth.ResolveRealm(cred.Realm, cred.Domain)
	remain, used, size, packs, fetchErr := resourceSummary(client, realm, cred)
	resp := managementQuotaResp{AuthIndex: request.AuthIndex}
	if fetchErr != nil {
		resp.Error = quotaErrorMask(fetchErr)
	} else {
		resp.Remain, resp.Used, resp.Size, resp.Packages = remain, used, size, packs
		RecordManualLedger(s.authIDForIndex(request.AuthIndex, cred), request.AuthIndex, remain)
	}
	return jsonManagementResponse(http.StatusOK, resp)
}

func (s *managementService) authIDForIndex(authIndex string, cred wbauth.Credential) string {
	raw, err := s.hostCall(pluginabi.MethodHostAuthGetRuntime, pluginapi.HostAuthGetRequest{AuthIndex: authIndex})
	var result pluginapi.HostAuthGetRuntimeResponse
	if err != nil || json.Unmarshal(raw, &result) != nil || result.Auth.AuthIndex != authIndex || !isWorkbuddyProvider(result.Auth) {
		return credentialAuthID(cred)
	}
	return authIDForFile(result.Auth, cred)
}

// checkinHandler 处理 POST /workbuddy/checkin。
func (s *managementService) checkinHandler(body []byte) (pluginapi.ManagementResponse, error) {
	var request struct {
		AuthIndex string `json:"auth_index"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return jsonManagementError(http.StatusBadRequest, "invalid JSON body"), nil
	}
	request.AuthIndex = strings.TrimSpace(request.AuthIndex)
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := s.hostCall(pluginabi.MethodHostAuthList, nil)
	if err != nil {
		return jsonManagementError(http.StatusBadGateway, "failed to list accounts"), nil
	}
	var result struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return jsonManagementError(http.StatusBadGateway, "decode auth list failed"), nil
	}
	results := make([]managementCheckinResp, 0)
	for _, file := range result.Files {
		if !strings.EqualFold(file.Provider, wbauth.Provider) && !strings.EqualFold(file.Type, wbauth.Provider) {
			continue
		}
		if request.AuthIndex != "" && file.AuthIndex != request.AuthIndex {
			continue
		}
		rawAuth, getErr := s.hostCall(pluginabi.MethodHostAuthGet, pluginapi.HostAuthGetRequest{AuthIndex: file.AuthIndex})
		if getErr != nil {
			results = append(results, managementCheckinResp{UID: file.AuthIndex, Status: "FAIL", Message: "failed to get credential"})
			continue
		}
		var auth pluginapi.HostAuthGetResponse
		if json.Unmarshal(rawAuth, &auth) != nil {
			results = append(results, managementCheckinResp{UID: file.AuthIndex, Status: "FAIL", Message: "invalid credential"})
			continue
		}
		cred, perr := wbauth.Parse(auth.JSON)
		if perr != nil || cred.AccessToken == "" {
			results = append(results, managementCheckinResp{UID: file.AuthIndex, Status: "FAIL", Message: "invalid credential"})
			continue
		}
		realm := wbauth.ResolveRealm(cred.Realm, cred.Domain)
		if blocked, ok := checkinSecurityBlockFor(file.AuthIndex); ok {
			results = append(results, managementCheckinResp{
				UID:     uidTail(cred.UID),
				Status:  "FAIL",
				Message: blocked.Message,
				Code:    blocked.Code,
			})
			continue
		}
		client, cerr := s.controlClient()
		if cerr != nil {
			results = append(results, managementCheckinResp{UID: file.AuthIndex, Status: "FAIL", Message: "host unavailable"})
			continue
		}
		result := doCheckinResult(client, realm, cred)
		if result.SecurityBlocked {
			rememberCheckinSecurityBlockAt(file.AuthIndex, result, time.Now())
		}
		status := mapCheckinManagementStatus(result.Status)
		resp := managementCheckinResp{
			UID:        uidTail(cred.UID),
			Status:     status,
			Message:    fmtCheckinResult(status),
			Code:       result.Code,
			Credit:     result.Credit,
			StreakDays: result.StreakDays,
		}
		if result.Message != "" {
			if result.Status == "already" {
				// ALREADY 必须保留上游原文，不伪造积分或替换为固定文案。
				resp.Message = result.Message
			} else if result.Message != resp.Message {
				resp.Message += "：" + result.Message
			}
		}
		if result.Status == "checked" || result.Status == "already" {
			if remain, _, _, _, qerr := resourceSummary(client, realm, cred); qerr == nil {
				resp.Remain = &remain
				RecordManualLedger(authIDForFile(file, cred), file.AuthIndex, remain)
			}
		}
		results = append(results, resp)
	}
	return jsonManagementResponse(http.StatusOK, map[string]any{"results": results})
}

func mapCheckinManagementStatus(status string) string {
	switch status {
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

// streakHandler 处理 POST /workbuddy/streak（auth_index 为空 = 全部账号）。
// C3：直连上游 growth streak 端点，回连登天数与 7d/14d/28d 领奖档位状态。
func (s *managementService) streakHandler(body []byte) (pluginapi.ManagementResponse, error) {
	var request struct {
		AuthIndex string `json:"auth_index"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return jsonManagementError(http.StatusBadRequest, "invalid JSON body"), nil
	}
	request.AuthIndex = strings.TrimSpace(request.AuthIndex)
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := s.hostCall(pluginabi.MethodHostAuthList, nil)
	if err != nil {
		return jsonManagementError(http.StatusBadGateway, "failed to list accounts"), nil
	}
	var result struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return jsonManagementError(http.StatusBadGateway, "decode auth list failed"), nil
	}
	results := make([]managementStreakResp, 0)
	for _, file := range result.Files {
		if !strings.EqualFold(file.Provider, wbauth.Provider) && !strings.EqualFold(file.Type, wbauth.Provider) {
			continue
		}
		if request.AuthIndex != "" && file.AuthIndex != request.AuthIndex {
			continue
		}
		resp := managementStreakResp{AuthIndex: file.AuthIndex}
		rawAuth, getErr := s.hostCall(pluginabi.MethodHostAuthGet, pluginapi.HostAuthGetRequest{AuthIndex: file.AuthIndex})
		var auth pluginapi.HostAuthGetResponse
		if getErr != nil || json.Unmarshal(rawAuth, &auth) != nil {
			resp.Error = "failed to get credential"
			results = append(results, resp)
			continue
		}
		cred, perr := wbauth.Parse(auth.JSON)
		if perr != nil || cred.AccessToken == "" {
			resp.Error = "invalid credential"
			results = append(results, resp)
			continue
		}
		client, cerr := s.controlClient()
		if cerr != nil {
			resp.Error = "host unavailable"
			results = append(results, resp)
			continue
		}
		st, serr := growthStreak(client, wbauth.ResolveRealm(cred.Realm, cred.Domain), cred)
		if serr != nil {
			resp.Error = quotaErrorMask(serr)
			results = append(results, resp)
			continue
		}
		resp.Days = st.Streak.Days
		resp.Tier7d = st.Redemption.Tier7dStatus
		resp.Tier14d = st.Redemption.Tier14dStatus
		resp.Tier28d = st.Redemption.Tier28dStatus
		results = append(results, resp)
	}
	return jsonManagementResponse(http.StatusOK, map[string]any{"streaks": results})
}
