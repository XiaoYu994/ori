package console

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"ori/internal/identity"
	"ori/internal/platform/ratelimit/redisrl"
	"ori/internal/tenant"
)

// testAPIKeyOther 是第二个租户的固定密钥，格式和 testAPIKey 一样。
var testAPIKeyOther = "orik_" + strings.Repeat("cd", 32)

// tenantKey 按密钥返回不同租户，用来验证按租户限流和改值生效。
type tenantKey map[string]tenant.Tenant

func (k tenantKey) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	tn, ok := k[token]
	if !ok {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return identity.Principal{
		Tenant:    tn,
		ActorKind: identity.ActorAPIKey,
		ActorID:   tn.ID,
		Scopes:    identity.AllAPIKeyScopes(),
	}, nil
}

func newLimitTestServer(keys APIKeyAuthenticator) *Server {
	return newServer(serverDeps{
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		requestTimeout: 5 * time.Second,
		registry:       newTestRegistry(),
		keys:           keys,
		authorizer:     identity.NewMapAuthorizer(),
		modules:        []Module{probeConsoleModule{}},
	})
}

// doRateLimitedRequest 用指定密钥请求受保护的探针路由，返回响应。
func doRateLimitedRequest(t *testing.T, handler http.Handler, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

/*
TestRateLimitRejectsWithRetryAfter 验证超限返回 429、Retry-After 和 JSON 错误体，
同一租户的后续请求在虚拟时钟未补满 1 个令牌前仍被拒绝，补满后恢复放行。
*/
func TestRateLimitRejectsWithRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := tenantKey{testAPIKey: {ID: 1, RateLimit: 1}}
		srv := newLimitTestServer(keys)
		if got := srv.RateLimitMode(); got != "local" {
			t.Fatalf("RateLimitMode = %q, want local", got)
		}
		handler := srv.Routes()

		if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusCreated {
			t.Fatalf("first request = %d, want %d", rec.Code, http.StatusCreated)
		}

		rec := doRateLimitedRequest(t, handler, testAPIKey)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("second request = %d, want %d", rec.Code, http.StatusTooManyRequests)
		}
		if got, want := rec.Body.String(), `{"code":"RATE_LIMIT_EXCEEDED","message":"rate limit exceeded"}`; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
		retryAfter, err := strconv.Atoi(rec.Header().Get("Retry-After"))
		if err != nil || retryAfter < 1 {
			t.Errorf("Retry-After = %q, want an integer of at least 1 (err %v)", rec.Header().Get("Retry-After"), err)
		}
		if got := testutil.ToFloat64(srv.rateLimited); got != 1 {
			t.Errorf("rate limited counter = %v, want 1", got)
		}

		// 公开端点和探针不受限流影响，它们不经过 authenticate 和 rateLimit。
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET /healthz = %d, want %d", rec.Code, http.StatusOK)
		}

		// 虚拟时钟只过半秒，桶里只有 0.5 个令牌，仍被拒绝。
		time.Sleep(500 * time.Millisecond)
		if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("request after 500ms = %d, want %d", rec.Code, http.StatusTooManyRequests)
		}
		if got := testutil.ToFloat64(srv.rateLimited); got != 2 {
			t.Errorf("rate limited counter = %v, want 2", got)
		}

		// 再过半秒凑满 1 秒，x/time/rate 按气泡时钟补回 1 个令牌并恢复放行。
		time.Sleep(500 * time.Millisecond)
		if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusCreated {
			t.Fatalf("request after 1s = %d, want %d", rec.Code, http.StatusCreated)
		}
		if got := testutil.ToFloat64(srv.rateLimited); got != 2 {
			t.Errorf("rate limited counter after recovery = %v, want 2", got)
		}
	})
}

/*
TestRateLimitIsPerTenant 验证一个租户打满配额不会影响另一个租户。
放进 synctest 气泡里保证前后两次请求之间虚拟时钟不前进，不会因机器卡顿意外补回令牌。
*/
func TestRateLimitIsPerTenant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := tenantKey{
			testAPIKey:      {ID: 1, RateLimit: 1},
			testAPIKeyOther: {ID: 2, RateLimit: 1},
		}
		handler := newLimitTestServer(keys).Routes()

		if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusCreated {
			t.Fatalf("tenant 1 first request = %d, want %d", rec.Code, http.StatusCreated)
		}
		if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("tenant 1 second request = %d, want %d", rec.Code, http.StatusTooManyRequests)
		}
		if rec := doRateLimitedRequest(t, handler, testAPIKeyOther); rec.Code != http.StatusCreated {
			t.Fatalf("tenant 2 first request = %d, want %d", rec.Code, http.StatusCreated)
		}
	})
}

/*
TestRateLimitChangeTakesEffect 验证改掉租户的速率后不用重启：
鉴权读到新值，限流器跟着调整。
*/
func TestRateLimitChangeTakesEffect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := tenantKey{testAPIKey: {ID: 1, RateLimit: 1}}
		srv := newLimitTestServer(keys)
		handler := srv.Routes()

		if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusCreated {
			t.Fatalf("first request = %d, want %d", rec.Code, http.StatusCreated)
		}
		if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("second request = %d, want %d", rec.Code, http.StatusTooManyRequests)
		}

		// 和 SetTenantLimits 之后下一次鉴权返回的效果一样：同一个租户、新的速率。
		keys[testAPIKey] = tenant.Tenant{ID: 1, RateLimit: 1000}
		if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusCreated {
			t.Fatalf("request after limit increase = %d, want %d", rec.Code, http.StatusCreated)
		}
	})
}

// TestRateLimitDisabled 验证 rate_limit_per_second 为 0 时不限流，也不占限流桶。
func TestRateLimitDisabled(t *testing.T) {
	srv := newLimitTestServer(tenantKey{testAPIKey: {ID: 1}})
	handler := srv.Routes()

	for i := range 20 {
		if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusCreated {
			t.Fatalf("request %d = %d, want %d", i, rec.Code, http.StatusCreated)
		}
	}
	if got := srv.limiter.LocalLen(); got != 0 {
		t.Errorf("limiter buckets = %d, want 0 when the tenant is unlimited", got)
	}
}

type countingAuth struct {
	calls int
}

func (a *countingAuth) Authenticate(context.Context, string) (identity.Principal, error) {
	a.calls++
	return identity.Principal{}, identity.ErrUnauthenticated
}

func TestIPRateLimitBlocksForgedTokensBeforeAuth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		auth := &countingAuth{}
		srv := newServer(serverDeps{
			logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			requestTimeout:    5 * time.Second,
			registry:          newTestRegistry(),
			keys:              auth,
			authorizer:        identity.NewMapAuthorizer(),
			modules:           []Module{probeConsoleModule{}},
			trustProxyHeaders: true,
			trustedProxyCIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
			ipRateLimit:       1,
			ipRateBurst:       2,
		})
		handler := srv.Routes()

		send := func(ip, xff string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/probe", nil)
			req.RemoteAddr = ip
			if xff != "" {
				req.Header.Set("X-Forwarded-For", xff)
			}
			// 格式合法但不存在的伪造 Bearer Token，若未被限流会直接穿透到 Authenticate。
			req.Header.Set("Authorization", "Bearer orik_"+strings.Repeat("12", 32))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			return rec
		}

		// 前两次消耗 burst=2，放行到鉴权返回 401；第 3 次直接 429，不触发 Authenticate。
		for i := range 2 {
			if rec := send("10.0.0.5:1234", "203.0.113.7, 10.0.0.9"); rec.Code != http.StatusUnauthorized {
				t.Fatalf("req %d = %d, want 401", i, rec.Code)
			}
		}
		rec := send("10.0.0.5:1234", "203.0.113.7, 10.0.0.9")
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("3rd req = %d, want 429", rec.Code)
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Error("missing Retry-After on 429 response")
		}
		if auth.calls != 2 {
			t.Errorf("Authenticate calls = %d, want 2 (blocked before DB lookup)", auth.calls)
		}
		if got := testutil.ToFloat64(srv.ipRateLimited); got != 1 {
			t.Errorf("ipRateLimited = %v, want 1", got)
		}
	})
}

func TestIPRateLimiterBoundedBuckets(t *testing.T) {
	l := newIPRateLimiter(10, 20, 4, nil, 0, nil, nil, nil)
	for i := range 12 {
		l.allow(context.Background(), fmt.Sprintf("203.0.113.%d", i))
	}
	if got := l.limiter.LocalLen(); got > 4 {
		t.Fatalf("buckets len = %d, want <= 4", got)
	}
}

func TestIPRateLimiterEmptyIPUsesUnknownBucket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newIPRateLimiter(1, 1, 4, nil, 0, nil, nil, nil)
		if _, ok := l.allow(context.Background(), ""); !ok {
			t.Fatal("first empty-ip request should be allowed")
		}
		if _, ok := l.allow(context.Background(), ""); ok {
			t.Fatal("second immediate empty-ip request should share unknown bucket and be rejected")
		}
	})
}

type fakeRateLimitScripter struct {
	calls atomic.Int32
	eval  func(ctx context.Context, keys []string, args ...any) ([]int64, error)
}

func (f *fakeRateLimitScripter) Eval(ctx context.Context, _ string, keys []string, args ...any) *redis.Cmd {
	f.calls.Add(1)
	if f.eval == nil {
		return redis.NewCmdResult([]any{int64(1), int64(0)}, nil)
	}
	res, err := f.eval(ctx, keys, args...)
	if err != nil {
		return redis.NewCmdResult(nil, err)
	}
	raw := make([]any, len(res))
	for i, v := range res {
		raw[i] = v
	}
	return redis.NewCmdResult(raw, nil)
}

func (f *fakeRateLimitScripter) EvalSha(ctx context.Context, _ string, keys []string, args ...any) *redis.Cmd {
	return f.Eval(ctx, "", keys, args...)
}

func (f *fakeRateLimitScripter) EvalRO(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
	return f.Eval(ctx, script, keys, args...)
}

func (f *fakeRateLimitScripter) EvalShaRO(ctx context.Context, sha1 string, keys []string, args ...any) *redis.Cmd {
	return f.Eval(ctx, sha1, keys, args...)
}

func (f *fakeRateLimitScripter) ScriptExists(_ context.Context, hashes ...string) *redis.BoolSliceCmd {
	res := make([]bool, len(hashes))
	for i := range res {
		res[i] = true
	}
	return redis.NewBoolSliceResult(res, nil)
}

func (f *fakeRateLimitScripter) ScriptLoad(_ context.Context, _ string) *redis.StringCmd {
	return redis.NewStringResult("fake-sha", nil)
}

func newTestRateLimitRedis(t *testing.T) *redis.Client {
	t.Helper()
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse TEST_REDIS_URL: %v", err)
	}
	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = 200 * time.Millisecond
	opts.WriteTimeout = 200 * time.Millisecond
	rdb := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		t.Fatalf("ping redis: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func TestDistributedTenantRateLimitAcrossReplicas(t *testing.T) {
	rdb := newTestRateLimitRedis(t)
	tenantID := time.Now().UnixNano()%1_000_000_000 + 1_000_000
	t.Cleanup(func() {
		_ = rdb.Del(context.Background(), rateLimitTenantPrefix+strconv.FormatInt(tenantID, 10)).Err()
	})

	keys := tenantKey{testAPIKey: {ID: tenantID, RateLimit: 3}}
	newReplica := func() *Server {
		return newServer(serverDeps{
			logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			requestTimeout: 5 * time.Second,
			registry:       newTestRegistry(),
			keys:           keys,
			authorizer:     identity.NewMapAuthorizer(),
			modules:        []Module{probeConsoleModule{}},
			rateLimitRedis: rdb,
		})
	}
	s1 := newReplica()
	s2 := newReplica()
	if s1.RateLimitMode() != "redis" || s2.RateLimitMode() != "redis" {
		t.Fatalf("modes = (%q, %q), want both redis", s1.RateLimitMode(), s2.RateLimitMode())
	}
	h1 := s1.Routes()
	h2 := s2.Routes()

	// 跨两个副本交替打入 3 次（等于全局 burst=3），均应放行。
	if rec := doRateLimitedRequest(t, h1, testAPIKey); rec.Code != http.StatusCreated {
		t.Fatalf("req 1 on replica 1 = %d, want 201", rec.Code)
	}
	if rec := doRateLimitedRequest(t, h2, testAPIKey); rec.Code != http.StatusCreated {
		t.Fatalf("req 2 on replica 2 = %d, want 201", rec.Code)
	}
	if rec := doRateLimitedRequest(t, h1, testAPIKey); rec.Code != http.StatusCreated {
		t.Fatalf("req 3 on replica 1 = %d, want 201", rec.Code)
	}
	// 第 4 次打向副本 2 必须被全局限流拦住，不能再放大成 2*3=6。
	rec := doRateLimitedRequest(t, h2, testAPIKey)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("req 4 on replica 2 = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("missing Retry-After on distributed 429")
	}
	if got := testutil.ToFloat64(s1.rateLimitFallback.WithLabelValues(rateLimitScopeTenant)); got != 0 {
		t.Errorf("replica 1 fallback = %v, want 0", got)
	}
	if got := testutil.ToFloat64(s2.rateLimitFallback.WithLabelValues(rateLimitScopeTenant)); got != 0 {
		t.Errorf("replica 2 fallback = %v, want 0", got)
	}
}

func TestDistributedIPRateLimitAcrossReplicas(t *testing.T) {
	rdb := newTestRateLimitRedis(t)
	// 使用唯一 IPv6 文档前缀地址隔离并发测试。
	clientIP := fmt.Sprintf("2001:db8::%x", time.Now().UnixNano()&0xffff_ffff)
	t.Cleanup(func() {
		_ = rdb.Del(context.Background(), rateLimitIPPrefix+clientIP).Err()
	})

	auth := &countingAuth{}
	newReplica := func() *Server {
		return newServer(serverDeps{
			logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			requestTimeout:    5 * time.Second,
			registry:          newTestRegistry(),
			keys:              auth,
			authorizer:        identity.NewMapAuthorizer(),
			modules:           []Module{probeConsoleModule{}},
			trustProxyHeaders: true,
			trustedProxyCIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
			ipRateLimit:       1,
			ipRateBurst:       2,
			rateLimitRedis:    rdb,
		})
	}
	h1 := newReplica().Routes()
	h2 := newReplica().Routes()

	send := func(h http.Handler) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/probe", nil)
		req.RemoteAddr = "10.0.0.5:1234"
		req.Header.Set("X-Forwarded-For", clientIP+", 10.0.0.9")
		req.Header.Set("Authorization", "Bearer orik_"+strings.Repeat("12", 32))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := send(h1); rec.Code != http.StatusUnauthorized {
		t.Fatalf("replica 1 req 1 = %d, want 401", rec.Code)
	}
	if rec := send(h2); rec.Code != http.StatusUnauthorized {
		t.Fatalf("replica 2 req 2 = %d, want 401", rec.Code)
	}
	rec := send(h1)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("replica 1 req 3 = %d, want 429", rec.Code)
	}
	if auth.calls != 2 {
		t.Errorf("Authenticate calls = %d, want 2 (blocked globally across replicas)", auth.calls)
	}
}

func TestRateLimitRedisFallbackAndMetrics(t *testing.T) {
	fake := &fakeRateLimitScripter{
		eval: func(context.Context, []string, ...any) ([]int64, error) {
			return nil, errors.New("redis connection refused")
		},
	}
	reg := newTestRegistry()
	srv := newServer(serverDeps{
		logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		requestTimeout:   5 * time.Second,
		registry:         reg,
		keys:             tenantKey{testAPIKey: {ID: 42, RateLimit: 1}},
		authorizer:       identity.NewMapAuthorizer(),
		modules:          []Module{probeConsoleModule{}},
		ipRateLimit:      10,
		ipRateBurst:      10,
		rateLimitRedis:   fake,
		rateLimitTimeout: 30 * time.Millisecond,
	})
	handler := srv.Routes()

	// 第 1 次请求：IP 与租户限流均触发 Redis fallback -> 切回本地桶放行 201。
	if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusCreated {
		t.Fatalf("first request = %d, want 201", rec.Code)
	}
	// 第 2 次请求：本地租户桶超限拒绝 429。
	if rec := doRateLimitedRequest(t, handler, testAPIKey); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request = %d, want 429 via local fallback", rec.Code)
	}
	if got := testutil.ToFloat64(srv.rateLimitFallback.WithLabelValues(rateLimitScopeIP)); got != 2 {
		t.Errorf("fallback{scope=ip} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(srv.rateLimitFallback.WithLabelValues(rateLimitScopeTenant)); got != 2 {
		t.Errorf("fallback{scope=tenant} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(srv.rateLimited); got != 1 {
		t.Errorf("rateLimited = %v, want 1", got)
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	var foundDuration bool
	for _, mf := range families {
		if mf.GetName() == rateLimitRedisDurationName {
			foundDuration = len(mf.GetMetric()) >= 2
		}
	}
	if !foundDuration {
		t.Errorf("expected %s histogram observations for ip and tenant fallback", rateLimitRedisDurationName)
	}
}

func TestRateLimitCanceledAndTimedOutContextDoNotCharge429(t *testing.T) {
	t.Run("canceled context short-circuits without 429 or fallback", func(t *testing.T) {
		fake := &fakeRateLimitScripter{}
		srv := newServer(serverDeps{
			logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			requestTimeout: 5 * time.Second,
			registry:       newTestRegistry(),
			keys:           tenantKey{testAPIKey: {ID: 7, RateLimit: 1}},
			authorizer:     identity.NewMapAuthorizer(),
			modules:        []Module{probeConsoleModule{}},
			ipRateLimit:    1,
			ipRateBurst:    1,
			rateLimitRedis: fake,
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/probe", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.ipRateLimit(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("next handler should not run on canceled context")
		})).ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Errorf("unexpected response on canceled context: code=%d body=%q", rec.Code, rec.Body.String())
		}
		if got := testutil.ToFloat64(srv.ipRateLimited); got != 0 {
			t.Errorf("ipRateLimited = %v, want 0", got)
		}
		if got := testutil.ToFloat64(srv.rateLimitFallback.WithLabelValues(rateLimitScopeIP)); got != 0 {
			t.Errorf("fallback = %v, want 0", got)
		}
		if fake.calls.Load() != 0 {
			t.Errorf("fake scripter calls = %d, want 0", fake.calls.Load())
		}
		if srv.ipLimiter.limiter.LocalLen() != 0 {
			t.Errorf("local ip buckets = %d, want 0", srv.ipLimiter.limiter.LocalLen())
		}
	})

	t.Run("request timeout during slow redis returns 504 without fallback or 429", func(t *testing.T) {
		fake := &fakeRateLimitScripter{
			eval: func(ctx context.Context, _ []string, _ ...any) ([]int64, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		srv := newServer(serverDeps{
			logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
			requestTimeout:   25 * time.Millisecond,
			registry:         newTestRegistry(),
			keys:             tenantKey{testAPIKey: {ID: 8, RateLimit: 1}},
			authorizer:       identity.NewMapAuthorizer(),
			modules:          []Module{probeConsoleModule{}},
			ipRateLimit:      1,
			ipRateBurst:      1,
			rateLimitRedis:   fake,
			rateLimitTimeout: 500 * time.Millisecond,
		})

		rec := doRateLimitedRequest(t, srv.Routes(), testAPIKey)
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504 (body=%s)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), CodeRequestTimeout) {
			t.Errorf("body = %q, want %s", rec.Body.String(), CodeRequestTimeout)
		}
		if got := testutil.ToFloat64(srv.ipRateLimited); got != 0 {
			t.Errorf("ipRateLimited = %v, want 0", got)
		}
		if got := testutil.ToFloat64(srv.rateLimited); got != 0 {
			t.Errorf("rateLimited = %v, want 0", got)
		}
		if got := testutil.ToFloat64(srv.rateLimitFallback.WithLabelValues(rateLimitScopeIP)); got != 0 {
			t.Errorf("ip fallback = %v, want 0", got)
		}
		if got := testutil.ToFloat64(srv.rateLimitFallback.WithLabelValues(rateLimitScopeTenant)); got != 0 {
			t.Errorf("tenant fallback = %v, want 0", got)
		}
		if srv.ipLimiter.limiter.LocalLen() != 0 {
			t.Errorf("local ip buckets = %d, want 0", srv.ipLimiter.limiter.LocalLen())
		}
	})
}

var _ redisrl.Scripter = (*fakeRateLimitScripter)(nil)
