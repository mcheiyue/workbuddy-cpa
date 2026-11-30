package main

import (
	"encoding/json"
	"testing"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
)

// 宿主会把投影 Metadata 持久化进文件顶层；轮换后旧顶层 token（含 camelCase 别名）
// 不得被旧文件回填复活，嵌套 auth 才是唯一真值。
func TestMergeForeignAuthMetadataDropsStaleProjectedTokens(t *testing.T) {
	cred := wbauth.Credential{
		AccessToken: "new-at", RefreshToken: "new-rt", ExpiresAt: 1893456000,
		Realm: wbauth.RealmCN, UID: "u1",
	}
	fresh := cred.AuthData("").StorageJSON
	old := []byte(`{"type":"workbuddy",
		"auth":{"accessToken":"old-at","refreshToken":"old-rt","expiresAt":1,"realm":"cn"},
		"account":{"uid":"u1"},
		"access_token":"old-at","refresh_token":"old-rt","expires_at":1,
		"accessToken":"old-at","refreshToken":"old-rt","expiresAt":1,
		"priority":7,"disabled":true,"note":"keep-me"}`)

	merged, err := mergeForeignAuthMetadata(old, fresh)
	if err != nil {
		t.Fatal(err)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(merged, &top); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{"access_token", "refresh_token", "expires_at", "accessToken", "refreshToken", "expiresAt"} {
		if v, ok := top[stale]; ok {
			t.Errorf("stale top-level %q survived rotation: %s", stale, v)
		}
	}
	if string(top["priority"]) != "7" {
		t.Errorf("priority=%s, want 7", top["priority"])
	}
	if string(top["disabled"]) != "true" {
		t.Errorf("disabled=%s, want true", top["disabled"])
	}
	if string(top["note"]) != `"keep-me"` {
		t.Errorf("note=%s, want keep-me", top["note"])
	}

	// 回读合并结果：嵌套 auth 携带新 token，顶层残留不会污染解析。
	parsed, err := wbauth.Parse(merged)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.AccessToken != "new-at" || parsed.RefreshToken != "new-rt" || parsed.ExpiresAt != 1893456000 {
		t.Fatalf("nested auth must stay source of truth: %+v", parsed)
	}
}
