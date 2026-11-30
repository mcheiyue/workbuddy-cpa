package wbauth

import "testing"

// 宿主只把 AuthData.Metadata 投影成 core Auth 的 Metadata，token 与过期时间
// 都从那里读；缺了它，宿主恒判"无可用 AT"，刷新失败即把仍可用的账号标成不可用。
func TestAuthDataMetadataProjectsCanonicalTokens(t *testing.T) {
	cred := Credential{
		AccessToken: "at-1", RefreshToken: "rt-1", ExpiresAt: 1893456000,
		Realm: RealmGlobal, UID: "u1",
	}

	md := cred.AuthData("").Metadata

	if md["access_token"] != "at-1" {
		t.Errorf("access_token=%v, want at-1", md["access_token"])
	}
	if md["refresh_token"] != "rt-1" {
		t.Errorf("refresh_token=%v, want rt-1", md["refresh_token"])
	}
	if got := metadataUnix(t, md["expires_at"]); got != 1893456000 {
		t.Errorf("expires_at=%d, want 1893456000", got)
	}
	// 只允许 snake_case 单份投影；camelCase 别名会与嵌套 auth 形成可漂移的副本。
	for _, alias := range []string{"accessToken", "refreshToken", "expiresAt"} {
		if v, ok := md[alias]; ok {
			t.Errorf("metadata must not carry camelCase alias %q=%v", alias, v)
		}
	}
}

// 未知过期（0）必须省略 expires_at：写 0 会让宿主解析成零值时间并判 token 不可用。
func TestAuthDataMetadataOmitsAbsentFields(t *testing.T) {
	cred := Credential{AccessToken: "at-only", UID: "u1"}

	md := cred.AuthData("").Metadata

	if v, ok := md["refresh_token"]; ok {
		t.Errorf("refresh_token must be omitted when absent, got %v", v)
	}
	if v, ok := md["expires_at"]; ok {
		t.Errorf("expires_at must be omitted when unknown, got %v", v)
	}
}

func metadataUnix(t *testing.T, v any) int64 {
	t.Helper()
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	t.Fatalf("expires_at type=%T, want numeric", v)
	return 0
}
