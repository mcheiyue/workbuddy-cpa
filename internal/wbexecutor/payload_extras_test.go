package wbexecutor_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
)

func TestPreparePayloadAddsClientExtrasWithoutOverwriting(t *testing.T) {
	out := wbexecutor.PreparePayload([]byte(`{"model":"m","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`))
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["cache_retention"] != "long" {
		t.Fatalf("cache_retention=%v, want long", got["cache_retention"])
	}
	if got["reasoning_summary"] != "auto" {
		t.Fatalf("reasoning_summary=%v, want auto", got["reasoning_summary"])
	}
	vars, ok := got["extra_vars"].(map[string]any)
	if !ok {
		t.Fatalf("extra_vars=%T, want object", got["extra_vars"])
	}
	if vars["initiator"] != "user" || vars["interactionType"] != "prompt" {
		t.Fatalf("extra_vars=%v", vars)
	}
	metadata, ok := vars["harnessMetadata"].(string)
	if !ok {
		t.Fatalf("harnessMetadata=%T, want JSON string", vars["harnessMetadata"])
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(metadata), &decoded); err != nil {
		t.Fatalf("harnessMetadata is not JSON: %v", err)
	}
	if decoded["schemaVersion"] != float64(1) || decoded["harnessVersion"] != "2.185.0" {
		t.Fatalf("harnessMetadata=%v", decoded)
	}
}

func TestPreparePayloadPreservesExistingClientExtrasAndGrowthEvent(t *testing.T) {
	src := []byte(`{"model":"m","cache_retention":"short","reasoning_effort":"high","reasoning_summary":"brief","extra_vars":{"keep":true,"growthEvent":"[{}]"}}`)
	out := wbexecutor.PreparePayload(src)
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	wantVars := map[string]any{"keep": true, "growthEvent": "[{}]"}
	if !reflect.DeepEqual(got["extra_vars"], wantVars) {
		t.Fatalf("extra_vars=%v, want %v", got["extra_vars"], wantVars)
	}
	if got["cache_retention"] != "short" || got["reasoning_summary"] != "brief" {
		t.Fatalf("existing extras overwritten: cache=%v summary=%v", got["cache_retention"], got["reasoning_summary"])
	}
}

func TestPreparePayloadEmptyIsUnchanged(t *testing.T) {
	var src []byte
	if got := wbexecutor.PreparePayload(src); got != nil {
		t.Fatalf("empty payload=%v, want nil", got)
	}
}
