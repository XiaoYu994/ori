package redisrl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"

	"ori/internal/platform/ratelimit"
)

type fakeScripter struct {
	calls atomic.Int32
	eval  func(ctx context.Context, keys []string, args ...any) ([]int64, error)
}

func (f *fakeScripter) Eval(ctx context.Context, _ string, keys []string, args ...any) *redis.Cmd {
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

func (f *fakeScripter) EvalSha(ctx context.Context, _ string, keys []string, args ...any) *redis.Cmd {
	return f.Eval(ctx, "", keys, args...)
}

func (f *fakeScripter) EvalRO(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
	return f.Eval(ctx, script, keys, args...)
}

func (f *fakeScripter) EvalShaRO(ctx context.Context, sha1 string, keys []string, args ...any) *redis.Cmd {
	return f.Eval(ctx, sha1, keys, args...)
}

func (f *fakeScripter) ScriptExists(_ context.Context, hashes ...string) *redis.BoolSliceCmd {
	res := make([]bool, len(hashes))
	for i := range res {
		res[i] = true
	}
	return redis.NewBoolSliceResult(res, nil)
}

func (f *fakeScripter) ScriptLoad(_ context.Context, _ string) *redis.StringCmd {
	return redis.NewStringResult("fake-sha", nil)
}

func newTestRedisClient(t *testing.T) *redis.Client {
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

func uniquePrefix(t *testing.T) string {
	t.Helper()
	safeName := strings.ReplaceAll(t.Name(), "/", "-")
	return fmt.Sprintf("ori:test:rl:%s:%d:", safeName, time.Now().UnixNano())
}

func TestEmbeddedGCRAScript(t *testing.T) {
	if strings.TrimSpace(gcraScriptSource) == "" {
		t.Fatal("embedded gcra.lua must not be empty")
	}
	if len(gcraScript.Hash()) != 40 {
		t.Fatalf("gcraScript.Hash() = %q (len=%d), want 40-char sha1", gcraScript.Hash(), len(gcraScript.Hash()))
	}
}

func TestNilAndTypedNilUsesLocalMode(t *testing.T) {
	var nilLimiter *Limiter[string]
	if retry, ok := nilLimiter.Allow(context.Background(), "a", 1, 1); !ok || retry != 0 {
		t.Fatalf("nil Allow = (%v, %v), want (0, true)", retry, ok)
	}
	if mode := nilLimiter.Mode(); mode != "local" {
		t.Fatalf("nil Mode = %q, want local", mode)
	}
	if n := nilLimiter.LocalLen(); n != 0 {
		t.Fatalf("nil LocalLen = %d, want 0", n)
	}

	var typedNil *redis.Client
	synctest.Test(t, func(t *testing.T) {
		var observed []AllowResult
		l := New[int64](typedNil, Options[int64]{
			FormatKey: func(id int64) string { return strconv.FormatInt(id, 10) },
			OnObserve: func(_ context.Context, res AllowResult, _ time.Duration, _ error) {
				observed = append(observed, res)
			},
		})
		if mode := l.Mode(); mode != "local" {
			t.Fatalf("typed-nil Mode = %q, want local", mode)
		}
		if _, ok := l.Allow(context.Background(), 1, 1, 1); !ok {
			t.Fatal("first request should be allowed")
		}
		if retry, ok := l.Allow(context.Background(), 1, 1, 1); ok || retry <= 0 {
			t.Fatalf("second request = (%v, %v), want (>0, false)", retry, ok)
		}
		if len(observed) != 2 || observed[0] != ResultLocal || observed[1] != ResultLocal {
			t.Fatalf("observed = %v, want [local local]", observed)
		}
		if l.LocalLen() != 1 {
			t.Fatalf("LocalLen = %d, want 1", l.LocalLen())
		}
	})
}

func TestUnlimitedSkipsRedisAndLocalBuckets(t *testing.T) {
	fake := &fakeScripter{}
	l := New[int64](fake, Options[int64]{
		FormatKey: func(id int64) string { return strconv.FormatInt(id, 10) },
	})
	if mode := l.Mode(); mode != "redis" {
		t.Fatalf("Mode = %q, want redis", mode)
	}
	for range 5 {
		if retry, ok := l.Allow(context.Background(), 42, 0, 0); !ok || retry != 0 {
			t.Fatalf("unlimited Allow = (%v, %v), want (0, true)", retry, ok)
		}
	}
	if calls := fake.calls.Load(); calls != 0 {
		t.Errorf("fake scripter calls = %d, want 0", calls)
	}
	if l.LocalLen() != 0 {
		t.Errorf("LocalLen = %d, want 0", l.LocalLen())
	}
}

func TestCanceledCallerContextDoesNotTouchRedisOrLocalFallback(t *testing.T) {
	fake := &fakeScripter{}
	var observed []AllowResult
	l := New[string](fake, Options[string]{
		OnObserve: func(_ context.Context, res AllowResult, _ time.Duration, _ error) {
			observed = append(observed, res)
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if retry, ok := l.Allow(ctx, "1.2.3.4", 1, 1); ok || retry != 0 {
		t.Fatalf("canceled Allow = (%v, %v), want (0, false)", retry, ok)
	}

	expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if retry, ok := l.Allow(expiredCtx, "1.2.3.4", 1, 1); ok || retry != 0 {
		t.Fatalf("expired Allow = (%v, %v), want (0, false)", retry, ok)
	}

	if calls := fake.calls.Load(); calls != 0 {
		t.Errorf("fake scripter calls = %d, want 0", calls)
	}
	if l.LocalLen() != 0 {
		t.Errorf("LocalLen = %d, want 0 (local bucket must stay untouched)", l.LocalLen())
	}
	if len(observed) != 2 || observed[0] != ResultCanceled || observed[1] != ResultCanceled {
		t.Errorf("observed = %v, want [canceled canceled]", observed)
	}
}

func TestParentCancelDuringSlowRedisDoesNotFallback(t *testing.T) {
	entered := make(chan struct{})
	fake := &fakeScripter{
		eval: func(ctx context.Context, _ []string, _ ...any) ([]int64, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	var observed []AllowResult
	l := New[int64](fake, Options[int64]{
		OpTimeout: time.Second,
		OnObserve: func(_ context.Context, res AllowResult, _ time.Duration, _ error) {
			observed = append(observed, res)
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() {
		_, ok := l.Allow(ctx, 7, 1, 1)
		done <- ok
	}()
	<-entered
	cancel()

	if ok := <-done; ok {
		t.Fatal("expected Allow to return false when parent context canceled")
	}
	if l.LocalLen() != 0 {
		t.Errorf("LocalLen = %d, want 0 when parent canceled", l.LocalLen())
	}
	if len(observed) != 1 || observed[0] != ResultCanceled {
		t.Errorf("observed = %v, want [canceled]", observed)
	}
}

func TestSlowRedisTimesOutAndFallsBackToLocalThenRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var down atomic.Bool
		down.Store(true)
		fake := &fakeScripter{
			eval: func(ctx context.Context, _ []string, _ ...any) ([]int64, error) {
				if down.Load() {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return []int64{1, 0}, nil
			},
		}

		var results []AllowResult
		var mu sync.Mutex
		l := New[int64](fake, Options[int64]{
			OpTimeout: 40 * time.Millisecond,
			Local:     ratelimit.Options{MaxBuckets: 16},
			OnObserve: func(_ context.Context, res AllowResult, _ time.Duration, _ error) {
				mu.Lock()
				results = append(results, res)
				mu.Unlock()
			},
		})

		// 1. Slow Redis hits OpTimeout -> falls back to local bucket -> allowed (1/1).
		start := time.Now()
		if _, ok := l.Allow(context.Background(), 9, 1, 1); !ok {
			t.Fatal("first request should succeed via local fallback")
		}
		if elapsed := time.Since(start); elapsed != 40*time.Millisecond {
			t.Errorf("fallback took %v, want exact OpTimeout (40ms)", elapsed)
		}

		// 2. Second immediate request also falls back -> rejected by local bucket.
		if retry, ok := l.Allow(context.Background(), 9, 1, 1); ok || retry <= 0 {
			t.Fatalf("second request = (%v, %v), want rejected by local fallback", retry, ok)
		}
		if l.LocalLen() != 1 {
			t.Errorf("LocalLen = %d, want 1", l.LocalLen())
		}

		// 3. Redis recovers -> uses Redis result directly.
		down.Store(false)
		if _, ok := l.Allow(context.Background(), 9, 1, 1); !ok {
			t.Fatal("request after Redis recovery should succeed via Redis")
		}

		mu.Lock()
		defer mu.Unlock()
		if len(results) != 3 || results[0] != ResultFallback || results[1] != ResultFallback || results[2] != ResultAllowed {
			t.Errorf("observed results = %v, want [fallback fallback allowed]", results)
		}
	})
}

func TestRedisErrorFallsBackToLocal(t *testing.T) {
	fake := &fakeScripter{
		eval: func(context.Context, []string, ...any) ([]int64, error) {
			return nil, errors.New("connection refused")
		},
	}
	var gotResult AllowResult
	var gotErr error
	l := New[string](fake, Options[string]{
		OnObserve: func(_ context.Context, res AllowResult, _ time.Duration, err error) {
			gotResult = res
			gotErr = err
		},
	})

	if _, ok := l.Allow(context.Background(), "203.0.113.10", 5, 5); !ok {
		t.Fatal("expected local fallback to allow first request")
	}
	if gotResult != ResultFallback || gotErr == nil {
		t.Fatalf("observe = (%q, %v), want (fallback, non-nil err)", gotResult, gotErr)
	}
}

func TestRedisMultiReplicaConsistency(t *testing.T) {
	rdb := newTestRedisClient(t)
	prefix := uniquePrefix(t)
	key := prefix + "101"
	t.Cleanup(func() { _ = rdb.Del(context.Background(), key).Err() })

	const replicas = 3
	const perReplica = 10
	const burst = 5

	limiters := make([]*Limiter[int64], replicas)
	for i := range replicas {
		limiters[i] = New[int64](rdb, Options[int64]{
			Prefix:    prefix,
			FormatKey: func(id int64) string { return strconv.FormatInt(id, 10) },
		})
	}

	var allowedCount, rejectedCount atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range replicas {
		for range perReplica {
			lim := limiters[i]
			wg.Go(func() {
				<-start
				retry, ok := lim.Allow(context.Background(), 101, 1, burst)
				if ok {
					if retry != 0 {
						t.Errorf("allowed request returned retryAfter=%v", retry)
					}
					allowedCount.Add(1)
					return
				}
				if retry <= 0 {
					t.Errorf("rejected request returned non-positive retryAfter=%v", retry)
				}
				rejectedCount.Add(1)
			})
		}
	}
	close(start)
	wg.Wait()

	if got := allowedCount.Load(); got != burst {
		t.Errorf("cluster-wide allowed = %d, want %d (must not multiply by %d replicas)", got, burst, replicas)
	}
	if got := rejectedCount.Load(); got != replicas*perReplica-burst {
		t.Errorf("cluster-wide rejected = %d, want %d", got, replicas*perReplica-burst)
	}
	if got := limiters[0].LocalLen(); got != 0 {
		t.Errorf("LocalLen = %d, want 0 when Redis succeeds", got)
	}
}

func TestRedisRejectDoesNotOverdrawFutureTokensAndExpiresKey(t *testing.T) {
	rdb := newTestRedisClient(t)
	prefix := uniquePrefix(t)
	key := prefix + "k"
	t.Cleanup(func() { _ = rdb.Del(context.Background(), key).Err() })

	l := New[string](rdb, Options[string]{Prefix: prefix})
	ctx := context.Background()

	if _, ok := l.Allow(ctx, "k", 1, 1); !ok {
		t.Fatal("first request should be allowed")
	}

	pttl, err := rdb.PTTL(ctx, key).Result()
	if err != nil || pttl <= 0 {
		t.Fatalf("PTTL = (%v, %v), want > 0", pttl, err)
	}

	// 连刷 15 次拒绝不应向 TAT 追加债务。
	for i := range 15 {
		retry, ok := l.Allow(ctx, "k", 1, 1)
		if ok || retry <= 0 {
			t.Fatalf("reject %d = (%v, %v), want (>0, false)", i, retry, ok)
		}
	}

	time.Sleep(1050 * time.Millisecond)
	if _, ok := l.Allow(ctx, "k", 1, 1); !ok {
		t.Fatal("request after 1.05s should recover without overdrawn future tokens")
	}
}

func TestRedisDynamicLimitChangeAndCorruptValueRecovery(t *testing.T) {
	rdb := newTestRedisClient(t)
	prefix := uniquePrefix(t)
	key := prefix + "7"
	t.Cleanup(func() { _ = rdb.Del(context.Background(), key).Err() })

	l := New[int64](rdb, Options[int64]{
		Prefix:    prefix,
		FormatKey: func(id int64) string { return strconv.FormatInt(id, 10) },
	})
	ctx := context.Background()

	if _, ok := l.Allow(ctx, 7, 1, 1); !ok {
		t.Fatal("first request should be allowed")
	}
	if _, ok := l.Allow(ctx, 7, 1, 1); ok {
		t.Fatal("second request at rps=1 should be rejected")
	}

	// 提升租户速率后应立即重置满桶生效。
	if _, ok := l.Allow(ctx, 7, 100, 100); !ok {
		t.Fatal("request after rate increase should be allowed immediately")
	}

	// 写入脏值应自愈，不得卡死或降级。
	if err := rdb.Set(ctx, key, "corrupt-data", time.Minute).Err(); err != nil {
		t.Fatalf("seed corrupt value: %v", err)
	}
	if _, ok := l.Allow(ctx, 7, 10, 10); !ok {
		t.Fatal("corrupt key should self-heal and allow request")
	}
	val, err := rdb.Get(ctx, key).Result()
	if err != nil || !strings.HasPrefix(val, "10:10|") {
		t.Fatalf("healed key = (%q, %v), want prefix \"10:10|\"", val, err)
	}
}
