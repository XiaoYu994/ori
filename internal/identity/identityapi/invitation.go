package identityapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// InvitationStore 定义组织邀请管理与直兑接口所需的存储能力，由 postgres.Store 实现。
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
	sessions    console.SessionManager
	invitations InvitationStore
	demoSandbox *console.DemoSandboxPolicy
	maxOwned    int
}

func newInvitationHandler(logger *slog.Logger, sessions console.SessionManager, invitations InvitationStore, demoSandbox *console.DemoSandboxPolicy) *invitationHandler {
	return &invitationHandler{
		logger:      logger,
		sessions:    sessions,
		invitations: invitations,
		demoSandbox: demoSandbox,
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
	logx.SetAction(r.Context(), "invitation.list")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	items, err := h.invitations.ListInvitations(r.Context(), p.Tenant.ID)
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "list invitations", err)
		return
	}
	logx.AddAttrs(r.Context(), slog.Int("rows", len(items)))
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
	logx.SetAction(r.Context(), "invitation.create")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "invitations cannot be sent from demo organizations")
		return
	}

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req createInvitationRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		httpx.WriteAPIError(h.logger, r.Context(), w, console.DecodeExpiresAtError(err))
		return
	}

	var email string
	if strings.TrimSpace(req.Email) != "" {
		var err error
		email, err = identity.NormalizeEmail(req.Email)
		if err != nil {
			console.WriteMappedError(h.logger, w, r, "normalize invitation email", err)
			return
		}
	}
	role := identity.Role(req.Role)
	if !role.Valid() {
		console.WriteMappedError(h.logger, w, r, "validate invitation role", identity.ErrInvalidRole)
		return
	}
	if !identity.CanAssignMemberRole(p.Role, role) {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, console.CodeForbidden, "forbidden")
		return
	}
	logx.AddAttrs(r.Context(), slog.String("role", string(role)))

	issued, err := h.invitations.CreateOrgInvitation(r.Context(), identity.CreateInvitationParams{
		TenantID:  p.Tenant.ID,
		Email:     email,
		Role:      role,
		InvitedBy: p.ActorID,
		ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "create invitation", err)
		return
	}
	logx.SetResource(r.Context(), "invitation", strconv.FormatInt(issued.Invitation.ID, 10))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusCreated, createdInvitationResponse{
		invitationResponse: newInvitationResponse(issued.Invitation, time.Now().UTC()),
		InviteToken:        issued.Token,
	})
}

func (h *invitationHandler) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "invitation.revoke")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if !identity.CanManageMembers(p.Role) {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, console.CodeForbidden, "forbidden")
		return
	}

	invID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid invitation id")
		return
	}
	logx.SetResource(r.Context(), "invitation", strconv.FormatInt(invID, 10))

	if err := h.invitations.RevokeInvitation(r.Context(), identity.RevokeInvitationParams{
		TenantID:     p.Tenant.ID,
		InvitationID: invID,
		ActorUserID:  p.ActorID,
	}); err != nil {
		console.WriteMappedError(h.logger, w, r, "revoke invitation", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

/*
handlePreview 在未登录或已登录双态下只读预览一次性直兑邀请摘要：
使用 POST JSON 请求体传递令牌，避免一次性凭证落入访问日志或 Referer；
令牌格式非法在入口直接返回 404，不触发任何会话或邀请查询。
携带有效 ori_session 时额外核验是否已被当前登录用户本人兑现（用于 OIDC 回跳后平滑展示已加入状态）；
无效/过期会话静默回退匿名视图，绝不在预览接口返回 401。
*/
func (h *invitationHandler) handlePreview(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "invitation.preview")
	if h.invitations == nil {
		h.logger.ErrorContext(r.Context(), "preview invitation", "err", errors.New("invitation store is not configured"))
		httpx.WriteError(h.logger, r.Context(), w, http.StatusInternalServerError, console.CodeInternalError, "internal error")
		return
	}

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req invitationTokenRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, console.DecodeErrorMessage(err))
		return
	}
	if !identity.InvitationToken.Valid(req.Token) {
		console.WriteMappedError(h.logger, w, r, "preview invitation", identity.ErrInvitationInvalid)
		return
	}

	var viewerUserID int64
	if r.Header.Get("Authorization") == "" && h.sessions != nil {
		cookies := console.SessionCookies(r)
		if len(cookies) == 1 && identity.SessionToken.Valid(cookies[0].Value) {
			info, err := h.sessions.GetSessionInfo(console.WithRequestSessionMeta(r), cookies[0].Value)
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
		console.WriteMappedError(h.logger, w, r, "preview invitation", err)
		return
	}
	logx.AddAttrs(r.Context(),
		slog.String("role", string(preview.Role)),
		slog.Bool("expired", preview.Expired),
	)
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
handleAccept 由已登录用户显式确认接受组织邀请：
只认唯一 ori_session Cookie（拒绝 API Key 与多份同名 Cookie）、不要求 X-Org-ID，并强制经过 CSRF 检查。
非法邀请令牌格式在入口直接返回 404，不触发存储写操作。
*/
func (h *invitationHandler) handleAccept(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "invitation.accept")
	if h.invitations == nil {
		h.logger.ErrorContext(r.Context(), "accept invitation", "err", errors.New("invitation store is not configured"))
		httpx.WriteError(h.logger, r.Context(), w, http.StatusInternalServerError, console.CodeInternalError, "internal error")
		return
	}
	info, ok := console.SessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoUser(info.User.Email) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "demo accounts cannot accept organization invitations")
		return
	}

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req invitationTokenRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, console.DecodeErrorMessage(err))
		return
	}
	if !identity.InvitationToken.Valid(req.Token) {
		console.WriteMappedError(h.logger, w, r, "accept invitation", identity.ErrInvitationInvalid)
		return
	}

	accepted, err := h.invitations.AcceptInvitation(r.Context(), identity.AcceptInvitationParams{
		UserID:       info.User.ID,
		Token:        req.Token,
		MaxOwnedOrgs: h.maxOwned,
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "accept invitation", err)
		return
	}
	logx.SetResource(r.Context(), "org", strconv.FormatInt(accepted.OrgID, 10))
	logx.AddAttrs(r.Context(),
		slog.String("role", string(accepted.Role)),
		slog.Bool("already_member", accepted.AlreadyMember),
	)
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, acceptInvitationResponse{
		OrganizationID:   accepted.OrgID,
		OrganizationName: accepted.OrgName,
		Role:             string(accepted.Role),
		AlreadyMember:    accepted.AlreadyMember,
	})
}
