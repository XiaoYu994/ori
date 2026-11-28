package console

import (
	"log/slog"
	"net/http"

	"ori/internal/httpx"
	"ori/internal/idgen"
)

/*
handleGet 返回单条详情，包含已过期、已停用和已封禁的链接；被封禁的链接只读。
不存在和其他租户的链接都返回 404，不透露链接是否存在。
*/
func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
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

	got, err := s.admin.GetForTenant(r.Context(), p.Tenant.ID, code)
	if err != nil {
		s.handleAdminStoreError(w, r, "get link", err, code)
		return
	}
	w.Header().Set("ETag", formatLinkETag(got.Version))
	httpx.WriteJSON(s.logger, r.Context(), w, http.StatusOK, newLinkResponse(*got, s.hasModule(ModuleAnalytics)))
}

/*
validLinkCode 取出路径里的短码并校验格式。
管理接口对非法短码也按 404 处理，避免无意义的数据库查询。
*/
func (s *Server) validLinkCode(w http.ResponseWriter, r *http.Request) (string, bool) {
	return validLinkCode(s.logger, w, r)
}

func validLinkCode(logger *slog.Logger, w http.ResponseWriter, r *http.Request) (string, bool) {
	code := r.PathValue("code")
	if !idgen.ValidCode(code) {
		writeLinkNotFound(logger, r, w)
		return "", false
	}
	return code, true
}

// writeLinkNotFound 统一管理接口找不到或无权访问时的 404 正文，不区分不存在、已下线和其他租户。
func writeLinkNotFound(logger *slog.Logger, r *http.Request, w http.ResponseWriter) {
	httpx.WriteError(logger, r.Context(), w, http.StatusNotFound, CodeLinkNotFound, "link not found")
}
