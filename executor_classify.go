package main

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbexecutor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

const errorCodeUnclassifiedUnauthorized = "unclassified_unauthorized"

// executorFailure 带结构化错误码的执行器错误。
type executorFailure struct {
	code    string
	message string
	status  int
	// retryAfter 上游 Retry-After / 限流恢复提示的秒数（0=无）；经
	// errorEnvelopeRetry 传给宿主 RetryAfterSeconds，宿主映射为 Retry-After 头。
	retryAfter int
	cause      error
}

func (e *executorFailure) Error() string { return e.message }
func (e *executorFailure) Unwrap() error { return e.cause }

// classifyExecutorError 将各类错误映射为结构化 executorFailure。
func classifyExecutorError(err error) *executorFailure {
	var failure *executorFailure
	if errors.As(err, &failure) {
		return failure
	}
	var execErr *wbexecutor.ExecError
	if errors.As(err, &execErr) {
		code := execErr.Kind.String()
		status := execErr.Status
		message := execErr.Msg
		switch execErr.Kind {
		case wbexecutor.ErrGlobalQueue, wbexecutor.ErrModelMissing:
			code = pluginabi.ErrorCodeRequestScoped
		case wbexecutor.ErrModelBlocked:
			code = pluginabi.ErrorCodeModelNotFound
		case wbexecutor.ErrGatewayAuth:
			code = errorCodeUnclassifiedUnauthorized
			// CPA checks HTTP 401 before its error code and would refresh this auth.
			status = http.StatusBadGateway
			message = "upstream gateway_auth"
		case wbexecutor.ErrSessionRevoked:
			status = http.StatusBadGateway
		}
		return &executorFailure{
			code:       code,
			message:    message,
			status:     status,
			retryAfter: execErr.RetryAfterSec,
			cause:      err,
		}
	}
	if errors.Is(err, context.Canceled) {
		return &executorFailure{code: "client_canceled", message: "request canceled", status: 499, cause: err}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &executorFailure{
			code: "upstream_timeout", message: "upstream timed out",
			status: http.StatusGatewayTimeout, cause: err,
		}
	}
	if errors.Is(err, wbexecutor.ErrMissingTerminal) {
		return &executorFailure{
			code:    pluginabi.ErrorCodeStreamTruncated,
			message: scrubErrorMessage(err.Error()),
			status:  http.StatusBadGateway,
			cause:   err,
		}
	}
	return &executorFailure{code: "upstream_error", message: scrubErrorMessage(err.Error()), status: http.StatusBadGateway, cause: err}
}

// scrubErrorMessage 截断并移除可能泄露的敏感信息（Bearer token、Authorization header 等）。
func scrubErrorMessage(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = s[:200]
	}
	s = tokenScrub(s)
	lower := strings.ToLower(s)
	if i := strings.Index(lower, "authorization"); i >= 0 {
		s = s[:i] + "[REDACTED]"
	}
	return s
}
