package console

import (
	"context"
	"net/http"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/httpx"
)

const (
	// APIV1Prefix 是管理 API 的版本前缀。
	APIV1Prefix = "/api/v1"
)

/*
Routes 返回管理进程的路由：能力发现、已注册 AuthMethod 与会话路由、业务模块、
前端 SPA 以及运维端点。
鉴权和限流只包受保护的管理 API。能力发现、登录流程、登出、/me、存活/就绪检查与指标不经过按租户限流。
每个管理路由单独包：ServeMux 没有路由组，套在 /api/v1/ 前缀上的中间件不会被更具体的路由继承。
*/
func (s *Server) registerRoutes(mux *http.ServeMux) {
	mux.Handle("GET "+capabilitiesPath, s.ipRateLimit(NoStore(http.HandlerFunc(s.handleCapabilities))))
	if s.auth != nil {
		s.auth.registerRoutes(mux, s.ipRateLimit)
	}
	reg := RouteRegistrar{
		Mux:                  mux,
		IPRateLimit:          s.ipRateLimit,
		Console:              s.consoleRoute,
		StreamConsole:        s.streamConsoleRoute,
		StreamUserConsole:    s.streamUserConsoleRoute,
		UserConsole:          s.userConsoleRoute,
		NoStoreCSRF:          s.noStoreCSRFRoute,
		APIKeyOnly:           s.apiKeyOnlyRoute,
		InternalAPITransport: s.newInternalAPITransport(mux),
		Idempotency:          s.idempotencyRoute,
		IdempotencyWithLimit: s.idempotencyRouteWithLimit,
		HasModule:            s.hasModule,
		CSRF:                 s.csrf,
		Authorizer:           s.authz,
		ShutdownCh:           s.shutdownCh,
		Logger:               s.logger,
	}
	for _, m := range s.modules {
		m.RegisterRoutes(reg)
	}
	if s.web != nil {
		mux.Handle("/", wrapWebWithAPIMethodCheck(mux, s.web, s.logger))
	}
}

func (s *Server) Routes() http.Handler {
	return s.wrapErrorMappers(s.base.Handler(s.registerRoutes))
}

// RoutesBusiness 只返回管理 API 与前端路由（供启用 CONSOLE_OPS_ADDR 时使用）。
func (s *Server) RoutesBusiness() http.Handler {
	return s.wrapErrorMappers(s.base.BusinessHandler(s.registerRoutes))
}

func (s *Server) wrapErrorMappers(next http.Handler) http.Handler {
	if len(s.errorMappers) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(withErrorMappers(r.Context(), s.errorMappers)))
	})
}

// OpsHandler 只返回 /healthz、/readyz、/metrics 运维端点。
func (s *Server) OpsHandler() http.Handler {
	return s.base.OpsHandler()
}

/*
consoleRoute 给管理 handler 套上鉴权前按 IP 限流、鉴权、按租户限流和权限校验。
顺序不能反：
1. ipRateLimit 挡掉鉴权前伪造 token 的单源洪水；
2. authenticate 确定租户和执行者身份；
3. rateLimit 放在 requirePerm 外面，避免低权限密钥疯狂刷写接口时绕过限流（也保护以后更重的 Authorizer 实现）；
4. requirePerm 最后按动作校验权限。
超限或无权限的请求都不会进入 handler，也不会查库或更新缓存。
*/
func (s *Server) consoleRoute(perm identity.Perm, h http.HandlerFunc) http.Handler {
	protected := s.requirePerm(perm, h)
	outer := s.ipRateLimit(s.authenticate(s.rateLimit(protected)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isInternalAPIKeyDispatch(r.Context()) {
			p, ok := principalFrom(r.Context())
			if !ok || !identity.ValidAPIKeyPrincipal(p) {
				s.logger.ErrorContext(r.Context(), "invalid principal in internal api dispatch")
				httpx.WriteError(s.logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
				return
			}
			protected.ServeHTTP(w, r)
			return
		}
		outer.ServeHTTP(w, r)
	})
}

func (s *Server) apiKeyOnlyRoute(h http.HandlerFunc) http.Handler {
	return NoStore(s.ipRateLimit(s.authenticateAPIKeyOnly(s.rateLimit(h))))
}

/*
streamConsoleRoute 为 SSE 等长连接路由把“握手阶段短超时”和“长流无短超时”解耦：
 1. /api/v1/events 已从 httpx 全局 timeout 豁免，这里仅在 ipRateLimit/authenticate/rateLimit/requirePerm
    期间施加 requestTimeout，避免认证慢查询拖死；
 2. 握手通过后立即释放计时器，并用剥离短超时的基础 ctx（保留客户端断开取消、request_id 与主体上下文）进入流式 handler。
*/
func (s *Server) streamConsoleRoute(perm identity.Perm, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		baseCtx := r.Context()
		authCtx := baseCtx
		cancel := func() {}
		if s.requestTimeout > 0 {
			authCtx, cancel = context.WithTimeout(baseCtx, s.requestTimeout)
		}

		var (
			authedPrincipal identity.Principal
			passed          bool
		)
		guard := s.consoleRoute(perm, func(w http.ResponseWriter, r *http.Request) {
			p, ok := PrincipalOrInternalError(s.logger, w, r)
			if !ok {
				return
			}
			authedPrincipal = p
			passed = true
		})
		guard.ServeHTTP(w, r.WithContext(authCtx))
		cancel()
		if !passed {
			return
		}
		if httpx.IsClientGone(s.logger, r) {
			return
		}
		// 流式路由（SSE、CSV 导出）解除 http.Server 默认短 WriteTimeout，
		// 改由各流式 handler 通过 WithFirstBatchContext / ResponseController 自行施加有界写截止，
		// 避免首包查询超过 10s 后连接在写回 JSON 504 或 HEAD 响应头前被底层提前切断。
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		h.ServeHTTP(w, r.WithContext(withAuthenticatedContext(baseCtx, authedPrincipal)))
	})
}

// userConsoleRoute 在 consoleRoute 基础上叠加 Cache-Control: no-store 与仅允许会话用户的纵深防御。
func (s *Server) userConsoleRoute(perm identity.Perm, h http.HandlerFunc) http.Handler {
	return NoStore(s.consoleRoute(perm, requireUser(s.logger)(h).ServeHTTP))
}

// streamUserConsoleRoute 在 streamConsoleRoute 基础上叠加 Cache-Control: no-store 与仅允许会话用户的纵深防御。
func (s *Server) streamUserConsoleRoute(perm identity.Perm, h http.HandlerFunc) http.Handler {
	return NoStore(s.streamConsoleRoute(perm, requireUser(s.logger)(h).ServeHTTP))
}

func (s *Server) noStoreCSRFRoute(h http.HandlerFunc) http.Handler {
	return s.ipRateLimit(NoStore(RequireCSRF(s.logger, s.csrf)(h)))
}

func (s *Server) idempotencyRoute(scope IdempotencyScope, routePattern string, h http.HandlerFunc) http.HandlerFunc {
	return requireIdempotency(s.logger, s.idempotency, scope, routePattern, h)
}

func (s *Server) idempotencyRouteWithLimit(scope IdempotencyScope, routePattern string, maxBodyBytes int64, h http.HandlerFunc) http.HandlerFunc {
	return requireIdempotencyWithLimit(s.logger, s.idempotency, scope, routePattern, maxBodyBytes, h)
}
