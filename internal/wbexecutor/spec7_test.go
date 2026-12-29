package wbexecutor_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

func TestExecute11153RepairsToolThenUserOnce(t *testing.T) {
	var calls int
	var bodies []map[string]any
	cfg := wbexecutor.Config{Doer: newDoer(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		var obj map[string]any
		if err := json.Unmarshal(body, &obj); err != nil {
			t.Fatalf("request JSON: %v", err)
		}
		bodies = append(bodies, obj)
		if calls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":11153,"msg":"messages must end with a user message"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"ok","choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	})}
	req := dummyReq("m")
	req.Payload = []byte(`{"model":"m","messages":[{"role":"user","content":"q"},{"role":"assistant","content":"","tool_calls":[{"id":"c1"}]},{"role":"tool","tool_call_id":"c1","content":"r"},{"role":"user","content":"continue"}]}`)
	if _, err := wbexecutor.Execute(context.Background(), cfg, req); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("upstream calls=%d, want one repair retry", calls)
	}
	msgs, _ := bodies[1]["messages"].([]any)
	found := false
	for i := 1; i < len(msgs); i++ {
		previous := msgs[i-1].(map[string]any)
		current := msgs[i].(map[string]any)
		if previous["role"] == "tool" && current["role"] == "assistant" && current["content"] == "" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("repaired messages=%v", msgs)
	}
}

func TestExecute11153DoesNotRetrySecurityOrWrongShape(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		input string
	}{
		{name: "security", body: `{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`, input: `{"model":"m","messages":[{"role":"tool","content":"r"},{"role":"user","content":"continue"}]}`},
		{name: "wrong-shape", body: `{"code":11153,"msg":"messages must end with a user message"}`, input: `{"model":"m","messages":[{"role":"assistant","content":"prefill"},{"role":"user","content":"continue"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			cfg := wbexecutor.Config{Doer: newDoer(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, tc.body)
			})}
			req := dummyReq("m")
			req.Payload = []byte(tc.input)
			if _, err := wbexecutor.Execute(context.Background(), cfg, req); err == nil {
				t.Fatal("expected upstream error")
			}
			if calls != 1 {
				t.Fatalf("upstream calls=%d, want no repair retry", calls)
			}
		})
	}
}

func TestExecuteStream11153RepairsOnlyBeforeOutput(t *testing.T) {
	for _, tc := range []struct {
		name      string
		emitFirst bool
		wantCalls int
	}{
		{name: "no output retries once", wantCalls: 2},
		{name: "visible output does not retry", emitFirst: true, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var emitted [][]byte
			cfg := wbexecutor.Config{
				StreamDoer: func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
					calls++
					body := ""
					if tc.emitFirst {
						body = `data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n"
					}
					body += `data: {"code":11153,"msg":"messages must end with a user message"}` + "\n\ndata: [DONE]\n\n"
					return streamDoerOf(http.StatusOK, body)(context.Background(), "POST", "", nil, nil)
				},
				StreamEmit:  func(_ string, payload []byte) error { emitted = append(emitted, payload); return nil },
				StreamClose: func(string, string) {},
			}
			req := dummyReq("m")
			req.Payload = []byte(`{"messages":[{"role":"tool","content":"result"},{"role":"user","content":"continue"}]}`)
			err := wbexecutor.ExecuteStream(context.Background(), cfg, req)
			if err == nil || err.Kind != wbexecutor.ErrClient {
				t.Fatalf("error=%v, want original client error", err)
			}
			if calls != tc.wantCalls {
				t.Fatalf("upstream calls=%d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestNormalizeChatResponseMessageContentShape(t *testing.T) {
	cfg := wbexecutor.Config{Doer: rawDoer(`{"id":"c1","choices":[
		{"message":{"role":"assistant"}},
		{"message":{"role":"assistant","content":null}},
		{"message":{"role":"assistant","content":[]}},
		{"message":{"role":"assistant","content":"keep","tool_calls":[{"id":"c1"}]}}
	]}`)}
	out, err := wbexecutor.Execute(context.Background(), cfg, dummyReq("m"))
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatal(err)
	}
	choices := obj["choices"].([]any)
	for i := 0; i < 3; i++ {
		msg := choices[i].(map[string]any)["message"].(map[string]any)
		if got, ok := msg["content"].(string); !ok || got != "" {
			t.Fatalf("choice %d content=%v, want empty string", i, msg["content"])
		}
	}
	msg := choices[3].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "keep" || msg["tool_calls"] == nil {
		t.Fatalf("meaningful response changed: %v", msg)
	}
}

func TestPumpStreamTruncationEmitsOnlySanitizedErrorFrame(t *testing.T) {
	var emitted [][]byte
	cfg := wbexecutor.Config{
		StreamDoer: func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
			return streamDoerOf(http.StatusOK, `data: {"choices":[{"delta":{"content":"partial"}}]}`+"\n\n")(context.Background(), "POST", "", nil, nil)
		},
		StreamEmit:  func(_ string, payload []byte) error { emitted = append(emitted, payload); return nil },
		StreamClose: func(string, string) {},
	}
	err := wbexecutor.ExecuteStream(context.Background(), cfg, dummyReq("m"))
	if err == nil || err.Kind != wbexecutor.ErrStreamTruncated {
		t.Fatalf("error=%v, want stream truncated", err)
	}
	joined := string(bytesJoin(emitted))
	if !strings.Contains(joined, `"code":"upstream_stream_interrupted"`) {
		t.Fatalf("missing interruption error frame: %s", joined)
	}
	if strings.Contains(joined, "[DONE]") || strings.Contains(joined, `"finish_reason"`) {
		t.Fatalf("truncation fabricated terminal data: %s", joined)
	}
}

func TestPumpStreamExistingBusinessErrorIsNotDuplicated(t *testing.T) {
	var emitted [][]byte
	cfg := wbexecutor.Config{
		StreamDoer: func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
			body := `data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n" +
				`data: {"code":11128,"msg":"Illegal API invocation from an unapproved channel"}` + "\n\n" +
				"data: [DONE]\n\n"
			return streamDoerOf(http.StatusOK, body)(context.Background(), "POST", "", nil, nil)
		},
		StreamEmit:  func(_ string, payload []byte) error { emitted = append(emitted, payload); return nil },
		StreamClose: func(string, string) {},
	}
	err := wbexecutor.ExecuteStream(context.Background(), cfg, dummyReq("m"))
	if err == nil || err.Kind != wbexecutor.ErrContentBlocked {
		t.Fatalf("error=%v, want business error", err)
	}
	if len(emitted) != 1 || strings.Contains(string(emitted[0]), `"error"`) {
		t.Fatalf("business error duplicated as SSE error: %s", bytesJoin(emitted))
	}
}

func TestPumpStreamExistingErrorFrameIsNotDuplicated(t *testing.T) {
	var emitted [][]byte
	cfg := wbexecutor.Config{
		StreamDoer: func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
			body := `data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n" +
				`data: {"error":{"message":"upstream rejected","code":"upstream_error"}}` + "\n\n"
			return streamDoerOf(http.StatusOK, body)(context.Background(), "POST", "", nil, nil)
		},
		StreamEmit:  func(_ string, payload []byte) error { emitted = append(emitted, payload); return nil },
		StreamClose: func(string, string) {},
	}
	_ = wbexecutor.ExecuteStream(context.Background(), cfg, dummyReq("m"))
	if len(emitted) != 2 || !strings.Contains(string(emitted[1]), `"upstream_error"`) {
		t.Fatalf("expected existing error frame only after partial output: %s", bytesJoin(emitted))
	}
}

func TestPumpStreamClientCancelDoesNotEmitErrorFrame(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var emitted [][]byte
	cfg := wbexecutor.Config{
		StreamDoer: func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
			first := true
			return wbexecutor.StreamHandle{StatusCode: http.StatusOK, Read: func() ([]byte, bool, error) {
				if first {
					first = false
					return []byte(`data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n"), false, nil
				}
				cancel()
				return nil, false, context.Canceled
			}, Close: func() {}}, nil
		},
		StreamEmit:  func(_ string, payload []byte) error { emitted = append(emitted, payload); return nil },
		StreamClose: func(string, string) {},
	}
	err := wbexecutor.ExecuteStream(ctx, cfg, dummyReq("m"))
	if err == nil || err.Status != 499 {
		t.Fatalf("error=%v, want client cancellation", err)
	}
	if strings.Contains(string(bytesJoin(emitted)), `"error"`) {
		t.Fatalf("client cancellation emitted error frame: %s", bytesJoin(emitted))
	}
}

func bytesJoin(parts [][]byte) []byte {
	var out []byte
	for _, part := range parts {
		out = append(out, part...)
	}
	return out
}
