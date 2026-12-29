package wbexecutor

import (
	"encoding/json"
	"testing"
)

func contextWindowIDFromPayload(t *testing.T, payload []byte) string {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(payload, &obj); err != nil {
		t.Fatal(err)
	}
	vars, ok := obj["extra_vars"].(map[string]any)
	if !ok {
		t.Fatalf("extra_vars=%T, want object", obj["extra_vars"])
	}
	metadata, ok := vars["harnessMetadata"].(string)
	if !ok {
		t.Fatalf("harnessMetadata=%T, want JSON string", vars["harnessMetadata"])
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(metadata), &decoded); err != nil {
		t.Fatal(err)
	}
	id, ok := decoded["contextWindowId"].(string)
	if !ok || id == "" {
		t.Fatalf("contextWindowId=%v, want non-empty string", decoded["contextWindowId"])
	}
	return id
}

func TestPreparePayloadWithConversationContextWindowID(t *testing.T) {
	src := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	first := contextWindowIDFromPayload(t, preparePayloadWithConversation(src, "conversation-a"))
	again := contextWindowIDFromPayload(t, preparePayloadWithConversation(src, "conversation-a"))
	other := contextWindowIDFromPayload(t, preparePayloadWithConversation(src, "conversation-b"))
	fallback := contextWindowIDFromPayload(t, preparePayloadWithConversation(src, ""))
	fallbackAgain := contextWindowIDFromPayload(t, preparePayloadWithConversation(src, ""))
	if first != again {
		t.Fatalf("same conversation changed contextWindowId: %q vs %q", first, again)
	}
	if first == other {
		t.Fatalf("different conversations share contextWindowId: %q", first)
	}
	if fallback != fallbackAgain {
		t.Fatalf("empty conversation fallback changed: %q vs %q", fallback, fallbackAgain)
	}
	if fallback == first || fallback == other {
		t.Fatalf("empty conversation fallback collides with conversation ID: %q", fallback)
	}
}
