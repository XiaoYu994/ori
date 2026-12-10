package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"ori/internal/link"
	"ori/internal/platform/logx"
)

const (
	// DefaultOverviewCacheTTL 是组织级宏观看板短时缓存的默认过期时间。
	// 30 秒把大租户并发刷新与重复切换视图的数据库压力压到极低，同时保持宏观指标准实时。
	DefaultOverviewCacheTTL = 30 * time.Second

	overviewCacheKeyPrefix        = "ori:analytics:overview:v1:"
	defaultOverviewCacheOpTimeout = 500 * time.Millisecond
	defaultOverviewFetchTimeout   = 5 * time.Second
	overviewCacheWarnInterval     = 10 * time.Second

	overviewCacheLookupsMetricName = "ori_overview_cache_lookups_total"
	overviewCacheResultHit         = "hit"
	overviewCacheResultMiss        = "miss"
	overviewCacheResultFallback    = "fallback"
)

// OverviewCacheOptions 控制组织级宏观看板缓存的过期时间、单次回源超时与日志。零值使用默认值。
type OverviewCacheOptions struct {
	TTL          time.Duration
	FetchTimeout time.Duration
	Logger       *slog.Logger
}

/*
CachedOverviewReader 为 OverviewReader 提供按 (tenant_id, days, UTC 自然日) 键控的
短 TTL Redis 缓存与进程内 singleflight 回源合并：
  - rdb != nil：先读 Redis，命中直接返回；未命中或读失败（fail-open）经 singleflight 合并后回源数据库；
  - rdb == nil：跳过 Redis，仍保留进程内 singleflight 合并，避免同进程多人同时刷新压垮连接池；
  - 缓存键显式编入 UTC 自然日，确保跨零点后绝不返回前一日的窗口快照；
  - 返回的 *OrgOverview 在并发共享者之间只读复用，调用方不得就地修改切片或字段。
*/
type CachedOverviewReader struct {
	next         OverviewReader
	rdb          *redis.Client
	group        singleflight.Group
	ttl          time.Duration
	fetchTimeout time.Duration
	logger       *slog.Logger
	warnThrottle *logx.Throttler
	lookups      *prometheus.CounterVec
}

// NewCachedOverviewReader 构造组织级宏观看板缓存装饰器并在 registry 非空时注册查询结果指标。
func NewCachedOverviewReader(
	next OverviewReader,
	rdb *redis.Client,
	registry *prometheus.Registry,
	opts OverviewCacheOptions,
) *CachedOverviewReader {
	if next == nil {
		return nil
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultOverviewCacheTTL
	}
	fetchTimeout := opts.FetchTimeout
	if fetchTimeout <= 0 {
		fetchTimeout = defaultOverviewFetchTimeout
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	c := &CachedOverviewReader{
		next:         next,
		rdb:          rdb,
		ttl:          ttl,
		fetchTimeout: fetchTimeout,
		logger:       logger,
		warnThrottle: logx.NewThrottler(overviewCacheWarnInterval),
		lookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: overviewCacheLookupsMetricName,
			Help: "Total number of org overview cache lookups by result.",
		}, []string{"result"}),
	}
	c.lookups.WithLabelValues(overviewCacheResultHit)
	c.lookups.WithLabelValues(overviewCacheResultMiss)
	c.lookups.WithLabelValues(overviewCacheResultFallback)
	if registry != nil {
		registry.MustRegister(c.lookups)
	}
	return c
}

// OrgOverview 先查短 TTL Redis 缓存，未命中时经 singleflight 合并回源并在成功后尽力回填缓存。
func (c *CachedOverviewReader) OrgOverview(ctx context.Context, tenantID int64, opts OrgOverviewOptions) (*OrgOverview, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	days := opts.Days
	if days == 0 {
		days = DefaultOverviewDays
	}
	// 非法参数或无效租户直接透传给下游校验，不进入缓存键空间或污染指标。
	if tenantID <= 0 || ValidateOverviewDays(days) != nil {
		return c.next.OrgOverview(ctx, tenantID, opts)
	}

	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	key := overviewCacheKey(tenantID, days, now)

	redisFailed := false
	if c.rdb != nil {
		cached, hit, failed, err := c.readCache(ctx, key)
		if err != nil {
			return nil, err
		}
		if hit {
			logx.SetCacheResult(ctx, overviewCacheResultHit)
			return cached, nil
		}
		redisFailed = failed
		if failed {
			logx.SetCacheResult(ctx, overviewCacheResultFallback)
		} else {
			logx.SetCacheResult(ctx, overviewCacheResultMiss)
		}
	}

	/*
		使用 DoChan + 脱离单个调用方取消的 fetchCtx：
		1. 领头请求中途断开时不会把同批等待者的回源查询连带取消；
		2. 当前调用方取消时立即返回 ctx.Err()，不必死等回源结束。
	*/
	ch := c.group.DoChan(key, func() (any, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.fetchTimeout)
		defer cancel()

		ov, err := c.next.OrgOverview(fetchCtx, tenantID, OrgOverviewOptions{
			Days: days,
			Now:  now,
		})
		if err != nil {
			return nil, err
		}
		// Redis 刚读失败走降级通道时不再回写同一个不可达 Redis，避免叠加写入超时与告警刷屏。
		if c.rdb != nil && !redisFailed && ov != nil {
			c.writeCacheBestEffort(fetchCtx, key, ov)
		}
		return ov, nil
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		ov, _ := res.Val.(*OrgOverview)
		return ov, nil
	}
}

func overviewCacheKey(tenantID int64, days int, now time.Time) string {
	return fmt.Sprintf("%s%d:%d:%s", overviewCacheKeyPrefix, tenantID, days, link.DayKey(now))
}

func (c *CachedOverviewReader) readCache(ctx context.Context, key string) (*OrgOverview, bool, bool, error) {
	opCtx, cancel := context.WithTimeout(ctx, defaultOverviewCacheOpTimeout)
	defer cancel()

	raw, err := c.rdb.Get(opCtx, key).Bytes()
	switch {
	case err == nil:
		var ov OrgOverview
		if uerr := json.Unmarshal(raw, &ov); uerr != nil || ov.Days <= 0 {
			_ = c.rdb.Del(opCtx, key).Err()
			c.lookups.WithLabelValues(overviewCacheResultMiss).Inc()
			return nil, false, false, nil
		}
		c.lookups.WithLabelValues(overviewCacheResultHit).Inc()
		return &ov, true, false, nil
	case errors.Is(err, redis.Nil):
		c.lookups.WithLabelValues(overviewCacheResultMiss).Inc()
		return nil, false, false, nil
	default:
		// 调用方 ctx 已结束不属于 Redis 故障，不计 fallback 也不打告警。
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, false, ctxErr
		}
		c.lookups.WithLabelValues(overviewCacheResultFallback).Inc()
		c.warnCache(ctx, "read org overview cache", err)
		return nil, false, true, nil
	}
}

func (c *CachedOverviewReader) writeCacheBestEffort(ctx context.Context, key string, ov *OrgOverview) {
	data, err := json.Marshal(ov)
	if err != nil {
		return
	}
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultOverviewCacheOpTimeout)
	defer cancel()

	if err := c.rdb.Set(opCtx, key, data, c.ttl).Err(); err != nil {
		c.warnCache(ctx, "write org overview cache", err)
	}
}

func (c *CachedOverviewReader) warnCache(ctx context.Context, msg string, err error) {
	allowed, suppressed := c.warnThrottle.Allow()
	if !allowed {
		return
	}
	if suppressed > 0 {
		c.logger.WarnContext(ctx, msg, "err", err, "suppressed", suppressed)
		return
	}
	c.logger.WarnContext(ctx, msg, "err", err)
}
