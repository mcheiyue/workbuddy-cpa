package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	extraFieldsAuthID = "auth-u-extra"
	extraFieldsModel  = "workbuddy/extra-model"
)

// rpcChatMessage 请求/响应中的 chat message（只取本测试断言用到的字段）。
type rpcChatMessage struct {
	Role        string          `json:"role"`
	Content     string          `json:"content"`
	ExtraFields json.RawMessage `json:"extra_fields"`
}

// executeExecutorRPC 经真实 handleMethod(executor.execute) 往返，返回聚合 payload。
func executeExecutorRPC(t *testing.T, storageJSON, payload []byte) []byte {
	t.Helper()
	rawReq, err := json.Marshal(executorRequestHelper("workbuddy", extraFieldsAuthID, extraFieldsModel, storageJSON, payload, ""))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := handleMethod(pluginabi.MethodExecutorExecute, rawReq)
	if err != nil {
		t.Fatal(err)
	}
	var env pluginabi.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if !env.OK {
		t.Fatalf("non-stream RPC must succeed, envelope: %s", raw)
	}
	var response pluginapi.ExecutorResponse
	if err := json.Unmarshal(env.Result, &response); err != nil {
		t.Fatal(err)
	}
	return response.Payload
}

// outboundAssistant 取上游实际收到请求体中的唯一 assistant 消息。
func outboundAssistant(t *testing.T, body []byte) rpcChatMessage {
	t.Helper()
	var sent struct {
		Messages []rpcChatMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatalf("invalid outbound body: %v", err)
	}
	var assistants []rpcChatMessage
	for _, m := range sent.Messages {
		if m.Role == "assistant" {
			assistants = append(assistants, m)
		}
	}
	if len(assistants) != 1 {
		t.Fatalf("outbound body carries %d assistant messages, want 1: %s", len(assistants), body)
	}
	return assistants[0]
}

func decodeJSONValue(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("invalid JSON %s: %v", raw, err)
	}
	return v
}

func assertSameJSON(t *testing.T, name string, got json.RawMessage, want string) {
	t.Helper()
	if !reflect.DeepEqual(decodeJSONValue(t, got), decodeJSONValue(t, json.RawMessage(want))) {
		t.Fatalf("%s=%s, want %s", name, got, want)
	}
}

// 非流 RPC 边界的真实两轮流程：首轮上游逐帧下发 extra_fields（text 与
// content_signature 分帧，中间夹 null 帧），聚合响应必须带出合并结果；该 message
// 原样作为 assistant 消息回传第二轮，合并后的 extra_fields 必须到达上游边界。
// 第一轮预置的 assistant 元数据（sig-0）在同一出站体中原样保留，覆盖不减。
func TestExecutorExecuteRPCKeepsExtraFields(t *testing.T) {
	defaultRegistry.Store(extraFieldsAuthID, map[string]string{
		extraFieldsModel: "extra-model",
	})

	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "capture upstream body: "+err.Error(), http.StatusBadGateway)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"extra-1\",\"object\":\"chat.completion.chunk\",\"model\":\"extra-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\",\"extra_fields\":{\"reasoning_detail\":{\"text\":\"think\"},\"_meta\":{\"trace_id\":\"t1\"}}},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"extra-1\",\"object\":\"chat.completion.chunk\",\"model\":\"extra-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" there\",\"extra_fields\":{\"reasoning_detail\":{\"content_signature\":\"sig-1\"}}},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"extra-1\",\"object\":\"chat.completion.chunk\",\"model\":\"extra-model\",\"choices\":[{\"index\":0,\"delta\":{\"extra_fields\":null},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"extra-1\",\"object\":\"chat.completion.chunk\",\"model\":\"extra-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	orig := hostJSONCall
	t.Cleanup(func() { hostJSONCall = orig })
	hostJSONCall = func(method string, payload any) (json.RawMessage, error) {
		return mockHostHTTPDo(method, payload, upstream)
	}
	// sentBody 取第 turn 轮上游实际收到的请求体（写入端已持锁）。
	sentBody := func(turn int) []byte {
		mu.Lock()
		defer mu.Unlock()
		if turn >= len(bodies) {
			t.Fatalf("upstream captured %d request bodies, want turn %d", len(bodies), turn+1)
		}
		return append([]byte(nil), bodies[turn]...)
	}

	storageJSON := []byte(`{"auth":{"accessToken":"test-token","domain":"www.codebuddy.cn","realm":"cn"},"account":{"uid":"u-extra"}}`)
	preSuppliedExtra := `{"reasoning_detail":{"content_signature":"sig-0","text":"old"},"_meta":{"trace_id":"t0"}}`
	firstPayload := []byte(`{"model":"` + extraFieldsModel + `","messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":"prev","extra_fields":` + preSuppliedExtra + `},` +
		`{"role":"user","content":"again"}],"stream":false}`)

	firstCompletion := executeExecutorRPC(t, storageJSON, firstPayload)
	var first struct {
		Model   string `json:"model"`
		Choices []struct {
			Message json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(firstCompletion, &first); err != nil {
		t.Fatalf("invalid first completion JSON: %v", err)
	}
	if first.Model != extraFieldsModel || len(first.Choices) != 1 {
		t.Fatalf("first completion=%s, want public model and 1 choice", firstCompletion)
	}
	var firstMessage rpcChatMessage
	if err := json.Unmarshal(first.Choices[0].Message, &firstMessage); err != nil {
		t.Fatalf("invalid first message: %v", err)
	}
	if firstMessage.Content != "hi there" {
		t.Fatalf("first content=%q, want merged text", firstMessage.Content)
	}
	mergedExtra := `{"reasoning_detail":{"text":"think","content_signature":"sig-1"},"_meta":{"trace_id":"t1"}}`
	assertSameJSON(t, "first response extra_fields", firstMessage.ExtraFields, mergedExtra)

	// 第一轮出站体：预置的 assistant 元数据原样到达上游。
	firstOutbound := outboundAssistant(t, sentBody(0))
	if firstOutbound.Content != "prev" {
		t.Fatalf("first-turn assistant content=%q, want prev", firstOutbound.Content)
	}
	assertSameJSON(t, "pre-supplied assistant extra_fields", firstOutbound.ExtraFields, preSuppliedExtra)

	// 第二轮：首轮返回的 message 原样作为 assistant 消息回传（不是另造等价 fixture）。
	secondPayload, err := json.Marshal(map[string]any{
		"model":  extraFieldsModel,
		"stream": false,
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			json.RawMessage(first.Choices[0].Message),
			map[string]any{"role": "user", "content": "again"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	executeExecutorRPC(t, storageJSON, secondPayload)

	// 第二轮出站体：必须携带首轮那条 message（content 与 extra_fields 都来自首轮响应）。
	secondOutbound := outboundAssistant(t, sentBody(1))
	if secondOutbound.Content != firstMessage.Content {
		t.Fatalf("second-turn assistant content=%q, want first response content %q", secondOutbound.Content, firstMessage.Content)
	}
	if !reflect.DeepEqual(decodeJSONValue(t, secondOutbound.ExtraFields), decodeJSONValue(t, firstMessage.ExtraFields)) {
		t.Fatalf("second-turn extra_fields=%s, want first response extra_fields %s", secondOutbound.ExtraFields, firstMessage.ExtraFields)
	}
}
