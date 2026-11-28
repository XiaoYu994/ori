package console

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"shortlink/internal/httpx"
	"shortlink/internal/identity"
)

// InvitationStore 定义组织邀请管理与直兑接口所需的存储能力，由 postgres.Store 实现（ADR 0021、ADR 0036）。
type InvitationStore interface {
	ListInvitations(ctx context.Context, tenantID int64) ([]identity.Invitation, error)
	CreateOrgInvitation(ctx context.Context, p identity.CreateInvitationParams) (identity.IssuedInvitation, error)
	RevokeInvitation(ctx context.Context, p identity.RevokeInvitationParams) error
	PreviewInvitation(ctx context.Context, token string, viewerUserID int64) (identity.InvitationPreview, error)
	AcceptInvitation(ctx context.Context, p identity.AcceptInvitationParams) (identity.AcceptedInvitation, error)
}

// invitationHandler 独立承接 /api/v1/invitations 的列表、发起、撤销以及 /preview 与 /accept 直兑闭环。
type invitationHandler struct {
	logger      *slog.Logger
	sessions    SessionManager
	invitations InvitationStore
	maxOwned    int
}

func newInvitationHandler(logger *slog.Logger, sessions SessionManager, invitations InvitationStore) *invitationHandler {
	return &invitationHandler{
		logger:      logger,
		sessions:    sessions,
		invitations: invitations,
		maxOwned:    identity.DefaultMaxOwnedOrgs,
	}
}

type invitationResponse struct {
	ID         int64      `json:"id"`
	Email      string     `json:"email"`
	Role       string     `json:"role"`
	Status     string     `json:"status"`
	InvitedBy  *int64     `json:"invited_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	AcceptedAt *time.Time `json:"accepted_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

type createdInvitationResponse struct {
	invitationResponse
	InviteToken string `json:"invite_token"`
}

type listInvitationsResponse struct {
	Items []invitationResponse `json:"items"`
}

type createInvitationRequest struct {
	Email     string     `json:"email,omitempty"`
	Role      string     `json:"role"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type invitationTokenRequest struct {
	Token string `json:"token"`
}

type invitationPreviewResponse struct {
	OrganizationID      int64      `json:"organization_id,omitempty"`
	OrganizationName    string     `json:"organization_name"`
	Role                string     `json:"role"`
	RequiresEmail       bool       `json:"requires_email"`
	MaskedEmail         string     `json:"masked_email,omitempty"`
	ExpiresAt           *time.Time `json:"expires_at,omitempty"`
	Expired             bool       `json:"expired"`
	AlreadyAcceptedByMe bool       `json:"already_accepted_by_me,omitempty"`
}

type acceptInvitationResponse struct {
	OrganizationID   int64  `json:"organization_id"`
	OrganizationName string `json:"organization_name"`
	Role             string `json:"role"`
	AlreadyMember    bool   `json:"already_member"`
}

func newInvitationResponse(inv identity.Invitation, now time.Time) invitationResponse {
	return invitationResponse{
		ID:         inv.ID,
		Email:      inv.Email,
		Role:       string(inv.Role),
		Status:     inv.Status(now),
		InvitedBy:  inv.InvitedBy,
		CreatedAt:  inv.CreatedAt.UTC(),
		ExpiresAt:  inv.ExpiresAt,
		AcceptedAt: inv.AcceptedAt,
		RevokedAt:  inv.RevokedAt,
	}
}

func (h *invitationHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	p, ok := principalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	items, err := h.invitations.ListInvitations(r.Context(), p.Tenant.ID)
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "list invitations", err)
		return
	}
	now := time.Now().UTC()
	resp := listInvitationsResponse{Items: make([]invitationResponse, 0, len(items))}
	for _, inv := range items {
		resp.Items = append(resp.Items, newInvitationResponse(inv, now))
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *invitationHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	p, ok := principalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	body, ok := readSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req createInvitationRequest
	if err := decodeStrict(body, &req); err != nil {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, expiresAtDecodeMessage(err))
		return
	}

	var email string
	if strings.TrimSpace(req.Email) != "" {
		var err error
		email, err = identity.NormalizeEmail(req.Email)
		if err != nil {
			httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvalidEmail.Error())
			return
		}
	}
	role := identity.Role(req.Role)
	if !role.Valid() {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvalidRole.Error())
		return
	}
	if !identity.CanAssignMemberRole(p.Role, role) {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, "forbidden")
		return
	}

	issued, err := h.invitations.CreateOrgInvitation(r.Context(), identity.CreateInvitationParams{
		TenantID:  p.Tenant.ID,
		Email:     email,
		Role:      role,
		InvitedBy: p.ActorID,
		ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		h.handleInvitationError(w, r, "create invitation", err)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusCreated, createdInvitationResponse{
		invitationResponse: newInvitationResponse(issued.Invitation, time.Now().UTC()),
		InviteToken:        issued.Token,
	})
}

func (h *invitationHandler) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	p, ok := principalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if !identity.CanManageMembers(p.Role) {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, "forbidden")
		return
	}

	invID, ok := parsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, "invalid invitation id")
		return
	}

	if err := h.invitations.RevokeInvitation(r.Context(), identity.RevokeInvitationParams{
		TenantID:     p.Tenant.ID,
		InvitationID: invID,
		ActorRole:    p.Role,
	}); err != nil {
		h.handleInvitationError(w, r, "revoke invitation", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

/*
handlePreview 在未登录或已登录双态下只读预览一次性直兑邀请摘要（ADR 0036）：
使用 POST JSON 请求体传递令牌，避免一次性凭证落入访问日志或 Referer；
令牌格式非法在入口直接返回 404，不触发任何会话或邀请查询。
携带有效 sl_session 时额外核验是否已被当前登录用户本人兑现（用于 OIDC 回跳后平滑展示已加入状态）；
无效/过期会话静默回退匿名视图，绝不在预览接口返回 401。
*/
func (h *invitationHandler) handlePreview(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	if h.invitations == nil {
		h.logger.ErrorContext(r.Context(), "preview invitation", "err", errors.New("invitation store is not configured"))
		httpx.WriteError(h.logger, r.Context(), w, http.StatusInternalServerError, "internal error")
		return
	}

	body, ok := readSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req invitationTokenRequest
	if err := decodeStrict(body, &req); err != nil {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, decodeErrorMessage(err))
		return
	}
	if !identity.InvitationToken.Valid(req.Token) {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusNotFound, identity.ErrInvitationInvalid.Error())
		return
	}

	var viewerUserID int64
	if r.Header.Get("Authorization") == "" && h.sessions != nil {
		cookies := sessionCookies(r)
		if len(cookies) == 1 && identity.SessionToken.Valid(cookies[0].Value) {
			info, err := h.sessions.GetSessionInfo(r.Context(), cookies[0].Value)
			if err == nil {
				viewerUserID = info.User.ID
			} else if !errors.Is(err, identity.ErrUnauthenticated) {
				httpx.HandleStoreError(h.logger, w, r, "authenticate preview invitation", err)
				return
			}
		}
	}

	preview, err := h.invitations.PreviewInvitation(r.Context(), req.Token, viewerUserID)
	if err != nil {
		h.handleInvitationError(w, r, "preview invitation", err)
		return
	}
	resp := invitationPreviewResponse{
		OrganizationName:    preview.OrgName,
		Role:                string(preview.Role),
		RequiresEmail:       preview.RequiresEmail,
		MaskedEmail:         preview.MaskedEmail,
		ExpiresAt:           preview.ExpiresAt,
		Expired:             preview.Expired,
		AlreadyAcceptedByMe: preview.AlreadyAcceptedByViewer,
	}
	if preview.AlreadyAcceptedByViewer {
		resp.OrganizationID = preview.OrgID
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

/*
handleAccept 由已登录用户显式确认接受组织邀请（ADR 0036）：
只认唯一 sl_session Cookie（拒绝 API Key 与多份同名 Cookie）、不要求 X-Org-ID，并强制经过 CSRF 检查。
非法邀请令牌格式在入口直接返回 404，不触发存储写操作。
*/
func (h *invitationHandler) handleAccept(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	if h.invitations == nil {
		h.logger.ErrorContext(r.Context(), "accept invitation", "err", errors.New("invitation store is not configured"))
		httpx.WriteError(h.logger, r.Context(), w, http.StatusInternalServerError, "internal error")
		return
	}
	info, ok := sessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	body, ok := readSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req invitationTokenRequest
	if err := decodeStrict(body, &req); err != nil {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, decodeErrorMessage(err))
		return
	}
	if !identity.InvitationToken.Valid(req.Token) {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusNotFound, identity.ErrInvitationInvalid.Error())
		return
	}

	accepted, err := h.invitations.AcceptInvitation(r.Context(), identity.AcceptInvitationParams{
		UserID:       info.User.ID,
		Token:        req.Token,
		MaxOwnedOrgs: h.maxOwned,
	})
	if err != nil {
		h.handleInvitationError(w, r, "accept invitation", err)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, acceptInvitationResponse{
		OrganizationID:   accepted.OrgID,
		OrganizationName: accepted.OrgName,
		Role:             string(accepted.Role),
		AlreadyMember:    accepted.AlreadyMember,
	})
}

func (h *invitationHandler) handleInvitationError(w http.ResponseWriter, r *http.Request, op string, err error) {
	switch {
	case errors.Is(err, identity.ErrInvalidEmail):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvalidEmail.Error())
	case errors.Is(err, identity.ErrInvalidRole):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvalidRole.Error())
	case errors.Is(err, identity.ErrInvitationExpiresNotFuture):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvitationExpiresNotFuture.Error())
	case errors.Is(err, identity.ErrUnauthenticated):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, identity.ErrMemberForbidden):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, "forbidden")
	case errors.Is(err, identity.ErrInvitationEmailMismatch):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, identity.ErrInvitationEmailMismatch.Error())
	case errors.Is(err, identity.ErrInvitationNotFound), errors.Is(err, identity.ErrOrgNotFound):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusNotFound, identity.ErrInvitationNotFound.Error())
	case errors.Is(err, identity.ErrInvitationInvalid):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusNotFound, identity.ErrInvitationInvalid.Error())
	case errors.Is(err, identity.ErrInvitationPending):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusConflict, identity.ErrInvitationPending.Error())
	case errors.Is(err, identity.ErrInvitationNotPending):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusConflict, identity.ErrInvitationNotPending.Error())
	case errors.Is(err, identity.ErrOrgLimitExceeded):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusConflict, identity.ErrOrgLimitExceeded.Error())
	case errors.Is(err, identity.ErrInvitationExpired):
		httpx.WriteError(h.logger, r.Context(), w, http.StatusGone, identity.ErrInvitationExpired.Error())
	default:
		httpx.HandleStoreError(h.logger, w, r, op, err)
	}
}
