package identityapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

/*
MemberStore 定义成员管理接口需要的存储能力。
接口放在使用方（3 个方法以内），生产由 postgres.Store 实现。
*/
type MemberStore interface {
	ListMembers(ctx context.Context, tenantID int64) ([]identity.Member, error)
	UpdateMemberRole(ctx context.Context, p identity.UpdateMemberRoleParams) (identity.Member, error)
	RemoveMember(ctx context.Context, p identity.RemoveMemberParams) error
}

/*
memberHandler 独立承接组织成员列表、改角色与移出成员（不往 console.Server 堆成员字段）。
只持有日志和 MemberStore，不接触短链存储或 OIDC 客户端。
*/
type memberHandler struct {
	logger      *slog.Logger
	members     MemberStore
	demoSandbox *console.DemoSandboxPolicy
}

func newMemberHandler(logger *slog.Logger, members MemberStore, demoSandbox *console.DemoSandboxPolicy) *memberHandler {
	return &memberHandler{
		logger:      logger,
		members:     members,
		demoSandbox: demoSandbox,
	}
}

type memberResponse struct {
	UserID   int64     `json:"user_id"`
	Email    string    `json:"email"`
	Name     string    `json:"name"`
	Role     string    `json:"role"`
	JoinedAt time.Time `json:"joined_at"`
}

type listMembersResponse struct {
	Items []memberResponse `json:"items"`
}

type updateMemberRoleRequest struct {
	Role string `json:"role"`
}

func newMemberResponse(m identity.Member) memberResponse {
	return memberResponse{
		UserID:   m.UserID,
		Email:    m.Email,
		Name:     m.Name,
		Role:     string(m.Role),
		JoinedAt: m.JoinedAt.UTC(),
	}
}

// handleList 返回当前组织下的成员列表，需要 members:read。
func (h *memberHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "member.list")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	items, err := h.members.ListMembers(r.Context(), p.Tenant.ID)
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "list members", err)
		return
	}

	logx.AddAttrs(r.Context(), slog.Int("rows", len(items)))
	resp := listMembersResponse{Items: make([]memberResponse, 0, len(items))}
	for _, item := range items {
		resp.Items = append(resp.Items, newMemberResponse(item))
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

/*
handleUpdateRole 修改当前组织内目标成员的角色，需要 members:write（仅用户会话允许，API Key 在外层拒绝）。
在资源层按角色等级校验（admin 不能操作 owner，也不能把任何人设为 owner）；
最后一名 owner 不变量由存储层在同一事务里加行锁保证。
*/
func (h *memberHandler) handleUpdateRole(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "member.update_role")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "member roles cannot be changed in demo organizations")
		return
	}

	targetUserID, ok := console.ParsePositiveInt64(r.PathValue("user_id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid user_id")
		return
	}
	logx.SetResource(r.Context(), "user", strconv.FormatInt(targetUserID, 10))

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req updateMemberRoleRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		var apiErr *httpx.APIError
		if console.IsJSONFieldError(err, "role") {
			apiErr = console.InvalidFieldError(CodeInvalidRole, "invalid role", "role")
		} else {
			apiErr = console.InvalidRequestError(console.DecodeErrorMessage(err))
		}
		httpx.WriteAPIError(h.logger, r.Context(), w, apiErr)
		return
	}

	newRole := identity.Role(req.Role)
	if !newRole.Valid() {
		httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidFieldError(CodeInvalidRole, "invalid role", "role"))
		return
	}
	if !identity.CanAssignMemberRole(p.Role, newRole) {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, console.CodeForbidden, "forbidden")
		return
	}
	logx.AddAttrs(r.Context(), slog.String("role", string(newRole)))

	updated, err := h.members.UpdateMemberRole(r.Context(), identity.UpdateMemberRoleParams{
		TenantID:     p.Tenant.ID,
		ActorUserID:  p.ActorID,
		TargetUserID: targetUserID,
		NewRole:      newRole,
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "update member role", err, "target_user_id", targetUserID)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newMemberResponse(updated))
}

/*
handleRemove 将目标成员移出当前组织，需要 members:write。
成功返回 204，不吊销该用户的会话（他在其他组织的访问不受影响）。
*/
func (h *memberHandler) handleRemove(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "member.remove")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if !identity.CanManageMembers(p.Role) {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusForbidden, console.CodeForbidden, "forbidden")
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "members cannot be removed from demo organizations")
		return
	}

	targetUserID, ok := console.ParsePositiveInt64(r.PathValue("user_id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid user_id")
		return
	}
	logx.SetResource(r.Context(), "user", strconv.FormatInt(targetUserID, 10))

	if err := h.members.RemoveMember(r.Context(), identity.RemoveMemberParams{
		TenantID:     p.Tenant.ID,
		ActorUserID:  p.ActorID,
		TargetUserID: targetUserID,
	}); err != nil {
		console.WriteMappedError(h.logger, w, r, "remove member", err, "target_user_id", targetUserID)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
