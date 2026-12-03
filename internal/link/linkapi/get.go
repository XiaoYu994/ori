package linkapi

import (
	"log/slog"
	"net/http"

	"ori/internal/console"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

/*
handleGet 返回单条详情，包含已过期、已停用和已封禁的链接；被封禁的链接只读。
不存在和其他租户的链接都返回 404，不透露链接是否存在。
*/
func (h *linkHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.get")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	code, ok := validLinkCode(h.logger, w, r)
	if !ok {
		return
	}
	domainID, err := parseOptionalDomainID(r.URL.Query().Get("domain_id"))
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "parse domain_id", err)
		return
	}
	logx.SetResource(r.Context(), "link", code)

	got, err := h.admin.GetForTenant(r.Context(), p.Tenant.ID, code, domainID)
	if err != nil {
		h.handleAdminStoreError(w, r, "get link", err, code)
		return
	}
	w.Header().Set("ETag", formatLinkETag(got.Version))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newLinkResponse(*got, h.analyticsEnabled))
}

/*
validLinkCode 取出路径里的短码并校验格式。
管理接口对非法短码也按 404 处理，避免无意义的数据库查询。
*/
func validLinkCode(logger *slog.Logger, w http.ResponseWriter, r *http.Request) (string, bool) {
	code := r.PathValue("code")
	if !link.ValidLookupCode(code) {
		writeLinkNotFound(logger, r, w)
		return "", false
	}
	return code, true
}

// writeLinkNotFound 统一管理接口找不到或无权访问时的 404 正文，不区分不存在、已下线和其他租户。
func writeLinkNotFound(logger *slog.Logger, r *http.Request, w http.ResponseWriter) {
	httpx.WriteError(logger, r.Context(), w, http.StatusNotFound, console.CodeLinkNotFound, "link not found")
}
