package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
	"github.com/mcheiyue/workbuddy-cpa/internal/wbmodels"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func TestExecutorExecuteStreamRPCClosesBusinessErrorAfterPartialOutput(t *testing.T) {
	oldCall, oldRegistry, oldGate, oldContentGate := hostJSONCall, defaultRegistry, sharedDegradeGate, sharedContentDegradeGate
	t.Cleanup(func() {
		hostJSONCall, defaultRegistry, sharedDegradeGate, sharedContentDegradeGate = oldCall, oldRegistry, oldGate, oldContentGate
	})
	defaultRegistry = wbmodels.NewRegistry()
	defaultRegistry.Store("business-error-stream", map[string]string{"workbuddy/business-error-model": "business-error-model"})
	sharedDegradeGate = wbexecutor.NewDegradeGate()
	sharedContentDegradeGate = wbexecutor.NewContentDegradeGate()

	var opens, downstreamCloses, upstreamCloses atomic.Int32
	var body []byte
	var offset int
	var emitted [][]byte
	closed := make(chan json.RawMessage, 1)
	hostJSONCall = func(method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostStreamEmit:
			request := payload.(map[string]any)
			emitted = append(emitted, append([]byte(nil), request["payload"].([]byte)...))
			return json.RawMessage(`{}`), nil
		case pluginabi.MethodHostStreamClose:
			downstreamCloses.Add(1)
			raw, err := json.Marshal(payload)
			if err == nil {
				closed <- raw
			}
			return json.RawMessage(`{}`), err
		case pluginabi.MethodHostHTTPDoStream:
			opens.Add(1)
			body = []byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n" +
				"data: {\"code\":11128,\"msg\":\"Illegal API invocation from an unapproved channel\"}\n\n" + "data: [DONE]\n\n")
			offset = 0
			return json.Marshal(hostHTTPStreamResponse{StatusCode: http.StatusOK, Headers: http.Header{"Retry-After": []string{"45"}}, StreamID: "business-error-upstream"})
		case pluginabi.MethodHostHTTPStreamRead:
			if offset == len(body) {
				return json.Marshal(hostHTTPStreamChunk{Done: true})
			}
			next := bytes.Index(body[offset:], []byte("\n\n"))
			end := len(body)
			if next >= 0 {
				end = offset + next + 2
			}
			chunk := append([]byte(nil), body[offset:end]...)
			offset = end
			return json.Marshal(hostHTTPStreamChunk{Payload: chunk})
		case pluginabi.MethodHostHTTPStreamClose:
			upstreamCloses.Add(1)
			return json.RawMessage(`{}`), nil
		default:
			return nil, fmt.Errorf("unexpected host method: %s", method)
		}
	}

	request := executorStreamRequestHelper("workbuddy", "business-error-stream", "workbuddy/business-error-model",
		[]byte(`{"auth":{"accessToken":"test-token","realm":"cn"},"account":{"uid":"business-error-stream"}}`),
		[]byte(`{"model":"workbuddy/business-error-model","messages":[{"role":"user","content":"hello"}]}`), "business-error-downstream")
	rawRequest, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handleMethod(pluginabi.MethodExecutorExecuteStream, rawRequest); err != nil {
		t.Fatal(err)
	}

	var closePayload json.RawMessage
	select {
	case closePayload = <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("business-error stream did not close")
	}
	var closeRequest struct {
		Error       string           `json:"error"`
		ErrorDetail *pluginabi.Error `json:"error_detail"`
	}
	if err := json.Unmarshal(closePayload, &closeRequest); err != nil {
		t.Fatal(err)
	}
	if closeRequest.ErrorDetail == nil || closeRequest.ErrorDetail.Code != "content_blocked" || closeRequest.ErrorDetail.HTTPStatus != http.StatusOK || closeRequest.ErrorDetail.RetryAfterSeconds != 45 {
		t.Fatalf("error_detail=%+v, want content_blocked HTTP 200 Retry-After 45", closeRequest.ErrorDetail)
	}
	if !strings.Contains(closeRequest.Error, "code=11128") {
		t.Fatalf("error=%q, want original business code 11128", closeRequest.Error)
	}
	if opens.Load() != 1 || downstreamCloses.Load() != 1 || upstreamCloses.Load() != 1 {
		t.Fatalf("opens/downstream closes/upstream closes=(%d,%d,%d), want (1,1,1)", opens.Load(), downstreamCloses.Load(), upstreamCloses.Load())
	}
	if len(emitted) != 1 || !bytes.Contains(emitted[0], []byte(`"partial"`)) {
		t.Fatalf("emitted=%q, want only preceding partial output", emitted)
	}
}
