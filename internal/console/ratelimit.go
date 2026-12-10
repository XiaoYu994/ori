package console

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
	"ori/internal/platform/ratelimit"
	"ori/internal/platform/ratelimit/redisrl"
)

const (
	rateLimitedMetricName       = "ori_rate_limited_total"
	ipRateLimitedMetricName     = "ori_ip_rate_limited_total"
	rateLimitFallbackMetricName = "ori_ratelimit_fallback_total"
	rateLimitRedisDurationName  = "ori_ratelimit_redis_duration_seconds"
	defaultMaxIPBuckets         = ratelimit.DefaultMaxBuckets

	rateLimitTenantPrefix = "ori:rl:tenant:"
	rateLimitIPPrefix     = "ori:rl:ip:"

	rateLimitScopeTenant = "tenant"
	rateLimitScopeIP     = "ip"
	fallbackWarnInterval = 10 * time.Second
)

var rateLimitDurationBuckets = prometheus.ExponentialBuckets(0.0001, 2, 16)

func newRateLimitedCounter(registry *prometheus.Registry) prometheus.Counter {
	// 租户 ID 不能做 label：租户数量无上界，会把时间序列撑开。这里只记总数。
	c := prometheus.NewCounter(prometheus.CounterOpts{
		Name: rateLimitedMetricName,
		Help: "Total number of management API requests rejected by the per-tenant rate limiter.",
	})
	registry.MustRegister(c)
	return c
}

func newIPRateLimitedCounter(registry *prometheus.Registry) prometheus.Counter {
	// 来源 IP 基数无界，不放入 label，防止 Prometheus 时序膨胀。
	c := prometheus.NewCounter(prometheus.CounterOpts{
		Name: ipRateLimitedMetricName,
		Help: "Total number of management API requests rejected by the pre-auth per-IP rate limiter.",
	})
	registry.MustRegister(c)
	return c
}

func newRateLimitFallbackCounter(registry *prometheus.Registry) *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: rateLimitFallbackMetricName,
		Help: "Total number of distributed rate limit checks that fell back to the local limiter by scope.",
	}, []string{"scope"})
	c.WithLabelValues(rateLimitScopeTenant)
	c.WithLabelValues(rateLimitScopeIP)
	registry.MustRegister(c)
	return c
}

func newRateLimitRedisDurationHistogram(registry *prometheus.Registry) *prometheus.HistogramVec {
	h := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    rateLimitRedisDurationName,
		Help:    "Distributed Redis rate limiter script duration in seconds by scope and result.",
		Buckets: rateLimitDurationBuckets,
	}, []string{"scope", "result"})
	registry.MustRegister(h)
	return h
}

func newRateLimitObserver(
	logger *slog.Logger,
	scope string,
	fallback *prometheus.CounterVec,
	duration *prometheus.HistogramVec,
) func(context.Context, redisrl.AllowResult, time.Duration, error) {
	warnGate := logx.NewThrottler(fallbackWarnInterval)
	return func(ctx context.Context, res redisrl.AllowResult, d time.Duration, err error) {
		switch res {
		case redisrl.ResultAllowed, redisrl.ResultRejected:
			if duration != nil {
				duration.WithLabelValues(scope, string(res)).Observe(d.Seconds())
			}
		case redisrl.ResultFallback:
			if fallback != nil {
				fallback.WithLabelValues(scope).Inc()
			}
			if duration != nil {
				duration.WithLabelValues(scope, string(res)).Observe(d.Seconds())
			}
			if logger != nil {
				if allow, suppressed := warnGate.Allow(); allow {
					if suppressed > 0 {
						logger.WarnContext(ctx, "rate limit redis fallback to local", "scope", scope, "err", err, "suppressed", suppressed)
					} else {
						logger.WarnContext(ctx, "rate limit redis fallback to local", "scope", scope, "err", err)
					}
				}
			}
		case redisrl.ResultLocal, redisrl.ResultCanceled:
			// 本地模式或调用方 ctx 已取消均不计入 Redis 耗时与降级指标。
		}
	}
}

func newTenantRateLimiter(
	rdb redisrl.Scripter,
	opTimeout time.Duration,
	logger *slog.Logger,
	fallback *prometheus.CounterVec,
	duration *prometheus.HistogramVec,
) *redisrl.Limiter[int64] {
	return redisrl.New[int64](rdb, redisrl.Options[int64]{
		Prefix:    rateLimitTenantPrefix,
		FormatKey: func(id int64) string { return strconv.FormatInt(id, 10) },
		OpTimeout: opTimeout,
		OnObserve: newRateLimitObserver(logger, rateLimitScopeTenant, fallback, duration),
	})
}

/*
ipRateLimiter 是鉴权前的有界源 IP 限流器，阻断伪造凭证或未授权洪水穿透查库。
配置 REDIS_URL 时通过 Redis Lua GCRA 实现多副本一致限流；Redis 故障或超时时平滑降级到精确 LRU 本地桶。
*/
type ipRateLimiter struct {
	limiter *redisrl.Limiter[string]
	rps     int
	burst   int
}

func newIPRateLimiter(
	rps, burst, maxBuckets int,
	rdb redisrl.Scripter,
	opTimeout time.Duration,
	logger *slog.Logger,
	fallback *prometheus.CounterVec,
	duration *prometheus.HistogramVec,
) *ipRateLimiter {
	if rps <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = rps
	}
	if maxBuckets <= 0 {
		maxBuckets = defaultMaxIPBuckets
	}
	return &ipRateLimiter{
		limiter: redisrl.New[string](rdb, redisrl.Options[string]{
			Prefix:    rateLimitIPPrefix,
			FormatKey: func(ip string) string { return ip },
			Local:     ratelimit.Options{MaxBuckets: maxBuckets},
			OpTimeout: opTimeout,
			OnObserve: newRateLimitObserver(logger, rateLimitScopeIP, fallback, duration),
		}),
		rps:   rps,
		burst: burst,
	}
}

func (l *ipRateLimiter) allow(ctx context.Context, ip string) (retryAfter time.Duration, allowed bool) {
	if l == nil || l.rps <= 0 {
		return 0, true
	}
	if ip == "" {
		ip = "unknown"
	}
	return l.limiter.Allow(ctx, ip, l.rps, l.burst)
}

func (s *Server) handleRateLimitContextDone(w http.ResponseWriter, r *http.Request) bool {
	if httpx.IsClientGone(s.logger, r) {
		return true
	}
	if errors.Is(r.Context().Err(), context.DeadlineExceeded) {
		WriteMappedError(s.logger, w, r, "rate limit", r.Context().Err())
		return true
	}
	return false
}

/*
rateLimit 按租户限制管理 API 的请求速率。
它必须套在 authenticate 里面：要等鉴权把租户写进 context 才能按租户取桶。
超限返回 429 和 Retry-After（整数秒，至少 1），错误体和其他接口一样是 {"code":"...","message":"..."}。
*/
func (s *Server) rateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.handleRateLimitContextDone(w, r) {
			return
		}
		p, ok := PrincipalOrInternalError(s.logger, w, r)
		if !ok {
			return
		}
		retryAfter, allowed := s.limiter.Allow(r.Context(), p.Tenant.ID, p.Tenant.RateLimit, p.Tenant.RateLimit)
		if !allowed {
			if s.handleRateLimitContextDone(w, r) {
				return
			}
			s.writeRateLimited(w, r, s.rateLimited, rateLimitScopeTenant, retryAfter)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) ipRateLimit(next http.Handler) http.Handler {
	if s.ipLimiter == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.handleRateLimitContextDone(w, r) {
			return
		}
		ip := httpx.ClientIPFrom(r.Context())
		retryAfter, allowed := s.ipLimiter.allow(r.Context(), ip)
		if !allowed {
			if s.handleRateLimitContextDone(w, r) {
				return
			}
			s.writeRateLimited(w, r, s.ipRateLimited, rateLimitScopeIP, retryAfter)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) writeRateLimited(w http.ResponseWriter, r *http.Request, counter prometheus.Counter, scope string, retryAfter time.Duration) {
	counter.Inc()
	seconds := RetryAfterSeconds(retryAfter)
	logx.SetRateLimited(r.Context(), seconds)
	logx.AddAttrs(r.Context(), slog.String("limit_scope", scope))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	httpx.WriteError(s.logger, r.Context(), w, http.StatusTooManyRequests, CodeRateLimitExceeded, "rate limit exceeded")
}
