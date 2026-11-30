package wbauth

import "fmt"

// refreshTokenInvalidCode 是上游表示 refresh token 已失效的业务码。
const refreshTokenInvalidCode = 12153

// upstreamHTTPError 保留上游 HTTP 状态码；只留字符串会让调用方无法区分
// 401 拒绝与 403/5xx 瞬时失败。
type upstreamHTTPError struct {
	status int
}

func (e *upstreamHTTPError) Error() string {
	return fmt.Sprintf("http_error: upstream %d", e.status)
}

// RefreshRejectedError 表示上游明确拒绝 refresh 凭据（HTTP 401 或业务码 12153）。
// RPC 边界据此映射宿主的终止码；403/5xx/传输错误/未知业务码必须保持普通失败。
type RefreshRejectedError struct {
	HTTPStatus int
	Message    string
}

func (e *RefreshRejectedError) Error() string { return e.Message }
