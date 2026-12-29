package wbexecutor

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const streamInterruptedPayload = `{"error":{"message":"Upstream SSE stream failed: connection closed before completion","type":"upstream_error","code":"upstream_stream_interrupted"}}`

// pumpStream 从上游 SSE 流逐帧读取，提取裸 JSON chunk，发给宿主。
// RPC 出口按客户端协议决定是否补 data: 前缀。
//
// E2 A3b：tool_calls 帧经 toolCallHold 缓存到 finish/[DONE] 决策点——
// finish_reason=length 时剔除半截 arguments（ref truncation 语义），
// 其余场景按 index 聚合后完整放行；EOF 无 [DONE] 随既有错误关闭丢弃缓存。
// 无 tool_calls 的常见流走 bytes.Contains 快路径，行为与旧版逐帧直通一致。
func pumpStream(cfg Config, authID string, streamID string, r io.Reader, publicModel string, retryAfterHeader string) *ExecError {
	return pumpStreamWithContext(context.Background(), cfg, authID, streamID, r, publicModel, retryAfterHeader, false)
}

func pumpStreamWithTools(cfg Config, authID string, streamID string, r io.Reader, publicModel string, retryAfterHeader string, toolsEnabled bool) *ExecError {
	return pumpStreamWithContext(context.Background(), cfg, authID, streamID, r, publicModel, retryAfterHeader, toolsEnabled)
}

func pumpStreamWithContext(ctx context.Context, cfg Config, authID string, streamID string, r io.Reader, publicModel string, retryAfterHeader string, toolsEnabled bool) *ExecError {
	br := bufio.NewReaderSize(r, 64*1024)
	emitted := false
	streamEmit := cfg.StreamEmit
	cfg.StreamEmit = func(id string, payload []byte) error {
		err := streamEmit(id, payload)
		if err == nil {
			emitted = true
		}
		return err
	}
	sawDone := false
	sawData := false
	sawErrorFrame := false
	hold := &toolCallHold{}
	var filter *dsmlResidualFilter
	if toolsEnabled {
		filter = &dsmlResidualFilter{}
	}
	var terminalChunk []byte
	var finishReason string
	for {
		line, err := br.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed != "" {
			payload, done, ok := ParseSSELine(trimmed)
			if done {
				sawDone = true
				if filter != nil {
					if tail := filter.push("", true); tail != "" {
						content := contentChunk(publicModel, tail)
						filter.hasAnswer = filter.hasAnswer || strings.TrimSpace(tail) != ""
						if execErr := hold.feed(cfg, streamID, publicModel, content); execErr != nil {
							return execErr
						}
					}
					if filter.removed && !filter.hasAnswer && !isExplicitIncompleteTerminal(finishReason) {
						hold.reset()
						return &ExecError{Kind: ErrStreamTruncated, Status: http.StatusBadGateway, Msg: errDSMLOnlyResponse.Error()}
					}
					if terminalChunk != nil {
						if execErr := hold.feed(cfg, streamID, publicModel, terminalChunk); execErr != nil {
							return execErr
						}
					}
				}
				if execErr := hold.flush(cfg, streamID, publicModel, false, nil); execErr != nil {
					return execErr
				}
				break
			}
			if ok {
				var frame map[string]json.RawMessage
				if json.Unmarshal([]byte(payload), &frame) == nil && frame["error"] != nil {
					sawErrorFrame = true
				}
				if execErr := checkBusinessError([]byte(payload), retryAfterHeader); execErr != nil {
					return execErr
				}
				sawData = true
				// C4：末帧 usage.credit 消耗观测（credit 缺失由提取器忽略）。
				if cfg.OnUsage != nil && strings.Contains(payload, `"usage"`) {
					noteUsageJSON(cfg, authID, publicModel, []byte(payload))
				}
				// 规范化 chunk 全字段平台格式 + 注入公开 model ID。
				chunk := normalizeChunk([]byte(payload), publicModel, filter)
				if filter != nil && filter.finish != "" {
					terminalChunk, finishReason, filter.finish = chunk, filter.finish, ""
					continue
				}
				if chunk == nil {
					continue
				}
				if execErr := hold.feed(cfg, streamID, publicModel, chunk); execErr != nil {
					return execErr
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			if ctx.Err() != nil {
				hold.reset()
				return &ExecError{Kind: ErrClient, Status: 499, Msg: "request canceled"}
			}
			if emitted && !sawErrorFrame {
				if frameErr := emitInterrupted(ctx, cfg, streamID); frameErr != nil {
					return frameErr
				}
			}
			return &ExecError{Kind: ErrStreamTruncated, Status: http.StatusBadGateway, Msg: "stream read error"}
		}
	}
	// EOF 断流：缓存的 tool_calls（可能截断）不外发，随下方错误关闭一并作废。
	hold.reset()
	if ctx.Err() != nil {
		return &ExecError{Kind: ErrClient, Status: 499, Msg: "request canceled"}
	}
	if !sawData && !sawDone {
		return &ExecError{Kind: ErrServer, Status: http.StatusBadGateway, Msg: "upstream stream contained no valid data events"}
	}
	if !sawDone {
		if emitted && !sawErrorFrame {
			if frameErr := emitInterrupted(ctx, cfg, streamID); frameErr != nil {
				return frameErr
			}
		}
		return &ExecError{Kind: ErrStreamTruncated, Status: http.StatusBadGateway, Msg: "stream ended without terminal event"}
	}
	cfg.StreamClose(streamID, "")
	return nil
}

func emitInterrupted(ctx context.Context, cfg Config, streamID string) *ExecError {
	if err := cfg.StreamEmit(streamID, []byte(streamInterruptedPayload)); err != nil {
		if ctx.Err() != nil {
			return &ExecError{Kind: ErrClient, Status: 499, Msg: "request canceled"}
		}
		return &ExecError{Kind: ErrClient, Status: 0, Msg: "stream emit failed"}
	}
	return nil
}

// toolCallHold 缓存 tool_calls 帧并按 index 聚合参数，供 finish/[DONE] 决策点一次性放行。
// 只在帧真实携带 tool_calls 时激活；激活前所有帧字节级直通。
type toolCallHold struct {
	active bool
	calls  map[int]*aggregateToolCall
	order  []int
}
