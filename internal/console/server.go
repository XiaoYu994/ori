// Package console 放管理进程（console）的 HTTP 壳层：路由装配、鉴权、CSRF、幂等、按租户/IP 限流、能力发现与可插拔业务模块接口。
package console

import (
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/platform/httpx"
	"ori/internal/platform/ratelimit/redisrl"
)

// DefaultAccessLogSlowThreshold 是管理进程访问日志判定慢请求并升为 Warn 的默认耗时门槛。
const DefaultAccessLogSlowThreshold = 500 * time.Millisecond

// Options 是管理进程的鉴权、授权、可插拔认证方式与业务模块装配选项。
type Options struct {
	Keys       APIKeyAuthenticator
	Authorizer Authorizer
	// Sessions 非空时支持会话 Cookie + X-Org-ID 鉴权，并注册 logout 和 /me。
	Sessions SessionStore
	// IdentityBinder 非空且 Sessions 非空时，登录插件同时开启已登录态身份绑定入口。
	IdentityBinder IdentityBinder
	// AuthMethods 是启用的用户登录方式插件（如 OIDC、GitHub、邮箱/手机号 OTP）。
	AuthMethods []AuthMethod
	// Modules 是启用的 HTTP 业务模块（links、tags、orgs、members、invitations、api_keys、audit、webhooks、analytics 等）。
	Modules []Module
	// Idempotency 非空时为 POST /links、POST /tags、POST /orgs 开启 Idempotency-Key 去重与响应重放。
	Idempotency IdempotencyStore
	// RiskScanEnabled 与 EmailEnabled 用于在 /api/v1/capabilities 报告非 HTTP 后台特性状态。
	RiskScanEnabled bool
	EmailEnabled    bool
	// WebDistDir 非空时在 / 挂载前端构建产物（SPA），不拦截 /api/*、/r/* 和运维端点。
	WebDistDir string
	// PublicBaseURL 是公开短链跳转基地址（如 https://s.example.com），随 /api/v1/capabilities 下发给前端展示与复制。
	PublicBaseURL string
	// RegistrationMode 控制公开注册准入（open 或 invite_only），并随 /api/v1/capabilities 宣告给前端。
	RegistrationMode string
	// DemoSandbox 非空时在 /api/v1/capabilities 下发演示沙盒允许的目标域名白名单。
	DemoSandbox *DemoSandboxPolicy
	// SessionTTL 是新建服务端会话的有效期；不大于 0 时使用 identity.DefaultSessionTTL。
	SessionTTL time.Duration
	// TrustProxyHeaders 与 TrustedProxyCIDRs 控制访问日志与鉴权前按 IP 限流的客户端 IP 解析。
	TrustProxyHeaders bool
	TrustedProxyCIDRs []netip.Prefix
	// IPRateLimit 与 IPRateBurst 控制鉴权前按源 IP 限流（RPS 与突发容量；<=0 时不启用）。
	IPRateLimit int
	IPRateBurst int
	// RateLimitRedis 非空时租户与 IP 限流器切换为 Redis Lua 分布式模式，失败时自动降级本地桶。
	RateLimitRedis   redisrl.Scripter
	RateLimitTimeout time.Duration
	// AccessLogSlowThreshold 是管理面访问日志标记 slow=true 并升为 Warn 的耗时门槛（<=0 时用 DefaultAccessLogSlowThreshold）。
	AccessLogSlowThreshold time.Duration
}

// Server 持有管理进程壳层核心依赖与已注册的业务模块，复用 httpx 提供的运维端点与通用中间件。
type Server struct {
	base             *httpx.Server
	logger           *slog.Logger
	requestTimeout   time.Duration
	keys             APIKeyAuthenticator
	sessions         SessionAuthenticator
	authz            Authorizer
	csrf             *http.CrossOriginProtection
	auth             *authHandler
	modules          []Module
	moduleSet        map[string]struct{}
	errorMappers     []*ErrorMapper
	shutdownOnce     sync.Once
	shutdownCh       chan struct{}
	idempotency      IdempotencyStore
	riskScanEnabled  bool
	emailEnabled     bool
	web              http.Handler
	publicBaseURL    string
	registrationMode string
	demoSandbox      *DemoSandboxPolicy
	limiter          *redisrl.Limiter[int64]
	ipLimiter        *ipRateLimiter
	// 限流指标只属于管理 API；在 newServer 里注册一次，不在 Routes 中重复注册。
	rateLimited            prometheus.Counter
	ipRateLimited          prometheus.Counter
	rateLimitFallback      *prometheus.CounterVec
	rateLimitRedisDuration *prometheus.HistogramVec
}

// serverDeps 是 newServer 的参数，避免一长串容易错位的位置参数。
type serverDeps struct {
	logger                 *slog.Logger
	keys                   APIKeyAuthenticator
	sessions               SessionAuthenticator
	authorizer             Authorizer
	sessionMgr             SessionManager
	identityBinder         IdentityBinder
	authMethods            []AuthMethod
	modules                []Module
	idempotency            IdempotencyStore
	riskScanEnabled        bool
	emailEnabled           bool
	webDistDir             string
	publicBaseURL          string
	registrationMode       string
	demoSandbox            *DemoSandboxPolicy
	sessionTTL             time.Duration
	trustProxyHeaders      bool
	trustedProxyCIDRs      []netip.Prefix
	ipRateLimit            int
	ipRateBurst            int
	rateLimitRedis         redisrl.Scripter
	rateLimitTimeout       time.Duration
	accessLogSlowThreshold time.Duration
	requestTimeout         time.Duration
	registry               *prometheus.Registry
}

/*
New 组装管理进程，不注册跳转路由。
Authorizer 为 nil 时，已经通过鉴权的管理请求返回 500，而不是放开权限。
Keys 为 nil 时，带 Authorization 的请求返回 500；不带 Authorization 且 Sessions 非空时仍走会话鉴权。
Keys 和 Sessions 都为空时，管理请求返回 500。
*/
func New(logger *slog.Logger, requestTimeout time.Duration, registry *prometheus.Registry, opts Options) *Server {
	return newServer(serverDeps{
		logger:                 logger,
		keys:                   opts.Keys,
		sessions:               opts.Sessions,
		authorizer:             opts.Authorizer,
		sessionMgr:             opts.Sessions,
		identityBinder:         opts.IdentityBinder,
		authMethods:            opts.AuthMethods,
		modules:                opts.Modules,
		idempotency:            opts.Idempotency,
		riskScanEnabled:        opts.RiskScanEnabled,
		emailEnabled:           opts.EmailEnabled,
		webDistDir:             opts.WebDistDir,
		publicBaseURL:          opts.PublicBaseURL,
		registrationMode:       opts.RegistrationMode,
		demoSandbox:            opts.DemoSandbox,
		sessionTTL:             opts.SessionTTL,
		trustProxyHeaders:      opts.TrustProxyHeaders,
		trustedProxyCIDRs:      opts.TrustedProxyCIDRs,
		ipRateLimit:            opts.IPRateLimit,
		ipRateBurst:            opts.IPRateBurst,
		rateLimitRedis:         opts.RateLimitRedis,
		rateLimitTimeout:       opts.RateLimitTimeout,
		accessLogSlowThreshold: opts.AccessLogSlowThreshold,
		requestTimeout:         requestTimeout,
		registry:               registry,
	})
}

func newServer(d serverDeps) *Server {
	base := httpx.New(d.logger, d.requestTimeout, d.registry)
	base.SetTrustedProxies(d.trustProxyHeaders, d.trustedProxyCIDRs)
	slowThreshold := d.accessLogSlowThreshold
	if slowThreshold <= 0 {
		slowThreshold = DefaultAccessLogSlowThreshold
	}
	base.SetAccessLog(httpx.AccessLogOptions{
		SampleRate:    1,
		SlowThreshold: slowThreshold,
	})
	logger := base.Logger()
	csrf := http.NewCrossOriginProtection()

	var auth *authHandler
	hasNonNilMethod := false
	for _, m := range d.authMethods {
		if m != nil {
			hasNonNilMethod = true
			break
		}
	}
	if hasNonNilMethod || d.sessionMgr != nil {
		auth = newAuthHandler(logger, d.authMethods, d.sessionMgr, d.identityBinder, csrf, d.sessionTTL)
	}

	modules, moduleSet := indexModules(d.modules)
	var (
		streamRoutes  []string
		routeTimeouts map[string]time.Duration
		errorMappers  []*ErrorMapper
	)
	seenMappers := make(map[*ErrorMapper]struct{})
	addMapper := func(m *ErrorMapper) {
		if m == nil {
			return
		}
		if _, exists := seenMappers[m]; exists {
			return
		}
		seenMappers[m] = struct{}{}
		errorMappers = append(errorMappers, m)
	}
	addRouteTimeouts := func(timeouts map[string]time.Duration) {
		for pattern, timeout := range timeouts {
			// 路由级超时只用于给外部网络往返提供最小保障：不超过全局 request_timeout 时直接沿用全局超时，
			// 既不压低运维放宽的全局时限，也避免无意义的额外 context 包装。
			if pattern == "" || timeout <= d.requestTimeout {
				continue
			}
			if routeTimeouts == nil {
				routeTimeouts = make(map[string]time.Duration, len(timeouts))
			}
			if cur, exists := routeTimeouts[pattern]; !exists || timeout > cur {
				routeTimeouts[pattern] = timeout
			}
		}
	}
	for _, m := range modules {
		if sr, ok := m.(StreamRouteProvider); ok {
			streamRoutes = append(streamRoutes, sr.StreamRoutes()...)
		}
		if tp, ok := m.(RouteTimeoutProvider); ok {
			addRouteTimeouts(tp.RouteTimeouts())
		}
		if ep, ok := m.(ErrorMapperProvider); ok {
			addMapper(ep.ErrorMapper())
		}
	}
	if auth != nil {
		for _, m := range auth.methods {
			if tp, ok := m.(RouteTimeoutProvider); ok {
				addRouteTimeouts(tp.RouteTimeouts())
			}
			if ep, ok := m.(ErrorMapperProvider); ok {
				addMapper(ep.ErrorMapper())
			}
		}
	}
	if len(streamRoutes) > 0 {
		base.SetStreamRoutes(streamRoutes...)
	}
	if len(routeTimeouts) > 0 {
		base.SetRouteTimeouts(routeTimeouts)
	}

	var web http.Handler
	if d.webDistDir != "" {
		web = newWebSPAHandler(d.webDistDir, logger)
	}
	rateLimitFallback := newRateLimitFallbackCounter(d.registry)
	rateLimitRedisDuration := newRateLimitRedisDurationHistogram(d.registry)
	return &Server{
		base:                   base,
		logger:                 logger,
		requestTimeout:         d.requestTimeout,
		keys:                   d.keys,
		sessions:               d.sessions,
		authz:                  d.authorizer,
		csrf:                   csrf,
		auth:                   auth,
		modules:                modules,
		moduleSet:              moduleSet,
		errorMappers:           errorMappers,
		shutdownCh:             make(chan struct{}),
		idempotency:            d.idempotency,
		riskScanEnabled:        d.riskScanEnabled,
		emailEnabled:           d.emailEnabled,
		web:                    web,
		publicBaseURL:          d.publicBaseURL,
		registrationMode:       d.registrationMode,
		demoSandbox:            d.demoSandbox,
		limiter:                newTenantRateLimiter(d.rateLimitRedis, d.rateLimitTimeout, logger, rateLimitFallback, rateLimitRedisDuration),
		ipLimiter:              newIPRateLimiter(d.ipRateLimit, d.ipRateBurst, defaultMaxIPBuckets, d.rateLimitRedis, d.rateLimitTimeout, logger, rateLimitFallback, rateLimitRedisDuration),
		rateLimited:            newRateLimitedCounter(d.registry),
		ipRateLimited:          newIPRateLimitedCounter(d.registry),
		rateLimitFallback:      rateLimitFallback,
		rateLimitRedisDuration: rateLimitRedisDuration,
	}
}

// RateLimitMode 返回当前管理面限流器的运行模式（"redis" 或 "local"）。
func (s *Server) RateLimitMode() string {
	return s.limiter.Mode()
}

func (s *Server) hasModule(name string) bool {
	_, ok := s.moduleSet[name]
	return ok
}

// SetReadiness 接入就绪检查；后一次调用覆盖前一次。
func (s *Server) SetReadiness(checks ...httpx.ReadyCheck) {
	s.base.SetReadiness(checks...)
}

// SetDraining 让 /readyz 开始返回 503，并广播通知所有活跃 SSE 长连接立即退出以免阻塞关停。
func (s *Server) SetDraining() {
	s.base.SetDraining()
	if s.shutdownCh != nil {
		s.shutdownOnce.Do(func() {
			close(s.shutdownCh)
		})
	}
}
