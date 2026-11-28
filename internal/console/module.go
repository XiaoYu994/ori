package console

import (
	"fmt"
	"log/slog"
	"net/http"

	"ori/internal/identity"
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
	// ModuleOverview 是组织级宏观数据看板模块名。
	ModuleOverview = "overview"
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
	Idempotency   func(scope IdempotencyScope, routePattern string, h http.HandlerFunc) http.HandlerFunc
	CSRF          *http.CrossOriginProtection
	Authorizer    Authorizer
	ShutdownCh    <-chan struct{}
	Logger        *slog.Logger
}

// WrapModuleIdempotency 在启用幂等存储时为模块写路由包裹 Idempotency-Key 中间件。
func WrapModuleIdempotency(r RouteRegistrar, scope IdempotencyScope, routePattern string, h http.HandlerFunc) http.HandlerFunc {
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

// ErrorCodeProvider 允许可选业务模块向 OpenAPI 契约测试暴露自有稳定错误码。
type ErrorCodeProvider interface {
	ErrorCodes() []string
}

// StreamRouteProvider 允许长连接模块声明需要豁免全局短超时的路由模式（如 "GET /api/v1/events"）。
type StreamRouteProvider interface {
	StreamRoutes() []string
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
	r.Mux.Handle("GET "+APIV1Prefix+"/tags", r.Console(identity.PermLinksRead, h.handleList))
	r.Mux.Handle("POST "+APIV1Prefix+"/tags", r.Console(identity.PermLinksWrite, WrapModuleIdempotency(r, IdempotencyScopeTenant, "POST "+APIV1Prefix+"/tags", h.handleCreate)))
	r.Mux.Handle("PATCH "+APIV1Prefix+"/tags/{id}", r.Console(identity.PermLinksWrite, h.handleUpdate))
	r.Mux.Handle("DELETE "+APIV1Prefix+"/tags/{id}", r.Console(identity.PermLinksWrite, h.handleDelete))
}
