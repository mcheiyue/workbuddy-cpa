package wbauth

import (
	"fmt"
	"net/http"
	"strings"
)

// refreshTokenInvalidCode 是上游表示 refresh token 已失效的业务码。
const refreshTokenInvalidCode = 12153

// upstreamHTTPError 保留上游 HTTP 状态码；只留字符串会让调用方无法区分
// 401 拒绝与 403/5xx 瞬时失败。
type upstreamHTTPError struct {
	status  int
	headers http.Header
}

func (e *upstreamHTTPError) Error() string {
	return fmt.Sprintf("http_error: upstream %d", e.status)
}

const sessionRevokedDescription = "Session has been revoked, please login again"

type SessionRevokedError struct{}

func (SessionRevokedError) Error() string { return sessionRevokedDescription }

func IsSessionRevoked(status int, headers http.Header) bool {
	if status != http.StatusUnauthorized {
		return false
	}
	for key, values := range headers {
		if !strings.EqualFold(key, "WWW-Authenticate") {
			continue
		}
		for _, value := range values {
			parts, ok := splitAuthHeader(value)
			if !ok {
				continue
			}
			for i := 0; i+1 < len(parts); i++ {
				if strings.EqualFold(strings.TrimSpace(parts[i]), `Bearer error="invalid_token"`) &&
					strings.EqualFold(strings.TrimSpace(parts[i+1]), `error_description="`+sessionRevokedDescription+`"`) {
					return true
				}
			}
		}
	}
	return false
}

func splitAuthHeader(value string) ([]string, bool) {
	var parts []string
	start, quoted, escaped := 0, false, false
	for i := 0; i < len(value); i++ {
		if quoted {
			if escaped {
				escaped = false
			} else if value[i] == '\\' {
				escaped = true
			} else if value[i] == '"' {
				quoted = false
			}
		} else if value[i] == '"' {
			quoted = true
		} else if value[i] == ',' {
			parts = append(parts, value[start:i])
			start = i + 1
		}
	}
	if quoted || escaped {
		return nil, false
	}
	return append(parts, value[start:]), true
}

// RefreshRejectedError 表示上游以业务码 12153 和明确失效判词拒绝 refresh 凭据。
// 裸 HTTP 401 可能来自网关，不能据此映射宿主终止码。
type RefreshRejectedError struct {
	HTTPStatus int
	Message    string
}

func (e *RefreshRejectedError) Error() string { return e.Message }
