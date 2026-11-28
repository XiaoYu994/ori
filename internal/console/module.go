package console

import (
	"fmt"
	"log/slog"
	"net/http"

	"ori/internal/identity"
	"ori/internal/safehttp"
	"ori/internal/webhook"
)

const (
	// ModuleOrgs 是自助创建组织模块名。
	ModuleOrgs = "orgs"
	// ModuleMembers 是组织成员管理模块名。
	ModuleMembers = "members"
	// ModuleInvitations 是组织邀请管理模块名。
	ModuleInvitations = "invitations"
	// ModuleAPIKeys 是组织 API Key 管理模块名。
	ModuleAPIKeys = "api_keys"
	// ModuleAudit 是组织审计日志查询模块名。
	ModuleAudit = "audit"
	// ModuleWebhooks 是 Webhook 订阅与投递管理模块名。
	ModuleWebhooks = "webhooks"
	// ModuleAnalytics 是点击统计查询模块名。
	ModuleAnalytics = "analytics"
	// ModuleAccount 是个人账号资料、多身份与多设备会话治理模块名。
	ModuleAccount = "account"
	// ModuleTags 是短链多对多标签管理模块名。
	ModuleTags = "tags"
	// ModuleEvents 是跨副本 SSE 实时事件流推送模块名。
	ModuleEvents = "events"
)

/*
RouteRegistrar 向可选 HTTP 业务模块暴露受控的路由注册与通用中间件包装能力。
模块无需触碰 Server 内部字段，只依赖最小注册上下文。
*/
type RouteRegistrar struct {
	Mux           *http.ServeMux
	IPRateLimit   func(http.Handler) http.Handler
	Console       func(perm identity.Perm, h http.HandlerFunc) http.Handler
	StreamConsole func(perm identity.Perm, h http.HandlerFunc) http.Handler
	UserConsole   func(perm identity.Perm, h http.HandlerFunc) http.Handler
	NoStoreCSRF   func(h http.HandlerFunc) http.Handler
	Idempotency   func(scope identity.IdempotencyScope, routePattern string, h http.HandlerFunc) http.HandlerFunc
	CSRF          *http.CrossOriginProtection
	Authorizer    Authorizer
	ShutdownCh    <-chan struct{}
	Logger        *slog.Logger
}

func wrapModuleIdempotency(r RouteRegistrar, scope identity.IdempotencyScope, routePattern string, h http.HandlerFunc) http.HandlerFunc {
	if r.Idempotency == nil {
		return h
	}
	return r.Idempotency(scope, routePattern, h)
}

// Module 是管理进程可选 HTTP 业务模块的统一插件接口（2 个方法）。
type Module interface {
	Name() string
	RegisterRoutes(r RouteRegistrar)
}

func indexModules(modules []Module) ([]Module, map[string]struct{}) {
	filtered := make([]Module, 0, len(modules))
	seen := make(map[string]struct{}, len(modules))
	for _, m := range modules {
		if m == nil {
			continue
		}
		name := m.Name()
		if name == "" {
			panic("console: module name must not be empty")
		}
		if _, dup := seen[name]; dup {
			panic(fmt.Sprintf("console: duplicate module %q", name))
		}
		seen[name] = struct{}{}
		filtered = append(filtered, m)
	}
	return filtered, seen
}

type orgsModule struct {
	sessions SessionManager
	orgs     OrgStore
}

// NewOrgsModule 构造自助建组织模块（POST /api/v1/orgs）。
func NewOrgsModule(sessions SessionManager, orgs OrgStore) Module {
	if sessions == nil || orgs == nil {
		return nil
	}
	return &orgsModule{sessions: sessions, orgs: orgs}
}

func (m *orgsModule) Name() string { return ModuleOrgs }

func (m *orgsModule) RegisterRoutes(r RouteRegistrar) {
	h := newOrgHandler(r.Logger, m.orgs)
	r.Mux.Handle("POST "+apiV1Prefix+"/orgs", r.IPRateLimit(requireSession(r.Logger, m.sessions, r.CSRF, sessionGuardOptions{writeAction: true})(http.HandlerFunc(wrapModuleIdempotency(r, identity.IdempotencyScopeUser, "POST "+apiV1Prefix+"/orgs", h.handleCreate)))))
}

type membersModule struct {
	members MemberStore
}

// NewMembersModule 构造组织成员管理模块（/api/v1/members*）。
func NewMembersModule(members MemberStore) Module {
	if members == nil {
		return nil
	}
	return &membersModule{members: members}
}

func (m *membersModule) Name() string { return ModuleMembers }

func (m *membersModule) RegisterRoutes(r RouteRegistrar) {
	h := newMemberHandler(r.Logger, m.members)
	r.Mux.Handle("GET "+apiV1Prefix+"/members", r.UserConsole(identity.PermMembersRead, h.handleList))
	r.Mux.Handle("PATCH "+apiV1Prefix+"/members/{user_id}", r.UserConsole(identity.PermMembersWrite, h.handleUpdateRole))
	r.Mux.Handle("DELETE "+apiV1Prefix+"/members/{user_id}", r.UserConsole(identity.PermMembersWrite, h.handleRemove))
}

type invitationsModule struct {
	sessions    SessionManager
	invitations InvitationStore
}

// NewInvitationsModule 构造组织邀请管理与直兑模块（/api/v1/invitations*）。
func NewInvitationsModule(sessions SessionManager, invitations InvitationStore) Module {
	if sessions == nil || invitations == nil {
		return nil
	}
	return &invitationsModule{sessions: sessions, invitations: invitations}
}

func (m *invitationsModule) Name() string { return ModuleInvitations }

func (m *invitationsModule) RegisterRoutes(r RouteRegistrar) {
	h := newInvitationHandler(r.Logger, m.sessions, m.invitations)
	r.Mux.Handle("GET "+apiV1Prefix+"/invitations", r.UserConsole(identity.PermMembersRead, h.handleList))
	r.Mux.Handle("POST "+apiV1Prefix+"/invitations", r.UserConsole(identity.PermMembersWrite, h.handleCreate))
	r.Mux.Handle("DELETE "+apiV1Prefix+"/invitations/{id}", r.UserConsole(identity.PermMembersWrite, h.handleRevoke))
	r.Mux.Handle("POST "+apiV1Prefix+"/invitations/preview", r.NoStoreCSRF(h.handlePreview))
	r.Mux.Handle("POST "+apiV1Prefix+"/invitations/accept", r.IPRateLimit(requireSession(r.Logger, m.sessions, r.CSRF, sessionGuardOptions{writeAction: true})(http.HandlerFunc(h.handleAccept))))
}

type apiKeysModule struct {
	apiKeys APIKeyStore
}

// NewAPIKeysModule 构造组织 API Key 管理模块（/api/v1/api-keys*）。
func NewAPIKeysModule(apiKeys APIKeyStore) Module {
	if apiKeys == nil {
		return nil
	}
	return &apiKeysModule{apiKeys: apiKeys}
}

func (m *apiKeysModule) Name() string { return ModuleAPIKeys }

func (m *apiKeysModule) RegisterRoutes(r RouteRegistrar) {
	h := newAPIKeyHandler(r.Logger, m.apiKeys)
	r.Mux.Handle("GET "+apiV1Prefix+"/api-keys", r.UserConsole(identity.PermAPIKeysRead, h.handleList))
	r.Mux.Handle("POST "+apiV1Prefix+"/api-keys", r.UserConsole(identity.PermAPIKeysWrite, h.handleIssue))
	r.Mux.Handle("DELETE "+apiV1Prefix+"/api-keys/{id}", r.UserConsole(identity.PermAPIKeysWrite, h.handleRevoke))
}

type auditModule struct {
	logs AuditLogStore
}

// NewAuditModule 构造组织审计日志查询模块（GET /api/v1/audit-logs）。
func NewAuditModule(logs AuditLogStore) Module {
	if logs == nil {
		return nil
	}
	return &auditModule{logs: logs}
}

func (m *auditModule) Name() string { return ModuleAudit }

func (m *auditModule) RegisterRoutes(r RouteRegistrar) {
	h := newAuditHandler(r.Logger, m.logs)
	r.Mux.Handle("GET "+apiV1Prefix+"/audit-logs", r.UserConsole(identity.PermAuditRead, h.handleList))
}

type webhooksModule struct {
	store   WebhookStore
	cipher  *webhook.SecretCipher
	urlOpts safehttp.URLValidationOptions
}

// NewWebhooksModule 构造 Webhook 订阅与投递记录管理模块（/api/v1/webhooks*）。
func NewWebhooksModule(store WebhookStore, cipher *webhook.SecretCipher, urlOpts safehttp.URLValidationOptions) Module {
	if store == nil || cipher == nil {
		return nil
	}
	return &webhooksModule{store: store, cipher: cipher, urlOpts: urlOpts}
}

func (m *webhooksModule) Name() string { return ModuleWebhooks }

func (m *webhooksModule) RegisterRoutes(r RouteRegistrar) {
	h := newWebhookHandler(r.Logger, m.store, m.cipher, m.urlOpts)
	r.Mux.Handle("GET "+apiV1Prefix+"/webhooks", r.UserConsole(identity.PermWebhooksRead, h.handleList))
	r.Mux.Handle("POST "+apiV1Prefix+"/webhooks", r.UserConsole(identity.PermWebhooksWrite, h.handleCreate))
	r.Mux.Handle("PATCH "+apiV1Prefix+"/webhooks/{id}", r.UserConsole(identity.PermWebhooksWrite, h.handleUpdate))
	r.Mux.Handle("DELETE "+apiV1Prefix+"/webhooks/{id}", r.UserConsole(identity.PermWebhooksWrite, h.handleDelete))
	r.Mux.Handle("POST "+apiV1Prefix+"/webhooks/{id}/rotate-secret", r.UserConsole(identity.PermWebhooksWrite, h.handleRotateSecret))
	r.Mux.Handle("POST "+apiV1Prefix+"/webhooks/{id}/test", r.UserConsole(identity.PermWebhooksWrite, h.handleTest))
	r.Mux.Handle("GET "+apiV1Prefix+"/webhooks/{id}/deliveries", r.UserConsole(identity.PermWebhooksRead, h.handleListDeliveries))
}

type statsModule struct {
	stats LinkStatsStore
}

// NewStatsModule 构造短链点击统计查询模块（GET /api/v1/links/{code}/stats）。
func NewStatsModule(stats LinkStatsStore) Module {
	if stats == nil {
		return nil
	}
	return &statsModule{stats: stats}
}

func (m *statsModule) Name() string { return ModuleAnalytics }

func (m *statsModule) RegisterRoutes(r RouteRegistrar) {
	h := newStatsHandler(r.Logger, m.stats)
	r.Mux.Handle("GET "+apiV1Prefix+"/links/{code}/stats", r.Console(identity.PermStatsRead, h.handleStats))
}

type accountModule struct {
	sessions SessionManager
	store    AccountStore
}

// NewAccountModule 构造纯用户级个人账号设置与会话治理模块（/api/v1/account/*）。
func NewAccountModule(sessions SessionManager, store AccountStore) Module {
	if sessions == nil || store == nil {
		return nil
	}
	return &accountModule{sessions: sessions, store: store}
}

func (m *accountModule) Name() string { return ModuleAccount }

func (m *accountModule) RegisterRoutes(r RouteRegistrar) {
	h := newAccountHandler(r.Logger, m.store)
	wrap := r.IPRateLimit
	if wrap == nil {
		wrap = func(next http.Handler) http.Handler { return next }
	}
	readGuard := func(fn http.HandlerFunc) http.Handler {
		return wrap(requireSession(r.Logger, m.sessions, nil, sessionGuardOptions{writeAction: false})(fn))
	}
	writeGuard := func(fn http.HandlerFunc) http.Handler {
		return wrap(requireSession(r.Logger, m.sessions, r.CSRF, sessionGuardOptions{writeAction: true})(fn))
	}

	r.Mux.Handle("PATCH "+apiV1Prefix+"/account/profile", writeGuard(h.handleUpdateProfile))
	r.Mux.Handle("GET "+apiV1Prefix+"/account/identities", readGuard(h.handleListIdentities))
	r.Mux.Handle("DELETE "+apiV1Prefix+"/account/identities/{id}", writeGuard(h.handleUnlinkIdentity))
	r.Mux.Handle("GET "+apiV1Prefix+"/account/sessions", readGuard(h.handleListSessions))
	r.Mux.Handle("DELETE "+apiV1Prefix+"/account/sessions/{id}", writeGuard(h.handleRevokeSession))
	r.Mux.Handle("DELETE "+apiV1Prefix+"/account/sessions", writeGuard(h.handleRevokeOtherSessions))
}

type tagsModule struct {
	tags TagStore
}

// NewTagsModule 构造短链多对多标签管理模块（/api/v1/tags*，同时支持会话与 API Key 鉴权）。
func NewTagsModule(tags TagStore) Module {
	if tags == nil {
		return nil
	}
	return &tagsModule{tags: tags}
}

func (m *tagsModule) Name() string { return ModuleTags }

func (m *tagsModule) RegisterRoutes(r RouteRegistrar) {
	h := newTagHandler(r.Logger, m.tags)
	r.Mux.Handle("GET "+apiV1Prefix+"/tags", r.Console(identity.PermLinksRead, h.handleList))
	r.Mux.Handle("POST "+apiV1Prefix+"/tags", r.Console(identity.PermLinksWrite, wrapModuleIdempotency(r, identity.IdempotencyScopeTenant, "POST "+apiV1Prefix+"/tags", h.handleCreate)))
	r.Mux.Handle("PATCH "+apiV1Prefix+"/tags/{id}", r.Console(identity.PermLinksWrite, h.handleUpdate))
	r.Mux.Handle("DELETE "+apiV1Prefix+"/tags/{id}", r.Console(identity.PermLinksWrite, h.handleDelete))
}
