package analytics

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/platform/redisdb"
)

type countingOverviewReader struct {
	calls atomic.Int32
	fn    func(ctx context.Context, tenantID int64, opts OrgOverviewOptions) (*OrgOverview, error)
}

func (r *countingOverviewReader) OrgOverview(ctx context.Context, tenantID int64, opts OrgOverviewOptions) (*OrgOverview, error) {
	r.calls.Add(1)
	if r.fn != nil {
		return r.fn(ctx, tenantID, opts)
	}
	return defaultStubOverview(opts), nil
}

func TestCachedOverviewReaderCanceledContextNoSideEffects(t *testing.T) {
	down := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	t.Cleanup(func() { _ = down.Close() })

	next := &countingOverviewReader{}
	reg := prometheus.NewRegistry()
	cached := NewCachedOverviewReader(next, down, reg, OverviewCacheOptions{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := cached.OrgOverview(ctx, 1, OrgOverviewOptions{Days: OverviewDays30}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := next.calls.Load(); got != 0 {
		t.Errorf("downstream calls = %d, want 0", got)
	}
	for _, res := range []string{overviewCacheResultHit, overviewCacheResultMiss, overviewCacheResultFallback} {
		if got := testutil.ToFloat64(cached.lookups.WithLabelValues(res)); got != 0 {
			t.Errorf("lookups{%s} = %v, want 0 on pre-canceled ctx", res, got)
		}
	}
}

func TestCachedOverviewReaderSingleflightCoalescesAndIsolatesCallerCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var startedOnce sync.Once
		started := make(chan struct{})
		release := make(chan struct{})
		next := &countingOverviewReader{
			fn: func(ctx context.Context, _ int64, opts OrgOverviewOptions) (*OrgOverview, error) {
				startedOnce.Do(func() { close(started) })
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return defaultStubOverview(opts), nil
			},
		}

		cached := NewCachedOverviewReader(next, nil, prometheus.NewRegistry(), OverviewCacheOptions{
			FetchTimeout: 2 * time.Second,
		})
		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

		// Caller 1 作为领头发起查询，随后在途取消，不应影响并发等待的 Caller 2~8。
		ctx1, cancel1 := context.WithCancel(context.Background())
		err1Ch := make(chan error, 1)
		go func() {
			_, err := cached.OrgOverview(ctx1, 1, OrgOverviewOptions{Days: OverviewDays30, Now: now})
			err1Ch <- err
		}()
		<-started

		const waiters = 7
		var wg sync.WaitGroup
		errs := make(chan error, waiters)
		for range waiters {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := cached.OrgOverview(context.Background(), 1, OrgOverviewOptions{Days: OverviewDays30, Now: now})
				if err != nil {
					errs <- err
					return
				}
				if got.Days != OverviewDays30 {
					errs <- fmt.Errorf("got.Days = %d, want %d", got.Days, OverviewDays30)
				}
			}()
		}

		// 等待全部 7 个并发调用确定阻塞在 singleflight DoChan 上后再取消领头并放行回源。
		synctest.Wait()

		cancel1()
		if err := <-err1Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader err = %v, want context.Canceled", err)
		}

		close(release)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("waiter failed: %v", err)
		}
		if got := next.calls.Load(); got != 1 {
			t.Fatalf("downstream calls = %d, want 1 (singleflight coalesced)", got)
		}
	})
}

func TestCachedOverviewReaderFailOpenWhenRedisDown(t *testing.T) {
	down := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	_ = down.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	next := &countingOverviewReader{}
	reg := prometheus.NewRegistry()
	cached := NewCachedOverviewReader(next, down, reg, OverviewCacheOptions{Logger: logger})

	for range 3 {
		got, err := cached.OrgOverview(context.Background(), 1, OrgOverviewOptions{Days: OverviewDays30})
		if err != nil {
			t.Fatalf("OrgOverview fail-open err = %v", err)
		}
		if got.Days != OverviewDays30 {
			t.Errorf("Days = %d, want %d", got.Days, OverviewDays30)
		}
	}
	if next.calls.Load() != 3 {
		t.Errorf("downstream calls = %d, want 3", next.calls.Load())
	}
	if fb := testutil.ToFloat64(cached.lookups.WithLabelValues(overviewCacheResultFallback)); fb != 3 {
		t.Errorf("lookups{fallback} = %v, want 3", fb)
	}
	if lines := strings.Count(strings.TrimSpace(logBuf.String()), "\n") + 1; logBuf.Len() == 0 || lines != 1 {
		t.Errorf("throttled warn lines = %d, want 1; log=%s", lines, logBuf.String())
	}
}

func TestCachedOverviewReaderInvalidParamsBypassCache(t *testing.T) {
	down := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	_ = down.Close()

	wantErr := errors.New("invalid days")
	next := &countingOverviewReader{
		fn: func(context.Context, int64, OrgOverviewOptions) (*OrgOverview, error) {
			return nil, wantErr
		},
	}
	reg := prometheus.NewRegistry()
	cached := NewCachedOverviewReader(next, down, reg, OverviewCacheOptions{})

	if _, err := cached.OrgOverview(context.Background(), 1, OrgOverviewOptions{Days: 14}); !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	// 非法参数不应触碰 Redis，也不应产生 fallback 指标。
	if fb := testutil.ToFloat64(cached.lookups.WithLabelValues(overviewCacheResultFallback)); fb != 0 {
		t.Errorf("lookups{fallback} = %v, want 0", fb)
	}
}

func TestCachedOverviewReaderRedisRoundTripKeyIsolationAndCorruptRecovery(t *testing.T) {
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}
	ctx := context.Background()
	rdb, err := redisdb.Open(ctx, redisURL)
	if err != nil {
		t.Fatalf("open redis: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })

	pct := 12.5
	clickedAt := time.Date(2026, 11, 30, 8, 30, 0, 0, time.UTC)
	day1 := time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 1, 0, 1, 0, 0, time.UTC)
	tenantID := int64(900000 + time.Now().UnixNano()%100000)

	t.Cleanup(func() {
		_ = rdb.Del(context.Background(),
			overviewCacheKey(tenantID, OverviewDays30, day1),
			overviewCacheKey(tenantID, OverviewDays30, day2),
			overviewCacheKey(tenantID, OverviewDays7, day1),
		).Err()
	})

	want := &OrgOverview{
		Days:         OverviewDays30,
		From:         time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		To:           time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
		PreviousFrom: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC),
		PreviousTo:   time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC),
		Summary: OrgOverviewSummary{
			Clicks:          1200,
			BotClicks:       100,
			ClicksChangePct: &pct,
			UniqueVisitors:  500,
			TotalLinks:      50,
			LinkUsage:       12,
			LinkQuota:       1000,
		},
		Daily: []OrgOverviewDay{{
			Day:       time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
			Clicks:    40,
			BotClicks: 3,
			Visitors:  25,
			MA7Clicks: 35.5,
		}},
		Dimensions: OrgOverviewDimensions{
			DevicesTotal: 1100,
			Devices:      []OrgOverviewDimensionItem{{Value: click.DeviceMobile, Clicks: 800, PreviousClicks: 600}},
		},
		TopLinks: []OrgOverviewTopLink{{
			Rank:          1,
			ID:            101,
			Code:          "HotCode1",
			URL:           "https://example.com/hot",
			Status:        link.StatusActive,
			Clicks:        500,
			LastClickedAt: &clickedAt,
			Tags:          []link.TagSummary{{ID: 1, Name: "Promo", Color: link.TagColorYellow}},
		}},
		Tags:     []OrgOverviewTagStats{{Rank: 1, ID: 1, Name: "Promo", Color: link.TagColorYellow, LinkCount: 10, Clicks: 500}},
		Untagged: OrgOverviewUntaggedStats{LinkCount: 40, Clicks: 700},
	}

	next := &countingOverviewReader{
		fn: func(_ context.Context, _ int64, opts OrgOverviewOptions) (*OrgOverview, error) {
			cp := *want
			cp.Days = opts.Days
			return &cp, nil
		},
	}
	reg := prometheus.NewRegistry()
	cached := NewCachedOverviewReader(next, rdb, reg, OverviewCacheOptions{TTL: 30 * time.Second})

	// 1. 首次未命中 -> 回源并写入 Redis；第二次完整命中且字段无损反序列化。
	got1, err := cached.OrgOverview(ctx, tenantID, OrgOverviewOptions{Days: OverviewDays30, Now: day1})
	if err != nil {
		t.Fatalf("first call err = %v", err)
	}
	got2, err := cached.OrgOverview(ctx, tenantID, OrgOverviewOptions{Days: OverviewDays30, Now: day1})
	if err != nil {
		t.Fatalf("second call err = %v", err)
	}
	if next.calls.Load() != 1 {
		t.Fatalf("downstream calls after cache hit = %d, want 1", next.calls.Load())
	}
	if !reflect.DeepEqual(got2, got1) {
		t.Fatalf("cached round-trip mismatch:\ngot  = %+v\nwant = %+v", got2, got1)
	}

	// 2. 跨 UTC 零点后 cache key 切换，绝不返回前一天快照。
	if _, err := cached.OrgOverview(ctx, tenantID, OrgOverviewOptions{Days: OverviewDays30, Now: day2}); err != nil {
		t.Fatalf("next day call err = %v", err)
	}
	if next.calls.Load() != 2 {
		t.Fatalf("downstream calls after UTC midnight rollover = %d, want 2", next.calls.Load())
	}

	// 3. 缓存被写入损坏 JSON 时应自动清理并回源恢复，不返回错误。
	badKey := overviewCacheKey(tenantID, OverviewDays7, day1)
	if err := rdb.Set(ctx, badKey, "{corrupt", time.Minute).Err(); err != nil {
		t.Fatalf("seed corrupt key: %v", err)
	}
	got3, err := cached.OrgOverview(ctx, tenantID, OrgOverviewOptions{Days: OverviewDays7, Now: day1})
	if err != nil || got3.Days != OverviewDays7 {
		t.Fatalf("corrupt recovery got=(%+v, %v), want Days=7", got3, err)
	}
	if next.calls.Load() != 3 {
		t.Fatalf("downstream calls after corrupt recovery = %d, want 3", next.calls.Load())
	}
}
