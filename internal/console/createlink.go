package console

import (
	"errors"
	"net/http"
	"time"

	"shortlink/internal/httpx"
	"shortlink/internal/identity"
	"shortlink/internal/link"
)

type createLinkRequest struct {
	URL       string     `json:"url"`
	Title     string     `json:"title"`
	ExpiresAt *time.Time `json:"expires_at"`
	TagIDs    []int64    `json:"tag_ids"`
}

/*
handleCreate 解析并校验 JSON 请求体，创建短链后返回 201、Location 与 ETag。
请求体先限制大小并整体解码，避免只读到第一个 JSON 值就放过尾部内容。
*/
func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}

	body, ok := readSmallRequestBody(s.logger, w, r)
	if !ok {
		return
	}

	req, err := decodeCreateRequest(body)
	if err != nil {
		if isJSONFieldError(err, "title") {
			httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, "invalid title")
			return
		}
		if isJSONFieldError(err, "tag_ids") {
			httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, "invalid tag_ids")
			return
		}
		httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, expiresAtDecodeMessage(err))
		return
	}

	l, err := link.NewLink(req.URL, req.ExpiresAt)
	if err != nil {
		if verr, ok := errors.AsType[*link.ValidationError](err); ok {
			httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, verr.Error())
			return
		}
		s.logger.ErrorContext(r.Context(), "new link", "err", err)
		httpx.WriteError(s.logger, r.Context(), w, http.StatusInternalServerError, "internal error")
		return
	}

	title, err := link.ValidateTitle(req.Title)
	if err != nil {
		if verr, ok := errors.AsType[*link.ValidationError](err); ok {
			httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, verr.Error())
			return
		}
		s.logger.ErrorContext(r.Context(), "validate title", "err", err)
		httpx.WriteError(s.logger, r.Context(), w, http.StatusInternalServerError, "internal error")
		return
	}
	l.Title = title

	tagIDs, err := link.NormalizeTagIDs(req.TagIDs, link.MaxTagsPerLink)
	if err != nil {
		if verr, ok := errors.AsType[*link.ValidationError](err); ok {
			httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, verr.Error())
			return
		}
		s.logger.ErrorContext(r.Context(), "validate tag_ids", "err", err)
		httpx.WriteError(s.logger, r.Context(), w, http.StatusInternalServerError, "internal error")
		return
	}
	l.TagIDs = tagIDs

	// 租户与创建者来自鉴权中间件，不能从请求体传入。
	p, ok := principalOrInternalError(s.logger, w, r)
	if !ok {
		return
	}
	l.TenantID = p.Tenant.ID
	if p.ActorKind == identity.ActorUser && p.ActorID > 0 {
		uid := p.ActorID
		l.CreatedBy = &uid
	}

	if err := s.store.Create(r.Context(), l); err != nil {
		/*
			配额是租户策略，不是存储故障：403 告诉调用方链接本身没问题，本月额度用完了，删除链接也换不回来。
			用哨兵错误的文本，不把存储层包了一层的内部前缀暴露给客户端。
		*/
		if errors.Is(err, link.ErrQuotaExceeded) {
			httpx.WriteError(s.logger, r.Context(), w, http.StatusForbidden, link.ErrQuotaExceeded.Error())
			return
		}
		if errors.Is(err, link.ErrInvalidTagIDs) {
			httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, link.ErrInvalidTagIDs.Error())
			return
		}
		httpx.HandleStoreError(s.logger, w, r, "create link", err)
		return
	}

	w.Header().Set("Location", redirectPrefix+l.Code)
	w.Header().Set("ETag", formatLinkETag(l.Version))
	httpx.WriteJSON(s.logger, r.Context(), w, http.StatusCreated, newCreatedLinkResponse(l, nil, s.hasModule(ModuleAnalytics)))
}

// decodeCreateRequest 按严格模式解码创建短链请求，未知字段（例如拼错的 expire_at）会被拒绝。
func decodeCreateRequest(body []byte) (createLinkRequest, error) {
	var req createLinkRequest
	if err := decodeStrict(body, &req); err != nil {
		return createLinkRequest{}, err
	}
	return req, nil
}
