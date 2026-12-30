package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// handleAuthMethod 分发 auth 系列 RPC 到 wbauth 包。
func handleAuthMethod(method string, raw []byte) ([]byte, error) {
	ctx := context.Background()
	var result any
	var err error
	switch method {
	case pluginabi.MethodAuthIdentifier:
		result = struct {
			Identifier string `json:"identifier"`
		}{Identifier: wbauth.Provider}
	case pluginabi.MethodAuthParse:
		result, err = handleAuthParse(raw)
	case pluginabi.MethodAuthLoginStart:
		result, err = handleAuthLoginStart(ctx, raw)
	case pluginabi.MethodAuthLoginPoll:
		result, err = handleAuthLoginPoll(ctx, raw)
	case pluginabi.MethodAuthRefresh:
		result, err = handleAuthRefresh(ctx, raw)
	}
	if err != nil {
		var revoked wbauth.SessionRevokedError
		if errors.As(err, &revoked) || errors.Is(err, errSessionRevoked) {
			return errorEnvelopeStatus("session_revoked", "Session has been revoked, please login again", http.StatusBadGateway), nil
		}
		var rejected *wbauth.RefreshRejectedError
		if errors.As(err, &rejected) {
			return errorEnvelopeStatus("refresh_token_invalidated", err.Error(), http.StatusUnauthorized), nil
		}
		return errorEnvelope("auth_error", err.Error()), nil
	}
	return okEnvelope(result)
}

// rpcAuthLoginStartRequest 包含 CPA SDK 字段 + 宿主回调 ID。
type rpcAuthLoginStartRequest struct {
	pluginapi.AuthLoginStartRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

// rpcAuthLoginPollRequest 包含 CPA SDK 字段 + 宿主回调 ID。
type rpcAuthLoginPollRequest struct {
	pluginapi.AuthLoginPollRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

// rpcAuthRefreshRequest 包含 CPA SDK 字段 + 宿主回调 ID。
type rpcAuthRefreshRequest struct {
	pluginapi.AuthRefreshRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

func handleAuthParse(raw []byte) (pluginapi.AuthParseResponse, error) {
	var req pluginapi.AuthParseRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return pluginapi.AuthParseResponse{}, err
	}
	// 非 workbuddy provider → 不处理。
	if req.Provider != "" && !strings.EqualFold(req.Provider, wbauth.Provider) {
		return pluginapi.AuthParseResponse{}, nil
	}
	cred, err := wbauth.Parse(req.RawJSON)
	if err != nil {
		return pluginapi.AuthParseResponse{}, err
	}
	var state struct {
		Disabled bool   `json:"disabled"`
		Note     string `json:"note"`
	}
	if err := json.Unmarshal(req.RawJSON, &state); err != nil {
		return pluginapi.AuthParseResponse{}, err
	}
	data := cred.AuthData(req.FileName)
	data.StorageJSON = req.RawJSON
	data.Disabled = state.Disabled
	data.Metadata["disabled"] = state.Disabled
	data.Metadata["note"] = state.Note
	data.Attributes["note"] = state.Note
	return pluginapi.AuthParseResponse{
		Handled: true,
		Auth:    data,
	}, nil
}

func handleAuthLoginStart(ctx context.Context, raw []byte) (pluginapi.AuthLoginStartResponse, error) {
	var req rpcAuthLoginStartRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return pluginapi.AuthLoginStartResponse{}, err
	}
	client, err := newHostHTTPClient(req.HostCallbackID)
	if err != nil {
		return pluginapi.AuthLoginStartResponse{}, err
	}
	realm := wbauth.RealmCN
	if v, ok := req.Metadata["realm"].(string); ok {
		realm = wbauth.ResolveRealm(v, "")
	}
	start, err := wbauth.Start(ctx, client, wbauth.RealmBase(realm), wbauth.RealmOrigin(realm))
	if err != nil {
		return pluginapi.AuthLoginStartResponse{}, err
	}
	// 回填 realm：宿主把它存进 OAuth session，Poll 时原样带回，保证轮询与 start 同域。
	return pluginapi.AuthLoginStartResponse{
		Provider: wbauth.Provider,
		URL:      start.AuthURL,
		State:    start.State,
		Metadata: map[string]any{"realm": realm},
	}, nil
}

func handleAuthLoginPoll(ctx context.Context, raw []byte) (pluginapi.AuthLoginPollResponse, error) {
	var req rpcAuthLoginPollRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return pluginapi.AuthLoginPollResponse{}, err
	}
	client, err := newHostHTTPClient(req.HostCallbackID)
	if err != nil {
		return pluginapi.AuthLoginPollResponse{}, err
	}
	realm := wbauth.RealmCN
	if v, ok := req.Metadata["realm"].(string); ok {
		realm = wbauth.ResolveRealm(v, "")
	}
	poll, err := wbauth.Poll(ctx, client, wbauth.RealmBase(realm), wbauth.RealmOrigin(realm), realm, req.State)
	if err != nil {
		return pluginapi.AuthLoginPollResponse{}, err
	}
	if poll.Pending {
		return pluginapi.AuthLoginPollResponse{
			Status:  pluginapi.AuthLoginStatusPending,
			Message: "waiting for login",
		}, nil
	}
	// Start ops ticker now that an account exists.
	EnsureOpsStarted()
	pendingLogins.remember(req.State, poll.Credential, time.Now())
	data := poll.Credential.AuthData("")
	if poll.Credential.ExpiresAt <= 0 {
		// expires_at 不在宿主旧元数据排除表中；新登录未知时阻止合回旧到期时间。
		data.Metadata["expires_at"] = nil
	}
	return pluginapi.AuthLoginPollResponse{
		Status: pluginapi.AuthLoginStatusSuccess,
		Auth:   data,
	}, nil
}

func handleAuthRefresh(ctx context.Context, raw []byte) (pluginapi.AuthRefreshResponse, error) {
	var req rpcAuthRefreshRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return pluginapi.AuthRefreshResponse{}, err
	}
	cred, err := wbauth.Parse(req.StorageJSON)
	if err != nil {
		return pluginapi.AuthRefreshResponse{}, err
	}
	// E6① singleflight：与 ticker 保活同键合并——同账号并发只打一次上游，
	// 后到者复用执行方结果，其陈旧 StorageJSON 不再被用于轮换。
	realm := wbauth.ResolveRealm(cred.Realm, cred.Domain)
	refreshed, err := authRefreshMutex.Do(req.AuthID, func() (wbauth.RefreshResult, error) {
		client, err := newHostHTTPClient(req.HostCallbackID)
		if err != nil {
			return wbauth.RefreshResult{}, err
		}
		return wbauth.Refresh(ctx, client, wbauth.RealmBase(realm), wbauth.RealmOrigin(realm), cred)
	})
	if err != nil {
		return pluginapi.AuthRefreshResponse{}, err
	}
	// Start ops ticker now that an account exists (refresh confirms validity).
	EnsureOpsStarted()
	data := refreshed.Credential.AuthData("")
	data.StorageJSON, err = mergeForeignAuthMetadata(req.StorageJSON, data.StorageJSON)
	if err != nil {
		return pluginapi.AuthRefreshResponse{}, err
	}
	return pluginapi.AuthRefreshResponse{
		Auth:             data,
		NextRefreshAfter: refreshed.NextRefreshAfter,
	}, nil
}
