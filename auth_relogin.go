package main

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type pendingLogin struct {
	fileName string
	digest   [sha256.Size]byte
	until    time.Time
}

type pendingLoginBook struct {
	mu      sync.Mutex
	entries map[string]pendingLogin
}

var pendingLogins = newPendingLogins()

func newPendingLogins() *pendingLoginBook {
	return &pendingLoginBook{entries: make(map[string]pendingLogin)}
}

func credentialDigest(cred wbauth.Credential) [sha256.Size]byte {
	raw, _ := json.Marshal(cred)
	return sha256.Sum256(raw)
}

func (b *pendingLoginBook) remember(state string, cred wbauth.Credential, now time.Time) {
	if state == "" || cred.UID == "" {
		return
	}
	fileName := cred.AuthData("").FileName
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, entry := range b.entries {
		if !entry.until.After(now) || entry.fileName == fileName {
			delete(b.entries, key)
		}
	}
	b.entries[state] = pendingLogin{fileName: fileName, digest: credentialDigest(cred), until: now.Add(5 * time.Minute)}
}

// 页面仅在宿主 OAuth 保存返回成功后确认；解析凭据本身不是保存完成通知。
func (s *managementService) loginCompleteHandler(body []byte) (pluginapi.ManagementResponse, error) {
	var req struct {
		State string `json:"state"`
	}
	if json.Unmarshal(body, &req) != nil || req.State == "" {
		return jsonManagementError(http.StatusBadRequest, "missing login state"), nil
	}
	pendingLogins.mu.Lock()
	expected, ok := pendingLogins.entries[req.State]
	if !ok || !expected.until.After(time.Now()) {
		delete(pendingLogins.entries, req.State)
		pendingLogins.mu.Unlock()
		return jsonManagementError(http.StatusConflict, "unknown or expired login confirmation"), nil
	}
	pendingLogins.mu.Unlock()
	raw, err := s.hostCall(pluginabi.MethodHostAuthList, nil)
	if err != nil {
		return jsonManagementError(http.StatusBadGateway, "failed to list saved accounts"), nil
	}
	var list struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return jsonManagementError(http.StatusBadGateway, "invalid saved account list"), nil
	}
	for _, file := range list.Files {
		if !isWorkbuddyProvider(file) || file.Name != expected.fileName || file.AuthIndex == "" || file.RuntimeOnly {
			continue
		}
		raw, err = s.hostCall(pluginabi.MethodHostAuthGet, pluginapi.HostAuthGetRequest{AuthIndex: file.AuthIndex})
		if err != nil {
			return jsonManagementError(http.StatusBadGateway, "failed to read saved account"), nil
		}
		var saved pluginapi.HostAuthGetResponse
		if json.Unmarshal(raw, &saved) != nil {
			return jsonManagementError(http.StatusBadGateway, "invalid saved account"), nil
		}
		cred, err := wbauth.Parse(saved.JSON)
		if err != nil || credentialDigest(cred) != expected.digest {
			return jsonManagementError(http.StatusConflict, "saved credential does not match this login"), nil
		}
		var policy struct {
			Disabled bool `json:"disabled"`
		}
		if json.Unmarshal(saved.JSON, &policy) != nil {
			return jsonManagementError(http.StatusBadGateway, "invalid saved account policy"), nil
		}
		pendingLogins.mu.Lock()
		defer pendingLogins.mu.Unlock()
		if current, exists := pendingLogins.entries[req.State]; !exists || current != expected || !current.until.After(time.Now()) {
			return jsonManagementError(http.StatusConflict, "login confirmation was replaced or consumed"), nil
		}
		delete(pendingLogins.entries, req.State)
		if policy.Disabled || file.Disabled {
			return jsonManagementResponse(http.StatusOK, map[string]bool{"recovered": false})
		}
		deadSessions.recoverLogin(file.AuthIndex)
		ops.requestScan()
		return jsonManagementResponse(http.StatusOK, map[string]bool{"recovered": true})
	}
	return jsonManagementError(http.StatusConflict, "saved account not found"), nil
}
