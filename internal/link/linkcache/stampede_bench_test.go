package linkcache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"ori/internal/link"
	"ori/internal/platform/redisdb"
)

var stampedeUnlockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)

type cmdCountingHook struct {
	cmds atomic.Int64
}

func (h *cmdCountingHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *cmdCountingHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.cmds.Add(1)
		return next(ctx, cmd)
	}
}

func (h *cmdCountingHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		h.cmds.Add(int64(len(cmds)))
		return next(ctx, cmds)
	}
}

func newCountingTestRedis(t testing.TB) (*redis.Client, *cmdCountingHook) {
	t.Helper()
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}
	rdb, err := redisdb.NewClient(redisURL)
	if err != nil {
		t.Fatalf("redisdb.NewClient: %v", err)
	}
	hook := &cmdCountingHook{}
	rdb.AddHook(hook)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		t.Fatalf("ping redis: %v", err)
	}
	hook.cmds.Store(0)
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb, hook
}

// lockedReader 是用于对照实验的“进程内 singleflight + Redis SET NX PX 互斥回源锁 + Lua 释放”实现。
type lockedReader struct {
	next         LinkReader
	rdb          *redis.Client
	group        singleflight.Group
	lockPrefix   string
	lockTTL      time.Duration
	pollInterval time.Duration
	fetchTimeout time.Duration
}

func newLockedReader(next LinkReader, rdb *redis.Client, lockPrefix string, lockTTL, pollInterval, fetchTimeout time.Duration) *lockedReader {
	return &lockedReader{
		next:         next,
		rdb:          rdb,
		lockPrefix:   lockPrefix,
		lockTTL:      lockTTL,
		pollInterval: pollInterval,
		fetchTimeout: fetchTimeout,
	}
}

func randomLockToken() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (r *lockedReader) readCached(ctx context.Context, key, host, code string) (*link.Link, bool) {
	data, err := r.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	var cached *link.Link
	if err := json.Unmarshal(data, &cached); err != nil || !usableCachedLink(cached, host, code) {
		return nil, false
	}
	return cached, true
}

func (r *lockedReader) IsVerifiedDomain(ctx context.Context, host string) (bool, error) {
	return r.next.IsVerifiedDomain(ctx, host)
}

func (r *lockedReader) GetByHostCode(ctx context.Context, host, code string) (*link.Link, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := linkRedisKey(host, code)
	if cached, ok := r.readCached(ctx, key, host, code); ok {
		if cached == nil || !cached.Servable(time.Now()) {
			return nil, link.ErrNotFound
		}
		return cached, nil
	}

	res, err, _ := doTyped[*link.Link](ctx, &r.group, key, func() (*link.Link, error) {
		fetchCtx, cancel := fetchContext(ctx, r.fetchTimeout)
		defer cancel()

		lockKey := r.lockPrefix + code
		for {
			if fetchCtx.Err() != nil {
				return nil, fetchCtx.Err()
			}
			if cached, ok := r.readCached(fetchCtx, key, host, code); ok {
				if cached == nil || !cached.Servable(time.Now()) {
					return nil, link.ErrNotFound
				}
				return cached, nil
			}

			token := randomLockToken()
			acquired, lockErr := r.rdb.SetNX(fetchCtx, lockKey, token, r.lockTTL).Result()
			if lockErr != nil {
				return r.next.GetByHostCode(fetchCtx, host, code)
			}
			if acquired {
				defer func() {
					relCtx, relCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
					defer relCancel()
					_ = stampedeUnlockScript.Run(relCtx, r.rdb, []string{lockKey}, token).Err()
				}()

				if cached, ok := r.readCached(fetchCtx, key, host, code); ok {
					if cached == nil || !cached.Servable(time.Now()) {
						return nil, link.ErrNotFound
					}
					return cached, nil
				}

				found, getErr := r.next.GetByHostCode(fetchCtx, host, code)
				if getErr == nil || errors.Is(getErr, link.ErrNotFound) {
					val := found
					if errors.Is(getErr, link.ErrNotFound) {
						val = nil
					}
					ttl := negativeTTL
					if val != nil {
						ttl = cacheTTL(val)
					}
					if ttl > 0 {
						if payload, mErr := json.Marshal(val); mErr == nil {
							_ = r.rdb.SetNX(fetchCtx, key, payload, jitteredTTL(ttl)).Err()
						}
					}
				}
				return found, getErr
			}

			timer := time.NewTimer(r.pollInterval)
			select {
			case <-timer.C:
			case <-fetchCtx.Done():
				timer.Stop()
				return nil, fetchCtx.Err()
			}
		}
	})
	return res, err
}

type stampedeMetrics struct {
	name       string
	requests   int
	succeeded  int
	shedOrErr  int
	dbCalls    int32
	redisCmds  int64
	p50        time.Duration
	p99        time.Duration
	maxLatency time.Duration
	wallTime   time.Duration
}

func computeLatencies(d []time.Duration) (p50, p99, maxD time.Duration) {
	if len(d) == 0 {
		return 0, 0, 0
	}
	sorted := slices.Clone(d)
	slices.Sort(sorted)
	p50 = sorted[len(sorted)*50/100]
	p99Idx := min(len(sorted)*99/100, len(sorted)-1)
	p99 = sorted[p99Idx]
	maxD = sorted[len(sorted)-1]
	return p50, p99, maxD
}

func runHotKeyStampedeScenario(
	t *testing.T,
	label string,
	replicas int,
	totalReqs int,
	dbLatency time.Duration,
	missConcurrency int,
	lockTTL time.Duration,
	pollInterval time.Duration,
) (baseline, locked stampedeMetrics) {
	t.Helper()
	rdb, hook := newCountingTestRedis(t)
	lockPrefix := fmt.Sprintf("ori:test:lock:%d:", time.Now().UnixNano())

	runOne := func(useLock bool, name string) stampedeMetrics {
		code := newTestCode(t) + "-" + name
		cleanupTestKey(t, rdb, code)
		t.Cleanup(func() { _ = rdb.Del(context.Background(), lockPrefix+code).Err() })

		want := &link.Link{ID: 77, Code: code, URL: "https://example.com/stampede"}
		next := &fakeStore{
			get: func(ctx context.Context, _, _ string) (*link.Link, error) {
				timer := time.NewTimer(dbLatency)
				select {
				case <-timer.C:
					return want, nil
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			},
		}

		readers := make([]LinkReader, replicas)
		for i := range replicas {
			if useLock {
				readers[i] = newLockedReader(next, rdb, lockPrefix, lockTTL, pollInterval, 2*time.Second)
			} else {
				readers[i] = NewReader(next, rdb, prometheus.NewRegistry(), Options{
					MissConcurrency: missConcurrency,
					FetchTimeout:    2 * time.Second,
				})
			}
		}

		hook.cmds.Store(0)
		// 预热 Redis 连接池，避免首轮测试把冷建连耗时算在某一种策略头上。
		var warmWG sync.WaitGroup
		for range min(totalReqs, 32) {
			warmWG.Go(func() { _ = rdb.Ping(context.Background()).Err() })
		}
		warmWG.Wait()
		hook.cmds.Store(0)

		latencies := make([]time.Duration, totalReqs)
		var okCount, errCount atomic.Int32
		startBarrier := make(chan struct{})
		var wg sync.WaitGroup

		wallStart := time.Now()
		for i := range totalReqs {
			reader := readers[i%replicas]
			wg.Go(func() {
				<-startBarrier
				reqStart := time.Now()
				got, err := reader.GetByHostCode(context.Background(), "", code)
				latencies[i] = time.Since(reqStart)
				if err == nil && got != nil && got.Code == code {
					okCount.Add(1)
				} else {
					errCount.Add(1)
				}
			})
		}
		close(startBarrier)
		wg.Wait()
		wall := time.Since(wallStart)

		p50, p99, maxL := computeLatencies(latencies)
		return stampedeMetrics{
			name:       name,
			requests:   totalReqs,
			succeeded:  int(okCount.Load()),
			shedOrErr:  int(errCount.Load()),
			dbCalls:    next.calls.Load(),
			redisCmds:  hook.cmds.Load(),
			p50:        p50,
			p99:        p99,
			maxLatency: maxL,
			wallTime:   wall,
		}
	}

	baseline = runOne(false, label+"/singleflight")
	locked = runOne(true, label+"/setnx_lock")
	return baseline, locked
}

func runColdKeysScenario(t *testing.T, replicas, keyCount, concurrency int, dbLatency time.Duration) (baseline, locked stampedeMetrics) {
	t.Helper()
	rdb, hook := newCountingTestRedis(t)
	lockPrefix := fmt.Sprintf("ori:test:lock-cold:%d:", time.Now().UnixNano())

	runOne := func(useLock bool, name string) stampedeMetrics {
		codes := make([]string, keyCount)
		prefix := newTestCode(t) + "-" + name
		for i := range keyCount {
			codes[i] = fmt.Sprintf("%s-%d", prefix, i)
		}
		t.Cleanup(func() {
			keys := make([]string, 0, len(codes)*2)
			for _, c := range codes {
				keys = append(keys, linkRedisKey("", c), lockPrefix+c)
			}
			_ = rdb.Del(context.Background(), keys...).Err()
		})

		next := &fakeStore{
			get: func(ctx context.Context, _, c string) (*link.Link, error) {
				timer := time.NewTimer(dbLatency)
				select {
				case <-timer.C:
					return &link.Link{ID: 88, Code: c, URL: "https://example.com/cold"}, nil
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			},
		}

		readers := make([]LinkReader, replicas)
		for i := range replicas {
			if useLock {
				readers[i] = newLockedReader(next, rdb, lockPrefix, 500*time.Millisecond, 5*time.Millisecond, 2*time.Second)
			} else {
				readers[i] = NewReader(next, rdb, prometheus.NewRegistry(), Options{
					MissConcurrency: 64,
					FetchTimeout:    2 * time.Second,
				})
			}
		}

		hook.cmds.Store(0)
		var warmWG sync.WaitGroup
		for range min(concurrency, 32) {
			warmWG.Go(func() { _ = rdb.Ping(context.Background()).Err() })
		}
		warmWG.Wait()
		hook.cmds.Store(0)

		latencies := make([]time.Duration, keyCount)
		var okCount, errCount atomic.Int32
		idx := atomic.Int32{}
		var wg sync.WaitGroup
		wallStart := time.Now()
		for w := range concurrency {
			reader := readers[w%replicas]
			wg.Go(func() {
				for {
					i := int(idx.Add(1) - 1)
					if i >= keyCount {
						return
					}
					reqStart := time.Now()
					got, err := reader.GetByHostCode(context.Background(), "", codes[i])
					latencies[i] = time.Since(reqStart)
					if err == nil && got != nil {
						okCount.Add(1)
					} else {
						errCount.Add(1)
					}
				}
			})
		}
		wg.Wait()
		wall := time.Since(wallStart)

		p50, p99, maxL := computeLatencies(latencies)
		return stampedeMetrics{
			name:       name,
			requests:   keyCount,
			succeeded:  int(okCount.Load()),
			shedOrErr:  int(errCount.Load()),
			dbCalls:    next.calls.Load(),
			redisCmds:  hook.cmds.Load(),
			p50:        p50,
			p99:        p99,
			maxLatency: maxL,
			wallTime:   wall,
		}
	}

	baseline = runOne(false, "cold/singleflight")
	locked = runOne(true, "cold/setnx_lock")
	return baseline, locked
}

func TestCompareMultiReplicaStampede(t *testing.T) {
	type pair struct {
		b stampedeMetrics
		l stampedeMetrics
	}
	var pairs []pair

	b1, l1 := runHotKeyStampedeScenario(t, "4rep_200req_5msDB", 4, 200, 5*time.Millisecond, 8, 500*time.Millisecond, 5*time.Millisecond)
	pairs = append(pairs, pair{b1, l1})

	b2, l2 := runHotKeyStampedeScenario(t, "8rep_400req_30msDB", 8, 400, 30*time.Millisecond, 8, 500*time.Millisecond, 5*time.Millisecond)
	pairs = append(pairs, pair{b2, l2})

	b3, l3 := runHotKeyStampedeScenario(t, "4rep_80req_slowDB80ms_lock50ms", 4, 80, 80*time.Millisecond, 8, 50*time.Millisecond, 5*time.Millisecond)
	pairs = append(pairs, pair{b3, l3})

	b4, l4 := runColdKeysScenario(t, 4, 200, 32, 5*time.Millisecond)
	pairs = append(pairs, pair{b4, l4})

	for _, p := range pairs {
		for _, m := range []stampedeMetrics{p.b, p.l} {
			if m.succeeded != m.requests {
				t.Errorf("%s succeeded = %d/%d (shed/err=%d)", m.name, m.succeeded, m.requests, m.shedOrErr)
			}
			t.Logf("| %s | %d | %d | %d | %d | %v | %v | %v | %v |",
				m.name, m.requests, m.succeeded, m.dbCalls, m.redisCmds,
				m.p50.Round(10*time.Microsecond), m.p99.Round(10*time.Microsecond), m.maxLatency.Round(10*time.Microsecond), m.wallTime.Round(10*time.Microsecond))
		}
	}

	// 验证核心机理：正常热键击穿下 SET NX 锁将多副本回源压到 1，而当前方案受单副本 singleflight + 调度波次限制远低于请求总数。
	if b1.dbCalls < 1 || b1.dbCalls > 4*3 || l1.dbCalls != 1 {
		t.Errorf("4rep dbCalls = (baseline=%d, locked=%d), want baseline in [1,12] and locked==1", b1.dbCalls, l1.dbCalls)
	}
	if b2.dbCalls < 1 || b2.dbCalls > 8*3 || l2.dbCalls != 1 {
		t.Errorf("8rep dbCalls = (baseline=%d, locked=%d), want baseline in [1,24] and locked==1", b2.dbCalls, l2.dbCalls)
	}
	// 当持锁副本回源超时超过 lockTTL，锁提前释放会导致至少 2 次回源且没有避免重查。
	if l3.dbCalls < 2 {
		t.Errorf("expired lock scenario dbCalls = %d, want >= 2 when DB exceeds lockTTL", l3.dbCalls)
	}
	// 长尾冷键场景中，两种方案均触发 keyCount 次回源，但 SET NX 锁额外多出 2x+ Redis 命令往返。
	if b4.dbCalls != 200 || l4.dbCalls != 200 {
		t.Errorf("cold key dbCalls = (%d, %d), want both 200", b4.dbCalls, l4.dbCalls)
	}
	if l4.redisCmds <= b4.redisCmds {
		t.Errorf("cold key redisCmds: locked=%d should exceed baseline=%d due to SET NX + unlock", l4.redisCmds, b4.redisCmds)
	}
}

func BenchmarkMultiReplicaColdMiss(b *testing.B) {
	rdb, _ := newCountingTestRedis(b)
	const replicas = 4
	lockPrefix := fmt.Sprintf("ori:test:bench-lock:%d:", time.Now().UnixNano())
	prefix := fmt.Sprintf("bench-%d-", time.Now().UnixNano())
	next := &fakeStore{
		get: func(_ context.Context, _, c string) (*link.Link, error) {
			return &link.Link{ID: 1, Code: c, URL: "https://example.com/bench"}, nil
		},
	}

	b.Run("singleflight_only", func(b *testing.B) {
		readers := make([]*Reader, replicas)
		for i := range replicas {
			readers[i] = NewReader(next, rdb, prometheus.NewRegistry(), Options{MissConcurrency: 64})
		}
		var seq atomic.Int64
		var created []string
		var mu sync.Mutex
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				id := seq.Add(1)
				code := fmt.Sprintf("%ssf-%d", prefix, id)
				mu.Lock()
				created = append(created, linkRedisKey("", code))
				mu.Unlock()
				if _, err := readers[id%replicas].GetByHostCode(context.Background(), "", code); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.StopTimer()
		for i := 0; i < len(created); i += 500 {
			end := min(i+500, len(created))
			_ = rdb.Del(context.Background(), created[i:end]...).Err()
		}
	})

	b.Run("redis_setnx_lock", func(b *testing.B) {
		readers := make([]*lockedReader, replicas)
		for i := range replicas {
			readers[i] = newLockedReader(next, rdb, lockPrefix, 500*time.Millisecond, 2*time.Millisecond, time.Second)
		}
		var seq atomic.Int64
		var created []string
		var mu sync.Mutex
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				id := seq.Add(1)
				code := fmt.Sprintf("%slk-%d", prefix, id)
				mu.Lock()
				created = append(created, linkRedisKey("", code), lockPrefix+code)
				mu.Unlock()
				if _, err := readers[id%replicas].GetByHostCode(context.Background(), "", code); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.StopTimer()
		for i := 0; i < len(created); i += 500 {
			end := min(i+500, len(created))
			_ = rdb.Del(context.Background(), created[i:end]...).Err()
		}
	})
}
