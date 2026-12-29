package wbexecutor

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const clientCLIVersion = "2.185.0"

// PreparePayload 对下游 chat completion JSON 做上游适配改写：
//  1. 强制 stream:true（上游拒绝非流式）
//  2. max_completion_tokens → max_tokens 翻译（上游只认 max_tokens）
//  3. stream_options: {include_usage: true} 注入（末帧返回 usage）
//  4. tool_choice 归一化（上游该字段是 string，对象形式 400）
//  5. developer 角色 → system（上游 role 白名单不含 developer）
//
// ref: workbuddy2api/internal/upstream/payload.go
func PreparePayload(src []byte) []byte {
	return preparePayloadWithConversation(src, "")
}

func preparePayloadWithConversation(src []byte, conversationID string) []byte {
	if len(src) == 0 {
		return src
	}
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return src
	}
	obj["stream"] = true
	normalizeToolSchemaPatterns(obj)
	translateMaxCompletionTokens(obj)
	// Orchids 92cc1391：上游 working shape 缺省 max_tokens=8192；显式值保留。
	if _, has := obj["max_tokens"]; !has {
		obj["max_tokens"] = 8192
	}
	// Orchids d3b099ef：缓存选择与并行调度留给上游，顶层键省略。
	delete(obj, "prompt_cache_key")
	delete(obj, "parallel_tool_calls")
	if _, has := obj["stream_options"]; !has {
		obj["stream_options"] = map[string]any{"include_usage": true}
	}
	normalizeToolChoice(obj)
	normalizeRoles(obj)
	normalizeMessageContent(obj)
	// E2 A3a：tool 结果紧跟 tool_calls + 孤儿清理（ref tool_pairing.go，11148 破序防）
	if msgs, ok := obj["messages"].([]any); ok {
		if repacked, changed := repackToolResultBlocks(msgs); changed {
			msgs = repacked
			obj["messages"] = msgs
		}
		if cleaned, changed := cleanupOrphanToolCalls(msgs); changed {
			obj["messages"] = cleaned
		}
	}
	sanitizeBillingHeaders(obj)
	// 必须在 normalizeRoles（developer→system）与 A3a 重排之后跑：
	// 上游 11128 实测拒首条非 system；把首个 system 挪到首位或注入缺省。
	ensureLeadingSystem(obj)
	injectClientExtras(obj, conversationID)
	out, err := json.Marshal(obj)
	if err != nil {
		return src
	}
	return out
}

func injectClientExtras(obj map[string]any, conversationID string) {
	if _, has := obj["cache_retention"]; !has {
		obj["cache_retention"] = "long"
	}
	if _, has := obj["reasoning_summary"]; !has && reasoningRequested(obj) {
		obj["reasoning_summary"] = "auto"
	}
	if _, has := obj["extra_vars"]; !has {
		obj["extra_vars"] = buildClientExtraVars(obj, conversationID)
	}
}

func reasoningRequested(obj map[string]any) bool {
	for _, key := range []string{"reasoning_effort", "reasoningEffort"} {
		if _, ok := obj[key].(string); ok {
			return true
		}
	}
	if reasoning, ok := obj["reasoning"].(map[string]any); ok {
		if _, ok := reasoning["effort"].(string); ok {
			return true
		}
	}
	if thinking, ok := obj["thinking"].(map[string]any); ok {
		if typ, _ := thinking["type"].(string); strings.EqualFold(strings.TrimSpace(typ), "enabled") {
			return true
		}
	}
	return false
}

func buildClientExtraVars(obj map[string]any, conversationID string) map[string]any {
	raw, err := json.Marshal(map[string]any{
		"schemaVersion":   1,
		"harnessVersion":  clientCLIVersion,
		"stepIndex":       0,
		"contextWindowId": contextWindowID(obj, conversationID),
		"agent":           map[string]any{"depth": 0},
	})
	if err != nil {
		return nil
	}
	return map[string]any{
		"harnessMetadata": string(raw),
		"initiator":       trailingInitiator(obj),
		"interactionType": "prompt",
	}
}

func trailingInitiator(obj map[string]any) string {
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return "user"
	}
	last, ok := msgs[len(msgs)-1].(map[string]any)
	if !ok {
		return "user"
	}
	if role, _ := last["role"].(string); strings.EqualFold(strings.TrimSpace(role), "user") {
		return "user"
	}
	return "agent"
}

func contextWindowID(obj map[string]any, conversationID string) string {
	seed := conversationID
	if seed == "" {
		for _, key := range []string{"conversation_id", "conversationId", "session_id", "sessionId"} {
			if value, ok := obj[key].(string); ok && value != "" {
				seed = value
				break
			}
		}
	}
	if seed == "" {
		seed = "no-conversation"
	}
	sum := sha256.Sum256([]byte("wb2a:ctxwin:" + seed))
	b := sum[:16]
	return fmt.Sprintf("%s-%s-%s-%s-%s", hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]),
		hex.EncodeToString([]byte{(b[6] & 0x0f) | 0x70, b[7]}),
		hex.EncodeToString([]byte{(b[8] & 0x3f) | 0x80, b[9]}), hex.EncodeToString(b[10:16]))
}
