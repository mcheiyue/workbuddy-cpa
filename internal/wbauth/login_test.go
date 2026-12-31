package wbauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoginAuditIsDisabledByDefault(t *testing.T) {
	oldOutput := log.Writer()
	defer log.SetOutput(oldOutput)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Setenv("WORKBUDDY_LOGIN_AUDIT", "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{"state": "abc", "authUrl": "https://example.com/auth"})})
	}))
	defer srv.Close()

	if _, err := Start(context.Background(), srv.Client(), srv.URL, OriginCN); err != nil {
		t.Fatal(err)
	}
	if output.Len() != 0 {
		t.Fatalf("audit must be disabled by default, got %q", output.String())
	}
}

func TestLoginAuditRecordsLowSensitivityRequestOutcome(t *testing.T) {
	oldOutput := log.Writer()
	defer log.SetOutput(oldOutput)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Setenv("WORKBUDDY_LOGIN_AUDIT", "1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{"state": "abc", "authUrl": "https://example.com/auth"})})
	}))
	defer srv.Close()

	if _, err := Start(context.Background(), srv.Client(), srv.URL, OriginCN); err != nil {
		t.Fatal(err)
	}
	line := output.String()
	for _, want := range []string{"endpoint=/v2/plugin/auth/state", "status=200", "token_present=false", "X-Product_present=true", "User-Agent_present=true"} {
		if !strings.Contains(line, want) {
			t.Errorf("audit missing %q in %q", want, line)
		}
	}
	for _, forbidden := range []string{"configured-device-token", "Authorization:", "Cookie:", "authUrl"} {
		if strings.Contains(line, forbidden) {
			t.Errorf("audit leaked %q in %q", forbidden, line)
		}
	}
}

func TestLoginAuditRedactsDeviceTokenToLengthAndSHA256Prefix(t *testing.T) {
	oldOutput := log.Writer()
	defer log.SetOutput(oldOutput)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Setenv("WORKBUDDY_LOGIN_AUDIT", "1")
	deviceToken := "device-token-secret"
	sum := sha256.Sum256([]byte(deviceToken))
	wantPrefix := hex.EncodeToString(sum[:])[:12]

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{"state": "abc", "authUrl": "https://example.com/auth"})})
	}))
	defer srv.Close()

	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", deviceToken)
	if _, err := Start(context.Background(), srv.Client(), srv.URL, OriginCN); err != nil {
		t.Fatal(err)
	}
	line := output.String()
	for _, want := range []string{"token_present=true", "token_len=19", "token_sha256_prefix=" + wantPrefix} {
		if !strings.Contains(line, want) {
			t.Errorf("audit missing %q in %q", want, line)
		}
	}
	if strings.Contains(line, deviceToken) {
		t.Fatal("audit leaked device token")
	}
}

func TestLoginAuditRecordsPollEndpointsAndHeaderPresence(t *testing.T) {
	oldOutput := log.Writer()
	defer log.SetOutput(oldOutput)
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Setenv("WORKBUDDY_LOGIN_AUDIT", "1")
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", "poll-device-token-secret")

	const accessToken = "poll-access-token-secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/v2/plugin/auth/token"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]any{
				"accessToken":  accessToken,
				"refreshToken": "poll-refresh-token-secret",
			})})
		case strings.Contains(r.URL.Path, "/v2/plugin/login/account"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{"uid": "poll-user"})})
		default:
			t.Fatalf("unexpected endpoint: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	if _, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, RealmCN, "poll-state"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(output.String(), "\n")
	var tokenLine, accountLine string
	for _, line := range lines {
		switch {
		case strings.Contains(line, "endpoint=/v2/plugin/auth/token"):
			tokenLine = line
		case strings.Contains(line, "endpoint=/v2/plugin/login/account"):
			accountLine = line
		}
	}
	if tokenLine == "" || accountLine == "" {
		t.Fatalf("missing Poll audit lines: %q", output.String())
	}
	for endpoint, line := range map[string]string{"token": tokenLine, "account": accountLine} {
		for _, want := range []string{
			"status=200",
			"token_present=true",
			"Authorization_present=",
			"X-Domain_present=",
			"X-Client-Version_present=",
			"X-Client-Platform_present=",
			"X-Client-Product_present=",
			"X-Machine-ID_present=false",
			"X-Session-ID_present=false",
		} {
			if !strings.Contains(line, want) {
				t.Errorf("%s audit missing %q in %q", endpoint, want, line)
			}
		}
	}
	if !strings.Contains(tokenLine, "Authorization_present=false") || !strings.Contains(accountLine, "Authorization_present=true") {
		t.Fatalf("unexpected Authorization presence: token=%q account=%q", tokenLine, accountLine)
	}
	for _, forbidden := range []string{accessToken, "poll-device-token-secret", "Bearer " + accessToken} {
		if strings.Contains(output.String(), forbidden) {
			t.Fatalf("audit leaked %q in %q", forbidden, output.String())
		}
	}
}

func TestStartSuccess(t *testing.T) {
	// Given: mock state endpoint returns state + authUrl.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.Contains(r.URL.Path, "/v2/plugin/auth/state") {
			t.Errorf("unexpected: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{
			Code: 0,
			Data: mustJSON(map[string]string{"state": "abc", "authUrl": "https://example.com/auth"}),
		})
	}))
	defer srv.Close()

	// When: Start with test server URL.
	result, err := Start(context.Background(), srv.Client(), srv.URL, OriginCN)
	if err != nil {
		t.Fatalf("Start err: %v", err)
	}
	if result.State != "abc" {
		t.Errorf("state=%q", result.State)
	}
	if result.AuthURL != "https://example.com/auth?version=5.13.2" {
		t.Errorf("authURL=%q", result.AuthURL)
	}
}

func TestStartUpstreamError(t *testing.T) {
	// Given: upstream returns code!=0.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 500, Msg: "internal error"})
	}))
	defer srv.Close()

	// When/Then: must error.
	_, err := Start(context.Background(), srv.Client(), srv.URL, OriginCN)
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestPollSuccessPreservesUpstreamDeviceToken(t *testing.T) {
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", "configured-device-token")
	var accountDeviceToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/v2/plugin/auth/token"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]any{
				"accessToken": "at1", "deviceToken": "upstream-device-token",
			})})
		case strings.Contains(r.URL.Path, "/v2/plugin/login/account"):
			accountDeviceToken = r.Header.Get("X-Device-Token")
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{"uid": "u1"})})
		}
	}))
	defer srv.Close()

	result, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, RealmCN, "st1")
	if err != nil {
		t.Fatal(err)
	}
	if result.Credential.DeviceToken != "upstream-device-token" || accountDeviceToken != "upstream-device-token" {
		t.Fatalf("upstream device token was not retained/injected (saved len=%d, account header len=%d)", len(result.Credential.DeviceToken), len(accountDeviceToken))
	}
	restored, err := Parse(result.Credential.AuthData("").StorageJSON)
	if err != nil || restored.DeviceToken != "upstream-device-token" {
		t.Fatalf("device token was not persisted in AuthData (len=%d, err=%v)", len(restored.DeviceToken), err)
	}
}

func TestPollDeviceTokenFallbackFromConfigAndFile(t *testing.T) {
	file := t.TempDir() + "/device-token.txt"
	if err := os.WriteFile(file, []byte("file-device-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", "config-device-token")
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN_FILE", file)

	seen := make([]string, 0, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		seen = append(seen, r.Header.Get("X-Device-Token"))
		switch {
		case strings.Contains(r.URL.Path, "/v2/plugin/auth/token"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]any{"accessToken": "at1"})})
		case strings.Contains(r.URL.Path, "/v2/plugin/login/account"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{"uid": "u1"})})
		}
	}))
	defer srv.Close()

	result, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, RealmCN, "st1")
	if err != nil {
		t.Fatal(err)
	}
	if result.Credential.DeviceToken != "config-device-token" || len(seen) != 2 || seen[0] != "config-device-token" || seen[1] != "config-device-token" {
		t.Fatalf("device token fallback/injection mismatch (saved len=%d, header lengths=%v)", len(result.Credential.DeviceToken), []int{len(seen[0]), len(seen[1])})
	}

	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", "")
	result, err = Poll(context.Background(), srv.Client(), srv.URL, OriginCN, RealmCN, "st2")
	if err != nil {
		t.Fatal(err)
	}
	if result.Credential.DeviceToken != "file-device-token" || len(seen) != 4 || seen[2] != "file-device-token" || seen[3] != "file-device-token" {
		t.Fatalf("file fallback was not retained/injected (saved len=%d, header count=%d)", len(result.Credential.DeviceToken), len(seen))
	}
}

func TestCleanLoginDeviceTokenUses64KiBVisibleASCII(t *testing.T) {
	if got := cleanLoginDeviceToken(strings.Repeat("x", loginDeviceTokenMaxLen)); len(got) != loginDeviceTokenMaxLen {
		t.Fatalf("64 KiB token rejected (len=%d)", len(got))
	}
	for _, token := range []string{"", "token with space", "token\nline", strings.Repeat("x", loginDeviceTokenMaxLen+1)} {
		if got := cleanLoginDeviceToken(token); got != "" {
			t.Fatalf("invalid token accepted (len=%d)", len(got))
		}
	}
}

func TestLoginDeviceTokenFileCacheRefreshesAfterFiveSeconds(t *testing.T) {
	file := t.TempDir() + "/device-token.txt"
	if err := os.WriteFile(file, []byte("first-device-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	loginDeviceTokenFiles.Lock()
	loginDeviceTokenFiles.entries = make(map[string]loginDeviceTokenFileEntry)
	loginDeviceTokenFiles.Unlock()
	if got := loginDeviceTokenFile(file); got != "first-device-token" {
		t.Fatal("initial file token was not read")
	}
	if err := os.WriteFile(file, []byte("second-device-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loginDeviceTokenFile(file); got != "first-device-token" {
		t.Fatal("file value should be cached within TTL")
	}
	loginDeviceTokenFiles.Lock()
	entry := loginDeviceTokenFiles.entries[file]
	entry.at = time.Now().Add(-loginDeviceTokenFileTTL)
	loginDeviceTokenFiles.entries[file] = entry
	loginDeviceTokenFiles.Unlock()
	if got := loginDeviceTokenFile(file); got != "second-device-token" {
		t.Fatal("file value did not refresh after TTL")
	}
}

func TestPollSuccess(t *testing.T) {
	// Given: token endpoint returns tokens, account endpoint returns profile.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/v2/plugin/auth/token"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{
				Code: 0,
				Data: mustJSON(map[string]any{
					"accessToken":  "at1",
					"refreshToken": "rt1",
					"expiresIn":    3600,
					"domain":       "www.workbuddy.ai",
				}),
			})
		case strings.Contains(r.URL.Path, "/v2/plugin/login/account"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{
				Code: 0,
				Data: mustJSON(map[string]string{"uid": "u1", "nickname": "nick"}),
			})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	result, err := Poll(context.Background(), srv.Client(), srv.URL, OriginGlobal, "global", "st1")
	if err != nil {
		t.Fatalf("Poll err: %v", err)
	}
	if result.Pending {
		t.Fatal("expected not pending")
	}
	if result.Credential.AccessToken != "at1" {
		t.Errorf("accessToken=%q", result.Credential.AccessToken)
	}
	if result.Credential.UID != "u1" {
		t.Errorf("uid=%q", result.Credential.UID)
	}
	if result.Credential.Realm != "global" {
		t.Errorf("realm=%q", result.Credential.Realm)
	}
}

func TestPollPending(t *testing.T) {
	// Given: token endpoint returns non-zero code (pending state).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{
			Code: 1,
			Msg:  "login ing",
		})
	}))
	defer srv.Close()

	result, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, "cn", "st1")
	if err != nil {
		t.Fatalf("Poll err: %v", err)
	}
	if !result.Pending {
		t.Fatal("expected pending")
	}
}

func TestPollTokenEndpointError(t *testing.T) {
	// Given: token endpoint returns 500.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	_, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, "cn", "st1")
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestPollEmptyAccessTokenReturnsPending(t *testing.T) {
	// Given: token endpoint returns code=0 but empty accessToken.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{
			Code: 0,
			Data: mustJSON(map[string]any{"expiresIn": 3600}),
		})
	}))
	defer srv.Close()

	result, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, "cn", "st1")
	if err != nil {
		t.Fatalf("Poll err: %v", err)
	}
	if !result.Pending {
		t.Fatal("expected pending for empty accessToken")
	}
}

func TestStartUsesRealmSpecificPlatformHeadersAndVersion(t *testing.T) {
	cases := []struct {
		name      string
		origin    string
		platform  string
		userAgent string
		version   string
	}{
		{name: "default CN", origin: OriginCN, platform: "workbuddy", userAgent: "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0", version: "5.13.2"},
		{name: "Global by origin", origin: OriginGlobal, platform: "workbuddy-ai", userAgent: "workbuddy-ai/5.13.4 workbuddy-ai/5.13.4 CLI/2.185.0", version: "5.13.4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("platform"); got != tc.platform {
					t.Errorf("platform=%q, want %q", got, tc.platform)
				}
				if got := r.Header.Get("User-Agent"); got != tc.userAgent {
					t.Errorf("User-Agent=%q, want %q", got, tc.userAgent)
				}
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type=%q, want application/json", got)
				}
				for _, name := range []string{"Origin", "Referer", "X-Requested-With", "X-Device-Token"} {
					if got := r.Header.Get(name); got != "" {
						t.Errorf("%s=%q, want absent", name, got)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(apiEnvelope{
					Code: 0,
					Data: mustJSON(map[string]string{
						"state":   "abc",
						"authUrl": "https://example.com/login?platform=" + tc.platform + "&state=abc",
					}),
				})
			}))
			defer srv.Close()

			result, err := Start(context.Background(), srv.Client(), srv.URL, tc.origin)
			if err != nil {
				t.Fatalf("Start err: %v", err)
			}
			if got := result.AuthURL; !strings.Contains(got, "version="+tc.version) {
				t.Fatalf("AuthURL=%q, want version=%s", got, tc.version)
			}
		})
	}
}

func TestPollUsesEndpointSpecificHeaders(t *testing.T) {
	seen := make(map[string]http.Header)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen[r.URL.Path] = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/v2/plugin/auth/token"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]any{
				"accessToken": "at1", "refreshToken": "rt1", "domain": "www.workbuddy.ai",
			})})
		case strings.Contains(r.URL.Path, "/v2/plugin/login/account"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{"uid": "u1"})})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	if _, err := Poll(context.Background(), srv.Client(), srv.URL, OriginGlobal, RealmGlobal, "st1"); err != nil {
		t.Fatalf("Poll err: %v", err)
	}

	tokenHeaders := seen["/v2/plugin/auth/token"]
	accountHeaders := seen["/v2/plugin/login/account"]
	for endpoint, headers := range map[string]http.Header{"token": tokenHeaders, "account": accountHeaders} {
		if got := headers.Get("User-Agent"); got != "workbuddy-ai/5.13.4 workbuddy-ai/5.13.4 CLI/2.185.0" {
			t.Errorf("%s User-Agent=%q", endpoint, got)
		}
		for _, name := range []string{"Content-Type", "Origin", "Referer", "X-Requested-With"} {
			if got := headers.Get(name); got != "" {
				t.Errorf("%s %s=%q, want absent", endpoint, name, got)
			}
		}
	}
	if got := tokenHeaders.Get("X-Domain"); got != "" {
		t.Errorf("token X-Domain=%q, want absent", got)
	}
	if got := accountHeaders.Get("Authorization"); got != "Bearer at1" {
		t.Errorf("account Authorization=%q", got)
	}
}

func TestLoginCodeDispositionDoesNotTreatFatalAsPending(t *testing.T) {
	if got := loginCodeDisposition("token", 11217); got != loginCodePending {
		t.Fatalf("token retry code disposition=%v, want pending", got)
	}
	if got := loginCodeDisposition("account", 12151); got != loginCodePending {
		t.Fatalf("account retry code disposition=%v, want pending", got)
	}
	if got := loginCodeDisposition("token", 12005); got != loginCodeFatal {
		t.Fatalf("seat limit disposition=%v, want fatal", got)
	}
	if got := loginCodeDisposition("token", 1); got != loginCodeUnknown {
		t.Fatalf("unknown disposition=%v, want unknown", got)
	}
}

func TestPollFatalTokenCodeReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 12005, Msg: "seat limit"})
	}))
	defer srv.Close()

	result, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, RealmCN, "st1")
	if err == nil {
		t.Fatal("expected fatal token error")
	}
	if result.Pending {
		t.Fatal("fatal token code must not be pending")
	}
}

func TestLoginAttemptTokenIsScopedRetainedWhilePendingAndClearedOnSuccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket is not available on Windows")
	}

	workerPath := t.TempDir() + "/token.sock"
	listener, err := net.Listen("unix", workerPath)
	if err != nil {
		t.Fatal(err)
	}
	var workerMu sync.Mutex
	var workerUIDs []string
	workerServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := r.Header.Get("X-WorkBuddy-Account-UID")
		workerMu.Lock()
		workerUIDs = append(workerUIDs, uid)
		workerMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "v3:" + uid})
	})}
	go func() { _ = workerServer.Serve(listener) }()
	t.Cleanup(func() { _ = workerServer.Close() })
	t.Setenv("CODEBUDDY_TURING_TOKEN_SOCKET", workerPath)
	t.Setenv("CODEBUDDY_TURING_TOKEN_REQUIRED", "1")
	const upstreamDeviceToken = "upstream-issued-device-token"

	var upstreamMu sync.Mutex
	stateNumber := 0
	polls := make(map[string]int)
	seenTokens := make(map[string][]string)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/v2/plugin/auth/state") {
			upstreamMu.Lock()
			stateNumber++
			state := "login-state-" + string(rune('0'+stateNumber))
			seenTokens[state] = append(seenTokens[state], r.Header.Get("X-Device-Token"))
			upstreamMu.Unlock()
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
				"state": state, "authUrl": "https://example.com/auth",
			})})
			return
		}
		state := r.URL.Query().Get("state")
		upstreamMu.Lock()
		seenTokens[state] = append(seenTokens[state], r.Header.Get("X-Device-Token"))
		if strings.Contains(r.URL.Path, "/v2/plugin/auth/token") {
			polls[state]++
			poll := polls[state]
			upstreamMu.Unlock()
			if state == "login-state-1" && poll == 1 {
				_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 11217, Msg: "waiting"})
				return
			}
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
				"accessToken": "access-" + state,
				"deviceToken": upstreamDeviceToken,
			})})
			return
		}
		if strings.Contains(r.URL.Path, "/v2/plugin/login/account") {
			upstreamMu.Unlock()
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
				"uid": "uid-" + state,
			})})
			return
		}
		upstreamMu.Unlock()
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	first, err := Start(context.Background(), upstream.Client(), upstream.URL, OriginCN)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Start(context.Background(), upstream.Client(), upstream.URL, OriginCN)
	if err != nil {
		t.Fatal(err)
	}
	upstreamMu.Lock()
	firstToken := seenTokens[first.State][0]
	secondToken := seenTokens[second.State][0]
	upstreamMu.Unlock()
	if firstToken == "" || secondToken == "" || firstToken == secondToken {
		t.Fatalf("attempt tokens=%q and %q, want two distinct nonempty values", firstToken, secondToken)
	}

	pending, err := Poll(context.Background(), upstream.Client(), upstream.URL, OriginCN, RealmCN, first.State)
	if err != nil {
		t.Fatal(err)
	}
	if !pending.Pending {
		t.Fatal("first attempt poll must remain pending")
	}
	if _, ok := loginAttemptForState(first.State); !ok {
		t.Fatal("pending poll must retain the login attempt")
	}
	firstPoll, err := Poll(context.Background(), upstream.Client(), upstream.URL, OriginCN, RealmCN, first.State)
	if err != nil {
		t.Fatal(err)
	}
	secondPoll, err := Poll(context.Background(), upstream.Client(), upstream.URL, OriginCN, RealmCN, second.State)
	if err != nil {
		t.Fatal(err)
	}
	for name, result := range map[string]PollResult{"first": firstPoll, "second": secondPoll} {
		if result.Credential.DeviceToken != upstreamDeviceToken {
			t.Fatalf("%s credential device token=%q, want upstream-issued token", name, result.Credential.DeviceToken)
		}
		if result.Credential.DeviceToken == firstToken || result.Credential.DeviceToken == secondToken {
			t.Fatalf("%s credential persisted an attempt token", name)
		}
		restored, err := Parse(result.Credential.AuthData("").StorageJSON)
		if err != nil || restored.DeviceToken != upstreamDeviceToken {
			t.Fatalf("%s persisted device token=%q err=%v, want upstream-issued token", name, restored.DeviceToken, err)
		}
	}

	upstreamMu.Lock()
	firstSeen := append([]string(nil), seenTokens[first.State]...)
	secondSeen := append([]string(nil), seenTokens[second.State]...)
	upstreamMu.Unlock()
	for state, tokens := range map[string][]string{first.State: firstSeen, second.State: secondSeen} {
		if len(tokens) < 3 {
			t.Fatalf("state %q saw %d requests with device token, want start plus token/account", state, len(tokens))
		}
		for _, token := range tokens[1:] {
			if token != tokens[0] {
				t.Fatalf("state %q used device tokens %q, want one attempt token", state, tokens)
			}
		}
	}
	if _, ok := loginAttemptForState(first.State); ok {
		t.Fatal("successful poll must clear the first login attempt")
	}
	if _, ok := loginAttemptForState(second.State); ok {
		t.Fatal("successful poll must clear the second login attempt")
	}
	if _, err := Poll(context.Background(), upstream.Client(), upstream.URL, OriginCN, RealmCN, first.State); err == nil {
		t.Fatal("cleared login attempt must not be reusable")
	}
	workerMu.Lock()
	calls := append([]string(nil), workerUIDs...)
	workerMu.Unlock()
	if len(calls) != 4 || !strings.HasPrefix(calls[0], "login-") || !strings.HasPrefix(calls[1], "login-") ||
		calls[2] != "uid-"+first.State || calls[3] != "uid-"+second.State {
		t.Fatalf("worker UID calls=%v, want two login attempts followed by per-account UIDs", calls)
	}
}

func TestPollMissingAccountUIDFailsClosed(t *testing.T) {
	t.Setenv("CODEBUDDY_TURING_TOKEN_SOCKET", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/v2/plugin/auth/state"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
				"state": "missing-uid-state", "authUrl": "https://example.com/auth",
			})})
		case strings.Contains(r.URL.Path, "/v2/plugin/auth/token"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
				"accessToken": "missing-uid-access",
			})})
		case strings.Contains(r.URL.Path, "/v2/plugin/login/account"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
				"nickname": "missing uid",
			})})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	start, err := Start(context.Background(), srv.Client(), srv.URL, OriginCN)
	if err != nil {
		t.Fatal(err)
	}
	defer forgetLoginAttempt(start.State)
	if _, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, RealmCN, start.State); err == nil {
		t.Fatal("missing account UID must fail closed")
	}
}

func TestPollPreservesStaticFallbackWithLoginAttempt(t *testing.T) {
	const staticToken = "configured-static-device-token"
	t.Setenv("CODEBUDDY_TURING_TOKEN_SOCKET", "")
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", staticToken)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/v2/plugin/auth/state"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
				"state": "static-fallback-state", "authUrl": "https://example.com/auth",
			})})
		case strings.Contains(r.URL.Path, "/v2/plugin/auth/token"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
				"accessToken": "static-fallback-access",
			})})
		case strings.Contains(r.URL.Path, "/v2/plugin/login/account"):
			_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
				"uid": "static-fallback-user",
			})})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	start, err := Start(context.Background(), srv.Client(), srv.URL, OriginCN)
	if err != nil {
		t.Fatal(err)
	}
	defer forgetLoginAttempt(start.State)
	result, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, RealmCN, start.State)
	if err != nil {
		t.Fatal(err)
	}
	if result.Credential.DeviceToken != staticToken {
		t.Fatalf("credential device token=%q, want configured static fallback", result.Credential.DeviceToken)
	}
	restored, err := Parse(result.Credential.AuthData("").StorageJSON)
	if err != nil || restored.DeviceToken != staticToken {
		t.Fatalf("persisted device token=%q err=%v, want configured static fallback", restored.DeviceToken, err)
	}
}

func TestPollTerminalBusinessErrorClearsLoginAttempt(t *testing.T) {
	t.Setenv("CODEBUDDY_TURING_TOKEN_SOCKET", "")
	t.Setenv("CODEBUDDY_LOGIN_DEVICE_TOKEN", "")
	for _, tc := range []struct {
		name     string
		state    string
		terminal string
	}{
		{name: "token", state: "terminal-token-state", terminal: "token"},
		{name: "account", state: "terminal-account-state", terminal: "account"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/v2/plugin/auth/state"):
					_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
						"state": tc.state, "authUrl": "https://example.com/auth",
					})})
				case strings.Contains(r.URL.Path, "/v2/plugin/auth/token"):
					if tc.terminal == "token" {
						_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 12005, Msg: "terminal token error"})
						return
					}
					_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 0, Data: mustJSON(map[string]string{
						"accessToken": "terminal-account-access",
					})})
				case strings.Contains(r.URL.Path, "/v2/plugin/login/account"):
					if tc.terminal != "account" {
						t.Errorf("account endpoint called for %s terminal", tc.terminal)
					}
					_ = json.NewEncoder(w).Encode(apiEnvelope{Code: 12005, Msg: "terminal account error"})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			start, err := Start(context.Background(), srv.Client(), srv.URL, OriginCN)
			if err != nil {
				t.Fatal(err)
			}
			defer forgetLoginAttempt(start.State)
			if _, err := Poll(context.Background(), srv.Client(), srv.URL, OriginCN, RealmCN, start.State); err == nil {
				t.Fatalf("%s terminal business error must fail", tc.terminal)
			}
			if _, ok := loginAttemptForState(start.State); ok {
				t.Fatalf("%s terminal business error must clear state-to-attempt mapping", tc.terminal)
			}
		})
	}
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}
