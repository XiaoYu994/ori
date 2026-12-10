package identityapi

import (
	"errors"
	"net/http"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
)

// 身份、账号、组织、成员、邀请、API Key 与登录插件暴露给 OpenAPI 契约的机器可读错误码。
const (
	CodeAuthenticationFailed     = "AUTHENTICATION_FAILED"
	CodeProviderUnavailable      = "PROVIDER_UNAVAILABLE"
	CodeInvalidLoginState        = "INVALID_LOGIN_STATE"
	CodeMissingAuthorizationCode = "MISSING_AUTHORIZATION_CODE"
	CodeInvalidExternalIdentity  = "INVALID_EXTERNAL_IDENTITY"

	CodeInvalidEmail   = "INVALID_EMAIL"
	CodeInvalidPhone   = "INVALID_PHONE"
	CodeOTPInvalid     = "OTP_INVALID"
	CodeOTPCooldown    = "OTP_COOLDOWN"
	CodeOTPRateLimited = "OTP_RATE_LIMITED"

	CodeInvalidUserName         = "INVALID_USER_NAME"
	CodeIdentityAlreadyBound    = "IDENTITY_ALREADY_BOUND"
	CodeIdentityNotFound        = "IDENTITY_NOT_FOUND"
	CodeLastIdentityRequired    = "LAST_IDENTITY_REQUIRED"
	CodeSessionNotFound         = "SESSION_NOT_FOUND"
	CodeCannotRevokeCurrentSess = "CANNOT_REVOKE_CURRENT_SESSION"

	CodeInvalidOrgName   = "INVALID_ORG_NAME"
	CodeOrgLimitExceeded = "ORG_LIMIT_EXCEEDED"

	CodeMemberNotFound    = "MEMBER_NOT_FOUND"
	CodeMemberForbidden   = "MEMBER_FORBIDDEN"
	CodeInvalidRole       = "INVALID_ROLE"
	CodeLastOwnerRequired = "LAST_OWNER_REQUIRED"

	CodeInvitationNotFound      = "INVITATION_NOT_FOUND"
	CodeInvitationInvalid       = "INVITATION_INVALID"
	CodeInvitationExpired       = "INVITATION_EXPIRED"
	CodeInvitationPending       = "INVITATION_PENDING"
	CodeInvitationNotPending    = "INVITATION_NOT_PENDING"
	CodeInvitationEmailMismatch = "INVITATION_EMAIL_MISMATCH"

	CodeAPIKeyNotFound     = "API_KEY_NOT_FOUND"
	CodeAPIKeyRevoked      = "API_KEY_REVOKED"
	CodeInvalidAPIKeyName  = "INVALID_API_KEY_NAME"
	CodeInvalidAPIKeyScope = "INVALID_API_KEY_SCOPE"
)

// OrgErrorCodes 返回组织生命周期模块向 OpenAPI 契约暴露的稳定错误码。
func OrgErrorCodes() []string {
	return []string{
		CodeInvalidOrgName,
		CodeOrgLimitExceeded,
	}
}

// MemberErrorCodes 返回组织成员管理模块向 OpenAPI 契约暴露的稳定错误码。
func MemberErrorCodes() []string {
	return []string{
		CodeInvalidRole,
		CodeLastOwnerRequired,
		CodeMemberForbidden,
		CodeMemberNotFound,
	}
}

// InvitationErrorCodes 返回组织邀请管理模块向 OpenAPI 契约暴露的稳定错误码。
func InvitationErrorCodes() []string {
	return []string{
		CodeInvitationEmailMismatch,
		CodeInvitationExpired,
		CodeInvitationInvalid,
		CodeInvitationNotFound,
		CodeInvitationNotPending,
		CodeInvitationPending,
	}
}

// APIKeyErrorCodes 返回组织 API Key 管理模块向 OpenAPI 契约暴露的稳定错误码。
func APIKeyErrorCodes() []string {
	return []string{
		CodeAPIKeyNotFound,
		CodeAPIKeyRevoked,
		CodeInvalidAPIKeyName,
		CodeInvalidAPIKeyScope,
	}
}

// AccountErrorCodes 返回个人账号与会话治理模块向 OpenAPI 契约暴露的稳定错误码。
func AccountErrorCodes() []string {
	return []string{
		CodeCannotRevokeCurrentSess,
		CodeIdentityAlreadyBound,
		CodeIdentityNotFound,
		CodeInvalidUserName,
		CodeLastIdentityRequired,
		CodeSessionNotFound,
	}
}

// OAuthErrorCodes 返回 OAuth/OIDC 登录插件向 OpenAPI 契约暴露的稳定错误码。
func OAuthErrorCodes() []string {
	return []string{
		CodeAuthenticationFailed,
		CodeInvalidExternalIdentity,
		CodeInvalidLoginState,
		CodeMissingAuthorizationCode,
		CodeProviderUnavailable,
	}
}

// EmailOTPErrorCodes 返回邮箱验证码登录插件向 OpenAPI 契约暴露的稳定错误码。
func EmailOTPErrorCodes() []string {
	return []string{
		CodeInvalidEmail,
		CodeOTPCooldown,
		CodeOTPInvalid,
		CodeOTPRateLimited,
	}
}

// PhoneOTPErrorCodes 返回短信验证码登录插件向 OpenAPI 契约暴露的稳定错误码。
func PhoneOTPErrorCodes() []string {
	return []string{
		CodeInvalidPhone,
		CodeOTPCooldown,
		CodeOTPInvalid,
		CodeOTPRateLimited,
	}
}

var sharedErrorMapper = console.NewErrorMapper(MapError)

// MapError 将身份认证、账号、组织、成员、邀请、API Key 与 OTP 领域错误映射为结构化 HTTP 错误。
func MapError(err error) (*httpx.APIError, bool) {
	if err == nil {
		return nil, false
	}
	switch {
	case errors.Is(err, identity.ErrAuthFailed), errors.Is(err, identity.ErrNonceMismatch):
		return httpx.NewAPIError(http.StatusUnauthorized, CodeAuthenticationFailed, identity.ErrAuthFailed.Error()), true
	case errors.Is(err, identity.ErrProviderUnavailable):
		return httpx.NewAPIError(http.StatusBadGateway, CodeProviderUnavailable, identity.ErrProviderUnavailable.Error()), true
	case errors.Is(err, identity.ErrInvalidEmail):
		return console.InvalidFieldError(CodeInvalidEmail, identity.ErrInvalidEmail.Error(), "email"), true
	case errors.Is(err, identity.ErrInvalidPhone):
		return console.InvalidFieldError(CodeInvalidPhone, identity.ErrInvalidPhone.Error(), "phone"), true
	case errors.Is(err, identity.ErrOTPInvalid):
		return httpx.NewAPIError(http.StatusUnauthorized, CodeOTPInvalid, identity.ErrOTPInvalid.Error()), true
	case errors.Is(err, identity.ErrOTPCooldown):
		e := httpx.NewAPIError(http.StatusTooManyRequests, CodeOTPCooldown, identity.ErrOTPCooldown.Error())
		if d, ok := identity.OTPRetryAfter(err); ok {
			e = e.WithDetails(map[string]any{"retry_after": console.RetryAfterSeconds(d)})
		}
		return e, true
	case errors.Is(err, identity.ErrOTPRateLimited):
		e := httpx.NewAPIError(http.StatusTooManyRequests, CodeOTPRateLimited, identity.ErrOTPRateLimited.Error())
		if d, ok := identity.OTPRetryAfter(err); ok {
			e = e.WithDetails(map[string]any{"retry_after": console.RetryAfterSeconds(d)})
		}
		return e, true
	case errors.Is(err, identity.ErrInvalidOTPChannel):
		return console.InvalidRequestError(err.Error()), true
	case errors.Is(err, identity.ErrInvalidExternalIdentity):
		return httpx.NewAPIError(http.StatusBadRequest, CodeInvalidExternalIdentity, identity.ErrInvalidExternalIdentity.Error()), true
	case errors.Is(err, identity.ErrInvalidUserName):
		return console.InvalidFieldError(CodeInvalidUserName, identity.ErrInvalidUserName.Error(), "name"), true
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
	case errors.Is(err, identity.ErrInvalidOrgName):
		return console.InvalidFieldError(CodeInvalidOrgName, identity.ErrInvalidOrgName.Error(), "name"), true
	case errors.Is(err, identity.ErrOrgLimitExceeded):
		return httpx.NewAPIError(http.StatusConflict, CodeOrgLimitExceeded, identity.ErrOrgLimitExceeded.Error()), true
	case errors.Is(err, identity.ErrOrgDeleteConfirmMismatch):
		return console.InvalidFieldError(console.CodeInvalidRequest, identity.ErrOrgDeleteConfirmMismatch.Error(), "confirm_name"), true
	case errors.Is(err, identity.ErrOrgProtected):
		return httpx.NewAPIError(http.StatusForbidden, console.CodeDemoSandboxRestricted, identity.ErrOrgProtected.Error()), true
	case errors.Is(err, identity.ErrMemberNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeMemberNotFound, identity.ErrMemberNotFound.Error()), true
	case errors.Is(err, identity.ErrMemberForbidden):
		return httpx.NewAPIError(http.StatusForbidden, CodeMemberForbidden, identity.ErrMemberForbidden.Error()), true
	case errors.Is(err, identity.ErrInvalidRole):
		return console.InvalidFieldError(CodeInvalidRole, identity.ErrInvalidRole.Error(), "role"), true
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
		return console.InvalidFieldError(console.CodeInvalidExpiresAt, identity.ErrInvitationExpiresNotFuture.Error(), "expires_at"), true
	case errors.Is(err, identity.ErrAPIKeyNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeAPIKeyNotFound, identity.ErrAPIKeyNotFound.Error()), true
	case errors.Is(err, identity.ErrAPIKeyRevoked):
		return httpx.NewAPIError(http.StatusConflict, CodeAPIKeyRevoked, identity.ErrAPIKeyRevoked.Error()), true
	case errors.Is(err, identity.ErrInvalidAPIKeyName):
		return console.InvalidFieldError(CodeInvalidAPIKeyName, identity.ErrInvalidAPIKeyName.Error(), "name"), true
	case errors.Is(err, identity.ErrInvalidAPIKeyScope):
		return console.InvalidFieldError(CodeInvalidAPIKeyScope, identity.ErrInvalidAPIKeyScope.Error(), "scopes"), true
	default:
		return nil, false
	}
}
