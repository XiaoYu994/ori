package linkcache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maypok86/otter/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"ori/internal/link"
	"ori/internal/platform/logx"
)

const (
	// invalidationChannel 是跨副本 L1 失效广播通道，载荷为单个失效令牌、空格分隔列表或 "*"（全量清空）。
	invalidationChannel = "ori:link:inv"
	domainInvPrefix     = "domain:"

	// DefaultLocalCacheMaxEntries 是单副本 L1 进程内缓存默认最大条目数（32768 条约占 8~12 MiB，安全落在 210 MiB GOMEMLIMIT 内）。
	DefaultLocalCacheMaxEntries = 32768
	// DefaultLocalCachePositiveTTL 是 L1 正缓存安全上限 TTL（远短于 L2 的 5m，兜底极端网络异常）。
	DefaultLocalCachePositiveTTL = 30 * time.Second
	// DefaultLocalCacheNegativeTTL 是 L1 负缓存安全上限 TTL（收窄不存在短码的本地驻留时间）。
	DefaultLocalCacheNegativeTTL = 10 * time.Second

	defaultDomainL1MaxEntries = 4096
	domainL1PositiveTTL       = 60 * time.Second
	domainL1NegativeTTL       = 15 * time.Second

	invSeqShards = 64

	resultL1Hit = "l1_hit"

	l1InvalidationsMetricName = "ori_cache_l1_invalidations_total"
	l1ActiveMetricName        = "ori_cache_l1_active"

	invReasonPubSub         = "pubsub"
	invReasonReconnectClear = "reconnect_clear"
	invReasonExpiredHit     = "expired_hit"
	invReasonLocalWrite     = "local_write"

	l1SubscribeTimeout      = time.Second
	l1IdlePingInterval      = 15 * time.Second
	l1PongTimeout           = 3 * time.Second
	l1ReconnectInitialDelay = 100 * time.Millisecond
	l1ReconnectMaxDelay     = 2 * time.Second
)

/*
LocalCacheOptions 控制进程内 L1 近端缓存与 Redis Pub/Sub 毫秒级失效同步。
Enabled 为 false（零值）时完全关闭，不创建缓存表也不启动后台订阅协程。
*/
type LocalCacheOptions struct {
	Enabled     bool
	MaxEntries  int
	PositiveTTL time.Duration
	NegativeTTL time.Duration
}

func (o LocalCacheOptions) withDefaults() LocalCacheOptions {
	if o.MaxEntries <= 0 {
		o.MaxEntries = DefaultLocalCacheMaxEntries
	}
	if o.PositiveTTL <= 0 {
		o.PositiveTTL = DefaultLocalCachePositiveTTL
	}
	if o.NegativeTTL <= 0 {
		o.NegativeTTL = DefaultLocalCacheNegativeTTL
	}
	return o
}

type l1Entry struct {
	link *link.Link // nil 表示负缓存
	ttl  time.Duration
}

type domainL1Entry struct {
	verified bool
	ttl      time.Duration
}

/*
localCache 封装基于 otter/v2（W-TinyLFU/S3-FIFO）的进程内有界 L1 缓存与单连接 Redis Pub/Sub 失效订阅：
  - 只有 Pub/Sub 订阅处于健康确认态（active=true）时才开放读写，断连或重连瞬间自动旁路并全量清空，杜绝陈旧脏读；
  - 通过 64 分片无锁 invSeq 序列号配合写后双检（Double-Check），阻止在途旧 L2 快照在收到失效通知后反手写回 L1；
  - 99.9% 的 L1 命中热路径仅做内存读，不碰 invSeq 与网络栈。
*/
type localCache struct {
	cache       *otter.Cache[string, l1Entry]
	domainCache *otter.Cache[string, domainL1Entry]
	rdb         *redis.Client
	logger      *slog.Logger
	warn        *logx.Throttler
	positiveTTL time.Duration
	negativeTTL time.Duration

	active atomic.Bool
	invSeq [invSeqShards]atomic.Uint64

	invalidations *prometheus.CounterVec
	activeGauge   prometheus.Gauge

	stopCtx    context.Context
	stopCancel context.CancelFunc
	done       chan struct{}
	closeOnce  sync.Once

	subMu  sync.Mutex
	closed bool
	ps     *redis.PubSub
}

func newLocalCache(rdb *redis.Client, logger *slog.Logger, registry *prometheus.Registry, opts LocalCacheOptions) *localCache {
	opts = opts.withDefaults()
	cache := otter.Must(&otter.Options[string, l1Entry]{
		MaximumSize: opts.MaxEntries,
		ExpiryCalculator: otter.ExpiryWritingFunc[string, l1Entry](func(e otter.Entry[string, l1Entry]) time.Duration {
			return e.Value.ttl
		}),
	})
	domainCache := otter.Must(&otter.Options[string, domainL1Entry]{
		MaximumSize: defaultDomainL1MaxEntries,
		ExpiryCalculator: otter.ExpiryWritingFunc[string, domainL1Entry](func(e otter.Entry[string, domainL1Entry]) time.Duration {
			return e.Value.ttl
		}),
	})

	invalidations := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: l1InvalidationsMetricName,
		Help: "Total number of L1 local cache invalidations by reason.",
	}, []string{"reason"})
	activeGauge := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: l1ActiveMetricName,
		Help: "Whether the L1 local cache Pub/Sub invalidation stream is healthy and active (1 = active, 0 = bypassed).",
	})
	activeGauge.Set(0)
	if registry != nil {
		registry.MustRegister(invalidations, activeGauge)
	}

	stopCtx, stopCancel := context.WithCancel(context.Background())
	l := &localCache{
		cache:         cache,
		domainCache:   domainCache,
		rdb:           rdb,
		logger:        logger,
		warn:          logx.NewThrottler(cacheWarnInterval),
		positiveTTL:   opts.PositiveTTL,
		negativeTTL:   opts.NegativeTTL,
		invalidations: invalidations,
		activeGauge:   activeGauge,
		stopCtx:       stopCtx,
		stopCancel:    stopCancel,
		done:          make(chan struct{}),
	}

	// 启动期同步尝试建立首条订阅并等待 SUBSCRIBE 确认，使进程就绪前 L1 即进入健康可服务状态；
	// 若 Redis 瞬时抖动则保持 active=false（平滑回退 L2）并在后台退避重连。
	ps, err := l.dialAndSubscribe()
	if err == nil && ps != nil {
		l.activate(ps)
	} else if err != nil && l.stopCtx.Err() == nil {
		l.warnPubSub("l1 cache initial pubsub subscribe failed; bypassing l1 until reconnected", err)
	}
	go l.runLoop(ps)
	return l
}

func (l *localCache) get(key string) (*link.Link, bool) {
	if !l.active.Load() {
		return nil, false
	}
	entry, ok := l.cache.GetIfPresent(key)
	if !ok {
		return nil, false
	}
	return entry.link, true
}

func (l *localCache) getDomain(host string) (bool, bool) {
	if !l.active.Load() {
		return false, false
	}
	entry, ok := l.domainCache.GetIfPresent(host)
	if !ok {
		return false, false
	}
	return entry.verified, true
}

func (l *localCache) snapshotSeq(key string) uint64 {
	return l.invSeq[invShard(key)].Load()
}

func (l *localCache) entryTTL(val *link.Link) time.Duration {
	if val == nil {
		return jitteredTTL(l.negativeTTL)
	}
	ttl := l.positiveTTL
	if val.ExpiresAt != nil {
		remaining := time.Until(*val.ExpiresAt)
		if remaining <= 0 {
			return 0
		}
		if remaining < ttl {
			ttl = remaining
		}
	}
	return jitteredTTL(ttl)
}

/*
putIfCurrent 在未发生并发失效且 Pub/Sub 健康时回填 L1。
采用写前检查 + 写后双检：由于失效侧先递增 invSeq 再调用 Invalidate，
回填侧先 Set 再二次读取 invSeq，由原子 Store-Load 顺序保证在途旧快照绝不会滞留 L1。
*/
func (l *localCache) putIfCurrent(key string, val *link.Link, beforeSeq uint64) {
	if !l.active.Load() {
		return
	}
	shard := invShard(key)
	if l.invSeq[shard].Load() != beforeSeq {
		return
	}
	ttl := l.entryTTL(val)
	if ttl <= 0 {
		return
	}
	l.cache.Set(key, l1Entry{link: val, ttl: ttl})
	if !l.active.Load() || l.invSeq[shard].Load() != beforeSeq {
		l.cache.Invalidate(key)
	}
}

func (l *localCache) putDomainIfCurrent(host string, verified bool, beforeSeq uint64) {
	if !l.active.Load() || host == "" {
		return
	}
	shard := invShard(host)
	if l.invSeq[shard].Load() != beforeSeq {
		return
	}
	ttl := domainL1NegativeTTL
	if verified {
		ttl = domainL1PositiveTTL
	}
	ttl = jitteredTTL(ttl)
	l.domainCache.Set(host, domainL1Entry{verified: verified, ttl: ttl})
	if !l.active.Load() || l.invSeq[shard].Load() != beforeSeq {
		l.domainCache.Invalidate(host)
	}
}

func (l *localCache) invalidateKey(key, reason string) {
	if key == "" {
		return
	}
	l.invSeq[invShard(key)].Add(1)
	l.cache.Invalidate(key)
	l.invalidations.WithLabelValues(reason).Inc()
}

// invalidateDomain 仅递增目标域名分片序号并驱逐 domainCache 中的该 host 条目；
// 域名下短链已通过逐键失效与跳转入口的 IsVerifiedDomain 门禁兜底，不再清空全量 32k 跨租户 L1 短链缓存。
func (l *localCache) invalidateDomain(host, reason string) {
	if host == "" {
		return
	}
	l.invSeq[invShard(host)].Add(1)
	l.domainCache.Invalidate(host)
	l.invalidations.WithLabelValues(reason).Inc()
}

func (l *localCache) invalidateToken(tok, reason string) {
	if tok == "" {
		return
	}
	if host, ok := strings.CutPrefix(tok, domainInvPrefix); ok {
		l.invalidateDomain(host, reason)
		return
	}
	l.invalidateKey(tok, reason)
}

func (l *localCache) invalidateAll(reason string) {
	l.bumpAllSeqs()
	l.cache.InvalidateAll()
	l.domainCache.InvalidateAll()
	l.invalidations.WithLabelValues(reason).Inc()
}

func (l *localCache) bumpAllSeqs() {
	for i := range l.invSeq {
		l.invSeq[i].Add(1)
	}
}

func (l *localCache) activate(ps *redis.PubSub) {
	l.subMu.Lock()
	if l.closed {
		l.subMu.Unlock()
		_ = ps.Close()
		return
	}
	l.ps = ps
	l.subMu.Unlock()

	l.bumpAllSeqs()
	l.cache.InvalidateAll()
	l.domainCache.InvalidateAll()
	l.active.Store(true)
	l.activeGauge.Set(1)
}

func (l *localCache) deactivateAndClear(ps *redis.PubSub) {
	wasActive := l.active.Swap(false)
	l.bumpAllSeqs()
	l.cache.InvalidateAll()
	l.domainCache.InvalidateAll()
	l.activeGauge.Set(0)
	if wasActive {
		l.invalidations.WithLabelValues(invReasonReconnectClear).Inc()
	}

	l.subMu.Lock()
	if ps != nil && l.ps == ps {
		l.ps = nil
	}
	l.subMu.Unlock()
	if ps != nil {
		_ = ps.Close()
	}
}

func (l *localCache) dialAndSubscribe() (*redis.PubSub, error) {
	if l.rdb == nil {
		return nil, errors.New("redis client is nil")
	}
	dialCtx, cancel := context.WithTimeout(l.stopCtx, l1SubscribeTimeout)
	defer cancel()

	ps := l.rdb.Subscribe(dialCtx, invalidationChannel)
	msg, err := ps.ReceiveTimeout(dialCtx, l1SubscribeTimeout)
	if err != nil {
		_ = ps.Close()
		return nil, fmt.Errorf("subscribe %s: %w", invalidationChannel, err)
	}
	if _, ok := msg.(*redis.Subscription); !ok {
		_ = ps.Close()
		return nil, fmt.Errorf("subscribe %s: unexpected reply %T", invalidationChannel, msg)
	}
	return ps, nil
}

func (l *localCache) runLoop(initialPS *redis.PubSub) {
	defer close(l.done)

	ps := initialPS
	backoff := time.Duration(0)
	awaitingPong := false

	waitBackoff := func(msg string, err error) bool {
		if l.stopCtx.Err() != nil {
			return false
		}
		l.warnPubSub(msg, err)
		if backoff <= 0 {
			backoff = l1ReconnectInitialDelay
		} else {
			backoff = min(backoff*2, l1ReconnectMaxDelay)
		}
		timer := time.NewTimer(backoff)
		defer timer.Stop()
		select {
		case <-l.stopCtx.Done():
			return false
		case <-timer.C:
			return true
		}
	}

	for {
		if l.stopCtx.Err() != nil {
			l.deactivateAndClear(ps)
			return
		}
		if ps == nil {
			nextPS, err := l.dialAndSubscribe()
			if err != nil {
				awaitingPong = false
				if !waitBackoff("l1 cache pubsub reconnect failed", err) {
					return
				}
				continue
			}
			ps = nextPS
			l.activate(ps)
			backoff = 0
			awaitingPong = false
		}

		waitTimeout := l1IdlePingInterval
		if awaitingPong {
			waitTimeout = l1PongTimeout
		}
		// 用 ReceiveTimeout 代替 context.WithTimeout：保留连接可读状态，便于空闲时主动发 PING/PONG 探测半开连接。
		msg, err := ps.ReceiveTimeout(l.stopCtx, waitTimeout)
		if err != nil {
			if l.stopCtx.Err() != nil {
				l.deactivateAndClear(ps)
				return
			}
			if isNetTimeout(err) {
				if awaitingPong {
					awaitingPong = false
					pongErr := fmt.Errorf("l1 pubsub pong timeout after %s", l1PongTimeout)
					l.deactivateAndClear(ps)
					ps = nil
					if !waitBackoff("l1 cache pubsub pong timeout; cleared l1", pongErr) {
						return
					}
					continue
				}
				pingCtx, pingCancel := context.WithTimeout(l.stopCtx, l1PongTimeout)
				pingErr := ps.Ping(pingCtx)
				pingCancel()
				if pingErr != nil {
					l.deactivateAndClear(ps)
					ps = nil
					if !waitBackoff("l1 cache pubsub ping failed; cleared l1", pingErr) {
						return
					}
					continue
				}
				awaitingPong = true
				continue
			}
			awaitingPong = false
			l.deactivateAndClear(ps)
			ps = nil
			if !waitBackoff("l1 cache pubsub receive failed; cleared l1", err) {
				return
			}
			continue
		}

		backoff = 0
		awaitingPong = false
		if m, ok := msg.(*redis.Message); ok {
			l.handleInvalidationPayload(m.Payload)
		}
	}
}

func (l *localCache) handleInvalidationPayload(payload string) {
	if payload == "" {
		return
	}
	if payload == "*" {
		l.invalidateAll(invReasonPubSub)
		return
	}
	if strings.IndexByte(payload, ' ') < 0 {
		l.invalidateToken(payload, invReasonPubSub)
		return
	}
	for tok := range strings.FieldsSeq(payload) {
		l.invalidateToken(tok, invReasonPubSub)
	}
}

func (l *localCache) Close() {
	l.closeOnce.Do(func() {
		l.active.Store(false)
		l.activeGauge.Set(0)
		l.stopCancel()

		l.subMu.Lock()
		l.closed = true
		ps := l.ps
		l.ps = nil
		l.subMu.Unlock()
		if ps != nil {
			_ = ps.Close()
		}

		<-l.done
		l.cache.InvalidateAll()
		l.domainCache.InvalidateAll()
		l.cache.StopAllGoroutines()
		l.domainCache.StopAllGoroutines()
	})
}

func (l *localCache) warnPubSub(msg string, err error) {
	if l.logger == nil {
		return
	}
	allowed, suppressed := l.warn.Allow()
	if !allowed {
		return
	}
	if suppressed > 0 {
		l.logger.Warn(msg, "channel", invalidationChannel, "err", err, "suppressed", suppressed)
		return
	}
	l.logger.Warn(msg, "channel", invalidationChannel, "err", err)
}

func isNetTimeout(err error) bool {
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

// invShard 用内联 FNV-1a 将失效键映射到 64 个无锁失效序列分片，零分配。
func invShard(key string) uint64 {
	var h uint64 = 14695981039346656037
	for i := range len(key) {
		h ^= uint64(key[i])
		h *= 1099511628211
	}
	return h & (invSeqShards - 1)
}
