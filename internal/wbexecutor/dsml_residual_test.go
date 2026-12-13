package wbexecutor_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

const residualTag = "</｜DSML｜invoke>"

func TestDSMLResidualWithDeclaredTools(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		t.Run(map[bool]string{false: "aggregate", true: "stream"}[streamed], func(t *testing.T) {
			request := requestWithTools(true)
			splitAt := strings.Index(residualTag, "DSML")
			wire := residualSSE([]string{residualTag[:splitAt], residualTag[splitAt:]})
			var result []byte
			var execErr *wbexecutor.ExecError
			if streamed {
				var closed string
				cfg := wbexecutor.Config{
					StreamDoer:  fragmentingStreamDoer(wire, 5),
					StreamEmit:  func(string, []byte) error { return nil },
					StreamClose: func(_ string, message string) { closed = message },
				}
				execErr = wbexecutor.ExecuteStream(context.Background(), cfg, request)
				if closed != "" {
					t.Fatalf("stream closed as success before caller handled error: %q", closed)
				}
			} else {
				cfg := wbexecutor.Config{Doer: responseDoer(t, wire)}
				result, execErr = wbexecutor.Execute(context.Background(), cfg, request)
			}
			if execErr == nil || execErr.Kind != wbexecutor.ErrStreamTruncated || len(result) != 0 {
				t.Fatalf("result=%s error=%v, want stream-truncated", result, execErr)
			}
		})
	}
}

func TestDSMLResidualPreservesNormalContentAndToolCalls(t *testing.T) {
	tests := []struct {
		name    string
		tools   bool
		chunks  []string
		content string
		tool    string
	}{
		{"no tools", false, []string{residualTag}, residualTag, ""},
		{"quoted text", true, []string{"quoted: " + residualTag}, "quoted: " + residualTag, ""},
		{"code example", true, []string{"```\n" + residualTag + "\n```"}, "```\n" + residualTag + "\n```", ""},
		{"answer then residual", true, []string{"answer\n", residualTag}, "answer\n", ""},
		{"native tool call", true, []string{`{"tool_calls":[{"index":0,"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`}, "", "lookup"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wire := responseSSE(tt.chunks)
			cfg := wbexecutor.Config{Doer: responseDoer(t, wire)}
			result, execErr := wbexecutor.Execute(context.Background(), cfg, requestWithTools(tt.tools))
			if execErr != nil {
				t.Fatalf("execute: %v", execErr)
			}
			var completion struct {
				Choices []struct {
					Message struct {
						Content   string `json:"content"`
						ToolCalls []struct {
							Function struct {
								Name string `json:"name"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"message"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(result, &completion); err != nil || len(completion.Choices) != 1 {
				t.Fatalf("completion=%s err=%v", result, err)
			}
			got := completion.Choices[0].Message
			if got.Content != tt.content {
				t.Fatalf("content=%q want %q", got.Content, tt.content)
			}
			if tt.tool == "" && len(got.ToolCalls) != 0 || tt.tool != "" && (len(got.ToolCalls) != 1 || got.ToolCalls[0].Function.Name != tt.tool) {
				t.Fatalf("tool_calls=%+v want %q", got.ToolCalls, tt.tool)
			}
		})
	}
}

func TestDSMLResidualPreservesExplicitTerminals(t *testing.T) {
	for _, reason := range []string{"length", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			content, _ := json.Marshal(residualTag)
			wire := "data: {\"choices\":[{\"delta\":{\"content\":" + string(content) + "},\"finish_reason\":\"" + reason + "\"}]}\n\ndata: [DONE]\n\n"
			request := requestWithTools(true)
			result, execErr := wbexecutor.Execute(context.Background(), wbexecutor.Config{Doer: responseDoer(t, wire)}, request)
			if execErr != nil {
				t.Fatalf("aggregate execute: %v", execErr)
			}
			var completion struct {
				Choices []struct {
					FinishReason string `json:"finish_reason"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(result, &completion); err != nil || len(completion.Choices) != 1 || completion.Choices[0].FinishReason != reason {
				t.Fatalf("aggregate=%s err=%v", result, err)
			}

			var emitted strings.Builder
			var closeMessage string
			cfg := wbexecutor.Config{
				StreamDoer:  fragmentingStreamDoer(wire, 5),
				StreamEmit:  func(_ string, payload []byte) error { emitted.Write(payload); return nil },
				StreamClose: func(_ string, message string) { closeMessage = message },
			}
			if execErr := wbexecutor.ExecuteStream(context.Background(), cfg, request); execErr != nil {
				t.Fatalf("stream execute: %v", execErr)
			}
			if closeMessage != "" || !strings.Contains(emitted.String(), `"finish_reason":"`+reason+`"`) {
				t.Fatalf("stream close=%q emitted=%s", closeMessage, emitted.String())
			}
		})
	}
}

func requestWithTools(enabled bool) wbexecutor.ExecuteRequest {
	tools := ""
	if enabled {
		tools = `,"tools":[{"type":"function","function":{"name":"lookup"}}]`
	}
	return wbexecutor.ExecuteRequest{
		AuthID: "test-auth", PublicModelID: "test-model", StreamID: "stream-1", ChatBaseURL: "http://unused",
		Payload: []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]` + tools + `}`),
		Cred:    wbexecutor.Credential{AccessToken: "synthetic-token", UID: "user", Realm: "cn"},
	}
}

func residualSSE(parts []string) string {
	if len(parts) != 2 {
		return responseSSE(parts)
	}
	return responseSSE([]string{
		`{"content":"` + parts[0] + `"}`,
		`{"content":"` + parts[1] + `","finish_reason":"stop"}`,
	})
}

func responseSSE(deltas []string) string {
	var b strings.Builder
	for _, delta := range deltas {
		if strings.HasPrefix(delta, "{") {
			b.WriteString("data: {\"choices\":[{\"delta\":")
			b.WriteString(delta)
			b.WriteString(",\"finish_reason\":\"tool_calls\"}] }\n\n")
			continue
		}
		encoded, _ := json.Marshal(delta)
		b.WriteString("data: {\"choices\":[{\"delta\":{\"content\":")
		b.Write(encoded)
		b.WriteString("},\"finish_reason\":null}]}\n\n")
	}
	if len(deltas) > 0 && !strings.HasPrefix(deltas[len(deltas)-1], "{") {
		b.WriteString("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

func responseDoer(t *testing.T, wire string) func(*http.Request) (*http.Response, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, wire)
	}))
	t.Cleanup(server.Close)
	return func(req *http.Request) (*http.Response, error) {
		req.URL.Scheme = "http"
		req.URL.Host = server.Listener.Addr().String()
		return server.Client().Do(req)
	}
}

func fragmentingStreamDoer(wire string, chunkSize int) wbexecutor.StreamDoer {
	data := []byte(wire)
	return func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
		return wbexecutor.StreamHandle{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"Content-Type": {"text/event-stream"}},
			Read: func() ([]byte, bool, error) {
				if len(data) == 0 {
					return nil, true, nil
				}
				n := chunkSize
				if n > len(data) {
					n = len(data)
				}
				part := append([]byte(nil), data[:n]...)
				data = data[n:]
				return part, len(data) == 0, nil
			},
			Close: func() {},
		}, nil
	}
}
