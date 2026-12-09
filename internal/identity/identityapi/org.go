package identityapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// OrgStore 定义自助创建、重命名、退出与解散组织需要的存储能力，由 postgres.Store 实现。
type OrgStore interface {
	CreateOrgForUser(ctx context.Context, userID int64, name string, maxOwned int) (identity.CreatedOrg, error)
	UpdateOrgName(ctx context.Context, p identity.UpdateOrgParams) (identity.CreatedOrg, error)
	LeaveOrg(ctx context.Context, tenantID, actorUserID int64) error
	DeleteOrg(ctx context.Context, p identity.DeleteOrgParams) error
}

/*
orgHandler 承接 POST /api/v1/orgs 与当前组织生命周期接口（PATCH /api/v1/org、POST /api/v1/org/leave、DELETE /api/v1/org）。
写请求均经过 CrossOriginProtection，拒绝 API Key 调用。
*/
type orgHandler struct {
	logger               *slog.Logger
	orgs                 OrgStore
	disableSelfCreate    bool
	demoSandbox          *console.DemoSandboxPolicy
	protectedExternalIDs []string
	maxOwned             int
}

func newOrgHandler(logger *slog.Logger, orgs OrgStore, disableSelfCreate bool, demoSandbox *console.DemoSandboxPolicy, protectedExternalIDs ...string) *orgHandler {
	return &orgHandler{
		logger:               logger,
		orgs:                 orgs,
		disableSelfCreate:    disableSelfCreate,
		demoSandbox:          demoSandbox,
		protectedExternalIDs: slices.Clone(protectedExternalIDs),
		maxOwned:             identity.DefaultMaxOwnedOrgs,
	}
}

type createOrgRequest struct {
	Name string `json:"name"`
}

type deleteOrgRequest struct {
	ConfirmName string `json:"confirm_name"`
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
	if h.demoSandbox.IsDemoUser(info.User.Email) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "demo accounts cannot create new organizations")
		return
	}
	if h.disableSelfCreate {
		console.WriteMappedError(h.logger, w, r, "create org", identity.ErrRegistrationClosed)
		return
	}

	req, ok := h.decodeOrgNameBody(w, r)
	if !ok {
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

func (h *orgHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "org.update")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if p.Role != identity.RoleOwner {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, console.CodeForbidden, "forbidden")
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "demo organizations cannot be renamed")
		return
	}

	req, ok := h.decodeOrgNameBody(w, r)
	if !ok {
		return
	}

	updated, err := h.orgs.UpdateOrgName(r.Context(), identity.UpdateOrgParams{
		TenantID:    p.Tenant.ID,
		ActorUserID: p.ActorID,
		Name:        req.Name,
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "update org", err)
		return
	}

	logx.SetResource(r.Context(), "org", strconv.FormatInt(updated.ID, 10))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, createOrgResponse{
		ID:        updated.ID,
		Name:      updated.Name,
		Role:      string(updated.Role),
		CreatedAt: updated.CreatedAt.UTC(),
	})
}

func (h *orgHandler) handleLeave(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "member.leave")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "demo accounts cannot leave demo organizations")
		return
	}
	logx.SetResource(r.Context(), "user", strconv.FormatInt(p.ActorID, 10))

	if err := h.orgs.LeaveOrg(r.Context(), p.Tenant.ID, p.ActorID); err != nil {
		console.WriteMappedError(h.logger, w, r, "leave org", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *orgHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "org.delete")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if p.Role != identity.RoleOwner {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, console.CodeForbidden, "forbidden")
		return
	}

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req deleteOrgRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		var apiErr *httpx.APIError
		if console.IsJSONFieldError(err, "confirm_name") {
			apiErr = console.InvalidFieldError(console.CodeInvalidRequest, "invalid confirm_name", "confirm_name")
		} else {
			apiErr = console.InvalidRequestError(console.DecodeErrorMessage(err))
		}
		httpx.WriteAPIError(h.logger, r.Context(), w, apiErr)
		return
	}
	if req.ConfirmName == "" {
		httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidFieldError(console.CodeInvalidRequest, "confirm_name is required", "confirm_name"))
		return
	}

	err := h.orgs.DeleteOrg(r.Context(), identity.DeleteOrgParams{
		TenantID:             p.Tenant.ID,
		ActorUserID:          p.ActorID,
		ConfirmName:          req.ConfirmName,
		ProtectedExternalIDs: h.protectedExternalIDs,
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "delete org", err)
		return
	}
	logx.SetResource(r.Context(), "org", strconv.FormatInt(p.Tenant.ID, 10))
	w.WriteHeader(http.StatusNoContent)
}

func (h *orgHandler) decodeOrgNameBody(w http.ResponseWriter, r *http.Request) (createOrgRequest, bool) {
	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return createOrgRequest{}, false
	}
	var req createOrgRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		var apiErr *httpx.APIError
		if console.IsJSONFieldError(err, "name") {
			apiErr = console.InvalidFieldError(CodeInvalidOrgName, identity.ErrInvalidOrgName.Error(), "name")
		} else {
			apiErr = console.InvalidRequestError(console.DecodeErrorMessage(err))
		}
		httpx.WriteAPIError(h.logger, r.Context(), w, apiErr)
		return createOrgRequest{}, false
	}
	return req, true
}
