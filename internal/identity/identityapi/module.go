// Package identityapi 提供账号设置、组织、成员、邀请、API Key 及 OAuth/OTP 登录方式的控制面 HTTP 模块。
package identityapi

import (
	"net/http"

	"ori/internal/console"
	"ori/internal/identity"
)

type orgsModule struct {
	sessions             console.SessionManager
	orgs                 OrgStore
	protectedExternalIDs []string
	disableSelfCreate    bool
	demoSandbox          *console.DemoSandboxPolicy
}

// OrgsOption 配置组织生命周期模块的可选依赖。
type OrgsOption func(*orgsModule)

// WithProtectedOrgExternalIDs 指定受保护不允许解散的内置组织 external_id 列表（如演示组织）。
func WithProtectedOrgExternalIDs(ids ...string) OrgsOption {
	return func(m *orgsModule) {
		for _, id := range ids {
			if id != "" {
				m.protectedExternalIDs = append(m.protectedExternalIDs, id)
			}
		}
	}
}

// WithOrgSelfCreateDisabled 在 invite_only 模式下关闭普通用户自助创建新组织入口（POST /api/v1/orgs）。
func WithOrgSelfCreateDisabled(disabled bool) OrgsOption {
	return func(m *orgsModule) {
		m.disableSelfCreate = disabled
	}
}

// WithOrgDemoSandbox 注入演示沙盒策略，禁止演示账号通过自建新组织逃逸沙盒。
func WithOrgDemoSandbox(policy *console.DemoSandboxPolicy) OrgsOption {
	return func(m *orgsModule) {
		m.demoSandbox = policy
	}
}

// NewOrgsModule 构造自助建组织与组织生命周期模块（POST /api/v1/orgs、PATCH/DELETE /api/v1/org、POST /api/v1/org/leave）。
func NewOrgsModule(sessions console.SessionManager, orgs OrgStore, opts ...OrgsOption) console.Module {
	if sessions == nil || orgs == nil {
		return nil
	}
	m := &orgsModule{sessions: sessions, orgs: orgs}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *orgsModule) Name() string { return console.ModuleOrgs }

func (m *orgsModule) ErrorCodes() []string { return OrgErrorCodes() }

func (m *orgsModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *orgsModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newOrgHandler(r.Logger, m.orgs, m.disableSelfCreate, m.demoSandbox, m.protectedExternalIDs...)
	r.Mux.Handle("POST "+console.APIV1Prefix+"/orgs", r.IPRateLimit(console.RequireSession(r.Logger, m.sessions, r.CSRF, console.SessionGuardOptions{WriteAction: true})(http.HandlerFunc(console.WrapModuleIdempotency(r, console.IdempotencyScopeUser, "POST "+console.APIV1Prefix+"/orgs", h.handleCreate)))))
	r.Mux.Handle("PATCH "+console.APIV1Prefix+"/org", r.UserConsole(identity.PermMembersWrite, h.handleUpdate))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/org/leave", r.UserConsole(identity.PermLinksRead, h.handleLeave))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/org", r.UserConsole(identity.PermMembersWrite, h.handleDelete))
}

type membersModule struct {
	members     MemberStore
	demoSandbox *console.DemoSandboxPolicy
}

// MembersOption 配置组织成员管理模块的可选安全策略。
type MembersOption func(*membersModule)

// WithMembersDemoSandbox 注入演示沙盒策略，禁止在演示组织内修改成员角色或移出成员。
func WithMembersDemoSandbox(policy *console.DemoSandboxPolicy) MembersOption {
	return func(m *membersModule) {
		m.demoSandbox = policy
	}
}

// NewMembersModule 构造组织成员管理模块（/api/v1/members*）。
func NewMembersModule(members MemberStore, opts ...MembersOption) console.Module {
	if members == nil {
		return nil
	}
	m := &membersModule{members: members}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *membersModule) Name() string { return console.ModuleMembers }

func (m *membersModule) ErrorCodes() []string { return MemberErrorCodes() }

func (m *membersModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *membersModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newMemberHandler(r.Logger, m.members, m.demoSandbox)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/members", r.UserConsole(identity.PermMembersRead, h.handleList))
	r.Mux.Handle("PATCH "+console.APIV1Prefix+"/members/{user_id}", r.UserConsole(identity.PermMembersWrite, h.handleUpdateRole))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/members/{user_id}", r.UserConsole(identity.PermMembersWrite, h.handleRemove))
}

type invitationsModule struct {
	sessions    console.SessionManager
	invitations InvitationStore
	demoSandbox *console.DemoSandboxPolicy
}

// InvitationsOption 配置组织邀请模块的可选安全策略。
type InvitationsOption func(*invitationsModule)

// WithInvitationDemoSandbox 注入演示沙盒策略，禁止在演示组织内对外签发成员邀请。
func WithInvitationDemoSandbox(policy *console.DemoSandboxPolicy) InvitationsOption {
	return func(m *invitationsModule) {
		m.demoSandbox = policy
	}
}

// NewInvitationsModule 构造组织邀请管理与直兑模块（/api/v1/invitations*）。
func NewInvitationsModule(sessions console.SessionManager, invitations InvitationStore, opts ...InvitationsOption) console.Module {
	if sessions == nil || invitations == nil {
		return nil
	}
	m := &invitationsModule{sessions: sessions, invitations: invitations}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *invitationsModule) Name() string { return console.ModuleInvitations }

func (m *invitationsModule) ErrorCodes() []string { return InvitationErrorCodes() }

func (m *invitationsModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *invitationsModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newInvitationHandler(r.Logger, m.sessions, m.invitations, m.demoSandbox)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/invitations", r.UserConsole(identity.PermMembersRead, h.handleList))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/invitations", r.UserConsole(identity.PermMembersWrite, h.handleCreate))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/invitations/{id}", r.UserConsole(identity.PermMembersWrite, h.handleRevoke))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/invitations/preview", r.NoStoreCSRF(h.handlePreview))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/invitations/accept", r.IPRateLimit(console.RequireSession(r.Logger, m.sessions, r.CSRF, console.SessionGuardOptions{WriteAction: true})(http.HandlerFunc(h.handleAccept))))
}

type apiKeysModule struct {
	apiKeys APIKeyStore
}

// NewAPIKeysModule 构造组织 API Key 管理模块（/api/v1/api-keys*）。
func NewAPIKeysModule(apiKeys APIKeyStore) console.Module {
	if apiKeys == nil {
		return nil
	}
	return &apiKeysModule{apiKeys: apiKeys}
}

func (m *apiKeysModule) Name() string { return console.ModuleAPIKeys }

func (m *apiKeysModule) ErrorCodes() []string { return APIKeyErrorCodes() }

func (m *apiKeysModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *apiKeysModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newAPIKeyHandler(r.Logger, m.apiKeys)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/api-keys", r.UserConsole(identity.PermAPIKeysRead, h.handleList))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/api-keys", r.UserConsole(identity.PermAPIKeysWrite, h.handleIssue))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/api-keys/{id}", r.UserConsole(identity.PermAPIKeysWrite, h.handleRevoke))
}

type accountModule struct {
	sessions    console.SessionManager
	store       AccountStore
	demoSandbox *console.DemoSandboxPolicy
}

// AccountOption 配置个人账号治理模块的可选安全策略。
type AccountOption func(*accountModule)

// WithAccountDemoSandbox 注入演示沙盒策略，禁止演示账号篡改或解绑登录凭据。
func WithAccountDemoSandbox(policy *console.DemoSandboxPolicy) AccountOption {
	return func(m *accountModule) {
		m.demoSandbox = policy
	}
}

// NewAccountModule 构造纯用户级个人账号设置与会话治理模块（/api/v1/account/*）。
func NewAccountModule(sessions console.SessionManager, store AccountStore, opts ...AccountOption) console.Module {
	if sessions == nil || store == nil {
		return nil
	}
	m := &accountModule{sessions: sessions, store: store}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *accountModule) Name() string { return console.ModuleAccount }

func (m *accountModule) ErrorCodes() []string { return AccountErrorCodes() }

func (m *accountModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *accountModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newAccountHandler(r.Logger, m.store, m.demoSandbox)
	wrap := r.IPRateLimit
	if wrap == nil {
		wrap = func(next http.Handler) http.Handler { return next }
	}
	readGuard := func(fn http.HandlerFunc) http.Handler {
		return wrap(console.RequireSession(r.Logger, m.sessions, nil, console.SessionGuardOptions{WriteAction: false})(fn))
	}
	writeGuard := func(fn http.HandlerFunc) http.Handler {
		return wrap(console.RequireSession(r.Logger, m.sessions, r.CSRF, console.SessionGuardOptions{WriteAction: true})(fn))
	}

	r.Mux.Handle("PATCH "+console.APIV1Prefix+"/account/profile", writeGuard(h.handleUpdateProfile))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/account/identities", readGuard(h.handleListIdentities))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/account/identities/{id}", writeGuard(h.handleUnlinkIdentity))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/account/sessions", readGuard(h.handleListSessions))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/account/sessions/{id}", writeGuard(h.handleRevokeSession))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/account/sessions", writeGuard(h.handleRevokeOtherSessions))
}
