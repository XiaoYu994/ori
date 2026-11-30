package httpx

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"

	"go.opentelemetry.io/otel/trace"

	"ori/internal/platform/logx"
)

// 通用基础设施与 HTTP 协议级错误码，供全部服务进程复用。
const (
	CodeInvalidRequest    = "INVALID_REQUEST"
	CodePayloadTooLarge   = "PAYLOAD_TOO_LARGE"
	CodeMethodNotAllowed  = "METHOD_NOT_ALLOWED"
	CodeRequestTimeout    = "REQUEST_TIMEOUT"
	CodeUnauthorized      = "UNAUTHORIZED"
	CodeForbidden         = "FORBIDDEN"
	CodeNotFound          = "NOT_FOUND"
	CodeConflict          = "CONFLICT"
	CodeRateLimitExceeded = "RATE_LIMIT_EXCEEDED"
	CodeServiceOverloaded = "SERVICE_OVERLOADED"
	CodeInternalError     = "INTERNAL_ERROR"
)

/*
APIError 表示 HTTP 协议边界的扁平结构化错误值对象。
Status 与 Cause 仅用于响应状态码输出与内部日志排障，绝不序列化到 HTTP JSON 响应体。
*/
type APIError struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
	Cause   error          `json:"-"`
}

// NewAPIError 构造携带 HTTP 状态码、稳定错误码与人类可读提示的结构化错误。
func NewAPIError(status int, code, message string) *APIError {
	return &APIError{
		Status:  status,
		Code:    code,
		Message: message,
	}
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s (%s): %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap 暴露内部 Cause，保持与 errors.Is / errors.As / errors.AsType 兼容。
func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// WithField 返回克隆副本并在 details 中附带单个出错字段名，供前端精准高亮输入框。
func (e *APIError) WithField(field string) *APIError {
	if e == nil || field == "" {
		return e
	}
	return e.WithDetails(map[string]any{"field": field})
}

// WithDetails 返回克隆副本并合并附加结构化上下文字段。
func (e *APIError) WithDetails(details map[string]any) *APIError {
	if e == nil || len(details) == 0 {
		return e
	}
	next := *e
	if e.Details != nil {
		next.Details = maps.Clone(e.Details)
	} else {
		next.Details = make(map[string]any, len(details))
	}
	maps.Copy(next.Details, details)
	return &next
}

// WithCause 返回克隆副本并挂载内部根因错误（仅记入日志与链路追踪，不对外输出）。
func (e *APIError) WithCause(err error) *APIError {
	if e == nil || err == nil {
		return e
	}
	next := *e
	next.Cause = err
	return &next
}

// WriteAPIError 按统一 {code, message, details?} 契约写出 HTTP 错误响应，并将错误码与根因同步到请求宽事件和当前 Span。
func WriteAPIError(logger *slog.Logger, ctx context.Context, w http.ResponseWriter, apiErr *APIError) {
	if apiErr == nil {
		apiErr = NewAPIError(http.StatusInternalServerError, CodeInternalError, "internal error")
	}
	status := apiErr.Status
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusInternalServerError
	}
	code := apiErr.Code
	if code == "" {
		code = CodeInternalError
	}
	msg := apiErr.Message
	if msg == "" {
		msg = "internal error"
	}
	payload := APIError{
		Code:    code,
		Message: msg,
		Details: maps.Clone(apiErr.Details),
	}
	if logger == nil {
		logger = slog.Default()
	}
	logx.SetErrorCode(ctx, code)
	if apiErr.Cause != nil {
		logx.SetErrorCause(ctx, apiErr.Cause)
		trace.SpanFromContext(ctx).RecordError(apiErr.Cause)
	}
	WriteJSON(logger, ctx, w, status, payload)
}
