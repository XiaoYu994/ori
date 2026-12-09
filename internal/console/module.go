package console

import (
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/httpx"
)

const (
	// ModuleLinks 是核心短链 CRUD 管理模块名。
	ModuleLinks = "links"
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
	// ModuleBulkImport 是 CSV 批量导入短链异步作业与失败明细模块名。
	ModuleBulkImport = "bulk_import"
	// ModuleEvents 是跨副本 SSE 实时事件流推送模块名。
	ModuleEvents = "events"
	// ModuleDomains 是自定义品牌域名绑定与 DNS 验证模块名。
	ModuleDomains = "domains"
	// ModuleMCP 是远程 Streamable HTTP MCP 服务模块名。
	ModuleMCP = "mcp"
)

/*
RouteRegistrar 向可选 HTTP 业务模块暴露受控的路由注册与通用中间件包装能力。
模块无需触碰 Server 内部字段，只依赖最小注册上下文。
*/
type RouteRegistrar struct {
	Mux                  *http.ServeMux
	IPRateLimit          func(http.Handler) http.Handler
	Console              func(perm identity.Perm, h http.HandlerFunc) http.Handler
	StreamConsole        func(perm identity.Perm, h http.HandlerFunc) http.Handler
	StreamUserConsole    func(perm identity.Perm, h http.HandlerFunc) http.Handler
	UserConsole          func(perm identity.Perm, h http.HandlerFunc) http.Handler
	NoStoreCSRF          func(h http.HandlerFunc) http.Handler
	APIKeyOnly           func(h http.HandlerFunc) http.Handler
	InternalAPITransport http.RoundTripper
	Idempotency          func(scope IdempotencyScope, routePattern string, h http.HandlerFunc) http.HandlerFunc
	IdempotencyWithLimit func(scope IdempotencyScope, routePattern string, maxBodyBytes int64, h http.HandlerFunc) http.HandlerFunc
	HasModule            func(name string) bool
	CSRF                 *http.CrossOriginProtection
	Authorizer           Authorizer
	ShutdownCh           <-chan struct{}
	Logger               *slog.Logger
}

// WrapModuleIdempotency 在启用幂等存储时为模块写路由包裹 Idempotency-Key 中间件。
func WrapModuleIdempotency(r RouteRegistrar, scope IdempotencyScope, routePattern string, h http.HandlerFunc) http.HandlerFunc {
	if r.Idempotency == nil {
		return h
	}
	return r.Idempotency(scope, routePattern, h)
}

// WrapModuleIdempotencyWithLimit 为使用大请求体的模块写路由按给定上限包裹 Idempotency-Key 中间件。
func WrapModuleIdempotencyWithLimit(r RouteRegistrar, scope IdempotencyScope, routePattern string, maxBodyBytes int64, h http.HandlerFunc) http.HandlerFunc {
	if r.IdempotencyWithLimit != nil {
		return r.IdempotencyWithLimit(scope, routePattern, maxBodyBytes, h)
	}
	return WrapModuleIdempotency(r, scope, routePattern, h)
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

// ErrorMapper 将单个业务域的领域错误映射为结构化 HTTP 错误。
// 同一业务域下的多个 Module / AuthMethod 可共享同一个包级 *ErrorMapper 单例指针，
// 控制台启动装配时按指针去重，避免重复执行同一映射函数。
type ErrorMapper struct {
	fn func(err error) (*httpx.APIError, bool)
}

// NewErrorMapper 构造一个可复用的域级错误映射器；fn 为 nil 时返回 nil。
func NewErrorMapper(fn func(err error) (*httpx.APIError, bool)) *ErrorMapper {
	if fn == nil {
		return nil
	}
	return &ErrorMapper{fn: fn}
}

// MapError 调用内部错误映射函数；接收者或映射函数为 nil 时返回 (nil, false)。
func (m *ErrorMapper) MapError(err error) (*httpx.APIError, bool) {
	if m == nil || m.fn == nil {
		return nil, false
	}
	return m.fn(err)
}

// ErrorMapperProvider 允许可选业务模块或登录插件向控制台注册域级错误映射器，
// 使控制台壳层不再维护跨业务域的集中错误映射表。
type ErrorMapperProvider interface {
	ErrorMapper() *ErrorMapper
}

// StreamRouteProvider 允许长连接模块声明需要豁免全局短超时的路由模式（如 "GET /api/v1/events"）。
type StreamRouteProvider interface {
	StreamRoutes() []string
}

// RouteTimeoutProvider 允许业务模块或登录插件为涉及外部网络往返的特定路由声明最小请求超时
// （例如 OAuth/OIDC 回调需串联公网 IdP 请求，不宜被全局短 request_timeout 截断）。
type RouteTimeoutProvider interface {
	RouteTimeouts() map[string]time.Duration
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
