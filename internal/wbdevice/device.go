// Package wbdevice obtains a domestic WorkBuddy device token from the optional
// host-side Turing worker. The token is request-scoped and is never persisted
// in the WorkBuddy auth record by this package.
package wbdevice

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	defaultSocketPath = "/run/workbuddy-turing/token.sock"
	maxTokenLength    = 64 * 1024
	requestTimeout    = 4 * time.Second
)

// Token is the result of one device-token resolution.
type Token struct {
	Value   string
	Dynamic bool
}

type safeError struct{ code string }

func (e *safeError) Error() string { return "device token unavailable: " + e.code }

var (
	errInvalidToken = &safeError{code: "invalid_response"}
)

// Resolve returns the configured static token unless the optional host worker
// is enabled for a domestic personal account. The first form keeps existing
// callers source-compatible: Resolve(ctx, realm, enterpriseID, fallback). The
// UID-scoped form is Resolve(ctx, realm, enterpriseID, uid, fallback).
func Resolve(ctx context.Context, realm, enterpriseID string, args ...string) (Token, error) {
	var uid, fallback string
	switch len(args) {
	case 1:
		fallback = args[0]
	case 2:
		uid, fallback = args[0], args[1]
	default:
		return Token{}, &safeError{code: "invalid_arguments"}
	}
	fallback = clean(fallback)
	if realm != "cn" || strings.TrimSpace(enterpriseID) != "" {
		return Token{Value: fallback}, nil
	}
	socketPath := strings.TrimSpace(os.Getenv("CODEBUDDY_TURING_TOKEN_SOCKET"))
	if socketPath == "" {
		return Token{Value: fallback}, nil
	}
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return Token{}, &safeError{code: "uid_required"}
	}
	if !safeUID(uid) {
		return Token{}, &safeError{code: "invalid_uid"}
	}

	callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	token, err := fetch(callCtx, socketPath, uid)
	if err == nil {
		return Token{Value: token, Dynamic: true}, nil
	}
	if envBool("CODEBUDDY_TURING_TOKEN_REQUIRED") {
		return Token{}, err
	}
	return Token{Value: fallback}, nil
}

// Apply adds a token. Synthetic device IDs and static client identity are
// changed only for a token minted by the host worker.
func Apply(headers http.Header, token Token) {
	if headers == nil || token.Value == "" {
		return
	}
	headers.Set("X-Device-Token", token.Value)
	if token.Dynamic {
		headers.Del("X-Machine-ID")
		headers.Del("X-Session-ID")
		headers.Set("X-Client-Version", "5.13.2")
		headers.Set("X-Client-Platform", "windows")
		headers.Set("X-Client-Product", "workbuddy-desktop")
		headers.Set("X-Custom-Channel-Id", "109144")
		headers.Set("X-Product", "SaaS")
	}
}

func fetch(ctx context.Context, socketPath, uid string) (string, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	if err != nil {
		return "", &safeError{code: "worker_unavailable"}
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://workbuddy-turing/v1/token", nil)
	if err != nil {
		return "", &safeError{code: "request_invalid"}
	}
	req.Header.Set("X-WorkBuddy-Account-UID", uid)
	if err := req.Write(conn); err != nil {
		return "", &safeError{code: "worker_unavailable"}
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return "", &safeError{code: "worker_unavailable"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", &safeError{code: "worker_unavailable"}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenLength+256))
	if err != nil {
		return "", &safeError{code: "invalid_response"}
	}
	var payload struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", errInvalidToken
	}
	token := clean(payload.Token)
	if !strings.HasPrefix(token, "v3:") {
		return "", errInvalidToken
	}
	return token, nil
}

func clean(raw string) string {
	token := strings.TrimSpace(raw)
	if token == "" || len(token) > maxTokenLength {
		return ""
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] > 0x7e {
			return ""
		}
	}
	return token
}

func safeUID(uid string) bool {
	if uid == "" || len(uid) > 64 {
		return false
	}
	for i := 0; i < len(uid); i++ {
		c := uid[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// ErrorCode exposes only the safe worker reason, without filesystem or socket
// details. It is useful to keep management/log output low sensitivity.
func ErrorCode(err error) string {
	var safe *safeError
	if errors.As(err, &safe) {
		return safe.code
	}
	if err == nil {
		return ""
	}
	return fmt.Sprintf("%T", err)
}
