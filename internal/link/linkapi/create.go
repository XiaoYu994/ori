package linkapi

import (
	"log/slog"
	"net/http"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

type createLinkRequest struct {
	URL       string     `json:"url"`
	Code      string     `json:"code"`
	DomainID  *int64     `json:"domain_id"`
	Title     string     `json:"title"`
	ExpiresAt *time.Time `json:"expires_at"`
	TagIDs    []int64    `json:"tag_ids"`
}

/*
handleCreate 解析并校验 JSON 请求体，创建短链后返回 201、Location 与 ETag。
请求体先限制大小并整体解码，避免只读到第一个 JSON 值就放过尾部内容。
*/
func (h *linkHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.create")

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}

	req, err := decodeCreateRequest(body)
	if err != nil {
		var apiErr *httpx.APIError
		switch {
		case console.IsJSONFieldError(err, "code"):
			apiErr = console.InvalidFieldError(CodeInvalidCode, "invalid code", "code")
		case console.IsJSONFieldError(err, "domain_id"):
			apiErr = console.InvalidFieldError(CodeInvalidDomainID, "invalid domain_id", "domain_id")
		case console.IsJSONFieldError(err, "title"):
			apiErr = console.InvalidFieldError(CodeInvalidTitle, "invalid title", "title")
		case console.IsJSONFieldError(err, "tag_ids"):
			apiErr = console.InvalidFieldError(CodeInvalidTagIDs, "invalid tag_ids", "tag_ids")
		default:
			apiErr = console.DecodeExpiresAtError(err)
		}
		httpx.WriteAPIError(h.logger, r.Context(), w, apiErr)
		return
	}

	if req.DomainID != nil && *req.DomainID <= 0 {
		httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidFieldError(CodeInvalidDomainID, "invalid domain_id", "domain_id"))
		return
	}

	var customCode string
	if req.Code != "" {
		slug, slugErr := link.ValidateCustomSlug(req.Code)
		if slugErr != nil {
			console.WriteMappedError(h.logger, w, r, "validate code", slugErr)
			return
		}
		customCode = slug
	}

	l, err := link.NewLink(req.URL, req.ExpiresAt)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "new link", err)
		return
	}
	l.Code = customCode
	l.DomainID = req.DomainID

	title, err := link.ValidateTitle(req.Title)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "validate title", err)
		return
	}
	l.Title = title

	tagIDs, err := link.NormalizeTagIDs(req.TagIDs, link.MaxTagsPerLink)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "validate tag_ids", err)
		return
	}
	l.TagIDs = tagIDs

	// 租户与创建者来自鉴权中间件，不能从请求体传入。
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) && !h.demoSandbox.AllowsTargetURL(l.URL) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "demo sandbox only allows target URLs on allowlisted showcase domains")
		return
	}
	l.TenantID = p.Tenant.ID
	if p.ActorKind == identity.ActorUser && p.ActorID > 0 {
		uid := p.ActorID
		l.CreatedBy = &uid
	}

	if err := h.store.Create(r.Context(), l); err != nil {
		console.WriteMappedError(h.logger, w, r, "create link", err)
		return
	}

	logx.SetResource(r.Context(), "link", l.Code)
	logx.AddAttrs(r.Context(),
		slog.Int64("link_id", l.ID),
		slog.String("dest_host", logx.URLHost(l.URL)),
		slog.Int("tags_count", len(l.TagIDs)),
	)
	if l.DomainHost != "" {
		logx.AddAttrs(r.Context(), slog.String("domain_host", l.DomainHost))
	}

	w.Header().Set("Location", l.ShortPath())
	w.Header().Set("ETag", formatLinkETag(l.Version))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusCreated, newCreatedLinkResponse(l, nil, h.analyticsEnabled))
}

// decodeCreateRequest 按严格模式解码创建短链请求，未知字段（例如拼错的 expire_at）会被拒绝。
func decodeCreateRequest(body []byte) (createLinkRequest, error) {
	var req createLinkRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		return createLinkRequest{}, err
	}
	return req, nil
}
