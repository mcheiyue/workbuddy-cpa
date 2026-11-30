package wbexecutor_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

// 非流聚合必须保留 delta.extra_fields，并按 WorkBuddy 客户端语义合并：
// 记录属性一层合并，其余后者覆盖前者；null / 非对象 / 空对象 incoming 不清空已有数据，
// 而属性级 null 属于"后者覆盖"，写入 null。
func TestAggregate_MergesExtraFields(t *testing.T) {
	frame := func(delta string) string {
		return "data: {\"choices\":[{\"index\":0,\"delta\":" + delta + "}]}\n\n"
	}
	// 上游终帧形状：finish_reason 在 choice 上，delta 为空。
	const terminalFrame = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	tests := []struct {
		name        string
		deltas      []string
		wantExtra   string // 期望 message.extra_fields；空串表示字段不应出现
		wantContent string
	}{
		{
			name: "distinct chunks merge record properties",
			deltas: []string{
				`{"role":"assistant","content":"hi","extra_fields":{"reasoning_detail":{"text":"think"},"_meta":{"trace_id":"t1"}}}`,
				`{"content":" there","extra_fields":{"reasoning_detail":{"content_signature":"sig-1"}}}`,
			},
			wantExtra:   `{"reasoning_detail":{"text":"think","content_signature":"sig-1"},"_meta":{"trace_id":"t1"}}`,
			wantContent: "hi there",
		},
		{
			name: "null non-object and empty object do not erase",
			deltas: []string{
				`{"extra_fields":{"reasoning_detail":{"content_signature":"keep"}}}`,
				`{"extra_fields":null}`,
				`{"extra_fields":{}}`,
				`{"extra_fields":"nope"}`,
			},
			wantExtra: `{"reasoning_detail":{"content_signature":"keep"}}`,
		},
		{
			name: "scalar replaces earlier value",
			deltas: []string{
				`{"extra_fields":{"flag":"old","_meta":{"a":1}}}`,
				`{"extra_fields":{"flag":"new","_meta":{"b":2}}}`,
			},
			wantExtra: `{"flag":"new","_meta":{"a":1,"b":2}}`,
		},
		{
			name: "only one level merges",
			deltas: []string{
				`{"extra_fields":{"reasoning_detail":{"inner":{"x":1}}}}`,
				`{"extra_fields":{"reasoning_detail":{"inner":{"y":2}}}}`,
			},
			wantExtra: `{"reasoning_detail":{"inner":{"y":2}}}`,
		},
		{
			name: "property null replaces earlier value",
			deltas: []string{
				`{"extra_fields":{"reasoning_detail":{"content_signature":"sig-1","text":"t"}}}`,
				`{"extra_fields":{"reasoning_detail":null}}`,
			},
			wantExtra: `{"reasoning_detail":null}`,
		},
		{
			name:      "no extra_fields stays absent",
			deltas:    []string{`{"content":"x"}`},
			wantExtra: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sse strings.Builder
			for _, d := range tt.deltas {
				sse.WriteString(frame(d))
			}
			sse.WriteString(terminalFrame)
			sse.WriteString("data: [DONE]\n\n")
			out, err := wbexecutor.Aggregate(strings.NewReader(sse.String()))
			if err != nil {
				t.Fatalf("Aggregate: %v", err)
			}
			var resp struct {
				Choices []struct {
					Message struct {
						Content     string          `json:"content"`
						ExtraFields json.RawMessage `json:"extra_fields"`
					} `json:"message"`
					FinishReason any `json:"finish_reason"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(out, &resp); err != nil {
				t.Fatalf("parse aggregate: %v", err)
			}
			if len(resp.Choices) != 1 {
				t.Fatalf("choices=%d, want 1", len(resp.Choices))
			}
			if resp.Choices[0].FinishReason != "stop" {
				t.Fatalf("finish_reason=%v, want stop on choice", resp.Choices[0].FinishReason)
			}
			msg := resp.Choices[0].Message
			if tt.wantContent != "" && msg.Content != tt.wantContent {
				t.Errorf("content=%q, want %q", msg.Content, tt.wantContent)
			}
			if tt.wantExtra == "" {
				if len(msg.ExtraFields) != 0 {
					t.Errorf("extra_fields must be absent, got %s", msg.ExtraFields)
				}
				return
			}
			var got, want any
			if err := json.Unmarshal(msg.ExtraFields, &got); err != nil {
				t.Fatalf("extra_fields missing or invalid: %v (%s)", err, msg.ExtraFields)
			}
			if err := json.Unmarshal([]byte(tt.wantExtra), &want); err != nil {
				t.Fatalf("bad fixture: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("extra_fields=%s, want %s", msg.ExtraFields, tt.wantExtra)
			}
		})
	}
}

// 流式路径只剥离空值：非空 extra_fields（含嵌套 null）必须原样保留。
func TestNormalizeChunk_PreservesNonEmptyExtraFields(t *testing.T) {
	raw := `{"choices":[{"index":0,"delta":{"content":"x","extra_fields":{"reasoning_detail":{"content_signature":"sig-1"},"_meta":null}},"finish_reason":""}],"id":"c1","model":"k"}`
	out := wbexecutor.NormalizeChunk([]byte(raw), "pub/model")
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	delta := obj["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	ef, ok := delta["extra_fields"].(map[string]any)
	if !ok {
		t.Fatalf("extra_fields dropped: %v", delta)
	}
	detail, ok := ef["reasoning_detail"].(map[string]any)
	if !ok || detail["content_signature"] != "sig-1" {
		t.Errorf("content_signature lost: %v", ef)
	}
	if v, has := ef["_meta"]; !has || v != nil {
		t.Errorf("nested null must survive: %v (has=%v)", v, has)
	}
}

// 客户端回传的 assistant 消息里的 extra_fields 必须原样通过 PreparePayload。
func TestPreparePayload_KeepsAssistantExtraFields(t *testing.T) {
	src := []byte(`{"model":"m","messages":[` +
		`{"role":"system","content":"s"},` +
		`{"role":"assistant","content":"a","extra_fields":{"reasoning_detail":{"content_signature":"sig-1","text":"t"},"_meta":{"trace_id":"t1"}}}]}`)
	out := wbexecutor.PreparePayload(src)
	var obj struct {
		Messages []struct {
			Role        string          `json:"role"`
			ExtraFields json.RawMessage `json:"extra_fields"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("parse prepared payload: %v", err)
	}
	if len(obj.Messages) != 2 || obj.Messages[1].Role != "assistant" {
		t.Fatalf("messages rewritten unexpectedly: %s", out)
	}
	var got, want any
	if err := json.Unmarshal(obj.Messages[1].ExtraFields, &got); err != nil {
		t.Fatalf("extra_fields missing: %v (%s)", err, out)
	}
	wantJSON := `{"reasoning_detail":{"content_signature":"sig-1","text":"t"},"_meta":{"trace_id":"t1"}}`
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatalf("bad fixture: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("extra_fields=%s, want %s", obj.Messages[1].ExtraFields, wantJSON)
	}
}
