package wbexecutor_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

func TestExecuteStream_BusinessErrorAfterOutputDoesNotRetryOrSucceed(t *testing.T) {
	var opens int
	var emitted [][]byte
	body := `data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n" +
		`data: {"code":11128,"msg":"Illegal API invocation from an unapproved channel"}` + "\n\n" +
		"data: [DONE]\n\n"
	cfg := wbexecutor.Config{
		StreamDoer: func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
			opens++
			return wbexecutor.StreamHandle{
				StatusCode: http.StatusOK,
				Headers:    http.Header{"Retry-After": []string{"45"}},
				Read: func() ([]byte, bool, error) {
					if body == "" {
						return nil, true, nil
					}
					payload := []byte(body)
					body = ""
					return payload, true, nil
				},
				Close: func() {},
			}, nil
		},
		StreamEmit: func(_ string, payload []byte) error {
			emitted = append(emitted, payload)
			return nil
		},
		StreamClose:    func(string, string) {},
		ContentDegrade: wbexecutor.NewContentDegradeGate(),
	}

	err := wbexecutor.ExecuteStream(context.Background(), cfg, wbexecutor.ExecuteRequest{
		AuthID: "auth", PublicModelID: "model", StreamID: "stream", Payload: []byte(`{"messages":[]}`),
	})
	if err == nil || err.Kind != wbexecutor.ErrContentBlocked {
		t.Fatalf("error=%v, want content_blocked", err)
	}
	if !strings.Contains(err.Msg, "code=11128") || err.Status != http.StatusOK || err.RetryAfterSec != 45 {
		t.Fatalf("error=(%s,%d,%d), want original code=11128, status=200, retry_after=45", err.Msg, err.Status, err.RetryAfterSec)
	}
	if opens != 1 {
		t.Fatalf("upstream opens=%d, want 1 after visible output", opens)
	}
	if len(emitted) != 1 || !strings.Contains(string(emitted[0]), `"partial"`) {
		t.Fatalf("emitted=%q, want one preceding output only", emitted)
	}
}

func TestExecuteStream_FirstContentBlockWithoutOutputRetries(t *testing.T) {
	var opens int
	var bodies []string
	var emitted [][]byte
	gate := wbexecutor.NewContentDegradeGate()
	cfg := wbexecutor.Config{
		StreamDoer: func(_ context.Context, _, _ string, _ http.Header, body []byte) (wbexecutor.StreamHandle, error) {
			opens++
			bodies = append(bodies, string(body))
			if opens == 1 {
				return streamHandle(`data: {"code":11128,"msg":"Illegal API invocation from an unapproved channel"}` + "\n\ndata: [DONE]\n\n"), nil
			}
			return streamHandle(`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\ndata: [DONE]\n\n"), nil
		},
		StreamEmit: func(_ string, payload []byte) error {
			emitted = append(emitted, payload)
			return nil
		},
		StreamClose:    func(string, string) {},
		ContentDegrade: gate,
	}

	err := wbexecutor.ExecuteStream(context.Background(), cfg, wbexecutor.ExecuteRequest{
		AuthID: "auth", PublicModelID: "model", StreamID: "stream",
		Payload: []byte(`{"messages":[{"role":"system","content":"client marker"}]}`),
	})
	if err != nil {
		t.Fatalf("content block without output should retry successfully, got %v", err)
	}
	if opens != 2 || len(bodies) != 2 {
		t.Fatalf("upstream opens=%d bodies=%d, want initial plus one retry", opens, len(bodies))
	}
	if !strings.Contains(bodies[0], "client marker") || strings.Contains(bodies[1], "client marker") {
		t.Fatalf("retry bodies must switch to the neutral prompt: %q", bodies)
	}
	if len(emitted) != 1 || !strings.Contains(string(emitted[0]), `"ok"`) {
		t.Fatalf("emitted=%q, want the successful retry output", emitted)
	}
}

func TestExecuteStream_FirstBusinessErrorEmitsNothing(t *testing.T) {
	var emitted int
	body := `data: {"code":12153,"msg":"session dead"}` + "\n\n" + "data: [DONE]\n\n"
	cfg := wbexecutor.Config{
		StreamDoer: func(context.Context, string, string, http.Header, []byte) (wbexecutor.StreamHandle, error) {
			return streamHandle(body), nil
		},
		StreamEmit:  func(string, []byte) error { emitted++; return nil },
		StreamClose: func(string, string) {},
	}

	err := wbexecutor.ExecuteStream(context.Background(), cfg, wbexecutor.ExecuteRequest{
		AuthID: "auth", PublicModelID: "model", StreamID: "stream", Payload: []byte(`{"messages":[]}`),
	})
	if err == nil || err.Kind != wbexecutor.ErrSessionDead || err.Status != http.StatusOK {
		t.Fatalf("error=%v, want session_dead at HTTP 200", err)
	}
	if emitted != 0 {
		t.Fatalf("emitted=%d, want no business-error or success chunk", emitted)
	}
}

func TestAggregate_BusinessErrorBeforeDoneReturnsError(t *testing.T) {
	sse := `data: {"choices":[{"delta":{"content":"partial"}}]}` + "\n\n" +
		`data: {"code":12153,"msg":"session dead"}` + "\n\n" +
		"data: [DONE]\n\n"

	_, err := wbexecutor.Aggregate(strings.NewReader(sse))
	var execErr *wbexecutor.ExecError
	if !errors.As(err, &execErr) {
		t.Fatalf("error=%v, want ExecError", err)
	}
	if execErr.Kind != wbexecutor.ErrSessionDead || execErr.Status != http.StatusOK {
		t.Fatalf("error=%+v, want session_dead HTTP 200", execErr)
	}
}

func TestAggregate_MessageTextAndToolArgumentsMentioningCodeRemainData(t *testing.T) {
	sse := `data: {"choices":[{"delta":{"content":"the code is 12153","tool_calls":[{"index":0,"function":{"name":"lookup","arguments":"{\"code\":12153}"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"

	out, err := wbexecutor.Aggregate(strings.NewReader(sse))
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	result := string(out)
	if !strings.Contains(result, "the code is 12153") || !strings.Contains(result, `\"code\":12153`) {
		t.Fatalf("aggregate=%s, want message and tool argument preserved", result)
	}
}

func streamHandle(body string) wbexecutor.StreamHandle {
	return wbexecutor.StreamHandle{
		StatusCode: http.StatusOK,
		Read: func() ([]byte, bool, error) {
			if body == "" {
				return nil, true, nil
			}
			payload := []byte(body)
			body = ""
			return payload, true, nil
		},
		Close: func() {},
	}
}
