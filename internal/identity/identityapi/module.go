// Package identityapi 提供账号设置、组织、成员、邀请、API Key 及 OAuth/OTP 登录方式的控制面 HTTP 模块。
package identityapi

import (
	"net/http"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
)

type orgsModule struct {
	sessions             console.SessionManager
	orgs                 OrgStore
	cache                LinkCacheInvalidator
	protectedExternalIDs []string
}

// OrgsOption 配置组织生命周期模块的可选依赖。
type OrgsOption func(*orgsModule)

// WithLinkCacheInvalidator 在组织解散后同步失效受影响短链的跳转缓存。
func WithLinkCacheInvalidator(inv LinkCacheInvalidator) OrgsOption {
	return func(m *orgsModule) {
		m.cache = inv
	}
}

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

func (m *orgsModule) MapError(err error) (*httpx.APIError, bool) { return MapError(err) }

func (m *orgsModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newOrgHandler(r.Logger, m.orgs, m.cache, m.protectedExternalIDs...)
	r.Mux.Handle("POST "+console.APIV1Prefix+"/orgs", r.IPRateLimit(console.RequireSession(r.Logger, m.sessions, r.CSRF, console.SessionGuardOptions{WriteAction: true})(http.HandlerFunc(console.WrapModuleIdempotency(r, console.IdempotencyScopeUser, "POST "+console.APIV1Prefix+"/orgs", h.handleCreate)))))
	r.Mux.Handle("PATCH "+console.APIV1Prefix+"/org", r.UserConsole(identity.PermMembersWrite, h.handleUpdate))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/org/leave", r.UserConsole(identity.PermLinksRead, h.handleLeave))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/org", r.UserConsole(identity.PermMembersWrite, h.handleDelete))
}

type membersModule struct {
	members MemberStore
}

// NewMembersModule 构造组织成员管理模块（/api/v1/members*）。
func NewMembersModule(members MemberStore) console.Module {
	if members == nil {
		return nil
	}
	return &membersModule{members: members}
}

func (m *membersModule) Name() string { return console.ModuleMembers }

func (m *membersModule) ErrorCodes() []string { return MemberErrorCodes() }

func (m *membersModule) MapError(err error) (*httpx.APIError, bool) { return MapError(err) }

func (m *membersModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newMemberHandler(r.Logger, m.members)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/members", r.UserConsole(identity.PermMembersRead, h.handleList))
	r.Mux.Handle("PATCH "+console.APIV1Prefix+"/members/{user_id}", r.UserConsole(identity.PermMembersWrite, h.handleUpdateRole))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/members/{user_id}", r.UserConsole(identity.PermMembersWrite, h.handleRemove))
}

type invitationsModule struct {
	sessions    console.SessionManager
	invitations InvitationStore
}

// NewInvitationsModule 构造组织邀请管理与直兑模块（/api/v1/invitations*）。
func NewInvitationsModule(sessions console.SessionManager, invitations InvitationStore) console.Module {
	if sessions == nil || invitations == nil {
		return nil
	}
	return &invitationsModule{sessions: sessions, invitations: invitations}
}

func (m *invitationsModule) Name() string { return console.ModuleInvitations }

func (m *invitationsModule) ErrorCodes() []string { return InvitationErrorCodes() }

func (m *invitationsModule) MapError(err error) (*httpx.APIError, bool) { return MapError(err) }

func (m *invitationsModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newInvitationHandler(r.Logger, m.sessions, m.invitations)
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

func (m *apiKeysModule) MapError(err error) (*httpx.APIError, bool) { return MapError(err) }

func (m *apiKeysModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newAPIKeyHandler(r.Logger, m.apiKeys)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/api-keys", r.UserConsole(identity.PermAPIKeysRead, h.handleList))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/api-keys", r.UserConsole(identity.PermAPIKeysWrite, h.handleIssue))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/api-keys/{id}", r.UserConsole(identity.PermAPIKeysWrite, h.handleRevoke))
}

type accountModule struct {
	sessions console.SessionManager
	store    AccountStore
}

// NewAccountModule 构造纯用户级个人账号设置与会话治理模块（/api/v1/account/*）。
func NewAccountModule(sessions console.SessionManager, store AccountStore) console.Module {
	if sessions == nil || store == nil {
		return nil
	}
	return &accountModule{sessions: sessions, store: store}
}

func (m *accountModule) Name() string { return console.ModuleAccount }

func (m *accountModule) ErrorCodes() []string { return AccountErrorCodes() }

func (m *accountModule) MapError(err error) (*httpx.APIError, bool) { return MapError(err) }

func (m *accountModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newAccountHandler(r.Logger, m.store)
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
