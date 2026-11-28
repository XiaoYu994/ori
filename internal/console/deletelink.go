package console

import (
	"net/http"

	"shortlink/internal/httpx"
	"shortlink/internal/identity"
)

/*
handleDelete 将短链软删除移入回收站，成功返回 204，无响应体。
不存在、已删除和其他租户的链接返回 404；已封禁的链接返回 403。
*/
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}
	p, ok := principalOrInternalError(s.logger, w, r)
	if !ok {
		return
	}
	code, ok := s.validLinkCode(w, r)
	if !ok {
		return
	}

	if err := s.admin.Delete(r.Context(), p.Tenant.ID, code); err != nil {
		s.handleAdminStoreError(w, r, "delete link", err, code)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

/*
handleRestore 将回收站中的短链恢复为主列表可管理状态。
具备 links:read 时返回 200（附带 ETag）及恢复后的链接对象，否则返回 204。
*/
func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}
	p, ok := principalOrInternalError(s.logger, w, r)
	if !ok {
		return
	}
	code, ok := s.validLinkCode(w, r)
	if !ok {
		return
	}

	restored, err := s.admin.Restore(r.Context(), p.Tenant.ID, code)
	if err != nil {
		s.handleAdminStoreError(w, r, "restore link", err, code)
		return
	}
	if s.authz != nil && s.authz.Can(p, identity.PermLinksRead) {
		w.Header().Set("ETag", formatLinkETag(restored.Version))
		httpx.WriteJSON(s.logger, r.Context(), w, http.StatusOK, newLinkResponse(*restored, s.hasModule(ModuleAnalytics)))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

/*
handlePermanentDelete 永久物理删除已在回收站中的短链并异步触发统计清理，成功返回 204。
未软删除、不存在或其他租户返回 404；已封禁返回 403。
*/
func (s *Server) handlePermanentDelete(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}
	p, ok := principalOrInternalError(s.logger, w, r)
	if !ok {
		return
	}
	code, ok := s.validLinkCode(w, r)
	if !ok {
		return
	}

	if err := s.admin.PermanentDelete(r.Context(), p.Tenant.ID, code); err != nil {
		s.handleAdminStoreError(w, r, "permanent delete link", err, code)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
