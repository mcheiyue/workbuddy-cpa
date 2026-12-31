package wbauth

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbdevice"
)

// apiEnvelope 是上游 {code,msg,data} 信封。
type apiEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// doJSON 发起 HTTP 请求并解析 {code,msg,data} 信封，code!=0 → error。
func doJSON(ctx context.Context, client *http.Client, method, url string, headers http.Header, body []byte) (json.RawMessage, error) {
	env, err := doJSONRaw(ctx, client, method, url, headers, body)
	if err != nil {
		return nil, err
	}
	if env.Code != 0 {
		return nil, fmt.Errorf("code=%d msg=%s", env.Code, env.Msg)
	}
	return env.Data, nil
}

// doJSONRaw 发起 HTTP 请求并返回完整信封（不检查 code），调用方自行判断。
func doJSONRaw(ctx context.Context, client *http.Client, method, url string, headers http.Header, body []byte) (apiEnvelope, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return apiEnvelope{}, err
	}
	for k, vs := range headers {
		req.Header[k] = vs
	}
	resp, err := client.Do(req)
	if err != nil {
		loginAudit(url, 0, req.Header)
		return apiEnvelope{}, err
	}
	defer resp.Body.Close()
	loginAudit(url, resp.StatusCode, req.Header)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return apiEnvelope{}, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		return apiEnvelope{}, &upstreamHTTPError{status: resp.StatusCode, headers: resp.Header.Clone()}
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return apiEnvelope{}, fmt.Errorf("parse failed: %w", err)
	}
	return env, nil
}

func loginAudit(rawURL string, status int, headers http.Header) {
	if strings.TrimSpace(os.Getenv("WORKBUDDY_LOGIN_AUDIT")) == "" {
		return
	}
	u, err := url.Parse(rawURL)
	endpoint := rawURL
	if err == nil {
		endpoint = u.Path
	}
	deviceToken := headers.Get("X-Device-Token")
	shaPrefix := ""
	if deviceToken != "" {
		sum := sha256.Sum256([]byte(deviceToken))
		shaPrefix = hex.EncodeToString(sum[:])[:12]
	}
	log.Printf("[wbauth-audit] endpoint=%s status=%d token_present=%t token_len=%d token_sha256_prefix=%s User-Agent_present=%t X-Product_present=%t Origin_present=%t Referer_present=%t X-Requested-With_present=%t Authorization_present=%t X-Domain_present=%t X-Client-Version_present=%t X-Client-Platform_present=%t X-Client-Product_present=%t X-Machine-ID_present=%t X-Session-ID_present=%t", endpoint, status, deviceToken != "", len(deviceToken), shaPrefix, headers.Get("User-Agent") != "", headers.Get("X-Product") != "", headers.Get("Origin") != "", headers.Get("Referer") != "", headers.Get("X-Requested-With") != "", headers.Get("Authorization") != "", headers.Get("X-Domain") != "", headers.Get("X-Client-Version") != "", headers.Get("X-Client-Platform") != "", headers.Get("X-Client-Product") != "", headers.Get("X-Machine-ID") != "", headers.Get("X-Session-ID") != "")
}

// StartResult 是 Device OAuth start 的返回值。
type StartResult struct {
	State   string
	AuthURL string
}

// Start 发起 Device OAuth。Start 的公共签名没有 realm 参数，因此按 origin 选择站点；
// 空值或未知 origin 保持 CN 默认行为。
func Start(ctx context.Context, client *http.Client, baseURL, origin string) (StartResult, error) {
	platform, _, version := loginSiteForOrigin(origin)
	realm := RealmGlobal
	if !strings.Contains(strings.ToLower(origin), "workbuddy.ai") {
		realm = RealmCN
	}
	attemptID := "login-" + newRequestID()
	deviceToken, err := wbdevice.Resolve(ctx, realm, "", attemptID, configuredLoginDeviceToken(""))
	if err != nil {
		return StartResult{}, err
	}
	headers := stateHeaders(origin)
	wbdevice.Apply(headers, deviceToken)
	data, err := doJSON(ctx, client, http.MethodPost,
		baseURL+"/v2/plugin/auth/state?platform="+platform, headers, []byte("{}"))
	if err != nil {
		return StartResult{}, fmt.Errorf("auth state: %w", err)
	}
	var st struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if err := json.Unmarshal(data, &st); err != nil || st.State == "" || st.AuthURL == "" {
		return StartResult{}, fmt.Errorf("auth state: missing state or authUrl")
	}
	rememberLoginAttempt(st.State, attemptID, deviceToken)
	return StartResult{State: st.State, AuthURL: decorateLoginURL(st.AuthURL, version)}, nil
}

// PollResult 是 Device OAuth poll 的返回值。
type PollResult struct {
	Credential Credential
	Pending    bool
}

const (
	loginDeviceTokenMaxLen  = 65536
	loginDeviceTokenFileTTL = 5 * time.Second
	loginAttemptTTL         = 10 * time.Minute
	loginAttemptMax         = 256
)

type loginAttemptEntry struct {
	attemptID string
	token     wbdevice.Token
	at        time.Time
}

var loginAttempts = struct {
	sync.Mutex
	entries map[string]loginAttemptEntry
}{entries: make(map[string]loginAttemptEntry)}

type loginDeviceTokenFileEntry struct {
	token string
	at    time.Time
}

var loginDeviceTokenFiles = struct {
	sync.Mutex
	entries map[string]loginDeviceTokenFileEntry
}{entries: make(map[string]loginDeviceTokenFileEntry)}

func loginAttemptKey(state string) string {
	sum := sha256.Sum256([]byte(state))
	return "login:" + hex.EncodeToString(sum[:])
}

func rememberLoginAttempt(state, attemptID string, token wbdevice.Token) {
	now := time.Now()
	key := loginAttemptKey(state)
	loginAttempts.Lock()
	defer loginAttempts.Unlock()
	for existingKey, entry := range loginAttempts.entries {
		if now.Sub(entry.at) >= loginAttemptTTL {
			delete(loginAttempts.entries, existingKey)
		}
	}
	if _, exists := loginAttempts.entries[key]; !exists && len(loginAttempts.entries) >= loginAttemptMax {
		oldestKey := ""
		var oldest time.Time
		for existingKey, entry := range loginAttempts.entries {
			if oldestKey == "" || entry.at.Before(oldest) {
				oldestKey, oldest = existingKey, entry.at
			}
		}
		if oldestKey != "" {
			delete(loginAttempts.entries, oldestKey)
		}
	}
	loginAttempts.entries[key] = loginAttemptEntry{attemptID: attemptID, token: token, at: now}
}

func loginAttemptForState(state string) (loginAttemptEntry, bool) {
	now := time.Now()
	key := loginAttemptKey(state)
	loginAttempts.Lock()
	defer loginAttempts.Unlock()
	for existingKey, entry := range loginAttempts.entries {
		if now.Sub(entry.at) >= loginAttemptTTL {
			delete(loginAttempts.entries, existingKey)
		}
	}
	entry, ok := loginAttempts.entries[key]
	return entry, ok
}

func forgetLoginAttempt(state string) {
	loginAttempts.Lock()
	delete(loginAttempts.entries, loginAttemptKey(state))
	loginAttempts.Unlock()
}

// cleanLoginDeviceToken validates a supplied token without exposing it in errors or logs.
func cleanLoginDeviceToken(raw string) string {
	token := strings.TrimSpace(raw)
	if token == "" || len(token) > loginDeviceTokenMaxLen {
		return ""
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return ""
		}
	}
	return token
}

func loginDeviceTokenFile(path string) string {
	if path == "" {
		return ""
	}
	now := time.Now()
	loginDeviceTokenFiles.Lock()
	defer loginDeviceTokenFiles.Unlock()
	if cached, ok := loginDeviceTokenFiles.entries[path]; ok && now.Sub(cached.at) < loginDeviceTokenFileTTL {
		return cached.token
	}
	var token string
	if info, err := os.Stat(path); err == nil && !info.IsDir() && info.Size() <= loginDeviceTokenMaxLen+64 {
		if raw, err := os.ReadFile(path); err == nil {
			token = cleanLoginDeviceToken(string(raw))
		}
	}
	loginDeviceTokenFiles.entries[path] = loginDeviceTokenFileEntry{token: token, at: now}
	return token
}

func configuredLoginDeviceToken(uid string) string {
	if token := cleanLoginDeviceToken(os.Getenv("CODEBUDDY_LOGIN_DEVICE_TOKEN")); token != "" {
		return token
	}
	path := strings.TrimSpace(os.Getenv("CODEBUDDY_LOGIN_DEVICE_TOKEN_FILE"))
	if path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return loginDeviceTokenFile(path)
	}
	if uid != "" && safeLoginDeviceTokenUID(uid) {
		if token := loginDeviceTokenFile(filepath.Join(path, uid+".txt")); token != "" {
			return token
		}
		if token := loginDeviceTokenFile(filepath.Join(path, uid)); token != "" {
			return token
		}
	}
	return loginDeviceTokenFile(filepath.Join(path, "default.txt"))
}

func safeLoginDeviceTokenUID(uid string) bool {
	if uid == "" || len(uid) > 128 {
		return false
	}
	for i := 0; i < len(uid); i++ {
		c := uid[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func resolveLoginDeviceToken(upstreamToken, uid string) string {
	if token := cleanLoginDeviceToken(upstreamToken); token != "" {
		return token
	}
	return configuredLoginDeviceToken(uid)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// Poll 轮询登录状态：GET /v2/plugin/auth/token + /v2/plugin/login/account。
func Poll(ctx context.Context, client *http.Client, baseURL, origin, realm, state string) (PollResult, error) {
	pollOriginRealm := ResolveRealm(realm, "")
	pollOrigin := RealmOrigin(pollOriginRealm)

	attempt, hasAttempt := loginAttemptForState(state)
	deviceToken := attempt.token
	if !hasAttempt {
		if strings.TrimSpace(os.Getenv("CODEBUDDY_TURING_TOKEN_SOCKET")) != "" {
			return PollResult{}, fmt.Errorf("login attempt expired or unknown state")
		}
		resolved, err := wbdevice.Resolve(ctx, pollOriginRealm, "", configuredLoginDeviceToken(""))
		if err != nil {
			return PollResult{}, err
		}
		deviceToken = resolved
	}

	// token 端点只把官方 RetryFetchToken 视为 pending；未知业务码保留旧的
	// pending 兼容行为，已知终态码必须返回错误，避免永久轮询。
	tokHeaders := tokenHeaders(pollOrigin)
	wbdevice.Apply(tokHeaders, deviceToken)
	env, err := doJSONRaw(ctx, client, http.MethodGet,
		baseURL+"/v2/plugin/auth/token?state="+state, tokHeaders, nil)
	if err != nil {
		return PollResult{}, fmt.Errorf("token endpoint: %w", err)
	}
	if env.Code != 0 {
		if loginCodeDisposition("token", env.Code) == loginCodeFatal {
			if hasAttempt {
				forgetLoginAttempt(state)
			}
			return PollResult{}, fmt.Errorf("token endpoint: code=%d msg=%s", env.Code, env.Msg)
		}
		return PollResult{Pending: true}, nil
	}
	var tok struct {
		AccessToken      string `json:"accessToken"`
		RefreshToken     string `json:"refreshToken"`
		ExpiresIn        int64  `json:"expiresIn"`
		Domain           string `json:"domain"`
		DeviceToken      string `json:"deviceToken"`
		DeviceTokenSnake string `json:"device_token"`
	}
	if err := json.Unmarshal(env.Data, &tok); err != nil || tok.AccessToken == "" {
		return PollResult{Pending: true}, nil
	}

	// account 端点拿 uid/nickname（带 Bearer；与 token 端点使用不同头集）。
	// 真实登录尝试必须复用 attempt token；无 Start 上下文的旧静态调用保留
	// upstream token 兼容行为。
	upstreamDeviceToken := cleanLoginDeviceToken(firstNonEmpty(tok.DeviceToken, tok.DeviceTokenSnake))
	accountDeviceToken := deviceToken
	if !hasAttempt {
		accountDeviceToken, err = wbdevice.Resolve(ctx, pollOriginRealm, "", resolveLoginDeviceToken(upstreamDeviceToken, ""))
		if err != nil {
			return PollResult{}, err
		}
	}
	acctH := accountHeaders(pollOrigin, tok.AccessToken)
	wbdevice.Apply(acctH, accountDeviceToken)
	var acct struct {
		UID          string `json:"uid"`
		EnterpriseID string `json:"enterpriseId"`
		Nickname     string `json:"nickname"`
	}
	acctEnv, err := doJSONRaw(ctx, client, http.MethodGet,
		baseURL+"/v2/plugin/login/account?state="+state, acctH, nil)
	if err != nil {
		return PollResult{}, fmt.Errorf("account endpoint: %w", err)
	}
	if acctEnv.Code != 0 {
		if loginCodeDisposition("account", acctEnv.Code) == loginCodePending {
			return PollResult{Pending: true}, nil
		}
		if hasAttempt {
			forgetLoginAttempt(state)
		}
		return PollResult{}, fmt.Errorf("account endpoint: code=%d msg=%s", acctEnv.Code, acctEnv.Msg)
	}
	if err := json.Unmarshal(acctEnv.Data, &acct); err != nil || strings.TrimSpace(acct.UID) == "" {
		return PollResult{}, fmt.Errorf("account endpoint: missing uid")
	}

	// The attempt token is no longer valid for subsequent account-scoped calls.
	if hasAttempt {
		forgetLoginAttempt(state)
	}
	deviceToken, err = wbdevice.Resolve(ctx, pollOriginRealm, acct.EnterpriseID, acct.UID,
		resolveLoginDeviceToken(upstreamDeviceToken, acct.UID))
	if err != nil {
		return PollResult{}, err
	}
	persistedDeviceToken := resolveLoginDeviceToken(upstreamDeviceToken, acct.UID)
	if (deviceToken.Dynamic && upstreamDeviceToken == "") ||
		(hasAttempt && attempt.token.Dynamic && persistedDeviceToken == attempt.token.Value) {
		persistedDeviceToken = ""
	}
	cred := Credential{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		Domain:       tok.Domain,
		Realm:        ResolveRealm(realm, tok.Domain),
		UID:          acct.UID,
		EnterpriseID: acct.EnterpriseID,
		Nickname:     acct.Nickname,
		DeviceToken:  persistedDeviceToken,
	}
	if tok.ExpiresIn > 0 {
		cred.ExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	}
	return PollResult{Credential: cred}, nil
}

const (
	loginVersionCN     = "5.13.2"
	loginVersionGlobal = "5.13.4"
	loginBuiltinCLI    = "2.185.0"
)

type loginCodeState uint8

const (
	loginCodeUnknown loginCodeState = iota
	loginCodePending
	loginCodeFatal
)

// loginCodeDisposition 保留官方 pending/fatal 码的内部判定；未知码由 Poll
// 继续沿用旧 pending 行为，避免改变现有调用方的轮询协议。
func loginCodeDisposition(endpoint string, code int) loginCodeState {
	switch {
	case endpoint == "token" && code == 11217, endpoint == "account" && code == 12151:
		return loginCodePending
	case code == 12005, code == 11212, code == 11216:
		return loginCodeFatal
	default:
		return loginCodeUnknown
	}
}

// loginSiteForOrigin 从现有 Start 的 origin 参数推导站点；Start 没有 realm 参数，
// 未知或空 origin 必须回落 CN。
func loginSiteForOrigin(origin string) (platform, userAgent, version string) {
	if strings.Contains(strings.ToLower(origin), "workbuddy.ai") {
		return "workbuddy-ai", "workbuddy-ai/" + loginVersionGlobal + " workbuddy-ai/" + loginVersionGlobal + " CLI/" + loginBuiltinCLI, loginVersionGlobal
	}
	return "workbuddy", "WorkBuddy/" + loginVersionCN + " WorkBuddy/" + loginVersionCN + " CLI/" + loginBuiltinCLI, loginVersionCN
}

// commonHeaders 构造设备码 RPC 的公共请求头。RPC 端点不使用浏览器 Origin、
// Referer 或 X-Requested-With；保留 Content-Type 供现有 refresh POST 兼容复用。
func commonHeaders(origin string) http.Header {
	_, userAgent, _ := loginSiteForOrigin(origin)
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json, text/plain, */*")
	h.Set("User-Agent", userAgent)
	h.Set("X-Product", "SaaS")
	h.Set("X-Request-ID", newRequestID())
	return h
}

func stateHeaders(origin string) http.Header {
	h := commonHeaders(origin)
	h.Set("Content-Type", "application/json")
	h.Set("X-Domain", rpcDomain(origin))
	h.Set("X-Custom-Channel-Id", "unknown")
	h.Set("X-No-User-Id", "true")
	h.Set("X-No-Enterprise-Id", "true")
	h.Set("X-No-Department-Info", "true")
	h.Set("X-No-Authorization", "true")
	return h
}

func tokenHeaders(origin string) http.Header {
	h := commonHeaders(origin)
	h.Del("Content-Type")
	h.Set("X-No-User-Id", "true")
	h.Set("X-No-Enterprise-Id", "true")
	h.Set("X-No-Department-Info", "true")
	h.Set("X-No-Authorization", "true")
	return h
}

func accountHeaders(origin, accessToken string) http.Header {
	h := commonHeaders(origin)
	h.Del("Content-Type")
	h.Set("X-Domain", rpcDomain(origin))
	h.Set("X-No-User-Id", "true")
	h.Set("X-No-Enterprise-Id", "true")
	h.Set("X-No-Department-Info", "true")
	h.Set("Authorization", "Bearer "+accessToken)
	return h
}

func rpcDomain(origin string) string {
	u, err := url.Parse(origin)
	if err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(origin, "https://"), "http://"), "/")
}

func newRequestID() string {
	var b [16]byte
	if _, err := cryptorand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%032x", time.Now().UnixNano())
}

func decorateLoginURL(raw, version string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	if q.Get("version") == "" {
		q.Set("version", version)
	}
	u.RawQuery = q.Encode()
	return u.String()
}
