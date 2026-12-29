package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
	"github.com/mcheiyue/workbuddy-cpa/internal/wbmodels"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const executorID = "workbuddy"

// rpcExecutorRequest 包含 CPA SDK 字段 + 宿主回调 ID + 流式 stream ID。
type rpcExecutorRequest struct {
	pluginapi.ExecutorRequest
	StreamID       string `json:"stream_id,omitempty"`
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

func handleExecutorMethod(method string, raw []byte) ([]byte, error) {
	// executor.identifier 直接返回插件标识，不解析 request。
	if method == pluginabi.MethodExecutorIdentifier {
		return okEnvelope(struct {
			Identifier string `json:"identifier"`
		}{Identifier: executorID})
	}
	// executor.http_request 本计划未覆盖（需 CPA 宿主原生 HTTP 透传）。
	if method == pluginabi.MethodExecutorHTTPRequest {
		return notImplemented(method)
	}
	var request rpcExecutorRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		return errorEnvelopeStatus("invalid_request", "invalid executor request", http.StatusBadRequest), nil
	}
	var result any
	var err error
	switch method {
	case pluginabi.MethodExecutorExecute:
		result, err = executorExecute(context.Background(), request)
	case pluginabi.MethodExecutorExecuteStream:
		response, streamErr := executorExecuteStream(context.Background(), request)
		err = streamErr
		result = struct {
			Headers http.Header `json:"headers,omitempty"`
		}{Headers: response.Headers}
	case pluginabi.MethodExecutorCountTokens:
		result, err = executorCountTokens(request)
	}
	if err != nil {
		failure := classifyExecutorError(err)
		// Scheduler hook: record model-scoped cooldown on ErrModelRateLimit (6004).
		if failure.code == "model_rate_limit" {
			aid := strings.TrimSpace(request.AuthID)
			if aid != "" {
				globalSchedulerState.setCooldown(aid, request.Model)
			}
		}
		return errorEnvelopeRetry(failure.code, failure.message, failure.status, failure.retryAfter), nil
	}
	return okEnvelope(result)
}

func executorExecute(ctx context.Context, req rpcExecutorRequest) (pluginapi.ExecutorResponse, error) {
	cfg, err := buildExecutorConfig(req)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	execReq, err := buildExecuteRequest(req)
	if err != nil {
		return pluginapi.ExecutorResponse{}, err
	}
	raw, execErr := wbexecutor.Execute(ctx, cfg, execReq)
	if execErr != nil {
		return pluginapi.ExecutorResponse{}, recordExecutorFailure(req, execErr)
	}
	raw = injectModelField(raw, execReq.PublicModelID)
	return pluginapi.ExecutorResponse{
		Payload: raw,
		Headers: http.Header{"Content-Type": {"application/json"}},
	}, nil
}

// injectModelField 在 JSON 中设置 model 字段。
func injectModelField(raw []byte, model string) []byte {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	obj["model"] = model
	result, _ := json.Marshal(obj)
	return result
}

func executorExecuteStream(ctx context.Context, req rpcExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	if strings.TrimSpace(req.StreamID) == "" {
		return pluginapi.ExecutorStreamResponse{}, &executorFailure{
			code: "invalid_request", message: "stream_id is required", status: http.StatusBadRequest,
		}
	}
	cfg, err := buildExecutorConfig(req)
	if err != nil {
		return pluginapi.ExecutorStreamResponse{}, err
	}
	path, _ := req.Metadata["request_path"].(string)
	firstResponse := path == "/v1/responses"
	cfg.StreamEmit = func(streamID string, payload []byte) error {
		// CPA v8.1.19 初始化 Responses 时会清空首帧用量，先用同一 ID 初始化。
		if firstResponse {
			firstResponse = false
			var frame map[string]json.RawMessage
			if json.Unmarshal(payload, &frame) == nil && frame["usage"] != nil {
				delete(frame, "usage")
				frame["choices"] = json.RawMessage(`[]`)
				start, err := json.Marshal(frame)
				if err != nil {
					return err
				}
				if err := hostStreamEmit(streamID, start); err != nil {
					return err
				}
			}
		}
		// CPA 的 Claude 转换器只接收 data: 行。
		if path == "/v1/messages" {
			payload = append([]byte("data: "), payload...)
		}
		return hostStreamEmit(streamID, payload)
	}
	cfg.StreamClose = hostStreamClose
	execReq, err := buildExecuteRequest(req)
	if err != nil {
		return pluginapi.ExecutorStreamResponse{}, err
	}
	go func() {
		if execErr := wbexecutor.ExecuteStream(ctx, cfg, execReq); execErr != nil {
			streamErr := recordExecutorFailure(req, execErr)
			failure := classifyExecutorError(streamErr)
			callHostJSON(pluginabi.MethodHostStreamClose, map[string]any{
				"stream_id": req.StreamID,
				"error":     streamErr.Error(),
				"error_detail": &pluginabi.Error{
					Code:              failure.code,
					Message:           streamErr.Error(),
					HTTPStatus:        failure.status,
					RetryAfterSeconds: failure.retryAfter,
				},
			})
		}
	}()
	return pluginapi.ExecutorStreamResponse{
		Headers: http.Header{"Content-Type": {"text/event-stream"}},
	}, nil
}

func executorCountTokens(req rpcExecutorRequest) (pluginapi.ExecutorResponse, error) {
	tokens := wbexecutor.CountTokens(req.Payload)
	payload, err := json.Marshal(struct {
		TotalTokens int  `json:"total_tokens"`
		InputTokens int  `json:"input_tokens"`
		Estimated   bool `json:"estimated"`
	}{TotalTokens: tokens, InputTokens: tokens, Estimated: true})
	if err != nil {
		return pluginapi.ExecutorResponse{}, fmt.Errorf("encode token estimate: %w", err)
	}
	return pluginapi.ExecutorResponse{Payload: payload}, nil
}

// sharedDegradeGate 聊天面账号级降权门（B2）：所有执行请求共享同一视图。
var sharedDegradeGate = wbexecutor.NewDegradeGate()

// 出口退避门与提示词降级门必须跨请求共享：否则每个请求各持一份状态，连败计数
// 与降级窗永远到不了阈值，等于没接。
var (
	sharedEgressGate         = wbexecutor.NewEgressGate()
	sharedContentDegradeGate = wbexecutor.NewContentDegradeGate()
	sharedAuth401Gate        = wbexecutor.NewAuth401Gate()
)

// buildExecutorConfig 构建 wbexecutor 的依赖注入。
func buildExecutorConfig(req rpcExecutorRequest) (wbexecutor.Config, error) {
	client, err := newHostHTTPClient(req.HostCallbackID)
	if err != nil {
		return wbexecutor.Config{}, &executorFailure{
			code: "host_unavailable", message: err.Error(), status: http.StatusBadGateway,
		}
	}
	return wbexecutor.Config{
		Doer:           client.Transport.RoundTrip,
		Refresh:        refreshExecutorCredential(req.HostCallbackID),
		Auth401Gate:    sharedAuth401Gate,
		StreamDoer:     makeHostStreamDoer(req.HostCallbackID),
		Resolver:       defaultRegistry,
		Efforts:        defaultRegistry.Efforts,
		Degrade:        sharedDegradeGate,
		Egress:         sharedEgressGate,
		ContentDegrade: sharedContentDegradeGate,
		OnUsage:        globalCosts.note,
	}, nil
}

// buildExecuteRequest 从 RPC 请求构造 wbexecutor.ExecuteRequest。
func buildExecuteRequest(req rpcExecutorRequest) (wbexecutor.ExecuteRequest, error) {
	cred, err := wbauth.Parse(req.StorageJSON)
	if err != nil {
		return wbexecutor.ExecuteRequest{}, &executorFailure{
			code: "invalid_auth", message: "invalid workbuddy credential", status: http.StatusUnauthorized,
		}
	}
	authID := strings.TrimSpace(req.AuthID)
	if authID == "" {
		authID = wbmodels.AuthIDFromCredential(cred)
	}
	realm := wbauth.ResolveRealm(cred.Realm, cred.Domain)
	return wbexecutor.ExecuteRequest{
		AuthID:         authID,
		PublicModelID:  req.Model,
		Payload:        req.Payload,
		StreamID:       req.StreamID,
		ConversationID: deriveConversationID(req.Headers, req.Metadata),
		ChatBaseURL:    wbauth.RealmBase(realm),
		Cred: wbexecutor.Credential{
			AccessToken:  cred.AccessToken,
			RefreshToken: cred.RefreshToken,
			ExpiresAt:    cred.ExpiresAt,
			UID:          cred.UID,
			DeviceToken:  cred.DeviceToken,
			EnterpriseID: cred.EnterpriseID,
			Domain:       cred.Domain,
			Realm:        cred.Realm,
		},
	}, nil
}

func refreshExecutorCredential(callbackID string) func(context.Context, string, wbexecutor.Credential) (wbexecutor.Credential, error) {
	return func(ctx context.Context, authID string, requested wbexecutor.Credential) (wbexecutor.Credential, error) {
		refreshed, err := authRefreshMutex.Do(authID, func() (wbauth.RefreshResult, error) {
			authFileWriteMu.Lock()
			defer authFileWriteMu.Unlock()

			raw, err := callHostJSON(pluginabi.MethodHostAuthList, nil)
			if err != nil {
				return wbauth.RefreshResult{}, fmt.Errorf("auth list unavailable")
			}
			var list struct {
				Files []pluginapi.HostAuthFileEntry `json:"files"`
			}
			if err := json.Unmarshal(raw, &list); err != nil {
				return wbauth.RefreshResult{}, fmt.Errorf("invalid auth list")
			}
			var account *pluginapi.HostAuthFileEntry
			for i := range list.Files {
				entry := &list.Files[i]
				if entry.ID == authID && strings.EqualFold(entry.Provider, wbauth.Provider) && !entry.RuntimeOnly && strings.HasSuffix(strings.ToLower(entry.Name), ".json") {
					account = entry
					break
				}
			}
			if account == nil || account.AuthIndex == "" {
				return wbauth.RefreshResult{}, fmt.Errorf("physical workbuddy account unavailable")
			}
			ticker := &opsTicker{callHostFn: callHostJSON}
			oldRaw, err := ticker.authPhysicalJSON(account.AuthIndex)
			if err != nil {
				return wbauth.RefreshResult{}, err
			}
			cred, err := wbauth.Parse(oldRaw)
			if err != nil {
				return wbauth.RefreshResult{}, err
			}
			if cred.AccessToken != requested.AccessToken {
				return wbauth.RefreshResult{Credential: cred, NextRefreshAfter: cred.AuthData(account.Name).NextRefreshAfter}, nil
			}
			httpClient, err := newHostHTTPClient(callbackID)
			if err != nil {
				return wbauth.RefreshResult{}, err
			}
			realm := wbauth.ResolveRealm(cred.Realm, cred.Domain)
			result, err := wbauth.Refresh(ctx, httpClient, wbauth.RealmBase(realm), wbauth.RealmOrigin(realm), cred)
			if err != nil {
				return wbauth.RefreshResult{}, err
			}

			for range 3 {
				currentRaw, readErr := ticker.authPhysicalJSON(account.AuthIndex)
				if readErr != nil {
					return wbauth.RefreshResult{}, readErr
				}
				current, parseErr := wbauth.Parse(currentRaw)
				if parseErr != nil || credentialDigest(current) != credentialDigest(cred) {
					return wbauth.RefreshResult{}, fmt.Errorf("credential changed during refresh")
				}
				data := result.Credential.AuthData(account.Name)
				payload, mergeErr := mergeForeignAuthMetadata(currentRaw, data.StorageJSON)
				if mergeErr != nil {
					return wbauth.RefreshResult{}, mergeErr
				}
				if _, saveErr := callHostJSON(pluginabi.MethodHostAuthSave, pluginapi.HostAuthSaveRequest{Name: account.Name, JSON: payload}); saveErr == nil {
					return result, nil
				} else if err = saveErr; err != nil {
					continue
				}
			}
			return wbauth.RefreshResult{}, err
		})
		if err != nil {
			return wbexecutor.Credential{}, err
		}
		return wbexecutor.Credential{AccessToken: refreshed.Credential.AccessToken, RefreshToken: refreshed.Credential.RefreshToken,
			ExpiresAt: refreshed.Credential.ExpiresAt, UID: refreshed.Credential.UID, DeviceToken: refreshed.Credential.DeviceToken,
			EnterpriseID: refreshed.Credential.EnterpriseID, Domain: refreshed.Credential.Domain, Realm: refreshed.Credential.Realm}, nil
	}
}

func hostStreamEmit(streamID string, payload []byte) error {
	_, err := callHostJSON(pluginabi.MethodHostStreamEmit, map[string]any{
		"stream_id": streamID,
		"payload":   payload,
	})
	return err
}

// hostStreamClose 通过 CPA 宿主回调关闭流；message 非空时为错误关闭。
func hostStreamClose(streamID string, message string) {
	closePayload := map[string]any{"stream_id": streamID}
	if message != "" {
		closePayload["error"] = message
	}
	callHostJSON(pluginabi.MethodHostStreamClose, closePayload)
}
