package chaos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/link/linkapi"
	"ori/internal/link/linkcache"
	"ori/internal/link/linkmem"
	"ori/internal/platform/job"
	"ori/internal/platform/pgdb"
	"ori/internal/platform/redisdb"
	"ori/internal/platform/safehttp"
	"ori/internal/tenant"
	"ori/internal/webhook"
)

func replaceURLHostPort(rawURL, defaultPort, newHostPort string) (targetAddr, rewrittenURL string, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", err
	}
	targetAddr = u.Host
	if _, _, splitErr := net.SplitHostPort(targetAddr); splitErr != nil {
		targetAddr = net.JoinHostPort(u.Hostname(), defaultPort)
	}
	u.Host = newHostPort
	return targetAddr, u.String(), nil
}

func TestDelayProxyInjectsLatencyAndClosesCleanly(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	proxy, err := NewDelayProxy(ln.Addr().String())
	if err != nil {
		t.Fatalf("NewDelayProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "tcp", proxy.Addr())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}

	roundTrip := func() time.Duration {
		start := time.Now()
		if _, wErr := conn.Write([]byte("ping")); wErr != nil {
			t.Fatalf("write: %v", wErr)
		}
		var buf [4]byte
		if _, rErr := io.ReadFull(conn, buf[:]); rErr != nil {
			t.Fatalf("read: %v", rErr)
		}
		return time.Since(start)
	}

	if d := roundTrip(); d >= 40*time.Millisecond {
		t.Fatalf("0ms delay round-trip = %v, want < 40ms", d)
	}

	proxy.SetDelay(80 * time.Millisecond)
	if d := roundTrip(); d < 70*time.Millisecond {
		t.Fatalf("80ms delay round-trip = %v, want >= 70ms", d)
	}

	proxy.SetDelay(0)
	if d := roundTrip(); d >= 40*time.Millisecond {
		t.Fatalf("restored 0ms round-trip = %v, want < 40ms", d)
	}

	_ = conn.Close()
	if err := proxy.Close(); err != nil {
		t.Fatalf("proxy Close: %v", err)
	}
	if got := proxy.ActiveConns(); got != 0 {
		t.Errorf("ActiveConns after Close = %d, want 0", got)
	}
}

type chaosTenantAuth map[string]tenant.Tenant

func (k chaosTenantAuth) Authenticate(_ context.Context, token string) (identity.Principal, error) {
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

type chaosLinkStore struct {
	*linkmem.Store
}

func (s *chaosLinkStore) List(context.Context, link.ListOptions) ([]link.AdminLink, error) {
	return nil, nil
}
func (s *chaosLinkStore) GetForTenant(context.Context, int64, string, *int64) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (s *chaosLinkStore) Update(context.Context, int64, string, *int64, link.Update) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (s *chaosLinkStore) Delete(context.Context, int64, string, *int64) (link.DeleteResult, error) {
	return link.DeleteResult{}, nil
}
func (s *chaosLinkStore) Restore(context.Context, int64, string, *int64) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (s *chaosLinkStore) PermanentDelete(context.Context, int64, string, *int64) (link.DeleteResult, error) {
	return link.DeleteResult{}, link.ErrNotFound
}
func (s *chaosLinkStore) BulkAction(context.Context, int64, link.BulkActionRequest) (*link.BulkActionResult, error) {
	return &link.BulkActionResult{}, nil
}

func readMetricValue(t *testing.T, reg *prometheus.Registry, metricName string, wantLabels map[string]string) (float64, bool) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := true
			for k, v := range wantLabels {
				found := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == k && lp.GetValue() == v {
						found = true
						break
					}
				}
				if !found {
					matched = false
					break
				}
			}
			if matched {
				if m.GetCounter() != nil {
					return m.GetCounter().GetValue(), true
				}
				if m.GetHistogram() != nil {
					return float64(m.GetHistogram().GetSampleCount()), true
				}
			}
		}
	}
	return 0, false
}

func TestChaosRedisSlowRateLimitFallback(t *testing.T) {
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}

	targetAddr, _, err := replaceURLHostPort(redisURL, "6379", "placeholder")
	if err != nil {
		t.Fatalf("parse TEST_REDIS_URL: %v", err)
	}
	proxy, err := NewDelayProxy(targetAddr)
	if err != nil {
		t.Fatalf("NewDelayProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	_, proxiedURL, err := replaceURLHostPort(redisURL, "6379", proxy.Addr())
	if err != nil {
		t.Fatalf("rewrite redis url: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rdb, err := redisdb.Open(ctx, proxiedURL)
	if err != nil {
		t.Fatalf("open proxied redis: %v", err)
	}
	defer func() { _ = rdb.Close() }()

	tenantID1 := time.Now().UnixNano()%1_000_000_000 + 2_000_000
	tenantID2 := tenantID1 + 1
	key1 := "orik_" + strings.Repeat("a1", 32)
	key2 := "orik_" + strings.Repeat("b2", 32)
	t.Cleanup(func() {
		directOpts, parseErr := redis.ParseURL(redisURL)
		if parseErr == nil {
			dc := redis.NewClient(directOpts)
			defer func() { _ = dc.Close() }()
			_ = dc.Del(context.Background(),
				"ori:rl:tenant:"+strconv.FormatInt(tenantID1, 10),
				"ori:rl:tenant:"+strconv.FormatInt(tenantID2, 10),
				"ori:rl:ip:192.0.2.1",
			).Err()
		}
	})

	reg := prometheus.NewRegistry()
	srv := console.New(
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		5*time.Second,
		reg,
		console.Options{
			Keys: chaosTenantAuth{
				key1: {ID: tenantID1, RateLimit: 1},
				key2: {ID: tenantID2, RateLimit: 5},
			},
			Authorizer: identity.NewMapAuthorizer(),
			Modules: []console.Module{
				linkapi.NewLinksModule(&chaosLinkStore{Store: linkmem.New()}),
			},
			IPRateLimit:      20,
			IPRateBurst:      20,
			RateLimitRedis:   rdb,
			RateLimitTimeout: 120 * time.Millisecond,
		},
	)
	handler := srv.Routes()

	sendCreate := func(bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com/chaos"}`))
		req.RemoteAddr = "192.0.2.1:5000"
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. 0ms 延迟：正常走分布式限流，无降级。
	if rec := sendCreate(key2); rec.Code != http.StatusCreated {
		t.Fatalf("baseline request = %d, want 201", rec.Code)
	}
	if v, _ := readMetricValue(t, reg, "ori_ratelimit_fallback_total", map[string]string{"scope": "tenant"}); v != 0 {
		t.Fatalf("baseline tenant fallback = %v, want 0", v)
	}

	// 2. 注入 500ms Redis 响应卡顿（远高于 RateLimitTimeout=120ms，但远低于 5s requestTimeout）：
	//    第 1 次降级到本地桶放行 201；第 2 次降级到本地桶触发 429，不返回 504。
	proxy.SetDelay(500 * time.Millisecond)

	start := time.Now()
	rec1 := sendCreate(key1)
	elapsed1 := time.Since(start)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("slow-redis req 1 = %d, want 201 via local fallback (body=%s)", rec1.Code, rec1.Body.String())
	}
	if elapsed1 >= 360*time.Millisecond {
		t.Errorf("slow-redis req 1 took %v, expected fast fallback near 2x120ms (< 360ms)", elapsed1)
	}

	rec2 := sendCreate(key1)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("slow-redis req 2 = %d, want 429 from local fallback", rec2.Code)
	}

	fbIP, _ := readMetricValue(t, reg, "ori_ratelimit_fallback_total", map[string]string{"scope": "ip"})
	fbTenant, _ := readMetricValue(t, reg, "ori_ratelimit_fallback_total", map[string]string{"scope": "tenant"})
	histTenant, _ := readMetricValue(t, reg, "ori_ratelimit_redis_duration_seconds", map[string]string{"scope": "tenant", "result": "fallback"})
	t.Logf("Redis 500ms slow chaos: req1=%v fallback_ip=%.0f fallback_tenant=%.0f hist_samples=%.0f", elapsed1, fbIP, fbTenant, histTenant)

	if fbIP < 2 || fbTenant < 2 || histTenant < 2 {
		t.Errorf("expected fallback metrics >= 2, got ip=%v tenant=%v hist=%v", fbIP, fbTenant, histTenant)
	}

	// 3. 恢复 0ms 后自动切回 Redis，不再继续产生 fallback。
	proxy.SetDelay(0)
	beforeFB := fbTenant
	if rec := sendCreate(key2); rec.Code != http.StatusCreated {
		t.Fatalf("recovered req = %d, want 201", rec.Code)
	}
	afterFB, _ := readMetricValue(t, reg, "ori_ratelimit_fallback_total", map[string]string{"scope": "tenant"})
	if afterFB != beforeFB {
		t.Errorf("fallback continued incrementing after recovery: before=%v after=%v", beforeFB, afterFB)
	}
}

type slowOriginReader struct {
	delay   time.Duration
	current atomic.Int32
	peak    atomic.Int32
	calls   atomic.Int32
}

func (r *slowOriginReader) IsVerifiedDomain(context.Context, string) (bool, error) {
	return true, nil
}

func (r *slowOriginReader) GetByHostCode(ctx context.Context, host, code string) (*link.Link, error) {
	cur := r.current.Add(1)
	for {
		old := r.peak.Load()
		if cur <= old || r.peak.CompareAndSwap(old, cur) {
			break
		}
	}
	defer r.current.Add(-1)
	r.calls.Add(1)

	timer := time.NewTimer(r.delay)
	select {
	case <-timer.C:
		return &link.Link{ID: 1, DomainHost: host, Code: code, URL: "https://example.com/slow-cache"}, nil
	case <-ctx.Done():
		timer.Stop()
		return nil, ctx.Err()
	}
}

func TestChaosRedisSlowCacheFallbackAndShedding(t *testing.T) {
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}

	targetAddr, _, err := replaceURLHostPort(redisURL, "6379", "placeholder")
	if err != nil {
		t.Fatalf("parse TEST_REDIS_URL: %v", err)
	}
	proxy, err := NewDelayProxy(targetAddr)
	if err != nil {
		t.Fatalf("NewDelayProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	_, proxiedURL, err := replaceURLHostPort(redisURL, "6379", proxy.Addr())
	if err != nil {
		t.Fatalf("rewrite redis url: %v", err)
	}

	rdb, err := redisdb.Open(context.Background(), proxiedURL)
	if err != nil {
		t.Fatalf("open proxied redis: %v", err)
	}
	defer func() { _ = rdb.Close() }()

	const totalReqs = 14
	prefix := fmt.Sprintf("chaos-%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		directOpts, parseErr := redis.ParseURL(redisURL)
		if parseErr == nil {
			dc := redis.NewClient(directOpts)
			defer func() { _ = dc.Close() }()
			keys := make([]string, totalReqs+1)
			keys[0] = "ori:v2:link:_:" + prefix + "seed"
			for i := range totalReqs {
				keys[i+1] = fmt.Sprintf("ori:v2:link:_:%s%d", prefix, i)
			}
			_ = dc.Del(context.Background(), keys...).Err()
		}
	})

	// 预先在 0ms 写入一个热 key，验证恢复后能继续命中缓存。
	seedPayload, _ := json.Marshal(&link.Link{ID: 99, Code: prefix + "seed", URL: "https://example.com/seed"})
	if err := rdb.Set(context.Background(), "ori:v2:link:_:"+prefix+"seed", seedPayload, time.Minute).Err(); err != nil {
		t.Fatalf("seed redis key: %v", err)
	}

	reg := prometheus.NewRegistry()
	origin := &slowOriginReader{delay: 150 * time.Millisecond}
	reader := linkcache.NewReader(origin, rdb, reg, linkcache.Options{FetchTimeout: 2 * time.Second})

	// 注入 500ms Redis 响应卡顿（超过 cache 200ms ReadTimeout），触发 fallback + fallbackConcurrency=8 舱壁保护。
	proxy.SetDelay(500 * time.Millisecond)

	var okCount, shedCount atomic.Int32
	var wg sync.WaitGroup
	barrier := make(chan struct{})
	for i := range totalReqs {
		code := fmt.Sprintf("%s%d", prefix, i)
		wg.Go(func() {
			<-barrier
			_, getErr := reader.GetByHostCode(context.Background(), "", code)
			if getErr == nil {
				okCount.Add(1)
				return
			}
			if temp, ok := errors.AsType[interface {
				error
				Temporary() bool
			}](getErr); ok && temp.Temporary() {
				shedCount.Add(1)
				return
			}
			t.Errorf("unexpected GetByHostCode error: %v", getErr)
		})
	}
	close(barrier)
	wg.Wait()

	fallbackGets, _ := readMetricValue(t, reg, "ori_cache_gets_total", map[string]string{"result": "fallback"})
	fallbackShed, _ := readMetricValue(t, reg, "ori_cache_shed_total", map[string]string{"path": "fallback"})
	t.Logf("Redis 500ms slow cache chaos: total=%d ok=%d shed=%d origin_peak=%d origin_calls=%d",
		totalReqs, okCount.Load(), shedCount.Load(), origin.peak.Load(), origin.calls.Load())

	if fallbackGets != totalReqs {
		t.Errorf("ori_cache_gets_total{result=fallback} = %v, want %d", fallbackGets, totalReqs)
	}
	if origin.peak.Load() > 8 {
		t.Errorf("origin peak concurrency = %d, want <= 8 (fallbackConcurrency)", origin.peak.Load())
	}
	if shedCount.Load() < 1 || fallbackShed < 1 {
		t.Errorf("expected bulkhead shedding under slow Redis, got shed=%d metric=%v", shedCount.Load(), fallbackShed)
	}

	// 恢复 0ms 延迟，热键立刻恢复缓存命中，不回源数据库。
	proxy.SetDelay(0)
	beforeCalls := origin.calls.Load()
	got, err := reader.GetByHostCode(context.Background(), "", prefix+"seed")
	if err != nil || got.Code != prefix+"seed" {
		t.Fatalf("recovered GetByHostCode = (%+v, %v)", got, err)
	}
	if origin.calls.Load() != beforeCalls {
		t.Errorf("expected cache hit after Redis recovery, origin calls grew from %d to %d", beforeCalls, origin.calls.Load())
	}
}

func TestChaosPostgresSlowQueryPoolQueueAndCancel(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	db, err := pgdb.Open(context.Background(), dsn, pgdb.PoolConfig{
		MaxOpenConns:    2,
		MaxIdleConns:    2,
		ConnMaxLifetime: time.Minute,
		ConnMaxIdleTime: time.Minute,
	})
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 并发 6 个 400ms 慢查询打入 MaxOpenConns=2 连接池，并给其中 4 个加 150ms 超时。
	const total = 6
	var wg sync.WaitGroup
	var succeeded, timedOut atomic.Int32
	for i := range total {
		wg.Go(func() {
			timeout := 2 * time.Second
			if i >= 2 {
				timeout = 150 * time.Millisecond
			}
			qCtx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			var one int
			qErr := db.QueryRowContext(qCtx, "SELECT 1 FROM pg_sleep(0.4)").Scan(&one)
			if qErr == nil {
				succeeded.Add(1)
				return
			}
			if errors.Is(qErr, context.DeadlineExceeded) {
				timedOut.Add(1)
				return
			}
			t.Errorf("unexpected query err: %v", qErr)
		})
	}
	wg.Wait()

	stats := db.Stats()
	t.Logf("PG slow-query pool chaos: max_open=%d succeeded=%d timed_out=%d wait_count=%d wait_duration=%v",
		stats.MaxOpenConnections, succeeded.Load(), timedOut.Load(), stats.WaitCount, stats.WaitDuration)

	if stats.WaitCount == 0 || stats.WaitDuration == 0 {
		t.Errorf("expected connection pool queuing (WaitCount>0, WaitDuration>0), got count=%d dur=%v", stats.WaitCount, stats.WaitDuration)
	}
	if timedOut.Load() == 0 {
		t.Errorf("expected queued requests to cancel at 150ms deadline, got timedOut=0")
	}
}

type chaosWebhookStore struct {
	mu       sync.Mutex
	target   webhook.DeliveryTarget
	recorded []webhook.RecordDeliveryParams
}

func (s *chaosWebhookStore) GetWebhookForDelivery(context.Context, int64) (webhook.DeliveryTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.target, nil
}

func (s *chaosWebhookStore) RecordWebhookDelivery(_ context.Context, p webhook.RecordDeliveryParams) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recorded = append(s.recorded, p)
	failures := 0
	for _, r := range s.recorded {
		if r.TerminalFailure && !r.IsPing {
			failures++
		}
	}
	if p.MaxConsecutiveFailures > 0 && failures >= p.MaxConsecutiveFailures {
		s.target.Enabled = false
		return true, nil
	}
	return false, nil
}

func TestChaosWebhookSlowTrickleCircuitBreaker(t *testing.T) {
	var serverCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverCalls.Add(1)
		// 模拟上游接包后响应头卡顿（400ms > 客户端 150ms Timeout），触发超时失败与连续失败计数。
		timer := time.NewTimer(400 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
			return
		}
	}))
	defer srv.Close()

	key, err := webhook.ParseMasterKeyHex(strings.Repeat("ef", 32))
	if err != nil {
		t.Fatalf("ParseMasterKeyHex: %v", err)
	}
	cipher, err := webhook.NewSecretCipher(key)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	plain, _, err := webhook.GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret: %v", err)
	}
	ct, err := cipher.Encrypt(1, plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	store := &chaosWebhookStore{
		target: webhook.DeliveryTarget{
			ID:               10,
			TenantID:         1,
			URL:              srv.URL,
			Enabled:          true,
			SecretCiphertext: ct,
		},
	}
	reg := prometheus.NewRegistry()
	handler := webhook.NewHandler(webhook.HandlerOptions{
		Store:                  store,
		HTTPClient:             safehttp.NewClient(safehttp.ClientOptions{Timeout: 150 * time.Millisecond, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
		Cipher:                 cipher,
		MaxConsecutiveFailures: 3,
		Registry:               reg,
	})

	payload, _ := json.Marshal(webhook.DeliverPayload{
		WebhookID:  10,
		EventID:    "evt_slow_1",
		Event:      webhook.EventLinkCreated,
		OccurredAt: time.Now().UTC(),
		Data:       json.RawMessage(`{"code":"slow1234"}`),
	})

	// 前 3 次单次尝试耗尽（MaxAttempts=1）且均在 ~150ms 超时触发终态失败，第 3 次触发自动熔断。
	for i := range 3 {
		err := handler(context.Background(), job.Job{
			ID:          int64(i + 1),
			Attempts:    1,
			MaxAttempts: 1,
			Payload:     payload,
		})
		if err == nil || job.IsSkipped(err) {
			t.Fatalf("attempt %d err = %v, want timeout failure", i+1, err)
		}
	}

	if got := testutil.ToFloat64(mustCounterMetric(t, reg, "ori_webhook_auto_disabled_total")); got != 1 {
		t.Errorf("ori_webhook_auto_disabled_total = %v, want 1", got)
	}
	if failedCnt, _ := readMetricValue(t, reg, "ori_webhook_deliveries_total", map[string]string{"event": "link.created", "result": "failed"}); failedCnt != 3 {
		t.Errorf("failed deliveries = %v, want 3", failedCnt)
	}

	// 第 4 次投递：已被熔断停用，直接 job.Skip，且慢滴流服务端不得再收到请求。
	err4 := handler(context.Background(), job.Job{
		ID:          4,
		Attempts:    1,
		MaxAttempts: 1,
		Payload:     payload,
	})
	if !job.IsSkipped(err4) {
		t.Fatalf("4th attempt after circuit break err = %v, want job.Skip", err4)
	}
	if calls := serverCalls.Load(); calls != 3 {
		t.Errorf("slow trickle server calls = %d, want 3 (must not dial after auto-disable)", calls)
	}
}

func mustCounterMetric(t *testing.T, reg *prometheus.Registry, name string) prometheus.Counter {
	t.Helper()
	val, ok := readMetricValue(t, reg, name, nil)
	if !ok {
		t.Fatalf("metric %s not found", name)
	}
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: name})
	c.Add(val)
	return c
}
