package console

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// 控制台全量机器可读错误码，与 api/openapi.yaml 中 components.schemas.ErrorCode 一一对应。
const (
	CodeInvalidRequest           = httpx.CodeInvalidRequest
	CodePayloadTooLarge          = httpx.CodePayloadTooLarge
	CodeMethodNotAllowed         = httpx.CodeMethodNotAllowed
	CodeRequestTimeout           = httpx.CodeRequestTimeout
	CodeUnauthorized             = httpx.CodeUnauthorized
	CodeForbidden                = httpx.CodeForbidden
	CodeNotFound                 = httpx.CodeNotFound
	CodeConflict                 = httpx.CodeConflict
	CodeRateLimitExceeded        = httpx.CodeRateLimitExceeded
	CodeServiceOverloaded        = httpx.CodeServiceOverloaded
	CodeInternalError            = httpx.CodeInternalError
	CodeCSRFRejected             = "CSRF_REJECTED"
	CodeAuthenticationFailed     = "AUTHENTICATION_FAILED"
	CodeProviderUnavailable      = "PROVIDER_UNAVAILABLE"
	CodeInvalidLoginState        = "INVALID_LOGIN_STATE"
	CodeMissingAuthorizationCode = "MISSING_AUTHORIZATION_CODE"
	CodeInvalidReturnTo          = "INVALID_RETURN_TO"
	CodeInvalidEmail             = "INVALID_EMAIL"
	CodeInvalidPhone             = "INVALID_PHONE"
	CodeOTPInvalid               = "OTP_INVALID"
	CodeOTPCooldown              = "OTP_COOLDOWN"
	CodeOTPRateLimited           = "OTP_RATE_LIMITED"
	CodeInvalidExternalIdentity  = "INVALID_EXTERNAL_IDENTITY"
	CodeInvalidUserName          = "INVALID_USER_NAME"
	CodeIdentityAlreadyBound     = "IDENTITY_ALREADY_BOUND"
	CodeIdentityNotFound         = "IDENTITY_NOT_FOUND"
	CodeLastIdentityRequired     = "LAST_IDENTITY_REQUIRED"
	CodeSessionNotFound          = "SESSION_NOT_FOUND"
	CodeCannotRevokeCurrentSess  = "CANNOT_REVOKE_CURRENT_SESSION"
	CodeInvalidOrgHeader         = "INVALID_ORG_HEADER"
	CodeOrgNotFound              = "ORG_NOT_FOUND"
	CodeInvalidOrgName           = "INVALID_ORG_NAME"
	CodeOrgLimitExceeded         = "ORG_LIMIT_EXCEEDED"
	CodeMemberNotFound           = "MEMBER_NOT_FOUND"
	CodeMemberForbidden          = "MEMBER_FORBIDDEN"
	CodeInvalidRole              = "INVALID_ROLE"
	CodeLastOwnerRequired        = "LAST_OWNER_REQUIRED"
	CodeInvitationNotFound       = "INVITATION_NOT_FOUND"
	CodeInvitationInvalid        = "INVITATION_INVALID"
	CodeInvitationExpired        = "INVITATION_EXPIRED"
	CodeInvitationPending        = "INVITATION_PENDING"
	CodeInvitationNotPending     = "INVITATION_NOT_PENDING"
	CodeInvitationEmailMismatch  = "INVITATION_EMAIL_MISMATCH"
	CodeInvalidExpiresAt         = "INVALID_EXPIRES_AT"
	CodeAPIKeyNotFound           = "API_KEY_NOT_FOUND"
	CodeAPIKeyRevoked            = "API_KEY_REVOKED"
	CodeInvalidAPIKeyName        = "INVALID_API_KEY_NAME"
	CodeInvalidAPIKeyScope       = "INVALID_API_KEY_SCOPE"
	CodeLinkNotFound             = "LINK_NOT_FOUND"
	CodeLinkBanned               = "LINK_BANNED"
	CodeLinkQuotaExceeded        = "LINK_QUOTA_EXCEEDED"
	CodeLinkVersionConflict      = "LINK_VERSION_CONFLICT"
	CodeLinkCodeConflict         = "LINK_CODE_CONFLICT"
	CodeLinkCodeAmbiguous        = "LINK_CODE_AMBIGUOUS"
	CodeInvalidCode              = "INVALID_CODE"
	CodeInvalidURL               = "INVALID_URL"
	CodeInvalidTitle             = "INVALID_TITLE"
	CodeInvalidTagIDs            = "INVALID_TAG_IDS"
	CodeInvalidExpectedVersion   = "INVALID_EXPECTED_VERSION"
	CodeInvalidDomainID          = "INVALID_DOMAIN_ID"
	CodeInvalidDomainHost        = "INVALID_DOMAIN_HOST"
	CodeDomainNotFound           = "DOMAIN_NOT_FOUND"
	CodeDomainNotVerified        = "DOMAIN_NOT_VERIFIED"
	CodeDomainConflict           = "DOMAIN_CONFLICT"
	CodeDomainLimitExceeded      = "DOMAIN_LIMIT_EXCEEDED"
	CodeDomainInUse              = "DOMAIN_IN_USE"
	CodeDomainReserved           = "DOMAIN_RESERVED"
	CodeTagNotFound              = "TAG_NOT_FOUND"
	CodeTagConflict              = "TAG_CONFLICT"
	CodeTagLimitExceeded         = "TAG_LIMIT_EXCEEDED"
	CodeInvalidTagName           = "INVALID_TAG_NAME"
	CodeInvalidTagColor          = "INVALID_TAG_COLOR"
	CodeAnalyticsDisabled        = "ANALYTICS_DISABLED"
	CodeInvalidIdempotencyKey    = "INVALID_IDEMPOTENCY_KEY"
	CodeIdempotencyInProgress    = "IDEMPOTENCY_IN_PROGRESS"
	CodeIdempotencyKeyReused     = "IDEMPOTENCY_KEY_REUSED"
)

var allErrorCodes = []string{
	CodeAnalyticsDisabled,
	CodeAPIKeyNotFound,
	CodeAPIKeyRevoked,
	CodeAuthenticationFailed,
	CodeCSRFRejected,
	CodeCannotRevokeCurrentSess,
	CodeConflict,
	CodeDomainConflict,
	CodeDomainInUse,
	CodeDomainLimitExceeded,
	CodeDomainNotFound,
	CodeDomainNotVerified,
	CodeDomainReserved,
	CodeForbidden,
	CodeIdempotencyInProgress,
	CodeIdempotencyKeyReused,
	CodeIdentityAlreadyBound,
	CodeIdentityNotFound,
	CodeInternalError,
	CodeInvalidAPIKeyName,
	CodeInvalidAPIKeyScope,
	CodeInvalidCode,
	CodeInvalidDomainHost,
	CodeInvalidDomainID,
	CodeInvalidEmail,
	CodeInvalidExpectedVersion,
	CodeInvalidExpiresAt,
	CodeInvalidExternalIdentity,
	CodeInvalidIdempotencyKey,
	CodeInvalidLoginState,
	CodeInvalidOrgHeader,
	CodeInvalidOrgName,
	CodeInvalidPhone,
	CodeInvalidRequest,
	CodeInvalidReturnTo,
	CodeInvalidRole,
	CodeInvalidTagColor,
	CodeInvalidTagIDs,
	CodeInvalidTagName,
	CodeInvalidTitle,
	CodeInvalidURL,
	CodeInvalidUserName,
	CodeInvitationEmailMismatch,
	CodeInvitationExpired,
	CodeInvitationInvalid,
	CodeInvitationNotFound,
	CodeInvitationNotPending,
	CodeInvitationPending,
	CodeLastIdentityRequired,
	CodeLastOwnerRequired,
	CodeLinkBanned,
	CodeLinkCodeAmbiguous,
	CodeLinkCodeConflict,
	CodeLinkNotFound,
	CodeLinkQuotaExceeded,
	CodeLinkVersionConflict,
	CodeMemberForbidden,
	CodeMemberNotFound,
	CodeMethodNotAllowed,
	CodeMissingAuthorizationCode,
	CodeNotFound,
	CodeOTPCooldown,
	CodeOTPInvalid,
	CodeOTPRateLimited,
	CodeOrgLimitExceeded,
	CodeOrgNotFound,
	CodePayloadTooLarge,
	CodeProviderUnavailable,
	CodeRateLimitExceeded,
	CodeRequestTimeout,
	CodeServiceOverloaded,
	CodeSessionNotFound,
	CodeTagConflict,
	CodeTagLimitExceeded,
	CodeTagNotFound,
	CodeUnauthorized,
}

// AllErrorCodes 返回全部稳定错误码的有序副本，供 OpenAPI 契约测试与前端类型生成校对。
func AllErrorCodes() []string {
	out := slices.Clone(allErrorCodes)
	slices.Sort(out)
	return slices.Compact(out)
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
WriteMappedError 按固定三步把领域或协议错误收口到统一 {code, message, details} 响应：
1. 若已是 *httpx.APIError（显式覆盖或解码阶段构建），直接写出并在 >=500 时将 op 与根因注入宽事件（未挂载宽事件时回退直接记日志）；
2. 否则查集中领域错误映射表 mapDomainError（>=500 时同样挂载原始 err 为 Cause）；
3. 未命中则交由 httpx.HandleStoreError 处理客户端取消、504 超时、503 过载与 500 兜底。
*/
func WriteMappedError(logger *slog.Logger, w http.ResponseWriter, r *http.Request, op string, err error, attrs ...any) {
	if httpx.IsClientGone(logger, r) {
		return
	}
	ctx := r.Context()
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		if apiErr.Status >= http.StatusInternalServerError {
			if logx.RequestEventFrom(ctx) != nil {
				logx.SetOp(ctx, op)
				httpx.AddEventAnyAttrs(ctx, attrs...)
			} else {
				args := append([]any{"code", apiErr.Code, "err", apiErr}, attrs...)
				logger.ErrorContext(ctx, op, args...)
			}
		}
		httpx.WriteAPIError(logger, ctx, w, apiErr)
		return
	}
	if mapped, ok := mapDomainError(err); ok {
		if mapped.Status >= http.StatusInternalServerError {
			mapped = mapped.WithCause(err)
			if logx.RequestEventFrom(ctx) != nil {
				logx.SetOp(ctx, op)
				httpx.AddEventAnyAttrs(ctx, attrs...)
			} else {
				args := append([]any{"code", mapped.Code, "err", err}, attrs...)
				logger.ErrorContext(ctx, op, args...)
			}
		}
		httpx.WriteAPIError(logger, ctx, w, mapped)
		return
	}
	httpx.HandleStoreError(logger, w, r, op, err, attrs...)
}

// MapDomainError 将核心领域错误映射为结构化 HTTP 错误，供批量操作部分成功项转换错误码。
func MapDomainError(err error) (*httpx.APIError, bool) {
	return mapDomainError(err)
}

func mapDomainError(err error) (*httpx.APIError, bool) {
	if err == nil {
		return nil, false
	}
	if verr, ok := errors.AsType[*link.ValidationError](err); ok {
		return mapLinkValidationError(verr), true
	}

	switch {
	// link 领域错误
	case errors.Is(err, link.ErrNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeLinkNotFound, "link not found"), true
	case errors.Is(err, link.ErrBanned):
		return httpx.NewAPIError(http.StatusForbidden, CodeLinkBanned, link.ErrBanned.Error()), true
	case errors.Is(err, link.ErrQuotaExceeded):
		return httpx.NewAPIError(http.StatusForbidden, CodeLinkQuotaExceeded, link.ErrQuotaExceeded.Error()), true
	case errors.Is(err, link.ErrVersionConflict):
		return httpx.NewAPIError(http.StatusConflict, CodeLinkVersionConflict, link.ErrVersionConflict.Error()), true
	case errors.Is(err, link.ErrURLChanged):
		return httpx.NewAPIError(http.StatusConflict, CodeConflict, link.ErrURLChanged.Error()), true
	case errors.Is(err, link.ErrCodeConflict):
		return httpx.NewAPIError(http.StatusConflict, CodeLinkCodeConflict, link.ErrCodeConflict.Error()).WithField("code"), true
	case errors.Is(err, link.ErrAmbiguousCode):
		return httpx.NewAPIError(http.StatusConflict, CodeLinkCodeAmbiguous, link.ErrAmbiguousCode.Error()), true
	case errors.Is(err, link.ErrDomainNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeDomainNotFound, link.ErrDomainNotFound.Error()), true
	case errors.Is(err, link.ErrDomainNotVerified):
		return httpx.NewAPIError(http.StatusConflict, CodeDomainNotVerified, link.ErrDomainNotVerified.Error()).WithField("domain_id"), true
	case errors.Is(err, link.ErrDomainConflict):
		return httpx.NewAPIError(http.StatusConflict, CodeDomainConflict, link.ErrDomainConflict.Error()).WithField("host"), true
	case errors.Is(err, link.ErrDomainLimitExceeded):
		return httpx.NewAPIError(http.StatusForbidden, CodeDomainLimitExceeded, link.ErrDomainLimitExceeded.Error()), true
	case errors.Is(err, link.ErrDomainInUse):
		return httpx.NewAPIError(http.StatusConflict, CodeDomainInUse, link.ErrDomainInUse.Error()), true
	case errors.Is(err, link.ErrDomainReserved):
		return InvalidFieldError(CodeDomainReserved, link.ErrDomainReserved.Error(), "host"), true
	case errors.Is(err, link.ErrAnalyticsDisabled):
		return httpx.NewAPIError(http.StatusBadRequest, CodeAnalyticsDisabled, link.ErrAnalyticsDisabled.Error()), true
	case errors.Is(err, link.ErrTagNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeTagNotFound, link.ErrTagNotFound.Error()), true
	case errors.Is(err, link.ErrTagConflict):
		return httpx.NewAPIError(http.StatusConflict, CodeTagConflict, link.ErrTagConflict.Error()).WithField("name"), true
	case errors.Is(err, link.ErrTagLimitExceeded):
		return httpx.NewAPIError(http.StatusForbidden, CodeTagLimitExceeded, link.ErrTagLimitExceeded.Error()), true
	case errors.Is(err, link.ErrInvalidTagIDs):
		return httpx.NewAPIError(http.StatusBadRequest, CodeInvalidTagIDs, link.ErrInvalidTagIDs.Error()).WithField("tag_ids"), true

	// identity / auth / account / org / member / invitation / api_key / otp 领域错误
	case errors.Is(err, identity.ErrUnauthenticated), errors.Is(err, identity.ErrUserNotFound):
		return httpx.NewAPIError(http.StatusUnauthorized, CodeUnauthorized, "unauthorized"), true
	case errors.Is(err, identity.ErrAuthFailed), errors.Is(err, identity.ErrNonceMismatch):
		return httpx.NewAPIError(http.StatusUnauthorized, CodeAuthenticationFailed, identity.ErrAuthFailed.Error()), true
	case errors.Is(err, identity.ErrProviderUnavailable):
		return httpx.NewAPIError(http.StatusBadGateway, CodeProviderUnavailable, err.Error()), true
	case errors.Is(err, identity.ErrInvalidEmail):
		return InvalidFieldError(CodeInvalidEmail, identity.ErrInvalidEmail.Error(), "email"), true
	case errors.Is(err, identity.ErrInvalidPhone):
		return InvalidFieldError(CodeInvalidPhone, identity.ErrInvalidPhone.Error(), "phone"), true
	case errors.Is(err, identity.ErrOTPInvalid):
		return httpx.NewAPIError(http.StatusUnauthorized, CodeOTPInvalid, identity.ErrOTPInvalid.Error()), true
	case errors.Is(err, identity.ErrOTPCooldown):
		e := httpx.NewAPIError(http.StatusTooManyRequests, CodeOTPCooldown, identity.ErrOTPCooldown.Error())
		if d, ok := identity.OTPRetryAfter(err); ok {
			e = e.WithDetails(map[string]any{"retry_after": RetryAfterSeconds(d)})
		}
		return e, true
	case errors.Is(err, identity.ErrOTPRateLimited):
		e := httpx.NewAPIError(http.StatusTooManyRequests, CodeOTPRateLimited, identity.ErrOTPRateLimited.Error())
		if d, ok := identity.OTPRetryAfter(err); ok {
			e = e.WithDetails(map[string]any{"retry_after": RetryAfterSeconds(d)})
		}
		return e, true
	case errors.Is(err, identity.ErrInvalidOTPChannel), errors.Is(err, identity.ErrInvalidSessionTTL):
		return InvalidRequestError(err.Error()), true
	case errors.Is(err, identity.ErrInvalidExternalIdentity):
		return httpx.NewAPIError(http.StatusBadRequest, CodeInvalidExternalIdentity, identity.ErrInvalidExternalIdentity.Error()), true
	case errors.Is(err, identity.ErrInvalidUserName):
		return InvalidFieldError(CodeInvalidUserName, identity.ErrInvalidUserName.Error(), "name"), true
	case errors.Is(err, identity.ErrIdentityAlreadyBound):
		return httpx.NewAPIError(http.StatusConflict, CodeIdentityAlreadyBound, identity.ErrIdentityAlreadyBound.Error()), true
	case errors.Is(err, identity.ErrIdentityNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeIdentityNotFound, identity.ErrIdentityNotFound.Error()), true
	case errors.Is(err, identity.ErrLastIdentity):
		return httpx.NewAPIError(http.StatusConflict, CodeLastIdentityRequired, identity.ErrLastIdentity.Error()), true
	case errors.Is(err, identity.ErrSessionNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeSessionNotFound, identity.ErrSessionNotFound.Error()), true
	case errors.Is(err, identity.ErrCannotRevokeCurrentSession):
		return httpx.NewAPIError(http.StatusBadRequest, CodeCannotRevokeCurrentSess, identity.ErrCannotRevokeCurrentSession.Error()), true
	case errors.Is(err, identity.ErrOrgNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeOrgNotFound, identity.ErrOrgNotFound.Error()), true
	case errors.Is(err, identity.ErrInvalidOrgName):
		return InvalidFieldError(CodeInvalidOrgName, identity.ErrInvalidOrgName.Error(), "name"), true
	case errors.Is(err, identity.ErrOrgLimitExceeded):
		return httpx.NewAPIError(http.StatusConflict, CodeOrgLimitExceeded, identity.ErrOrgLimitExceeded.Error()), true
	case errors.Is(err, identity.ErrOrgDeleteConfirmMismatch):
		return InvalidFieldError(CodeInvalidRequest, identity.ErrOrgDeleteConfirmMismatch.Error(), "confirm_name"), true
	case errors.Is(err, identity.ErrOrgProtected):
		return httpx.NewAPIError(http.StatusForbidden, CodeForbidden, "内置演示组织不可解散，如需体验解散功能请先新建一个测试组织"), true
	case errors.Is(err, identity.ErrMemberNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeMemberNotFound, identity.ErrMemberNotFound.Error()), true
	case errors.Is(err, identity.ErrForbidden):
		return httpx.NewAPIError(http.StatusForbidden, CodeForbidden, "forbidden"), true
	case errors.Is(err, identity.ErrMemberForbidden):
		return httpx.NewAPIError(http.StatusForbidden, CodeMemberForbidden, identity.ErrMemberForbidden.Error()), true
	case errors.Is(err, identity.ErrInvalidRole):
		return InvalidFieldError(CodeInvalidRole, identity.ErrInvalidRole.Error(), "role"), true
	case errors.Is(err, identity.ErrLastOwner):
		return httpx.NewAPIError(http.StatusConflict, CodeLastOwnerRequired, identity.ErrLastOwner.Error()), true
	case errors.Is(err, identity.ErrInvitationNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeInvitationNotFound, identity.ErrInvitationNotFound.Error()), true
	case errors.Is(err, identity.ErrInvitationInvalid):
		return httpx.NewAPIError(http.StatusNotFound, CodeInvitationInvalid, identity.ErrInvitationInvalid.Error()), true
	case errors.Is(err, identity.ErrInvitationExpired):
		return httpx.NewAPIError(http.StatusGone, CodeInvitationExpired, identity.ErrInvitationExpired.Error()), true
	case errors.Is(err, identity.ErrInvitationPending):
		return httpx.NewAPIError(http.StatusConflict, CodeInvitationPending, identity.ErrInvitationPending.Error()).WithField("email"), true
	case errors.Is(err, identity.ErrInvitationNotPending):
		return httpx.NewAPIError(http.StatusConflict, CodeInvitationNotPending, identity.ErrInvitationNotPending.Error()), true
	case errors.Is(err, identity.ErrInvitationEmailMismatch):
		return httpx.NewAPIError(http.StatusForbidden, CodeInvitationEmailMismatch, identity.ErrInvitationEmailMismatch.Error()), true
	case errors.Is(err, identity.ErrInvitationExpiresNotFuture):
		return InvalidFieldError(CodeInvalidExpiresAt, identity.ErrInvitationExpiresNotFuture.Error(), "expires_at"), true
	case errors.Is(err, identity.ErrExpiresNotFuture):
		return InvalidFieldError(CodeInvalidExpiresAt, identity.ErrExpiresNotFuture.Error(), "expires_at"), true
	case errors.Is(err, identity.ErrAPIKeyNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeAPIKeyNotFound, identity.ErrAPIKeyNotFound.Error()), true
	case errors.Is(err, identity.ErrAPIKeyRevoked):
		return httpx.NewAPIError(http.StatusConflict, CodeAPIKeyRevoked, identity.ErrAPIKeyRevoked.Error()), true
	case errors.Is(err, identity.ErrInvalidAPIKeyName):
		return InvalidFieldError(CodeInvalidAPIKeyName, identity.ErrInvalidAPIKeyName.Error(), "name"), true
	case errors.Is(err, identity.ErrInvalidAPIKeyScope):
		return InvalidFieldError(CodeInvalidAPIKeyScope, identity.ErrInvalidAPIKeyScope.Error(), "scopes"), true

	// 请求期未预期超时交还 HandleStoreError
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, false
	default:
		return nil, false
	}
}

func mapLinkValidationError(verr *link.ValidationError) *httpx.APIError {
	code := CodeInvalidRequest
	switch verr.Field {
	case "code":
		code = CodeInvalidCode
	case "host":
		code = CodeInvalidDomainHost
	case "domain_id":
		code = CodeInvalidDomainID
	case "url":
		code = CodeInvalidURL
	case "title":
		code = CodeInvalidTitle
	case "expires_at":
		code = CodeInvalidExpiresAt
	case "tag_ids":
		code = CodeInvalidTagIDs
	case "name":
		code = CodeInvalidTagName
	case "color":
		code = CodeInvalidTagColor
	}
	return httpx.NewAPIError(http.StatusBadRequest, code, verr.Error()).WithField(verr.Field)
}

// RetryAfterSeconds 把限流或冷却剩余时长向上取整为至少 1 秒的 Retry-After 秒数。
func RetryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	return max(int((d+time.Second-1)/time.Second), 1)
}
