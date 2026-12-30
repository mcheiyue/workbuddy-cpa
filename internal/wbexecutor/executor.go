package wbexecutor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Execute 非流式执行：发请求到上游，流式强制 stream=true，
// 本地聚合后返回合法 chat.completion JSON。
// Execute 非流式执行（B2 降权接线：入口 fail-fast，出口记成败）。
func Execute(ctx context.Context, cfg Config, req ExecuteRequest) ([]byte, *ExecError) {
	if cfg.Auth401Gate != nil && cfg.Auth401Gate.IsRevoked(req.Cred.AccessToken) {
		return nil, sessionRevokedError()
	}
	if e := cfg.Auth401Gate.enter(req.AuthID, req.Cred.AccessToken); e != nil {
		return nil, e
	}
	if e := cfg.Degrade.enter(req.AuthID); e != nil {
		return nil, e
	}
	if e := cfg.Egress.enter(req.ChatBaseURL); e != nil {
		return nil, e
	}
	out, err := execute(ctx, cfg, req)
	noteChannelBlock(req, err)
	cfg.Egress.note(req.ChatBaseURL, err)
	cfg.Degrade.note(req.AuthID, err)
	return out, err
}

// execute 原非流式主体（降权记账由 Execute 包装层负责）。
func execute(ctx context.Context, cfg Config, req ExecuteRequest) ([]byte, *ExecError) {
	resolver := cfg.resolver()
	internalModel, err := resolver.ResolveModel(req.AuthID, req.PublicModelID)
	if err != nil {
		return nil, &ExecError{Kind: ErrClient, Status: http.StatusBadRequest,
			Msg: fmt.Sprintf("model resolve failed: %s", sanitizeMsg(err.Error()))}
	}
	body := preparePayloadWithConversation(req.Payload, req.ConversationID)
	// 替换 model 为内部 key。
	body, err = setModel(body, internalModel, cfg.efforts(req.AuthID, req.PublicModelID))
	if err != nil {
		return nil, &ExecError{Kind: ErrClient, Status: http.StatusBadRequest, Msg: "invalid payload"}
	}
	neutralized := cfg.ContentDegrade.Active()
	if neutralized {
		body = rewriteSystemNeutral(body)
	}
	// 内容/渠道拦截与账号无关（现网实证：同一请求连打 7 个账号全部 11128），换号
	// 无用；改用中性提示词消掉 system 指纹后重试一次，并开降级窗供后续请求直用。
	raw, execErr := postWithBody(ctx, cfg, req, body)
	if isAfterToolsRefused(execErr) {
		if repaired, ok := repairAfterTools(body); ok {
			body = repaired
			raw, execErr = postWithBody(ctx, cfg, req, body)
		}
	}
	if execErr != nil && !neutralized && cfg.ContentDegrade != nil && degradeTriggerKind(execErr.Kind) {
		cfg.ContentDegrade.Trigger()
		raw, execErr = postWithBody(ctx, cfg, req, rewriteSystemNeutral(body))
	}
	if execErr != nil {
		return nil, execErr
	}
	// 替换响应中的 model 为公开 ID（上游返回内部 key，消费方要公开 ID）。
	result := injectModel(raw, req.PublicModelID)
	// C4：非流 usage.credit 消耗观测（credit 缺失由提取器忽略）。
	noteUsageJSON(cfg, req.AuthID, req.PublicModelID, raw)
	return result, nil
}

// postWithBody 发一次非流式上游请求：HTTP 4xx/5xx 与 HTTP 200 内嵌业务错误都转成
// *ExecError，成功时返回原始 200 body。
func postWithBody(ctx context.Context, cfg Config, req ExecuteRequest, body []byte) ([]byte, *ExecError) {
	out, execErr := postWithBodyOnce(ctx, cfg, req, body)
	if execErr == nil || execErr.Status != http.StatusUnauthorized || execErr.Kind != ErrClient || cfg.Refresh == nil {
		return out, execErr
	}
	return refreshAfterUnauthorized(ctx, cfg, &req, execErr, func() ([]byte, *ExecError) {
		return postWithBodyOnce(ctx, cfg, req, body)
	})
}

func postWithBodyOnce(ctx context.Context, cfg Config, req ExecuteRequest, body []byte) ([]byte, *ExecError) {
	if cfg.StreamDoer != nil {
		return postWithStreamBody(ctx, cfg, req, body, requestHasTools(body))
	}
	resp, execErr := doUpstream(ctx, cfg, req, body)
	if execErr != nil {
		return nil, execErr
	}
	defer resp.Body.Close()
	if IsSessionRevoked(resp.StatusCode, resp.Header) {
		cfg.Auth401Gate.MarkRevoked(req.Cred.AccessToken)
		return nil, sessionRevokedError()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, &ExecError{Kind: ErrTransport, Status: http.StatusBadGateway, Msg: "read body failed"}
	}
	if resp.StatusCode >= 400 {
		kind := Classify(resp.StatusCode, string(raw), resp.Header)
		if kind == ErrSessionRevoked {
			cfg.Auth401Gate.MarkRevoked(req.Cred.AccessToken)
			return nil, sessionRevokedError()
		}
		return nil, &ExecError{Kind: kind, Status: resp.StatusCode, Msg: sanitizeMsg(truncateBody(raw)),
			RetryAfterSec: retryAfterFor(string(raw), resp.Header.Get("Retry-After"), time.Now()),
			Restricted:    isAccountRestricted(string(raw))}
	}
	return decodeBufferedOrSSEBody(raw, resp.Header.Get("Retry-After"), requestHasTools(body))
}

func postWithStreamBody(ctx context.Context, cfg Config, req ExecuteRequest, body []byte, toolsEnabled bool) ([]byte, *ExecError) {
	httpReq, reqErr := buildUpstreamRequest(ctx, req, body)
	if reqErr != nil {
		return nil, reqErr
	}
	handle, doErr := cfg.StreamDoer(ctx, httpReq.Method, httpReq.URL.String(), httpReq.Header.Clone(), body)
	if doErr != nil {
		if errors.Is(doErr, context.Canceled) {
			return nil, &ExecError{Kind: ErrClient, Status: 499, Msg: "request canceled"}
		}
		return nil, &ExecError{Kind: ErrTransport, Status: http.StatusBadGateway, Msg: sanitizeMsg(doErr.Error())}
	}
	defer handle.Close()
	if handle.StatusCode >= 400 {
		raw := drainStream(handle)
		kind := Classify(handle.StatusCode, string(raw), handle.Headers)
		if kind == ErrSessionRevoked {
			cfg.Auth401Gate.MarkRevoked(req.Cred.AccessToken)
			return nil, sessionRevokedError()
		}
		return nil, &ExecError{Kind: kind, Status: handle.StatusCode, Msg: sanitizeMsg(truncateBody(raw)),
			RetryAfterSec: retryAfterFor(string(raw), handle.Headers.Get("Retry-After"), time.Now()),
			Restricted:    isAccountRestricted(string(raw))}
	}
	br := bufio.NewReaderSize(&streamReader{handle: handle}, 64*1024)
	first, readErr := readMeaningfulByte(br)
	if readErr != nil {
		if errors.Is(readErr, io.EOF) {
			return nil, &ExecError{Kind: ErrServer, Status: http.StatusBadGateway, Msg: errEmptyStream.Error()}
		}
		return nil, &ExecError{Kind: ErrTransport, Status: http.StatusBadGateway, Msg: "stream read error"}
	}
	if first == '{' {
		raw, err := io.ReadAll(br)
		if err != nil {
			return nil, &ExecError{Kind: ErrTransport, Status: http.StatusBadGateway, Msg: "stream read error"}
		}
		raw = append([]byte{first}, raw...)
		return decodeBufferedOrSSEBody(raw, handle.Headers.Get("Retry-After"), toolsEnabled)
	}
	return aggregateBody(io.MultiReader(bytes.NewReader([]byte{first}), br), handle.Headers.Get("Retry-After"), toolsEnabled)
}

func decodeBufferedOrSSEBody(raw []byte, retryAfterHeader string, toolsEnabled bool) ([]byte, *ExecError) {
	var directJSON map[string]json.RawMessage
	if err := json.Unmarshal(raw, &directJSON); err == nil && directJSON != nil {
		if bizErr := checkBusinessError(raw, retryAfterHeader); bizErr != nil {
			return nil, bizErr
		}
		return raw, nil
	}
	return aggregateBody(bytes.NewReader(raw), retryAfterHeader, toolsEnabled)
}

func aggregateBody(source io.Reader, retryAfterHeader string, toolsEnabled bool) ([]byte, *ExecError) {
	raw, err := aggregateWithTools(source, toolsEnabled)
	if err == nil {
		return raw, nil
	}
	var execErr *ExecError
	if errors.As(err, &execErr) {
		if execErr.RetryAfterSec == 0 {
			execErr.RetryAfterSec = retryAfterFor("", retryAfterHeader, time.Now())
		}
		return nil, execErr
	}
	if errors.Is(err, ErrMissingTerminal) || errors.Is(err, errDSMLOnlyResponse) {
		return nil, &ExecError{Kind: ErrStreamTruncated, Status: http.StatusBadGateway, Msg: err.Error()}
	}
	if errors.Is(err, errEmptyStream) {
		return nil, &ExecError{Kind: ErrServer, Status: http.StatusBadGateway, Msg: err.Error()}
	}
	return nil, &ExecError{Kind: ErrTransport, Status: http.StatusBadGateway, Msg: "stream read error"}
}

func readMeaningfulByte(br *bufio.Reader) (byte, error) {
	atLineStart := true
	for {
		b, err := br.ReadByte()
		if err != nil {
			return 0, err
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			if b == '\n' {
				atLineStart = true
			}
			continue
		}
		if atLineStart && b == ':' {
			for {
				b, err = br.ReadByte()
				if err != nil {
					return 0, err
				}
				if b == '\n' {
					atLineStart = true
					break
				}
			}
			continue
		}
		return b, nil
	}
}

// ExecuteStream 流式执行：经宿主 do_stream 桥直连上游 SSE，逐 chunk 转发裸
// JSON（无 "data: " 前缀）。宿主协议差异由 RPC 出口处理。
// 与旧全缓冲路径的区别：不等上游连接终结（h2 流不 END_STREAM 时旧路径死锁），
// 数据到齐 [DONE] 即收尾。
// ExecuteStream 流式执行（B2 降权接线：入口 fail-fast，头部结果记成败）。
func ExecuteStream(ctx context.Context, cfg Config, req ExecuteRequest) *ExecError {
	if cfg.Auth401Gate != nil && cfg.Auth401Gate.IsRevoked(req.Cred.AccessToken) {
		return sessionRevokedError()
	}
	if e := cfg.Auth401Gate.enter(req.AuthID, req.Cred.AccessToken); e != nil {
		return e
	}
	if e := cfg.Degrade.enter(req.AuthID); e != nil {
		return e
	}
	if e := cfg.Egress.enter(req.ChatBaseURL); e != nil {
		return e
	}
	err := executeStream(ctx, cfg, req)
	noteChannelBlock(req, err)
	cfg.Egress.note(req.ChatBaseURL, err)
	cfg.Degrade.note(req.AuthID, err)
	return err
}

// executeStream 流式主体：准备 body → 中性降级 → 上游尝试 → 命中内容/渠道拦截时
// 改用中性提示词重试一次（降权记账由 ExecuteStream 包装层负责）。
func executeStream(ctx context.Context, cfg Config, req ExecuteRequest) *ExecError {
	if cfg.StreamEmit == nil || cfg.StreamClose == nil {
		return &ExecError{Kind: ErrClient, Status: http.StatusBadRequest, Msg: "stream seams not configured"}
	}
	if strings.TrimSpace(req.StreamID) == "" {
		return &ExecError{Kind: ErrClient, Status: http.StatusBadRequest, Msg: "stream_id is required"}
	}
	if cfg.StreamDoer == nil {
		return &ExecError{Kind: ErrServer, Status: http.StatusBadGateway, Msg: "stream doer not configured"}
	}
	resolver := cfg.resolver()
	internalModel, err := resolver.ResolveModel(req.AuthID, req.PublicModelID)
	if err != nil {
		return &ExecError{Kind: ErrClient, Status: http.StatusBadRequest,
			Msg: fmt.Sprintf("model resolve failed: %s", sanitizeMsg(err.Error()))}
	}
	body := preparePayloadWithConversation(req.Payload, req.ConversationID)
	body, err = setModel(body, internalModel, cfg.efforts(req.AuthID, req.PublicModelID))
	if err != nil {
		return &ExecError{Kind: ErrClient, Status: http.StatusBadRequest, Msg: "invalid payload"}
	}
	neutralized := false
	if cfg.ContentDegrade.Active() {
		body = rewriteSystemNeutral(body)
		neutralized = true
	}
	var emitted bool
	execErr := streamWithBody(ctx, cfg, req, body, &emitted)
	if !emitted && isAfterToolsRefused(execErr) {
		if repaired, ok := repairAfterTools(body); ok {
			body = repaired
			execErr = streamWithBody(ctx, cfg, req, body, &emitted)
		}
	}
	if execErr != nil && !emitted && cfg.ContentDegrade != nil && degradeTriggerKind(execErr.Kind) && !neutralized {
		cfg.ContentDegrade.Trigger()
		emitted = false
		execErr = streamWithBody(ctx, cfg, req, rewriteSystemNeutral(body), &emitted)
	}
	return execErr
}

// streamWithBody 以给定 body 完成一次上游流式请求（状态码/首字节判定 + pump）。
func streamWithBody(ctx context.Context, cfg Config, req ExecuteRequest, body []byte, emitted *bool) *ExecError {
	execErr := streamWithBodyOnce(ctx, cfg, req, body, emitted)
	if execErr == nil || execErr.Status != http.StatusUnauthorized || execErr.Kind != ErrClient || cfg.Refresh == nil {
		return execErr
	}
	_, retryErr := refreshAfterUnauthorized(ctx, cfg, &req, execErr, func() ([]byte, *ExecError) {
		return nil, streamWithBodyOnce(ctx, cfg, req, body, emitted)
	})
	return retryErr
}

func streamWithBodyOnce(ctx context.Context, cfg Config, req ExecuteRequest, body []byte, emitted *bool) *ExecError {
	streamEmit := cfg.StreamEmit
	cfg.StreamEmit = func(streamID string, payload []byte) error {
		if err := streamEmit(streamID, payload); err != nil {
			return err
		}
		*emitted = true
		return nil
	}
	httpReq, reqErr := buildUpstreamRequest(ctx, req, body)
	if reqErr != nil {
		return reqErr
	}
	handle, doErr := cfg.StreamDoer(ctx, httpReq.Method, httpReq.URL.String(), httpReq.Header.Clone(), body)
	if doErr != nil {
		if errors.Is(doErr, context.Canceled) {
			return &ExecError{Kind: ErrClient, Status: 499, Msg: "request canceled"}
		}
		return &ExecError{Kind: ErrTransport, Status: http.StatusBadGateway, Msg: sanitizeMsg(doErr.Error())}
	}
	defer handle.Close()
	if handle.StatusCode >= 400 {
		raw := drainStream(handle)
		kind := Classify(handle.StatusCode, string(raw), handle.Headers)
		if kind == ErrSessionRevoked {
			cfg.Auth401Gate.MarkRevoked(req.Cred.AccessToken)
			return sessionRevokedError()
		}
		return &ExecError{Kind: kind, Status: handle.StatusCode, Msg: sanitizeMsg(truncateBody(raw)),
			RetryAfterSec: retryAfterFor(string(raw), handle.Headers.Get("Retry-After"), time.Now()),
			Restricted:    isAccountRestricted(string(raw))}
	}
	// 首字节判定：'{' = HTTP 200 内嵌 JSON（业务错误体），否则按 SSE 转发。
	br := bufio.NewReaderSize(&streamReader{handle: handle}, 64*1024)
	first, perr := br.ReadByte()
	if perr != nil {
		if errors.Is(perr, io.EOF) {
			return &ExecError{Kind: ErrServer, Status: http.StatusBadGateway, Msg: "upstream stream contained no valid data events"}
		}
		return &ExecError{Kind: ErrTransport, Status: http.StatusBadGateway, Msg: "stream read error"}
	}
	if first == '{' {
		rest, _ := io.ReadAll(io.LimitReader(br, 1<<20))
		raw := append([]byte{first}, rest...)
		if bizErr := checkBusinessError(raw, handle.Headers.Get("Retry-After")); bizErr != nil {
			return bizErr
		}
		// JSON 但非业务错误：br 已耗尽，pumpStream 走 empty-stream 收尾（对齐旧路径）。
		return pumpStreamWithContext(ctx, cfg, req.AuthID, req.StreamID, br, req.PublicModelID, handle.Headers.Get("Retry-After"), false)
	}

	if err := br.UnreadByte(); err != nil {
		return &ExecError{Kind: ErrTransport, Status: http.StatusBadGateway, Msg: "stream read error"}
	}
	return pumpStreamWithContext(ctx, cfg, req.AuthID, req.StreamID, br, req.PublicModelID, handle.Headers.Get("Retry-After"), requestHasTools(body))
}

// CountTokens 估算 token 数（粗略按 4 字节/token）。
func CountTokens(payload []byte) int {
	tokens := len(payload) / 4
	if tokens == 0 && len(payload) > 0 {
		tokens = 1
	}
	return tokens
}

// doUpstream 构造请求并执行，返回 HTTP 响应和可能的错误。
func doUpstream(ctx context.Context, cfg Config, req ExecuteRequest, body []byte) (*http.Response, *ExecError) {
	if cfg.Doer == nil {
		return nil, &ExecError{Kind: ErrServer, Status: http.StatusBadGateway, Msg: "HTTP doer not configured"}
	}
	httpReq, reqErr := buildUpstreamRequest(ctx, req, body)
	if reqErr != nil {
		return nil, reqErr
	}
	resp, err := cfg.Doer(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, &ExecError{Kind: ErrClient, Status: 499, Msg: "request canceled"}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, &ExecError{Kind: ErrTransport, Status: http.StatusGatewayTimeout, Msg: "upstream timed out"}
		}
		return nil, &ExecError{Kind: ErrTransport, Status: http.StatusBadGateway, Msg: sanitizeMsg(err.Error())}
	}
	return resp, nil
}

// injectModel 在 JSON 中把 model 字段替换为公开 ID（响应侧）。
func injectModel(raw []byte, publicModel string) []byte {
	return normalizeChatResponse(raw, publicModel)
}

func isAfterToolsRefused(err *ExecError) bool {
	if err == nil || err.Kind != ErrClient || err.Status == http.StatusUnauthorized {
		return false
	}
	lower := strings.ToLower(err.Msg)
	return hasBusinessCode(err.Msg, "11153") || strings.HasPrefix(lower, "code=11153 ") || strings.Contains(lower, "must end with a user message")
}

// checkBusinessError 检查 HTTP 200 body 是否内嵌业务错误（code 非 0）。
func checkBusinessError(raw []byte, retryAfterHeader string) *ExecError {
	var env struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil
	}
	if env.Code == 0 {
		return nil
	}
	kind := Classify(http.StatusOK, string(raw))
	if kind == ErrNone {
		kind = ErrClient
	}
	return &ExecError{Kind: kind, Status: http.StatusOK,
		Msg:           fmt.Sprintf("code=%d msg=%s", env.Code, truncateBody([]byte(env.Msg))),
		RetryAfterSec: retryAfterFor(string(raw), retryAfterHeader, time.Now()),
		Restricted:    isAccountRestricted(string(raw))}
}

// truncateBody 截断 body 用于错误消息（保留 code/type/message，不含 token）。
func truncateBody(raw []byte) string {
	s := string(raw)
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
