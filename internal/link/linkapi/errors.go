package linkapi

import (
	"errors"
	"net/http"

	"ori/internal/console"
	"ori/internal/link"
	"ori/internal/platform/httpx"
)

// 短链、标签与自定义域名管理模块暴露给 OpenAPI 契约的机器可读错误码。
const (
	CodeLinkNotFound           = "LINK_NOT_FOUND"
	CodeLinkBanned             = "LINK_BANNED"
	CodeLinkQuotaExceeded      = "LINK_QUOTA_EXCEEDED"
	CodeLinkVersionConflict    = "LINK_VERSION_CONFLICT"
	CodeLinkCodeConflict       = "LINK_CODE_CONFLICT"
	CodeLinkCodeAmbiguous      = "LINK_CODE_AMBIGUOUS"
	CodeInvalidCode            = "INVALID_CODE"
	CodeInvalidURL             = "INVALID_URL"
	CodeInvalidTitle           = "INVALID_TITLE"
	CodeInvalidTagIDs          = "INVALID_TAG_IDS"
	CodeInvalidExpectedVersion = "INVALID_EXPECTED_VERSION"

	CodeInvalidDomainID     = "INVALID_DOMAIN_ID"
	CodeInvalidDomainHost   = "INVALID_DOMAIN_HOST"
	CodeDomainNotFound      = "DOMAIN_NOT_FOUND"
	CodeDomainNotVerified   = "DOMAIN_NOT_VERIFIED"
	CodeDomainConflict      = "DOMAIN_CONFLICT"
	CodeDomainLimitExceeded = "DOMAIN_LIMIT_EXCEEDED"
	CodeDomainInUse         = "DOMAIN_IN_USE"
	CodeDomainReserved      = "DOMAIN_RESERVED"

	CodeTagNotFound      = "TAG_NOT_FOUND"
	CodeTagConflict      = "TAG_CONFLICT"
	CodeTagLimitExceeded = "TAG_LIMIT_EXCEEDED"
	CodeInvalidTagName   = "INVALID_TAG_NAME"
	CodeInvalidTagColor  = "INVALID_TAG_COLOR"

	// ANALYTICS_DISABLED 归属 analytics 模块 ErrorCodes()，此处仅用于按点击排序退回时的错误映射。
	codeAnalyticsDisabled = "ANALYTICS_DISABLED"
)

// LinkErrorCodes 返回核心短链模块向 OpenAPI 契约暴露的稳定错误码。
func LinkErrorCodes() []string {
	return []string{
		CodeInvalidCode,
		CodeInvalidExpectedVersion,
		CodeInvalidTagIDs,
		CodeInvalidTitle,
		CodeInvalidURL,
		CodeLinkBanned,
		CodeLinkCodeAmbiguous,
		CodeLinkCodeConflict,
		CodeLinkNotFound,
		CodeLinkQuotaExceeded,
		CodeLinkVersionConflict,
	}
}

// TagErrorCodes 返回短链标签模块向 OpenAPI 契约暴露的稳定错误码。
func TagErrorCodes() []string {
	return []string{
		CodeInvalidTagColor,
		CodeInvalidTagName,
		CodeTagConflict,
		CodeTagLimitExceeded,
		CodeTagNotFound,
	}
}

// DomainErrorCodes 返回自定义品牌域名模块向 OpenAPI 契约暴露的稳定错误码。
func DomainErrorCodes() []string {
	return []string{
		CodeDomainConflict,
		CodeDomainInUse,
		CodeDomainLimitExceeded,
		CodeDomainNotFound,
		CodeDomainNotVerified,
		CodeDomainReserved,
		CodeInvalidDomainHost,
		CodeInvalidDomainID,
	}
}

var sharedErrorMapper = console.NewErrorMapper(MapError)

// MapError 将短链、标签与域名领域错误映射为结构化 HTTP 错误，供控制台错误映射链及批量操作共用。
func MapError(err error) (*httpx.APIError, bool) {
	if err == nil {
		return nil, false
	}
	if verr, ok := errors.AsType[*link.ValidationError](err); ok {
		return mapValidationError(verr), true
	}

	switch {
	case errors.Is(err, link.ErrNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeLinkNotFound, "link not found"), true
	case errors.Is(err, link.ErrBanned):
		return httpx.NewAPIError(http.StatusForbidden, CodeLinkBanned, link.ErrBanned.Error()), true
	case errors.Is(err, link.ErrQuotaExceeded):
		return httpx.NewAPIError(http.StatusForbidden, CodeLinkQuotaExceeded, link.ErrQuotaExceeded.Error()), true
	case errors.Is(err, link.ErrVersionConflict):
		return httpx.NewAPIError(http.StatusConflict, CodeLinkVersionConflict, link.ErrVersionConflict.Error()), true
	case errors.Is(err, link.ErrURLChanged):
		return httpx.NewAPIError(http.StatusConflict, console.CodeConflict, link.ErrURLChanged.Error()), true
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
		return console.InvalidFieldError(CodeDomainReserved, link.ErrDomainReserved.Error(), "host"), true
	case errors.Is(err, link.ErrAnalyticsDisabled):
		return httpx.NewAPIError(http.StatusBadRequest, codeAnalyticsDisabled, link.ErrAnalyticsDisabled.Error()), true
	case errors.Is(err, link.ErrTagNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeTagNotFound, link.ErrTagNotFound.Error()), true
	case errors.Is(err, link.ErrTagConflict):
		return httpx.NewAPIError(http.StatusConflict, CodeTagConflict, link.ErrTagConflict.Error()).WithField("name"), true
	case errors.Is(err, link.ErrTagLimitExceeded):
		return httpx.NewAPIError(http.StatusForbidden, CodeTagLimitExceeded, link.ErrTagLimitExceeded.Error()), true
	case errors.Is(err, link.ErrInvalidTagIDs):
		return httpx.NewAPIError(http.StatusBadRequest, CodeInvalidTagIDs, link.ErrInvalidTagIDs.Error()).WithField("tag_ids"), true
	default:
		return nil, false
	}
}

func mapValidationError(verr *link.ValidationError) *httpx.APIError {
	code := console.CodeInvalidRequest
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
		code = console.CodeInvalidExpiresAt
	case "tag_ids":
		code = CodeInvalidTagIDs
	case "name":
		code = CodeInvalidTagName
	case "color":
		code = CodeInvalidTagColor
	}
	return httpx.NewAPIError(http.StatusBadRequest, code, verr.Error()).WithField(verr.Field)
}
