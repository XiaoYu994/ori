package console

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// 控制台壳层（认证、CSRF、X-Org-ID、幂等与通用 HTTP）持有的核心稳定错误码。
// 其余业务域错误码由各 console.Module / AuthMethod 实现 ErrorCodeProvider 自行声明。
const (
	CodeInvalidRequest        = httpx.CodeInvalidRequest
	CodePayloadTooLarge       = httpx.CodePayloadTooLarge
	CodeMethodNotAllowed      = httpx.CodeMethodNotAllowed
	CodeRequestTimeout        = httpx.CodeRequestTimeout
	CodeUnauthorized          = httpx.CodeUnauthorized
	CodeForbidden             = httpx.CodeForbidden
	CodeNotFound              = httpx.CodeNotFound
	CodeConflict              = httpx.CodeConflict
	CodeRateLimitExceeded     = httpx.CodeRateLimitExceeded
	CodeServiceOverloaded     = httpx.CodeServiceOverloaded
	CodeInternalError         = httpx.CodeInternalError
	CodeCSRFRejected          = "CSRF_REJECTED"
	CodeInvalidReturnTo       = "INVALID_RETURN_TO"
	CodeInvalidOrgHeader      = "INVALID_ORG_HEADER"
	CodeOrgNotFound           = "ORG_NOT_FOUND"
	CodeInvalidExpiresAt      = "INVALID_EXPIRES_AT"
	CodeInvalidIdempotencyKey = "INVALID_IDEMPOTENCY_KEY"
	CodeIdempotencyInProgress = "IDEMPOTENCY_IN_PROGRESS"
	CodeIdempotencyKeyReused  = "IDEMPOTENCY_KEY_REUSED"
	CodeRegistrationClosed    = "REGISTRATION_CLOSED"
	CodeDemoSandboxRestricted = "DEMO_SANDBOX_RESTRICTED"
)

var coreErrorCodes = []string{
	CodeCSRFRejected,
	CodeConflict,
	CodeDemoSandboxRestricted,
	CodeForbidden,
	CodeIdempotencyInProgress,
	CodeIdempotencyKeyReused,
	CodeInternalError,
	CodeInvalidExpiresAt,
	CodeInvalidIdempotencyKey,
	CodeInvalidOrgHeader,
	CodeInvalidRequest,
	CodeInvalidReturnTo,
	CodeMethodNotAllowed,
	CodeNotFound,
	CodeOrgNotFound,
	CodePayloadTooLarge,
	CodeRateLimitExceeded,
	CodeRegistrationClosed,
	CodeRequestTimeout,
	CodeServiceOverloaded,
	CodeUnauthorized,
}

// AllErrorCodes 返回控制台壳层自持的核心稳定错误码有序副本，供 OpenAPI 契约测试与各模块 ErrorCodes 汇总校对。
func AllErrorCodes() []string {
	out := slices.Clone(coreErrorCodes)
	slices.Sort(out)
	return slices.Compact(out)
}

type errorMappersContextKey struct{}

func withErrorMappers(ctx context.Context, mappers []*ErrorMapper) context.Context {
	return context.WithValue(ctx, errorMappersContextKey{}, mappers)
}

func errorMappersFrom(ctx context.Context) []*ErrorMapper {
	mappers, _ := ctx.Value(errorMappersContextKey{}).([]*ErrorMapper)
	return mappers
}

// InvalidRequestError 构造通用的 400 INVALID_REQUEST 响应错误。
func InvalidRequestError(msg string) *httpx.APIError {
	return httpx.NewAPIError(http.StatusBadRequest, CodeInvalidRequest, msg)
}

// InvalidFieldError 构造附带 details.field 的 400 字段级校验错误。
func InvalidFieldError(code, msg, field string) *httpx.APIError {
	return httpx.NewAPIError(http.StatusBadRequest, code, msg).WithField(field)
}

/*
WriteMappedError 按固定四步把领域或协议错误收口到统一 {code, message, details} 响应：
1. 若已是 *httpx.APIError（显式覆盖或解码阶段构建），直接写出并在 >=500 时将 op 与根因注入宽事件（未挂载宽事件时回退直接记日志）；
2. 若根因是 context.Canceled / context.DeadlineExceeded，直接交还 httpx.HandleStoreError 避免业务映射吞掉请求超时；
3. 依次询问挂载到当前请求 context 的模块级 ErrorMapper，未命中再查壳层核心错误 mapCoreError（>=500 时同样挂载原始 err 为 Cause）；
4. 仍未命中则交由 httpx.HandleStoreError 处理 503 过载与 500 兜底。
*/
func WriteMappedError(logger *slog.Logger, w http.ResponseWriter, r *http.Request, op string, err error, attrs ...any) {
	if logger == nil {
		logger = slog.Default()
	}
	if httpx.IsClientGone(logger, r) {
		return
	}
	ctx := r.Context()
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		logErr := error(apiErr)
		if apiErr.Cause != nil {
			logErr = apiErr.Cause
		}
		writeMappedAPIError(logger, ctx, w, op, apiErr, logErr, attrs...)
		return
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		if mapped, ok := mapRegisteredError(ctx, err); ok {
			if mapped.Status >= http.StatusInternalServerError {
				mapped = mapped.WithCause(err)
			}
			writeMappedAPIError(logger, ctx, w, op, mapped, err, attrs...)
			return
		}
	}
	httpx.HandleStoreError(logger, w, r, op, err, attrs...)
}

func writeMappedAPIError(logger *slog.Logger, ctx context.Context, w http.ResponseWriter, op string, apiErr *httpx.APIError, logErr error, attrs ...any) {
	if logger == nil {
		logger = slog.Default()
	}
	if apiErr.Status >= http.StatusInternalServerError {
		if logx.RequestEventFrom(ctx) != nil {
			logx.SetOp(ctx, op)
			httpx.AddEventAnyAttrs(ctx, attrs...)
		} else {
			args := append([]any{"code", apiErr.Code, "err", logErr}, attrs...)
			logger.ErrorContext(ctx, op, args...)
		}
	}
	httpx.WriteAPIError(logger, ctx, w, apiErr)
}

func mapRegisteredError(ctx context.Context, err error) (*httpx.APIError, bool) {
	if err == nil {
		return nil, false
	}
	for _, m := range errorMappersFrom(ctx) {
		if m == nil {
			continue
		}
		if mapped, ok := m.MapError(err); ok {
			return mapped, true
		}
	}
	return mapCoreError(err)
}

func mapCoreError(err error) (*httpx.APIError, bool) {
	switch {
	case errors.Is(err, identity.ErrUnauthenticated), errors.Is(err, identity.ErrUserNotFound):
		return httpx.NewAPIError(http.StatusUnauthorized, CodeUnauthorized, "unauthorized"), true
	case errors.Is(err, identity.ErrForbidden):
		return httpx.NewAPIError(http.StatusForbidden, CodeForbidden, "forbidden"), true
	case errors.Is(err, identity.ErrRegistrationClosed):
		return httpx.NewAPIError(http.StatusForbidden, CodeRegistrationClosed, identity.ErrRegistrationClosed.Error()), true
	case errors.Is(err, identity.ErrOrgNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeOrgNotFound, identity.ErrOrgNotFound.Error()), true
	case errors.Is(err, identity.ErrInvalidSessionTTL):
		return InvalidRequestError(err.Error()), true
	case errors.Is(err, identity.ErrExpiresNotFuture):
		return InvalidFieldError(CodeInvalidExpiresAt, identity.ErrExpiresNotFuture.Error(), "expires_at"), true
	default:
		return nil, false
	}
}

// RetryAfterSeconds 把限流或冷却剩余时长向上取整为至少 1 秒的 Retry-After 秒数。
func RetryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	return max(int((d+time.Second-1)/time.Second), 1)
}
