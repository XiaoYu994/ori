/*
Package httpx 提供零业务依赖的通用 HTTP 底座。

包含中间件链、请求编号（及 slog 注入）、访问日志、HTTP 指标、OpenTelemetry HTTP 入口追踪、panic 兜底、请求超时、
/healthz /readyz /metrics /debug/pprof/ 运维端点、客户端 IP 提取与通用 JSON/错误响应。
本包不 import 任何业务领域包，由 redirector 和 console 的 HTTP 包复用。
*/
package httpx

import (
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/trace"

	"ori/internal/platform/logx"
)

const (
	healthzPath = "/healthz"
	readyzPath  = "/readyz"
	// metricsPath 是抓取路径。observe（访问日志和 HTTP 指标）跳过它，避免抓取污染业务指标。
	metricsPath = "/metrics"
)

// isMetricsRequest 判断请求是否打到抓取端点；observe（访问日志和 HTTP 指标）跳过它。
func isMetricsRequest(r *http.Request) bool {
	return r.URL.Path == metricsPath
}

// isProbeRequest 判断请求是否打到存活或就绪探针。
func isProbeRequest(r *http.Request) bool {
	return r.URL.Path == healthzPath || r.URL.Path == readyzPath
}

/*
Server 提供两个进程共用的 HTTP 底座：已包装 requestIDHandler 的 logger、
/healthz /readyz /metrics、摘流状态与标准中间件链。
由 redirector 和 console 的 Server 组合使用。
*/
type Server struct {
	logger         *slog.Logger
	accessLog      accessLogger
	trustProxy     bool
	trustedProxies []netip.Prefix
	requestTimeout time.Duration
	registry       *prometheus.Registry
	metrics        *httpMetrics
	streamRoutes   map[string]struct{}
	routeTimeouts  map[string]time.Duration
	/*
		ready 是 /readyz 要问的检查项，readyWired 记录 SetReadiness 有没有调用过。
		两者分开：没接线要返回 503，接了线但一项都不查是合法的（redirector 就是这样）。
	*/
	ready      []ReadyCheck
	readyWired bool
	/*
		draining 为 true 时 /readyz 直接返回 503。关停时先置上，等探针把副本摘掉，再关闭监听。
		/healthz 不看它：进程还活着，不该被当成需要重启。
	*/
	draining atomic.Bool
}

/*
New 创建 HTTP 底座：给 logger 幂等套上 logx.WrapContext，并在 registry 上注册一次 HTTP 指标。
requestTimeout 是每个请求的处理时限，由 timeout 中间件执行，必须为正。
registry 由 main 创建并注入，测试每次传一个新的 Registry，避免同名指标重复注册。
*/
func New(logger *slog.Logger, requestTimeout time.Duration, registry *prometheus.Registry) *Server {
	var handler slog.Handler
	if logger != nil {
		handler = logger.Handler()
	}
	wrapped := slog.New(logx.WrapContext(handler))
	return &Server{
		logger: wrapped,
		accessLog: newAccessLogger(wrapped, AccessLogOptions{
			SampleRate:    1,
			SlowThreshold: DefaultSlowRequestThreshold,
		}),
		requestTimeout: requestTimeout,
		registry:       registry,
		metrics:        newHTTPMetrics(registry),
	}
}

// SetAccessLog 配置 HTTP 访问日志的分级、采样与慢请求门槛。
func (s *Server) SetAccessLog(opts AccessLogOptions) {
	s.accessLog = newAccessLogger(s.logger, opts)
}

/*
SetTrustedProxies 配置客户端 IP 解析是否信任代理头及多跳可信代理网段。
客户端 IP 在 observe 入口解析一次并写入 context，供访问日志、限流与点击访客哈希共用。
*/
func (s *Server) SetTrustedProxies(trustHeaders bool, cidrs []netip.Prefix) {
	s.trustProxy = trustHeaders
	s.trustedProxies = slices.Clone(cidrs)
}

/*
SetStreamRoutes 注册需豁免全局短超时、慢请求日志告警与常规耗时直方图的长连接流式路由模式
（格式与 http.ServeMux 模式一致，如 "GET /api/v1/events"）。应在调用 Handler 前配置。
*/
func (s *Server) SetStreamRoutes(patterns ...string) {
	if len(patterns) == 0 {
		s.streamRoutes = nil
		return
	}
	set := make(map[string]struct{}, len(patterns))
	for _, p := range patterns {
		if p != "" {
			set[p] = struct{}{}
		}
	}
	s.streamRoutes = set
}

func (s *Server) isStreamRoute(route string) bool {
	if route == "" || len(s.streamRoutes) == 0 {
		return false
	}
	_, ok := s.streamRoutes[route]
	return ok
}

/*
SetRouteTimeouts 为特定路由模式注册独立请求处理时限（格式与 http.ServeMux 模式一致，
如 "GET /api/v1/auth/github/callback"），仅对非流式路由生效。应在调用 Handler 前配置。
*/
func (s *Server) SetRouteTimeouts(timeouts map[string]time.Duration) {
	if len(timeouts) == 0 {
		s.routeTimeouts = nil
		return
	}
	cloned := make(map[string]time.Duration, len(timeouts))
	for pattern, d := range timeouts {
		if pattern != "" && d > 0 {
			cloned[pattern] = d
		}
	}
	if len(cloned) == 0 {
		s.routeTimeouts = nil
		return
	}
	s.routeTimeouts = cloned
}

func (s *Server) routeTimeout(route string) time.Duration {
	if route == "" || len(s.routeTimeouts) == 0 {
		return 0
	}
	return s.routeTimeouts[route]
}

// Logger 返回已经包好上下文提取器的日志器；带请求 context 的日志会自动写上关联字段。
func (s *Server) Logger() *slog.Logger {
	return s.logger
}

/*
Handler 创建独立的 ServeMux，注册 /healthz、/readyz、/metrics，调用 register 挂载业务路由，
再按固定顺序包上全套通用中间件。每次都用新 mux 并将其传给指标中间件查路由模式。
*/
func (s *Server) Handler(register func(mux *http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	s.registerOperational(mux)
	if register != nil {
		register(mux)
	}
	return s.withMiddleware(mux, true)
}

/*
BusinessHandler 创建仅含业务路由的 ServeMux 并包上标准中间件（不包含 /healthz、/readyz、/metrics）。
当业务进程配置独立运维端口（OPS_ADDR / CONSOLE_OPS_ADDR）时使用。
*/
func (s *Server) BusinessHandler(register func(mux *http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	if register != nil {
		register(mux)
	}
	return s.withMiddleware(mux, false)
}

/*
OpsHandler 创建仅含 /healthz、/readyz、/metrics 运维端点的 ServeMux 并包上标准中间件。
*/
func (s *Server) OpsHandler() http.Handler {
	return s.OpsHandlerWith(nil)
}

/*
OpsHandlerWith 创建含 /healthz、/readyz、/metrics 及额外内部运维端点（如 /internal/tls-ask）的 ServeMux 并包上标准中间件。
额外路由只挂载到运维处理器，绝不暴露于公开业务处理器。
*/
func (s *Server) OpsHandlerWith(register func(mux *http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	s.registerOperational(mux)
	if register != nil {
		register(mux)
	}
	return s.withMiddleware(mux, true)
}

// registerOperational 注册两个进程都有的运维端点。
func (s *Server) registerOperational(mux *http.ServeMux) {
	mux.HandleFunc("GET "+healthzPath, s.handleHealthz)
	mux.HandleFunc("GET "+readyzPath, s.handleReadyz)
	// /metrics 用注入的 Registry；promhttp.Handler() 抓的是 DefaultGatherer，注入的指标不会出现。
	mux.Handle("GET "+metricsPath, promhttp.HandlerFor(s.registry, promhttp.HandlerOpts{}))
}

/*
withMiddleware 给一组路由套上中间件。
observe 在最外层统一签发 X-Request-Id、解析客户端 IP、挂载 RequestEvent / requestMeta 与可选 OTel Span，
将原本分散的多次 r.WithContext 浅拷贝收口为一次，并放在 recoverer 外面：
panic 被写成 500 之后，访问日志、指标和 Span 状态码也都是 500。
timeout 在最里层：它只约束 handler，日志和 panic 兜底要完整执行，不能被时限打断。
mux 必须是这组路由自己的，observe 靠它查路由模式。
*/
func (s *Server) withMiddleware(mux *http.ServeMux, opsMounted bool) http.Handler {
	return chain(mux,
		s.observe(mux, opsMounted),
		recoverer(s.logger),
		timeoutExceptStream(s.requestTimeout),
	)
}

func (s *Server) observe(mux *http.ServeMux, opsMounted bool) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := attachRequestID(w, r)
			if opsMounted && isMetricsRequest(r) {
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			ip, fromTrusted := resolveClientIP(r, s.trustProxy, s.trustedProxies)
			ctx, ev := logx.WithRequestEvent(ctx)
			route := routePattern(mux, r)
			stream := s.isStreamRoute(route)
			probe := opsMounted && isProbeRequest(r)
			if ip != "" || fromTrusted || stream {
				ctx = withRequestMeta(ctx, requestMeta{
					clientIP:     ip,
					trustedProxy: fromTrusted,
					streamRoute:  stream,
				})
			}
			if !stream {
				if rt := s.routeTimeout(route); rt > 0 {
					ctx = withRouteTimeout(ctx, rt)
				}
			}

			var span trace.Span
			if !probe {
				ctx, span = startRequestSpan(ctx, r, route)
			}
			r = r.WithContext(ctx)

			start := time.Now()
			sw := acquireStatusWriter(w)
			defer func() {
				dur := time.Since(start)
				status := responseStatus(sw, r)
				bytesWritten := sw.bytes
				releaseStatusWriter(sw)

				s.metrics.observe(route, r.Method, status, dur, stream)
				level, slow, sampleRate, needLog := s.accessLog.prepare(ctx, status, dur, probe, stream, ev)
				needSpan := span != nil && span.IsRecording()
				if needLog || needSpan {
					snap := ev.Snapshot()
					if needLog {
						s.accessLog.emit(ctx, r, route, ip, status, bytesWritten, dur, snap, level, slow, sampleRate)
					}
					if needSpan {
						finishRequestSpan(span, status, bytesWritten, snap)
					}
				}
				if span != nil && !needSpan {
					span.End()
				}
			}()
			next.ServeHTTP(sw, r)
		})
	}
}
