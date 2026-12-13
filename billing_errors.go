package main

import (
	"encoding/json"
	"html"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
)

var (
	bearerPat     = regexp.MustCompile(`(?i)Bearer\s+[^\s,;"']+`)
	tokenFieldPat = regexp.MustCompile(`(?i)(access[_-]?token|refresh[_-]?token|device[_-]?token)(?:\s*["']?\s*[:=]\s*|\s+)(?:"[^"]*"?|'[^']*'?|[^\s,;"']+)`)
	jwtPat        = regexp.MustCompile(`\b[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)
	scriptPat     = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script\s*>`)
	stylePat      = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style\s*>`)
	tagPat        = regexp.MustCompile(`<[^>]*>`)
)

func upstreamFailure(raw []byte, cred wbauth.Credential) (int, string) {
	code, message, validJSON := extractUpstreamMessage(raw)
	if !validJSON {
		message = string(raw)
	}
	return code, sanitizeFailureText(message, cred, 120)
}

func extractUpstreamMessage(raw []byte) (int, string, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return 0, "", false
	}
	code := 0
	if value, ok := fields["code"]; ok {
		if json.Unmarshal(value, &code) != nil {
			var text string
			if json.Unmarshal(value, &text) == nil {
				code, _ = strconv.Atoi(strings.TrimSpace(text))
			}
		}
	}
	for _, key := range []string{"msg", "message"} {
		var message string
		if json.Unmarshal(fields[key], &message) == nil && strings.TrimSpace(message) != "" {
			return code, message, true
		}
	}
	if rawError, ok := fields["error"]; ok {
		var nested struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(rawError, &nested) == nil && strings.TrimSpace(nested.Message) != "" {
			return code, nested.Message, true
		}
		var message string
		if json.Unmarshal(rawError, &message) == nil && strings.TrimSpace(message) != "" {
			return code, message, true
		}
	}
	return code, "", true
}

func sanitizeFailureText(message string, cred wbauth.Credential, limit int) string {
	if _, detail, validJSON := extractUpstreamMessage([]byte(message)); validJSON {
		if detail == "" {
			message = "upstream request failed"
		} else {
			message = detail
		}
	}
	message = scriptPat.ReplaceAllString(message, " ")
	message = stylePat.ReplaceAllString(message, " ")
	message = tagPat.ReplaceAllString(message, " ")
	message = html.UnescapeString(message)
	secrets := []string{cred.AccessToken, cred.RefreshToken, cred.DeviceToken}
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[REDACTED]")
		}
	}
	message = bearerPat.ReplaceAllString(message, "Bearer [REDACTED]")
	message = tokenFieldPat.ReplaceAllString(message, "${1}[REDACTED]")
	message = jwtPat.ReplaceAllString(message, "[REDACTED]")
	message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, message)
	message = strings.Join(strings.Fields(message), " ")
	if message == "" {
		message = "upstream request failed"
	}
	if limit > 0 {
		message = truncateUTF8(message, limit)
	}
	return message
}

func truncateUTF8(message string, limit int) string {
	if len(message) <= limit {
		return message
	}
	message = message[:limit]
	for !utf8.ValidString(message) {
		message = message[:len(message)-1]
	}
	return message
}
