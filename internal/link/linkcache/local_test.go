package linkcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/link"
	"ori/internal/platform/redisdb"
)

type countingGetHook struct {
	gets      atomic.Int64
	blockCode string
	entered   chan struct{}
	release   chan struct{}
}

func (h *countingGetHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *countingGetHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "get" {
			h.gets.Add(1)
			err := next(ctx, cmd)
			if h.blockCode != "" && len(cmd.Args()) >= 2 {
				if key, ok := cmd.Args()[1].(string); ok && key == linkRedisKey("", h.blockCode) {
					select {
					case <-h.entered:
					default:
						close(h.entered)
					}
					<-h.release
				}
			}
			return err
		}
		return next(ctx, cmd)
	}
}

func (h *countingGetHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func newTestRedisWithHook(t *testing.T, hook redis.Hook) *redis.Client {
	t.Helper()
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rdb, err := redisdb.Open(ctx, redisURL)
	if err != nil {
		t.Fatalf("open test redis: %v", err)
	}
	if hook != nil {
		rdb.AddHook(hook)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func waitCondition(t *testing.T, timeout time.Duration, fn func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s after %s", desc, timeout)
}

func TestLocalCacheInvSeqPreventsStaleFillDuringConcurrentBan(t *testing.T) {
	code := "InvSeq01"
	oldLink := &link.Link{ID: 101, Code: code, URL: "https://old.example.com", TenantID: 1}
	rawOld, err := json.Marshal(oldLink)
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	memHook := &memoryRedisHook{
		data: map[string]string{linkRedisKey("", code): string(rawOld)},
	}
	gateHook := &countingGetHook{
		blockCode: code,
		entered:   entered,
		release:   release,
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	rdb.AddHook(gateHook)
	rdb.AddHook(memHook)
	t.Cleanup(func() { _ = rdb.Close() })

	reg := prometheus.NewRegistry()
	r := NewReader(&fakeStore{}, rdb, reg, Options{
		LocalCache: LocalCacheOptions{
			Enabled:     true,
			MaxEntries:  256,
			PositiveTTL: 30 * time.Second,
			NegativeTTL: 10 * time.Second,
		},
	})
	t.Cleanup(r.Close)
	// 离线单测无真实 Redis Pub/Sub，手工激活 L1 以精确构造在途 L2 读取与失效交错。
	r.l1.active.Store(true)
	r.l1.activeGauge.Set(1)

	gotCh := make(chan *link.Link, 1)
	errCh := make(chan error, 1)
	go func() {
		l, getErr := r.GetByHostCode(context.Background(), "", code)
		gotCh <- l
		errCh <- getErr
	}()

	<-entered
	// 模拟并发 Ban：L2 被覆写为负缓存且 Pub/Sub 推送失效通知递增 invSeq。
	memHook.mu.Lock()
	memHook.data[linkRedisKey("", code)] = "null"
	memHook.mu.Unlock()
	r.l1.handleInvalidationPayload(linkL1Key("", code))
	close(release)

	if getErr := <-errCh; getErr != nil {
		t.Fatalf("in-flight GetByHostCode err = %v", getErr)
	}
	if l := <-gotCh; l == nil || l.URL != oldLink.URL {
		t.Fatalf("in-flight GetByHostCode = %+v, want old link", l)
	}

	// 关键副作用断言：在途旧快照绝不能写进 L1。
	if cached, ok := r.l1.get(linkL1Key("", code)); ok {
		t.Fatalf("stale snapshot polluted L1 after concurrent invalidation: %+v", cached)
	}
	// 下一次请求应直查 L2 负缓存并立刻返回 ErrNotFound。
	if _, err := r.GetByHostCode(context.Background(), "", code); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("subsequent GetByHostCode err = %v, want link.ErrNotFound", err)
	}
}

func TestLocalCacheCanceledCtxAndExpiredEntrySideEffects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rdb := newMemoryRedisClient(&memoryRedisHook{})
		defer func() { _ = rdb.Close() }()

		reg := prometheus.NewRegistry()
		r := NewReader(&fakeStore{}, rdb, reg, Options{
			LocalCache: LocalCacheOptions{
				Enabled:     true,
				MaxEntries:  256,
				PositiveTTL: 30 * time.Second,
				NegativeTTL: 10 * time.Second,
			},
		})
		defer r.Close()
		r.l1.active.Store(true)

		// 1. 已取消 ctx 绝不触碰 L1 也不递增指标。
		actKey := linkL1Key("", "Act00001")
		r.l1.putIfCurrent(actKey, &link.Link{ID: 1, Code: "Act00001", URL: "https://ok.example.com", TenantID: 1}, r.l1.snapshotSeq(actKey))
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := r.GetByHostCode(canceledCtx, "", "Act00001"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled GetByHostCode err = %v, want context.Canceled", err)
		}
		if got := testutil.ToFloat64(r.gets.WithLabelValues(resultL1Hit)); got != 0 {
			t.Fatalf("l1_hit metric on canceled ctx = %v, want 0", got)
		}

		// 2. 放入一条极短有效期链接，过期后命中 L1 必须拦截并自清理，绝不放行过期跳转。
		exp := time.Now().Add(40 * time.Millisecond)
		expKey := linkL1Key("", "Exp00001")
		r.l1.cache.Set(expKey, l1Entry{
			link: &link.Link{ID: 2, Code: "Exp00001", URL: "https://exp.example.com", ExpiresAt: &exp, TenantID: 1},
			ttl:  10 * time.Second,
		})
		time.Sleep(60 * time.Millisecond)
		if _, err := r.GetByHostCode(context.Background(), "", "Exp00001"); !errors.Is(err, link.ErrNotFound) {
			t.Fatalf("expired L1 entry err = %v, want link.ErrNotFound", err)
		}
		if _, ok := r.l1.get(expKey); ok {
			t.Fatal("expired L1 entry was not evicted on read")
		}
		if got := testutil.ToFloat64(r.l1.invalidations.WithLabelValues(invReasonExpiredHit)); got != 1 {
			t.Fatalf("expired_hit invalidations = %v, want 1", got)
		}
	})
}

// 默认域 L1 命中必须零分配且不发 Redis 命令；在 L1 检查前拼 Redis 键会破坏前者。
func TestLocalCacheDefaultDomainHitZeroAllocs(t *testing.T) {
	hook := &memoryRedisHook{}
	rdb := newMemoryRedisClient(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	r := NewReader(&fakeStore{}, rdb, prometheus.NewRegistry(), Options{
		LocalCache: LocalCacheOptions{
			Enabled:     true,
			MaxEntries:  256,
			PositiveTTL: 30 * time.Second,
			NegativeTTL: 10 * time.Second,
		},
	})
	t.Cleanup(r.Close)
	r.l1.active.Store(true)

	const code = "Hot00001"
	key := linkL1Key("", code)
	r.l1.putIfCurrent(key, &link.Link{ID: 1, Code: code, URL: "https://ok.example.com", TenantID: 1}, r.l1.snapshotSeq(key))

	ctx := context.Background()
	// 生产未配 OTLP 时装的是 noop provider，热路径据此跳过 Span。
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(noop.NewTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	allocs := testing.AllocsPerRun(100, func() {
		l, err := r.GetByHostCode(ctx, "", code)
		if err != nil || l == nil {
			t.Fatalf("GetByHostCode = (%v, %v)", l, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("default-domain L1 hit allocs = %v, want 0", allocs)
	}
	// memoryRedisHook 收到首条命令才初始化 data，仍为 nil 即未发过命令。
	hook.mu.Lock()
	touched := hook.data != nil
	hook.mu.Unlock()
	if touched {
		t.Fatal("default-domain L1 hit issued redis commands")
	}
}

func TestLocalCacheBoundedSizeUnderRandomPenetration(t *testing.T) {
	rdb := newMemoryRedisClient(&memoryRedisHook{})
	t.Cleanup(func() { _ = rdb.Close() })

	r := NewReader(&fakeStore{}, rdb, prometheus.NewRegistry(), Options{
		LocalCache: LocalCacheOptions{
			Enabled:     true,
			MaxEntries:  256,
			PositiveTTL: 30 * time.Second,
			NegativeTTL: 10 * time.Second,
		},
	})
	t.Cleanup(r.Close)
	r.l1.active.Store(true)

	for i := range 4000 {
		code := fmt.Sprintf("R%07d", i)
		r.l1.putIfCurrent(code, nil, r.l1.snapshotSeq(code))
	}
	r.l1.cache.CleanUp()
	if size := r.l1.cache.EstimatedSize(); size > 300 {
		t.Fatalf("L1 EstimatedSize = %d, want bounded near MaxEntries=256", size)
	}
}

func TestLocalCacheLiveRedisMultiReplicaInvalidationAndBypass(t *testing.T) {
	hook1 := &countingGetHook{}
	hook2 := &countingGetHook{}
	rdb1 := newTestRedisWithHook(t, hook1)
	rdb2 := newTestRedisWithHook(t, hook2)
	rdbWriter := newTestRedisWithHook(t, nil)

	ctx := context.Background()
	code := fmt.Sprintf("test-l1-%d", time.Now().UnixNano())
	codeBulk := code + "-b"
	codeDel := code + "-d"
	t.Cleanup(func() {
		_ = rdbWriter.Del(context.Background(), linkRedisKey("", code), linkRedisKey("", codeBulk), linkRedisKey("", codeDel)).Err()
	})

	origin := &fakeStore{
		get: func(_ context.Context, host, c string) (*link.Link, error) {
			return &link.Link{ID: 10, Code: c, DomainHost: host, URL: "https://v1.example.com", TenantID: 1}, nil
		},
		update: func(_ context.Context, _ int64, c string, _ *int64, u link.Update) (*link.AdminLink, error) {
			return &link.AdminLink{Link: link.Link{ID: 10, Code: c, URL: *u.URL, TenantID: 1}}, nil
		},
		ban: func(_ context.Context, host, c string, _ link.BanReason, _ link.BanSource) (*link.Link, error) {
			now := time.Now()
			return &link.Link{ID: 10, Code: c, DomainHost: host, URL: "https://v2.example.com", TenantID: 1, Ban: &link.Ban{At: now, Reason: link.BanReasonPhishing}}, nil
		},
		unban: func(_ context.Context, host, c string) (*link.Link, error) {
			return &link.Link{ID: 10, Code: c, DomainHost: host, URL: "https://v2.example.com", TenantID: 1}, nil
		},
		bulkFn: func(_ context.Context, _ int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
			return &link.BulkActionResult{
				Succeeded: []link.Link{{ID: 11, Code: codeBulk, URL: "https://bulk.example.com", TenantID: 1}},
			}, nil
		},
	}

	reg1 := prometheus.NewRegistry()
	reg2 := prometheus.NewRegistry()
	replica1 := NewReader(origin, rdb1, reg1, Options{
		LocalCache: LocalCacheOptions{Enabled: true, MaxEntries: 1024, PositiveTTL: 30 * time.Second, NegativeTTL: 10 * time.Second},
	})
	t.Cleanup(replica1.Close)
	replica2 := NewReader(origin, rdb2, reg2, Options{
		LocalCache: LocalCacheOptions{Enabled: true, MaxEntries: 1024, PositiveTTL: 30 * time.Second, NegativeTTL: 10 * time.Second},
	})
	t.Cleanup(replica2.Close)
	writer := New(origin, rdbWriter, prometheus.NewRegistry(), Options{})

	if testutil.ToFloat64(replica1.l1.activeGauge) != 1 || testutil.ToFloat64(replica2.l1.activeGauge) != 1 {
		t.Fatalf("expected both replicas L1 active=1 on startup")
	}

	// 1. Create 写穿 L2，两副本首次读走 L2 填充 L1，后续热读完全绕过 Redis（redisGetCalls == 0）。
	if err := writer.Create(ctx, &link.Link{ID: 10, Code: code, URL: "https://v1.example.com", TenantID: 1}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitCondition(t, 2*time.Second, func() bool {
		return testutil.ToFloat64(replica1.l1.invalidations.WithLabelValues(invReasonPubSub)) >= 1 &&
			testutil.ToFloat64(replica2.l1.invalidations.WithLabelValues(invReasonPubSub)) >= 1
	}, "initial Create pubsub delivered to both replicas")
	for _, rep := range []*Reader{replica1, replica2} {
		l, err := rep.GetByHostCode(ctx, "", code)
		if err != nil || l.URL != "https://v1.example.com" {
			t.Fatalf("warm GetByHostCode = (%+v, %v)", l, err)
		}
	}
	getsBefore1, getsBefore2 := hook1.gets.Load(), hook2.gets.Load()
	for range 20 {
		l1, err1 := replica1.GetByHostCode(ctx, "", code)
		l2, err2 := replica2.GetByHostCode(ctx, "", code)
		if err1 != nil || err2 != nil || l1.URL != "https://v1.example.com" || l2.URL != "https://v1.example.com" {
			t.Fatalf("L1 hit failed: (%+v,%v) (%+v,%v)", l1, err1, l2, err2)
		}
	}
	if hook1.gets.Load() != getsBefore1 || hook2.gets.Load() != getsBefore2 {
		t.Fatalf("L1 hits should NOT query Redis: replica1 +%d, replica2 +%d",
			hook1.gets.Load()-getsBefore1, hook2.gets.Load()-getsBefore2)
	}
	if got := testutil.ToFloat64(replica1.gets.WithLabelValues(resultL1Hit)); got != 20 {
		t.Fatalf("replica1 l1_hit = %v, want 20", got)
	}

	// 2. Update 广播失效：两副本毫秒级切换至新 URL。
	newURL := "https://v2.example.com"
	if _, err := writer.Update(ctx, 1, code, nil, link.Update{URL: &newURL}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	waitCondition(t, 2*time.Second, func() bool {
		l1, e1 := replica1.GetByHostCode(ctx, "", code)
		l2, e2 := replica2.GetByHostCode(ctx, "", code)
		return e1 == nil && e2 == nil && l1.URL == newURL && l2.URL == newURL
	}, "both replicas see updated URL")

	// 3. Ban 广播失效：两副本毫秒级返回 404。
	if _, err := writer.Ban(ctx, "", code, link.BanReasonPhishing, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban: %v", err)
	}
	waitCondition(t, 2*time.Second, func() bool {
		_, e1 := replica1.GetByHostCode(ctx, "", code)
		_, e2 := replica2.GetByHostCode(ctx, "", code)
		return errors.Is(e1, link.ErrNotFound) && errors.Is(e2, link.ErrNotFound)
	}, "both replicas see banned 404")

	// 4. Unban 广播失效：覆盖负缓存，两副本立即恢复跳转。
	if _, err := writer.Unban(ctx, "", code); err != nil {
		t.Fatalf("Unban: %v", err)
	}
	waitCondition(t, 2*time.Second, func() bool {
		l1, e1 := replica1.GetByHostCode(ctx, "", code)
		l2, e2 := replica2.GetByHostCode(ctx, "", code)
		return e1 == nil && e2 == nil && l1.URL == newURL && l2.URL == newURL
	}, "both replicas recover after unban")

	// 5. BulkAction 与 DeleteTargets 批量失效。
	baseInv1 := testutil.ToFloat64(replica1.l1.invalidations.WithLabelValues(invReasonPubSub))
	if err := writer.Create(ctx, &link.Link{ID: 11, Code: codeBulk, URL: "https://bulk.example.com", TenantID: 1}); err != nil {
		t.Fatalf("Create bulk: %v", err)
	}
	if err := writer.Create(ctx, &link.Link{ID: 12, Code: codeDel, URL: "https://del.example.com", TenantID: 1}); err != nil {
		t.Fatalf("Create del: %v", err)
	}
	waitCondition(t, 2*time.Second, func() bool {
		return testutil.ToFloat64(replica1.l1.invalidations.WithLabelValues(invReasonPubSub)) >= baseInv1+2
	}, "Create bulk/del pubsub delivered before warming")
	_, _ = replica1.GetByHostCode(ctx, "", codeBulk)
	_, _ = replica1.GetByHostCode(ctx, "", codeDel)
	if _, okBulk := replica1.l1.get(linkL1Key("", codeBulk)); !okBulk {
		t.Fatal("expected codeBulk warmed in L1")
	}
	if _, okDel := replica1.l1.get(linkL1Key("", codeDel)); !okDel {
		t.Fatal("expected codeDel warmed in L1")
	}
	if _, err := writer.BulkAction(ctx, 1, link.BulkActionRequest{Action: link.BulkActionDisable, Codes: []string{codeBulk}}); err != nil {
		t.Fatalf("BulkAction: %v", err)
	}
	if err := DeleteTargets(ctx, rdbWriter, []link.CacheTarget{{Code: codeDel}}); err != nil {
		t.Fatalf("DeleteTargets: %v", err)
	}
	waitCondition(t, 2*time.Second, func() bool {
		_, okBulk := replica1.l1.get(linkL1Key("", codeBulk))
		_, okDel := replica1.l1.get(linkL1Key("", codeDel))
		return !okBulk && !okDel
	}, "bulk and DeleteTargets evicted from L1")

	// 6. 模拟 Pub/Sub 断连：主动关闭底层 PubSub，验证自动清空 L1、降级 L2 并自动重连恢复。
	replica1.l1.subMu.Lock()
	activePS := replica1.l1.ps
	replica1.l1.subMu.Unlock()
	if activePS == nil {
		t.Fatal("expected active PubSub connection on replica1")
	}
	_ = activePS.Close()

	waitCondition(t, 2*time.Second, func() bool {
		return testutil.ToFloat64(replica1.l1.invalidations.WithLabelValues(invReasonReconnectClear)) >= 1
	}, "disconnect triggers reconnect_clear")
	waitCondition(t, 3*time.Second, func() bool {
		return testutil.ToFloat64(replica1.l1.activeGauge) == 1
	}, "PubSub reconnect restores L1 active=1")

	// 验证重连后缓存正常继续服务。
	l, err := replica1.GetByHostCode(ctx, "", code)
	if err != nil || l.URL != newURL {
		t.Fatalf("post-reconnect GetByHostCode = (%+v, %v), want %s", l, err, newURL)
	}
}

func readRedisTotalCommands(b *testing.B, rdb *redis.Client) int64 {
	b.Helper()
	info, err := rdb.Info(context.Background(), "stats").Result()
	if err != nil {
		b.Fatalf("redis INFO stats: %v", err)
	}
	for line := range strings.SplitSeq(info, "\n") {
		if strings.HasPrefix(line, "total_commands_processed:") {
			raw := strings.TrimSpace(strings.TrimPrefix(line, "total_commands_processed:"))
			n, convErr := strconv.ParseInt(raw, 10, 64)
			if convErr != nil {
				b.Fatalf("parse total_commands_processed %q: %v", raw, convErr)
			}
			return n
		}
	}
	return 0
}

func BenchmarkReadCacheLiveRedis_L2vsL1(b *testing.B) {
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		b.Skip("TEST_REDIS_URL is not set")
	}
	otel.SetTracerProvider(noop.NewTracerProvider())

	ctx := context.Background()
	rdb, err := redisdb.Open(ctx, redisURL)
	if err != nil {
		b.Fatalf("open test redis: %v", err)
	}
	b.Cleanup(func() { _ = rdb.Close() })

	code := fmt.Sprintf("bench-l1-%d", time.Now().UnixNano())
	future := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	rawPos, err := json.Marshal(&link.Link{
		ID:        42,
		Code:      code,
		URL:       "https://example.com/landing/spring-campaign?utm_source=ori",
		Title:     "Spring Campaign",
		ExpiresAt: &future,
		CreatedAt: time.Now().Add(-time.Hour).UTC().Truncate(time.Second),
		TenantID:  7,
		Version:   3,
	})
	if err != nil {
		b.Fatal(err)
	}
	if err := rdb.Set(ctx, linkRedisKey("", code), rawPos, 5*time.Minute).Err(); err != nil {
		b.Fatalf("seed redis: %v", err)
	}
	b.Cleanup(func() { _ = rdb.Del(context.Background(), linkRedisKey("", code)).Err() })

	runCase := func(b *testing.B, enableL1, parallel bool) {
		r := NewReader(&fakeStore{}, rdb, prometheus.NewRegistry(), Options{
			LocalCache: LocalCacheOptions{
				Enabled:     enableL1,
				MaxEntries:  DefaultLocalCacheMaxEntries,
				PositiveTTL: DefaultLocalCachePositiveTTL,
				NegativeTTL: DefaultLocalCacheNegativeTTL,
			},
		})
		b.Cleanup(r.Close)

		// 预热一次使 L1 命中。
		if l, err := r.GetByHostCode(ctx, "", code); err != nil || l == nil {
			b.Fatalf("warmup GetByHostCode = (%v, %v)", l, err)
		}

		b.ReportAllocs()
		cmdsBefore := readRedisTotalCommands(b, rdb)
		b.ResetTimer()
		if !parallel {
			for b.Loop() {
				l, err := r.GetByHostCode(ctx, "", code)
				if err != nil || l == nil {
					b.Fatalf("GetByHostCode = (%v, %v)", l, err)
				}
			}
		} else {
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					l, err := r.GetByHostCode(ctx, "", code)
					if err != nil || l == nil {
						b.Fatalf("GetByHostCode = (%v, %v)", l, err)
					}
				}
			})
		}
		b.StopTimer()
		cmdsDelta := readRedisTotalCommands(b, rdb) - cmdsBefore - 1 // 扣除本次 INFO 自身
		if cmdsDelta < 0 {
			cmdsDelta = 0
		}
		b.ReportMetric(float64(cmdsDelta)/float64(max(1, b.N)), "redis_cmds/op")
		if secs := b.Elapsed().Seconds(); secs > 0 {
			b.ReportMetric(float64(b.N)/secs, "ops/s")
		}
	}

	b.Run("L2_RedisOnly_Serial", func(b *testing.B) { runCase(b, false, false) })
	b.Run("L1_LocalCache_Serial", func(b *testing.B) { runCase(b, true, false) })
	b.Run("L2_RedisOnly_Parallel", func(b *testing.B) { runCase(b, false, true) })
	b.Run("L1_LocalCache_Parallel", func(b *testing.B) { runCase(b, true, true) })
}

func TestLocalCacheMultiDomainIsolation(t *testing.T) {
	ctx := context.Background()
	hook := &memoryRedisHook{data: make(map[string]string)}
	rdb := newMemoryRedisClient(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	var originCalls atomic.Int32
	defaultLink := &link.Link{ID: 1, TenantID: 10, Code: "promo", URL: "https://default.example.com/promo"}
	customHost := "go.acme.com"
	customDomainID := int64(42)
	customLink := &link.Link{
		ID:         2,
		TenantID:   10,
		DomainID:   &customDomainID,
		DomainHost: customHost,
		Code:       "promo",
		URL:        "https://acme.example.com/promo",
	}

	deletedCustom := false
	next := &fakeStore{
		get: func(_ context.Context, host, code string) (*link.Link, error) {
			originCalls.Add(1)
			if code != "promo" {
				return nil, link.ErrNotFound
			}
			switch host {
			case "":
				return defaultLink, nil
			case customHost:
				if deletedCustom {
					return nil, link.ErrNotFound
				}
				return customLink, nil
			default:
				return nil, link.ErrNotFound
			}
		},
		deleteFn: func(_ context.Context, _ int64, code string, _ *int64) (link.DeleteResult, error) {
			deletedCustom = true
			return link.DeleteResult{Target: link.CacheTarget{Host: customHost, Code: code}, Cacheable: true}, nil
		},
	}

	s := New(next, rdb, prometheus.NewRegistry(), Options{
		LocalCache: LocalCacheOptions{
			Enabled:     true,
			MaxEntries:  256,
			PositiveTTL: 30 * time.Second,
			NegativeTTL: 10 * time.Second,
		},
	})
	t.Cleanup(s.Close)
	s.l1.active.Store(true)
	s.l1.activeGauge.Set(1)

	gotDefault, err := s.GetByHostCode(ctx, "", "promo")
	if err != nil || gotDefault.URL != defaultLink.URL {
		t.Fatalf("default GetByHostCode = (%+v, %v), want %q", gotDefault, err, defaultLink.URL)
	}
	gotCustom, err := s.GetByHostCode(ctx, customHost, "promo")
	if err != nil || gotCustom.URL != customLink.URL {
		t.Fatalf("custom GetByHostCode = (%+v, %v), want %q", gotCustom, err, customLink.URL)
	}
	if calls := originCalls.Load(); calls != 2 {
		t.Fatalf("initial originCalls = %d, want 2", calls)
	}

	// L1 命中，且同 code 不串域名。
	if got, err := s.GetByHostCode(ctx, "", "promo"); err != nil || got.URL != defaultLink.URL {
		t.Fatalf("default L1 hit = (%+v, %v)", got, err)
	}
	if got, err := s.GetByHostCode(ctx, customHost, "promo"); err != nil || got.URL != customLink.URL {
		t.Fatalf("custom L1 hit = (%+v, %v)", got, err)
	}
	if calls := originCalls.Load(); calls != 2 {
		t.Fatalf("originCalls after L1 hits = %d, want 2", calls)
	}

	// 删除 customHost 的 promo 后，仅 customHost 写入负缓存与失效 L1，defaultHost 保留。
	delRes, err := s.Delete(ctx, 10, "promo", &customDomainID)
	if err != nil || delRes.Target.Host != customHost || !delRes.Cacheable {
		t.Fatalf("Delete = (%+v, %v), want ({Target:{Host:%q Code:promo} Cacheable:true}, nil)", delRes, err, customHost)
	}
	if _, err := s.GetByHostCode(ctx, customHost, "promo"); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("custom after Delete = %v, want ErrNotFound", err)
	}
	if got, err := s.GetByHostCode(ctx, "", "promo"); err != nil || got.URL != defaultLink.URL {
		t.Fatalf("default after custom Delete = (%+v, %v), want %q", got, err, defaultLink.URL)
	}
	if calls := originCalls.Load(); calls != 2 {
		t.Fatalf("originCalls after Delete negative cache = %d, want 2", calls)
	}
}

func TestIsVerifiedDomainCacheAndInvalidation(t *testing.T) {
	ctx := context.Background()
	hook := &memoryRedisHook{data: make(map[string]string)}
	rdb := newMemoryRedisClient(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	var domainState atomic.Bool
	var domainCalls atomic.Int32
	next := &fakeStore{
		isVerifiedDomain: func(_ context.Context, host string) (bool, error) {
			domainCalls.Add(1)
			if host != "go.acme.com" {
				return false, nil
			}
			return domainState.Load(), nil
		},
		get: func(_ context.Context, host, code string) (*link.Link, error) {
			if host == "go.acme.com" && code == "promo" {
				return &link.Link{ID: 9, DomainHost: host, Code: code, URL: "https://acme.example.com"}, nil
			}
			return nil, link.ErrNotFound
		},
	}

	s := New(next, rdb, prometheus.NewRegistry(), Options{
		LocalCache: LocalCacheOptions{
			Enabled:     true,
			MaxEntries:  256,
			PositiveTTL: 30 * time.Second,
			NegativeTTL: 10 * time.Second,
		},
	})
	t.Cleanup(s.Close)
	s.l1.active.Store(true)
	s.l1.activeGauge.Set(1)

	// 1) 未验证状态写入 L1/L2 缓存，二次查询不再回源。
	ok, err := s.IsVerifiedDomain(ctx, "go.acme.com")
	if err != nil || ok {
		t.Fatalf("initial IsVerifiedDomain = (%v, %v), want (false, nil)", ok, err)
	}
	ok, err = s.IsVerifiedDomain(ctx, "go.acme.com")
	if err != nil || ok {
		t.Fatalf("cached false IsVerifiedDomain = (%v, %v), want (false, nil)", ok, err)
	}
	if got := domainCalls.Load(); got != 1 {
		t.Fatalf("domainCalls after false hit = %d, want 1", got)
	}

	// 2) 预热域名下短链与跨租户无关 L1 条目；验证通过调用 SetDomainVerified(true) 写权威 "1"，
	// 删除或复检失败调用 InvalidateDomain 写权威 "0" + 覆写受影响短链负缓存，且不误刷无关租户 L1 短链缓存。
	if _, err := s.GetByHostCode(ctx, "go.acme.com", "promo"); err != nil {
		t.Fatalf("warmup custom link: %v", err)
	}
	otherL1Key := linkL1Key("", "other001")
	s.l1.putIfCurrent(otherL1Key, &link.Link{ID: 88, Code: "other001", URL: "https://other.example.com", TenantID: 2}, s.l1.snapshotSeq(otherL1Key))
	otherDomainHost := "go.beta.com"
	s.l1.putDomainIfCurrent(otherDomainHost, true, s.l1.snapshotSeq(otherDomainHost))

	domainState.Store(true)
	s.SetDomainVerified(ctx, "go.acme.com", true, nil)

	// L2 写入权威 "1"，无需回源即刻生效，且在途旧快照 SetNX("0") 无法回盖。
	if setOK, err := rdb.SetNX(ctx, domainVerifiedRedisKey("go.acme.com"), "0", time.Minute).Result(); err != nil || setOK {
		t.Fatalf("in-flight SetNX(\"0\") after SetDomainVerified(true) = (%v, %v), want (false, nil)", setOK, err)
	}
	ok, err = s.IsVerifiedDomain(ctx, "go.acme.com")
	if err != nil || !ok {
		t.Fatalf("after SetDomainVerified(true) IsVerifiedDomain = (%v, %v), want (true, nil)", ok, err)
	}
	if got := domainCalls.Load(); got != 1 {
		t.Fatalf("domainCalls after SetDomainVerified(true) = %d, want 1 (served from authoritative L2 \"1\")", got)
	}
	// 窄化失效不得误清跨租户无关 L1 条目。
	if _, stillWarm := s.l1.get(otherL1Key); !stillWarm {
		t.Fatal("SetDomainVerified flushed unrelated L1 link entry")
	}
	if v, stillWarm := s.l1.getDomain(otherDomainHost); !stillWarm || !v {
		t.Fatalf("SetDomainVerified flushed unrelated L1 domain entry: (%v, %v)", v, stillWarm)
	}

	// 3) 域名删除或复检失败调用 InvalidateDomain：写入权威 "0" 挡住在途 SetNX("1")，并清掉受影响短链，仍保留跨租户无关 L1。
	domainState.Store(false)
	s.InvalidateDomain(ctx, "go.acme.com", []string{"promo"})

	if setOK, err := rdb.SetNX(ctx, domainVerifiedRedisKey("go.acme.com"), "1", time.Minute).Result(); err != nil || setOK {
		t.Fatalf("in-flight SetNX(\"1\") after InvalidateDomain = (%v, %v), want (false, nil)", setOK, err)
	}
	ok, err = s.IsVerifiedDomain(ctx, "go.acme.com")
	if err != nil || ok {
		t.Fatalf("after InvalidateDomain IsVerifiedDomain = (%v, %v), want (false, nil)", ok, err)
	}
	raw, err := rdb.Get(ctx, linkRedisKey("go.acme.com", "promo")).Result()
	if err != nil || raw != "null" {
		t.Fatalf("custom link L2 key after InvalidateDomain = (%q, %v), want (\"null\", nil)", raw, err)
	}
	if _, err := s.GetByHostCode(ctx, "go.acme.com", "promo"); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("custom link GetByHostCode after InvalidateDomain = %v, want ErrNotFound", err)
	}
	if _, stillWarm := s.l1.get(otherL1Key); !stillWarm {
		t.Fatal("InvalidateDomain flushed unrelated cross-tenant L1 link entry")
	}
	if v, stillWarm := s.l1.getDomain(otherDomainHost); !stillWarm || !v {
		t.Fatalf("InvalidateDomain flushed unrelated L1 domain entry: (%v, %v)", v, stillWarm)
	}
}

/*
TestSingleflightWaiterUsesLeaderOriginSeqFence 回归验证：
领头请求进 singleflight 读库前采样 originSeq，读库期间发生并发失效（invSeq 递增），
随后晚到的等待者在失效之后加入同一个 singleflight（其自身 l1Seq 等于新 invSeq）；
结果返回后，领头和等待者都必须按领头的 originSeq 校验 putIfCurrent，绝不能把旧快照回填进 L1。
*/
func TestSingleflightWaiterUsesLeaderOriginSeqFence(t *testing.T) {
	newOfflineRedisWithNotify := func(onGet func(), hook *memoryRedisHook) *redis.Client {
		rdb := redis.NewClient(&redis.Options{
			Addr: "127.0.0.1:1",
			Dialer: func(_ context.Context, _, _ string) (net.Conn, error) {
				return nil, errors.New("offline memory redis client")
			},
		})
		rdb.AddHook(&getNotifyHook{onGet: onGet})
		rdb.AddHook(hook)
		return rdb
	}

	t.Run("GetByHostCode waiter cannot bypass L1 fence with late l1Seq", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			hook := &memoryRedisHook{data: make(map[string]string)}
			waiterReadL2 := make(chan struct{})
			var getCount atomic.Int32
			rdb := newOfflineRedisWithNotify(func() {
				if getCount.Add(1) == 2 {
					close(waiterReadL2)
				}
			}, hook)
			defer func() { _ = rdb.Close() }()

			code := "SfFence1"
			enteredOrigin := make(chan struct{})
			releaseOrigin := make(chan struct{})
			next := &fakeStore{
				get: func(_ context.Context, host, c string) (*link.Link, error) {
					close(enteredOrigin)
					<-releaseOrigin
					return &link.Link{ID: 7, Code: c, DomainHost: host, URL: "https://stale.example.com", TenantID: 1}, nil
				},
			}
			r := NewReader(next, rdb, prometheus.NewRegistry(), Options{
				FetchTimeout: 5 * time.Second,
				LocalCache: LocalCacheOptions{
					Enabled:     true,
					MaxEntries:  256,
					PositiveTTL: 30 * time.Second,
					NegativeTTL: 10 * time.Second,
				},
			})
			defer r.Close()
			r.l1.active.Store(true)
			r.l1.activeGauge.Set(1)

			leaderDone := make(chan error, 1)
			go func() {
				_, err := r.GetByHostCode(ctx, "", code)
				leaderDone <- err
			}()
			<-enteredOrigin

			// 领头已在读旧快照，此时发生并发失效（L1 invSeq 递增），但 L2 仍未命中以便等待者进入同一个 singleflight。
			r.l1.handleInvalidationPayload(linkL1Key("", code))

			waiterDone := make(chan error, 1)
			go func() {
				_, err := r.GetByHostCode(ctx, "", code)
				waiterDone <- err
			}()
			<-waiterReadL2
			synctest.Wait()
			close(releaseOrigin)

			if err := <-leaderDone; err != nil {
				t.Fatalf("leader GetByHostCode err = %v", err)
			}
			if err := <-waiterDone; err != nil {
				t.Fatalf("waiter GetByHostCode err = %v", err)
			}
			if got := next.calls.Load(); got != 1 {
				t.Fatalf("origin calls = %d, want 1 (waiter must have shared leader singleflight)", got)
			}
			if cached, ok := r.l1.get(linkL1Key("", code)); ok {
				t.Fatalf("stale singleflight result poisoned L1 via waiter: %+v", cached)
			}
		})
	})

	t.Run("IsVerifiedDomain waiter cannot bypass L1 fence with late l1Seq", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			hook := &memoryRedisHook{data: make(map[string]string)}
			waiterReadL2 := make(chan struct{})
			var getCount atomic.Int32
			rdb := newOfflineRedisWithNotify(func() {
				if getCount.Add(1) == 2 {
					close(waiterReadL2)
				}
			}, hook)
			defer func() { _ = rdb.Close() }()

			host := "fence.acme.com"
			enteredOrigin := make(chan struct{})
			releaseOrigin := make(chan struct{})
			var originCalls atomic.Int32
			next := &fakeStore{
				isVerifiedDomain: func(context.Context, string) (bool, error) {
					originCalls.Add(1)
					close(enteredOrigin)
					<-releaseOrigin
					return true, nil
				},
			}
			r := NewReader(next, rdb, prometheus.NewRegistry(), Options{
				FetchTimeout: 5 * time.Second,
				LocalCache: LocalCacheOptions{
					Enabled:     true,
					MaxEntries:  256,
					PositiveTTL: 30 * time.Second,
					NegativeTTL: 10 * time.Second,
				},
			})
			defer r.Close()
			r.l1.active.Store(true)
			r.l1.activeGauge.Set(1)

			leaderDone := make(chan error, 1)
			go func() {
				_, err := r.IsVerifiedDomain(ctx, host)
				leaderDone <- err
			}()
			<-enteredOrigin

			// 领头读库期间收到域名失效，递增 host 分片序号。
			r.l1.handleInvalidationPayload(domainInvPrefix + host)

			waiterDone := make(chan error, 1)
			go func() {
				_, err := r.IsVerifiedDomain(ctx, host)
				waiterDone <- err
			}()
			<-waiterReadL2
			synctest.Wait()
			close(releaseOrigin)

			if err := <-leaderDone; err != nil {
				t.Fatalf("leader IsVerifiedDomain err = %v", err)
			}
			if err := <-waiterDone; err != nil {
				t.Fatalf("waiter IsVerifiedDomain err = %v", err)
			}
			if got := originCalls.Load(); got != 1 {
				t.Fatalf("origin domain calls = %d, want 1", got)
			}
			if v, ok := r.l1.getDomain(host); ok {
				t.Fatalf("stale domain singleflight result poisoned L1 via waiter: verified=%v", v)
			}
		})
	})
}

type getNotifyHook struct {
	onGet func()
}

func (h *getNotifyHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *getNotifyHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if cmd.Name() == "get" && h.onGet != nil {
			h.onGet()
		}
		return err
	}
}
func (h *getNotifyHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

/*
TestSoftDeletedCustomDomainNeverPoisonsCache 验证：
当旧租户的短链归属已软删或非 verified 自定义域名（DomainID != nil 且 DomainHost == ""，或 Delete/PermanentDelete 返回 Cacheable=false）时，
Delete / PermanentDelete / BulkAction / Ban / BanIfURL / Update / Restore / Unban 均不得覆写默认域 "_" 键或其他租户同名自定义域名键。
*/
func TestSoftDeletedCustomDomainNeverPoisonsCache(t *testing.T) {
	ctx := context.Background()
	deletedDomID := int64(10)
	tenantCDefault := &link.Link{ID: 300, TenantID: 3, Code: "promo", URL: "https://tenant-c.example/promo"}
	tenantBCustom := &link.Link{ID: 200, TenantID: 2, DomainHost: "go.acme.com", Code: "promo", URL: "https://tenant-b.example/promo"}
	rawDefault, _ := json.Marshal(tenantCDefault)
	rawCustom, _ := json.Marshal(tenantBCustom)

	hook := &memoryRedisHook{
		data: map[string]string{
			linkRedisKey("", "promo"):            string(rawDefault),
			linkRedisKey("go.acme.com", "promo"): string(rawCustom),
		},
	}
	rdb := newMemoryRedisClient(hook)
	t.Cleanup(func() { _ = rdb.Close() })

	staleLink := link.Link{ID: 100, TenantID: 1, DomainID: &deletedDomID, DomainHost: "", Code: "promo", URL: "https://evil-a.example/promo"}
	next := &fakeStore{
		update: func(context.Context, int64, string, *int64, link.Update) (*link.AdminLink, error) {
			return &link.AdminLink{Link: staleLink}, nil
		},
		deleteFn: func(context.Context, int64, string, *int64) (link.DeleteResult, error) {
			return link.DeleteResult{Target: link.CacheTarget{Host: "", Code: "promo"}, Cacheable: false}, nil
		},
		permanentDelete: func(context.Context, int64, string, *int64) (link.DeleteResult, error) {
			return link.DeleteResult{Target: link.CacheTarget{Host: "", Code: "promo"}, Cacheable: false}, nil
		},
		restore: func(context.Context, int64, string, *int64) (*link.AdminLink, error) {
			return &link.AdminLink{Link: staleLink}, nil
		},
		ban: func(context.Context, string, string, link.BanReason, link.BanSource) (*link.Link, error) {
			cp := staleLink
			return &cp, nil
		},
		banIfURL: func(context.Context, int64, string, link.BanReason, link.BanSource) (*link.Link, error) {
			cp := staleLink
			return &cp, nil
		},
		unban: func(context.Context, string, string) (*link.Link, error) {
			cp := staleLink
			return &cp, nil
		},
		bulkFn: func(_ context.Context, _ int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
			return &link.BulkActionResult{Action: req.Action, Succeeded: []link.Link{staleLink}}, nil
		},
	}

	s := New(next, rdb, prometheus.NewRegistry(), Options{
		LocalCache: LocalCacheOptions{Enabled: true, MaxEntries: 256, PositiveTTL: 30 * time.Second, NegativeTTL: 10 * time.Second},
	})
	t.Cleanup(s.Close)
	s.l1.active.Store(true)
	s.l1.activeGauge.Set(1)
	s.l1.putIfCurrent(linkL1Key("", "promo"), tenantCDefault, s.l1.snapshotSeq(linkL1Key("", "promo")))
	s.l1.putIfCurrent(linkL1Key("go.acme.com", "promo"), tenantBCustom, s.l1.snapshotSeq(linkL1Key("go.acme.com", "promo")))

	// 即使未传 domain_id（domainID == nil），Delete/PermanentDelete/Ban/BanIfURL 也绝不能覆写默认域 "_" 或他租户自定义域名缓存。
	if res, err := s.Delete(ctx, 1, "promo", nil); err != nil || res.Cacheable || res.Target.Host != "" {
		t.Fatalf("Delete = (%+v, %v), want (Cacheable=false Host=\"\", nil)", res, err)
	}
	if res, err := s.PermanentDelete(ctx, 1, "promo", nil); err != nil || res.Cacheable || res.Target.Host != "" {
		t.Fatalf("PermanentDelete = (%+v, %v), want (Cacheable=false Host=\"\", nil)", res, err)
	}
	if _, err := s.Ban(ctx, "go.acme.com", "promo", link.BanReasonPhishing, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban: %v", err)
	}
	if _, err := s.BanIfURL(ctx, 100, staleLink.URL, link.BanReasonPhishing, link.BanSourceRisk); err != nil {
		t.Fatalf("BanIfURL: %v", err)
	}
	newURL := "https://evil-a.example/new"
	if _, err := s.Update(ctx, 1, "promo", nil, link.Update{URL: &newURL}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, err := s.Restore(ctx, 1, "promo", nil); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, err := s.Unban(ctx, "go.acme.com", "promo"); err != nil {
		t.Fatalf("Unban: %v", err)
	}
	for _, act := range []link.BulkAction{link.BulkActionDisable, link.BulkActionDelete, link.BulkActionPermanentDelete, link.BulkActionRestore, link.BulkActionEnable} {
		if _, err := s.BulkAction(ctx, 1, link.BulkActionRequest{Action: act, Codes: []string{"promo"}}); err != nil {
			t.Fatalf("BulkAction(%s): %v", act, err)
		}
	}

	// 验证默认域 Tenant C 与自定义域 Tenant B 的 L2 与 L1 缓存都丝毫未受影响。
	if got, err := rdb.Get(ctx, linkRedisKey("", "promo")).Result(); err != nil || got != string(rawDefault) {
		t.Fatalf("default domain L2 cache tampered: (%q, %v)", got, err)
	}
	if got, err := rdb.Get(ctx, linkRedisKey("go.acme.com", "promo")).Result(); err != nil || got != string(rawCustom) {
		t.Fatalf("custom domain L2 cache tampered: (%q, %v)", got, err)
	}
	if got, ok := s.l1.get(linkL1Key("", "promo")); !ok || got.URL != tenantCDefault.URL {
		t.Fatalf("default domain L1 cache tampered: (%+v, %v)", got, ok)
	}
	if got, ok := s.l1.get(linkL1Key("go.acme.com", "promo")); !ok || got.URL != tenantBCustom.URL {
		t.Fatalf("custom domain L1 cache tampered: (%+v, %v)", got, ok)
	}
}
