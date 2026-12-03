package linkapi

import (
	"net/http"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

/*
handleDelete 将短链软删除移入回收站，成功返回 204，无响应体。
不存在、已删除和其他租户的链接返回 404；已封禁的链接返回 403。
*/
func (h *linkHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.delete")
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

	if _, err := h.admin.Delete(r.Context(), p.Tenant.ID, code, domainID); err != nil {
		h.handleAdminStoreError(w, r, "delete link", err, code)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

/*
handleRestore 将回收站中的短链恢复为主列表可管理状态。
具备 links:read 时返回 200（附带 ETag）及恢复后的链接对象，否则返回 204。
*/
func (h *linkHandler) handleRestore(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.restore")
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

	restored, err := h.admin.Restore(r.Context(), p.Tenant.ID, code, domainID)
	if err != nil {
		h.handleAdminStoreError(w, r, "restore link", err, code)
		return
	}
	if h.authz != nil && h.authz.Can(p, identity.PermLinksRead) {
		w.Header().Set("ETag", formatLinkETag(restored.Version))
		httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newLinkResponse(*restored, h.analyticsEnabled))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

/*
handlePermanentDelete 永久物理删除已在回收站中的短链并异步触发统计清理，成功返回 204。
未软删除、不存在或其他租户返回 404；已封禁返回 403。
*/
func (h *linkHandler) handlePermanentDelete(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.permanent_delete")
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

	if _, err := h.admin.PermanentDelete(r.Context(), p.Tenant.ID, code, domainID); err != nil {
		h.handleAdminStoreError(w, r, "permanent delete link", err, code)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
