package identityapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// OrgStore 定义自助创建组织需要的存储能力，由 postgres.Store 实现。
type OrgStore interface {
	CreateOrgForUser(ctx context.Context, userID int64, name string, maxOwned int) (identity.CreatedOrg, error)
}

/*
orgHandler 独立承接 POST /api/v1/orgs。
与 /api/v1/me 一样只认唯一 ori_session 会话 Cookie，不要求 X-Org-ID（新用户尚未加入任何组织），
并且作为写请求必须经过 CrossOriginProtection，拒绝 API Key 调用。
*/
type orgHandler struct {
	logger   *slog.Logger
	orgs     OrgStore
	maxOwned int
}

func newOrgHandler(logger *slog.Logger, orgs OrgStore) *orgHandler {
	return &orgHandler{
		logger:   logger,
		orgs:     orgs,
		maxOwned: identity.DefaultMaxOwnedOrgs,
	}
}

type createOrgRequest struct {
	Name string `json:"name"`
}

type createOrgResponse struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

func (h *orgHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "org.create")
	if h.orgs == nil {
		h.logger.ErrorContext(r.Context(), "create org", "err", errors.New("org store is not configured"))
		httpx.WriteError(h.logger, r.Context(), w, http.StatusInternalServerError, console.CodeInternalError, "internal error")
		return
	}
	info, ok := console.SessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req createOrgRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		var apiErr *httpx.APIError
		if console.IsJSONFieldError(err, "name") {
			apiErr = console.InvalidFieldError(console.CodeInvalidOrgName, identity.ErrInvalidOrgName.Error(), "name")
		} else {
			apiErr = console.InvalidRequestError(console.DecodeErrorMessage(err))
		}
		httpx.WriteAPIError(h.logger, r.Context(), w, apiErr)
		return
	}

	created, err := h.orgs.CreateOrgForUser(r.Context(), info.User.ID, req.Name, h.maxOwned)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "create org", err)
		return
	}

	logx.SetResource(r.Context(), "org", strconv.FormatInt(created.ID, 10))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusCreated, createOrgResponse{
		ID:        created.ID,
		Name:      created.Name,
		Role:      string(created.Role),
		CreatedAt: created.CreatedAt.UTC(),
	})
}
