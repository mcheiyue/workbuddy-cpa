package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type w2HostStreamFixture struct {
	body          []byte
	headers       http.Header
	offset        int
	opens         atomic.Int32
	closes        atomic.Int32
	reads         atomic.Int32
	readAfterDone atomic.Bool
}

func (f *w2HostStreamFixture) call(method string, _ any) (json.RawMessage, error) {
	switch method {
	case pluginabi.MethodHostHTTPDo:
		return nil, errors.New("non-stream host HTTP bridge must not be used")
	case pluginabi.MethodHostHTTPDoStream:
		f.opens.Add(1)
		return json.Marshal(hostHTTPStreamResponse{
			StatusCode: http.StatusOK,
			Headers:    f.headers,
			StreamID:   "w2-upstream",
		})
	case pluginabi.MethodHostHTTPStreamRead:
		f.reads.Add(1)
		if f.offset == 0 {
			f.offset = len(f.body)
			return json.Marshal(hostHTTPStreamChunk{Payload: f.body})
		}
		f.readAfterDone.Store(true)
		return nil, errors.New("upstream read after DONE")
	case pluginabi.MethodHostHTTPStreamClose:
		f.closes.Add(1)
		return json.RawMessage(`{}`), nil
	default:
		return nil, errors.New("unexpected host callback: " + method)
	}
}

func w2SSEFrame(payload any) []byte {
	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return []byte("data: " + string(body) + "\n\n")
}

func w2ExecutorRequest(authID, model string) []byte {
	request, err := json.Marshal(executorRequestHelper(
		"workbuddy", authID, model,
		[]byte(`{"auth":{"accessToken":"test-token","realm":"cn"},"account":{"uid":"`+authID+`"}}`),
		[]byte(`{"model":"`+model+`","messages":[{"role":"user","content":"hello"}],"stream":false}`), ""))
	if err != nil {
		panic(err)
	}
	return request
}

func TestExecutorExecuteRPCAggregatesLargeSSEThroughHostStreamBridge(t *testing.T) {
	const authID = "auth-w2-large"
	const model = "workbuddy/w2-large-model"
	defaultRegistry.Store(authID, map[string]string{model: "w2-large-model"})

	largeContent := strings.Repeat("content-", (1<<20/len("content-"))+1024)
	largeArguments := strings.Repeat("arg-", (1<<20/len("arg-"))+1024)
	body := bytes.Join([][]byte{
		[]byte("\n: keep-alive\n\n"),
		w2SSEFrame(map[string]any{
			"id": "w2-large-1", "object": "chat.completion.chunk", "model": "w2-large-model",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
				"role": "assistant", "reasoning_content": "reasoning-1",
				"extra_fields": map[string]any{"reasoning_detail": map[string]any{"phase": "analysis"}},
			}}},
		}),
		w2SSEFrame(map[string]any{
			"id": "w2-large-1", "model": "w2-large-model",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
				"content": largeContent,
				"tool_calls": []any{map[string]any{"index": 0, "id": "call-1", "type": "function", "function": map[string]any{
					"name": "lookup", "arguments": largeArguments[:len(largeArguments)/2],
				}}},
			}}},
		}),
		w2SSEFrame(map[string]any{
			"id": "w2-large-1", "model": "w2-large-model",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
				"reasoning_content": "reasoning-2",
				"extra_fields":      map[string]any{"_meta": map[string]any{"source": "w2"}},
				"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{
					"arguments": largeArguments[len(largeArguments)/2:],
				}}},
			}, "finish_reason": "tool_calls"}},
		}),
		w2SSEFrame(map[string]any{
			"id": "w2-large-1", "model": "w2-large-model",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 34, "total_tokens": 46, "credit": 2.5},
		}),
		[]byte("data: [DONE]\n\n"),
	}, nil)

	fixture := &w2HostStreamFixture{body: body, headers: http.Header{"Retry-After": {"45"}}}
	oldCall := hostJSONCall
	t.Cleanup(func() { hostJSONCall = oldCall })
	hostJSONCall = fixture.call

	raw, err := handleMethod(pluginabi.MethodExecutorExecute, w2ExecutorRequest(authID, model))
	if err != nil {
		t.Fatal(err)
	}
	var envelope pluginabi.Envelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if !envelope.OK {
		t.Fatalf("large SSE RPC failed: %s", raw)
	}
	var response pluginapi.ExecutorResponse
	if err := json.Unmarshal(envelope.Result, &response); err != nil {
		t.Fatal(err)
	}
	var completion struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
				ExtraFields map[string]any `json:"extra_fields"`
			} `json:"message"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(response.Payload, &completion); err != nil {
		t.Fatal(err)
	}
	if completion.Model != model || len(completion.Choices) != 1 {
		t.Fatalf("model/choices=(%q,%d), want (%q,1)", completion.Model, len(completion.Choices), model)
	}
	message := completion.Choices[0].Message
	if message.Content != largeContent || message.ReasoningContent != "reasoning-1reasoning-2" {
		t.Fatalf("content/reasoning lengths=(%d,%q), want (%d,%q)", len(message.Content), message.ReasoningContent, len(largeContent), "reasoning-1reasoning-2")
	}
	if len(message.ToolCalls) != 1 || message.ToolCalls[0].Function.Arguments != largeArguments {
		t.Fatalf("tool arguments length=%d, want %d", len(message.ToolCalls[0].Function.Arguments), len(largeArguments))
	}
	if completion.Usage["credit"] != 2.5 || completion.Usage["total_tokens"] != float64(46) {
		t.Fatalf("usage=%v, want credit 2.5 and total_tokens 46", completion.Usage)
	}
	if message.ExtraFields["reasoning_detail"].(map[string]any)["phase"] != "analysis" || message.ExtraFields["_meta"].(map[string]any)["source"] != "w2" {
		t.Fatalf("extra_fields=%v, want merged reasoning_detail and _meta", message.ExtraFields)
	}
	if fixture.opens.Load() != 1 || fixture.closes.Load() != 1 || fixture.reads.Load() != 1 || fixture.readAfterDone.Load() {
		t.Fatalf("host stream lifecycle opens/closes/reads/read_after_done=(%d,%d,%d,%t)", fixture.opens.Load(), fixture.closes.Load(), fixture.reads.Load(), fixture.readAfterDone.Load())
	}
}

func TestExecutorExecuteRPCReturnsBusinessErrorAtSerializedBoundary(t *testing.T) {
	const authID = "auth-w2-business"
	const model = "workbuddy/w2-business-model"
	defaultRegistry.Store(authID, map[string]string{model: "w2-business-model"})

	fixture := &w2HostStreamFixture{
		body:    []byte("data: {\"code\":14003,\"msg\":\"model busy\"}\n\ndata: [DONE]\n\n"),
		headers: http.Header{"Retry-After": {"45"}},
	}
	oldCall := hostJSONCall
	t.Cleanup(func() { hostJSONCall = oldCall })
	hostJSONCall = fixture.call

	raw, err := handleMethod(pluginabi.MethodExecutorExecute, w2ExecutorRequest(authID, model))
	if err != nil {
		t.Fatal(err)
	}
	var envelope pluginabi.Envelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.OK || envelope.Error == nil {
		t.Fatalf("business error envelope=%s, want failure", raw)
	}
	if envelope.Error.Code != "model_rate_limit" || envelope.Error.HTTPStatus != http.StatusOK || envelope.Error.RetryAfterSeconds != 45 {
		t.Fatalf("error=%+v, want model_rate_limit HTTP 200 Retry-After 45", envelope.Error)
	}
	if fixture.opens.Load() != 1 || fixture.closes.Load() != 1 {
		t.Fatalf("host stream lifecycle opens/closes=(%d,%d), want (1,1)", fixture.opens.Load(), fixture.closes.Load())
	}
}
