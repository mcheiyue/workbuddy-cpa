package wbexecutor

import (
	"net/http"
	"strings"
)

const sessionRevokedMessage = "Session has been revoked, please login again"

// IsSessionRevoked recognizes only the explicit Bearer challenge for a revoked session.
func IsSessionRevoked(status int, headers http.Header) bool {
	if status != http.StatusUnauthorized {
		return false
	}
	for key, values := range headers {
		if !strings.EqualFold(key, "WWW-Authenticate") {
			continue
		}
		for _, value := range values {
			if bearerChallengeRevoked(value) {
				return true
			}
		}
	}
	return false
}

func sessionRevokedError() *ExecError {
	return &ExecError{Kind: ErrSessionRevoked, Status: http.StatusUnauthorized, Msg: sessionRevokedMessage}
}

func bearerChallengeRevoked(header string) bool {
	segments, ok := splitAuthHeader(header)
	if !ok {
		return false
	}
	var scheme string
	params := make(map[string]string)
	invalid := false
	matches := func() bool {
		return strings.EqualFold(scheme, "Bearer") && !invalid &&
			strings.EqualFold(params["error"], "invalid_token") && params["error_description"] == sessionRevokedMessage
	}
	for _, segment := range segments {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			scheme, params, invalid = "", make(map[string]string), false
			continue
		}
		if name, value, ok := parseAuthParam(segment); ok {
			if scheme == "" {
				continue
			}
			name = strings.ToLower(name)
			if _, exists := params[name]; exists {
				invalid = true
			}
			params[name] = value
			continue
		}
		if matches() {
			return true
		}
		name, rest, ok := readAuthToken(segment)
		if !ok {
			scheme, params, invalid = "", make(map[string]string), false
			continue
		}
		scheme, params, invalid = name, make(map[string]string), false
		rest = strings.TrimLeft(rest, " \t")
		if rest != "" {
			if param, value, ok := parseAuthParam(rest); ok {
				params[strings.ToLower(param)] = value
			} else {
				invalid = true
			}
		}
	}
	return matches()
}

func splitAuthHeader(header string) ([]string, bool) {
	var segments []string
	start := 0
	quoted, escaped := false, false
	for i := 0; i < len(header); i++ {
		c := header[i]
		if quoted {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		if c == '"' {
			quoted = true
		} else if c == ',' {
			segments = append(segments, header[start:i])
			start = i + 1
		}
	}
	if quoted || escaped {
		return nil, false
	}
	return append(segments, header[start:]), true
}

func parseAuthParam(input string) (string, string, bool) {
	name, rest, ok := readAuthToken(input)
	if !ok {
		return "", "", false
	}
	rest = strings.TrimLeft(rest, " \t")
	if rest == "" || rest[0] != '=' {
		return "", "", false
	}
	value, rest, ok := readAuthValue(rest[1:])
	if !ok || strings.TrimSpace(rest) != "" {
		return "", "", false
	}
	return name, value, true
}

func readAuthToken(input string) (string, string, bool) {
	end := 0
	for end < len(input) && isAuthTokenChar(input[end]) {
		end++
	}
	if end == 0 {
		return "", input, false
	}
	return input[:end], input[end:], true
}

func readAuthValue(input string) (string, string, bool) {
	input = strings.TrimLeft(input, " \t")
	if input == "" {
		return "", input, false
	}
	if input[0] != '"' {
		return readAuthToken(input)
	}
	var value strings.Builder
	escaped := false
	for i := 1; i < len(input); i++ {
		c := input[i]
		if escaped {
			value.WriteByte(c)
			escaped = false
		} else if c == '\\' {
			escaped = true
		} else if c == '"' {
			return value.String(), input[i+1:], true
		} else {
			value.WriteByte(c)
		}
	}
	return "", input, false
}

func isAuthTokenChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c))
}
