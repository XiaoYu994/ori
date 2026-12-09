/*
Package linkcache 提供短链公开跳转与管理写穿的 Redis 读缓存装饰器。

读缓存包在 linkmetrics 外面，命中不再进入存储耗时。
*/
package linkcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"golang.org/x/sync/singleflight"

	"ori/internal/link"
	"ori/internal/platform/logx"
)

const (
	cacheTracerName = "ori/cache"

	// keyPrefix 与 domainVerifiedKeyPrefix 隔离 L2 多域名跳转缓存与校验域名状态缓存的键空间。
	keyPrefix               = "ori:v2:link:"
	domainVerifiedKeyPrefix = "ori:v2:domain:verified:"
	/*
		positiveTTL 是正缓存上限（5 分钟）。
		相比早期的 1 小时，短 TTL 把管理写瞬间 Redis 闪断或微秒级并发写交错的最坏陈旧窗口
		自然收窄到 <= 5 分钟，从而免去写后同步回查 DB 与 Outbox 异步对账两层复杂状态机；
		热链每 5 分钟仅多 1 次经 singleflight 合并的回源，对数据库几乎无感。
	*/
	positiveTTL = 5 * time.Minute
	// negativeTTL 更短：不存在的短码不该久占内存，又要挡住随机短码打数据库。
	negativeTTL       = time.Minute
	domainPositiveTTL = 60 * time.Second
	domainNegativeTTL = 15 * time.Second

	/*
		fallbackConcurrency 是 Redis 读失败时同时回源的最大请求数。
		比默认连接池上限 10 小，给创建等其他查询留余量；超出就快速失败，不排队。
	*/
	fallbackConcurrency = 8

	/*
		DefaultMissConcurrency 是普通未命中回源的默认并发上限。
		多 key 压测确认 8 能让连接池留出余量、不产生等待。
	*/
	DefaultMissConcurrency = 8

	/*
		DefaultFetchTimeout 是单次回源超时的默认值。
		数据库正常 p99 在 20ms 量级，1s 足够挡掉排队；
		它独立于 REQUEST_TIMEOUT。
	*/
	DefaultFetchTimeout = time.Second

	/*
		committedWriteTimeout 是管理写提交之后更新缓存的上限。
		这段不跟请求取消走：客户端断开或请求超时的时候，数据库已经提交。
		若这时跳过 SET，删除的链接会继续跳转，直到正缓存 TTL（最长 5 分钟）。
	*/
	committedWriteTimeout = time.Second
	cacheWarnInterval     = 10 * time.Second

	getsMetricName     = "ori_cache_gets_total"
	writesMetricName   = "ori_cache_writes_total"
	durationMetricName = "ori_cache_operation_duration_seconds"
	shedMetricName     = "ori_cache_shed_total"

	operationGet = "get"
	operationSet = "set"

	resultHit      = "hit"
	resultMiss     = "miss"
	resultFallback = "fallback"
	// resultSkipped 不计数，也不记耗时。调用方 ctx 已结束，不是 Redis 故障。
	resultSkipped = ""

	writeSuccess = "success"
	/*
		writeSkipped 表示回源的 SET NX 没写进去：key 已经有一个更新的值
		（并发的创建或管理写）。管理写的无条件 SET 不会产生这个结果。
	*/
	writeSkipped = "skipped"
	writeError   = "error"
)

/*
writeMode 区分回源和管理写。

回源用 writeNX：请求读到的是数据库的旧快照，只有 key 不存在时才写，
避免修改或删除提交之后，在途请求把旧值盖回来。

管理写（创建、修改、删除）用 writeOverwrite：数据库已经提交，
无条件覆盖缓存；删除写负缓存，修改后的链接已过期也写负缓存。
*/
type writeMode int

const (
	writeNX writeMode = iota
	writeOverwrite
)

/*
和 HTTP、存储指标用同一组桶：Redis 命中通常在 1ms 内，默认的 5ms 起步太粗。
从 0.1ms 开始按 2 倍增长，覆盖到约 13s。
*/
var durationBuckets = prometheus.ExponentialBuckets(0.0001, 2, 18)

/*
ErrNotUpdated 表示数据库已经提交，但缓存没有落到正确的值上。
Ban、Unban 返回这个哨兵时，*link.Link 是数据库里的结果；
调用方用 errors.Is 区分「库都没写成」（直接返回下游错误）和
「库写了、缓存没更新」（可以重跑同一条命令补写缓存）。
*/
var ErrNotUpdated = errors.New("cache not updated after successful write")

// LinkReader 是公开跳转进程所需的只读存储能力，与管理/下架写路径解耦。
type LinkReader interface {
	GetByHostCode(ctx context.Context, host, code string) (*link.Link, error)
	IsVerifiedDomain(ctx context.Context, host string) (bool, error)
}

/*
LinkStore 是装饰器需要的完整能力，按基础、管理和平台下架分组。
接口放在使用方，cache 就不依赖 redirector、console 和 postgres。
Create、Update、Delete、Ban、Unban 除了写库还要维护缓存，其余方法直接透传。
*/
type LinkStore interface {
	LinkBasics
	LinkAdmin
	LinkTakedown
}

// LinkBasics 是创建和跳转查询。
type LinkBasics interface {
	LinkReader
	Create(ctx context.Context, l *link.Link) error
}

// LinkAdmin 是管理接口的列表、详情、修改、软删、恢复与彻底删除。
type LinkAdmin interface {
	List(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error)
	GetForTenant(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error)
	Update(ctx context.Context, tenantID int64, code string, domainID *int64, u link.Update) (*link.AdminLink, error)
	Delete(ctx context.Context, tenantID int64, code string, domainID *int64) (string, error)
	Restore(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error)
	PermanentDelete(ctx context.Context, tenantID int64, code string, domainID *int64) (string, error)
	BulkAction(ctx context.Context, tenantID int64, req link.BulkActionRequest) (*link.BulkActionResult, error)
}

// LinkTakedown 是平台封禁和解封，按域名作用域与短码操作（或按 linkID 条件封禁）。
type LinkTakedown interface {
	Ban(ctx context.Context, host, code string, reason link.BanReason, source link.BanSource) (*link.Link, error)
	BanIfURL(ctx context.Context, linkID int64, expectedURL string, reason link.BanReason, source link.BanSource) (*link.Link, error)
	Unban(ctx context.Context, host, code string) (*link.Link, error)
}

// cacheTargetDeleter 允许底层存储在删除短链时精确告知是否允许写跳转缓存，
// 防止已软删自定义域名下的短链在 domainID==nil 时误回退覆写默认域 "_" 缓存键。
type cacheTargetDeleter interface {
	DeleteWithCacheTarget(ctx context.Context, tenantID int64, code string, domainID *int64) (link.CacheTarget, bool, error)
	PermanentDeleteWithCacheTarget(ctx context.Context, tenantID int64, code string, domainID *int64) (link.CacheTarget, bool, error)
}

func hasCacheTarget(l *link.Link) bool {
	if l == nil {
		return false
	}
	return l.DomainID == nil || l.DomainHost != ""
}

func linkRedisKey(host, code string) string {
	if host == "" {
		return keyPrefix + "_:" + code
	}
	return keyPrefix + host + ":" + code
}

func linkL1Key(host, code string) string {
	if host == "" {
		return code
	}
	return host + "/" + code
}

func domainVerifiedRedisKey(host string) string {
	return domainVerifiedKeyPrefix + host
}

/*
Options 控制回源保护和日志。零值换成默认值，测试可以只改关心的一项。
MissConcurrency 是普通未命中的回源许可数；FetchTimeout 是单次回源的超时。
Logger 只用来记录写缓存失败；为 nil 时丢弃日志，生产由 main 注入。
*/
type Options struct {
	MissConcurrency int
	FetchTimeout    time.Duration
	Logger          *slog.Logger
	LocalCache      LocalCacheOptions
}

func (o Options) withDefaults() Options {
	if o.MissConcurrency <= 0 {
		o.MissConcurrency = DefaultMissConcurrency
	}
	if o.FetchTimeout <= 0 {
		o.FetchTimeout = DefaultFetchTimeout
	}
	return o
}

/*
Reader 是公开跳转路径的只读 Redis 缓存装饰器。
Store 嵌入 *Reader 复用读取、回源保护与缓存写入逻辑，避免双份实现。
必须用指针：singleflight.Group、missSlots 和 fallbackSlots 都是共享状态。
*/
type Reader struct {
	next     LinkReader
	rdb      *redis.Client
	group    singleflight.Group // 零值就能用
	gets     *prometheus.CounterVec
	writes   *prometheus.CounterVec
	duration *prometheus.HistogramVec
	shed     *prometheus.CounterVec

	// hitMetricsOnce 在首次缓存命中时懒绑定热路径 Counter/Observer，
	// 既避免启动前提前创建零值时间序列，又消除每次命中 WithLabelValues 的切片分配与哈希查找。
	hitMetricsOnce sync.Once
	getsHit        prometheus.Counter
	durGetHit      prometheus.Observer

	l1MetricsOnce sync.Once
	getsL1Hit     prometheus.Counter
	durGetL1Hit   prometheus.Observer
	l1            *localCache

	/*
		missSlots 是普通未命中的回源许可。和 fallbackSlots 分开：
		长尾短码和 Redis 故障是两种压力，不能互相占满配额。
	*/
	missSlots chan struct{}
	// fallbackSlots 是 Redis 读失败时的回源许可。满了直接拒绝，排队只会一起超时。
	fallbackSlots chan struct{}

	// fetchTimeout 是单次回源的上限，独立于请求时限。
	fetchTimeout time.Duration
	logger       *slog.Logger
	warnThrottle *logx.Throttler
}

// NewReader 构造只读缓存装饰器并把指标注册到 registry。
func NewReader(next LinkReader, rdb *redis.Client, registry *prometheus.Registry, opts Options) *Reader {
	opts = opts.withDefaults()
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := &Reader{
		next:         next,
		rdb:          rdb,
		logger:       logger,
		warnThrottle: logx.NewThrottler(cacheWarnInterval),
		gets: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: getsMetricName,
			Help: "Total number of cache lookups by result.",
		}, []string{"result"}),
		writes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: writesMetricName,
			Help: "Total number of cache writes by result; skipped means an origin SET NX found a newer value.",
		}, []string{"result"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    durationMetricName,
			Help:    "Cache operation duration in seconds by operation and result.",
			Buckets: durationBuckets,
		}, []string{"operation", "result"}),
		shed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: shedMetricName,
			Help: "Total number of cache fetches rejected by the concurrency limit, by path.",
		}, []string{"path"}),
		missSlots:     make(chan struct{}, opts.MissConcurrency),
		fallbackSlots: make(chan struct{}, fallbackConcurrency),
		fetchTimeout:  opts.FetchTimeout,
	}
	registry.MustRegister(r.gets, r.writes, r.duration, r.shed)
	if opts.LocalCache.Enabled && rdb != nil {
		r.l1 = newLocalCache(rdb, logger, registry, opts.LocalCache)
	}
	return r
}

// Close 优雅停止可选 L1 本地缓存及其 Redis Pub/Sub 失效订阅协程，幂等安全。
func (r *Reader) Close() {
	if r == nil || r.l1 == nil {
		return
	}
	r.l1.Close()
}

/*
Store 是带 Redis 读缓存的完整 LinkStore。

Create 成功后写穿，盖掉负缓存，否则新短码会在 TTL 内继续 404。
必须用指针：嵌入的 *Reader 持有 singleflight.Group 与回源信号量。
*/
type Store struct {
	*Reader
	next LinkStore
}

// New 把指标注册到 registry。测试每次传新的，避免重复注册 panic。
func New(next LinkStore, rdb *redis.Client, registry *prometheus.Registry, opts Options) *Store {
	return &Store{
		Reader: NewReader(next, rdb, registry, opts),
		next:   next,
	}
}

/*
Create 成功后同步覆盖写缓存：可跳转写正缓存（盖掉负缓存），否则写负缓存。
写失败不影响创建结果，最坏陈旧窗口由 positiveTTL（5 分钟）兜底。
*/
func (s *Store) Create(ctx context.Context, l *link.Link) error {
	if err := s.next.Create(ctx, l); err != nil {
		return err
	}
	if !hasCacheTarget(l) {
		return nil
	}
	val := l
	if !l.Servable(time.Now()) {
		val = nil
	}
	s.writeCommitted(ctx, linkRedisKey(l.DomainHost, l.Code), linkL1Key(l.DomainHost, l.Code), val)
	return nil
}

/*
GetByHostCode 未命中或 Redis 故障时回源。负缓存的 value 是 JSON null。

普通未命中和 Redis 读失败（fallback）各有回源并发上限，超过上限快速返回
临时过载错误，由 HTTP 层映射成 503。回源用独立 ctx 和独立超时：
领头请求取消不再连累等待者，排队上限也不再是 REQUEST_TIMEOUT。
每个请求按自己的读取结果计数，包括等在 singleflight 里的；计数和耗时都在 readCache 里记。
被限流的请求按请求计一次 shed，等待者也会收到同一个错误。
*/
type singleflightResult struct {
	link       *link.Link
	originSpan trace.SpanContext
	originSeq  uint64
}

type domainSingleflightResult struct {
	verified  bool
	originSeq uint64
}

func tracingActive() bool {
	_, isNoop := otel.GetTracerProvider().(noop.TracerProvider)
	return !isNoop
}

func (r *Reader) GetByHostCode(ctx context.Context, host, code string) (*link.Link, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var span trace.Span
	traceOn := tracingActive()
	if traceOn {
		ctx, span = otel.Tracer(cacheTracerName).Start(ctx, "cache.get")
		defer span.End()
	}

	// Redis 键等 L1 未命中再拼：默认域 L1 键即 code 本身，热命中因此零分配。
	l1Key := linkL1Key(host, code)

	if r.l1 != nil {
		start := time.Now()
		if cached, ok := r.l1.get(l1Key); ok {
			if cached == nil || !cached.Servable(start) {
				if cached != nil {
					r.l1.invalidateKey(l1Key, invReasonExpiredHit)
					_ = r.rdb.Del(ctx, linkRedisKey(host, code)).Err()
				}
				r.finishL1Hit(start)
				logx.SetCacheResult(ctx, "l1_neg_hit")
				if span != nil && span.IsRecording() {
					span.SetAttributes(attribute.String("cache.result", "l1_neg_hit"))
				}
				return nil, link.ErrNotFound
			}
			r.finishL1Hit(start)
			logx.SetCacheResult(ctx, resultL1Hit)
			if span != nil && span.IsRecording() {
				span.SetAttributes(attribute.String("cache.result", resultL1Hit))
			}
			return cached, nil
		}
	}

	var l1Seq uint64
	if r.l1 != nil {
		l1Seq = r.l1.snapshotSeq(l1Key)
	}

	redisKey := linkRedisKey(host, code)
	cached, result := r.readCache(ctx, redisKey, host, code, traceOn)
	if result == resultHit {
		/*
			TTL 到点后 GET 读不到这个 key。这里再按 Servable 判断一次：
			时钟前跳，或 key 的 TTL 比链接寿命更长时，仍然不跳过期链接；
			带着停用或封禁信息的正缓存也按找不到处理，防写缓存的地方漏判。
		*/
		if cached == nil || !cached.Servable(time.Now()) {
			logx.SetCacheResult(ctx, "neg_hit")
			if span != nil && span.IsRecording() {
				span.SetAttributes(attribute.String("cache.result", "neg_hit"))
			}
			if cached != nil {
				_ = r.rdb.Del(ctx, redisKey).Err()
			} else if r.l1 != nil {
				r.l1.putIfCurrent(l1Key, nil, l1Seq)
			}
			return nil, link.ErrNotFound
		}
		if r.l1 != nil {
			r.l1.putIfCurrent(l1Key, cached, l1Seq)
		}
		logx.SetCacheResult(ctx, resultHit)
		if span != nil && span.IsRecording() {
			span.SetAttributes(attribute.String("cache.result", resultHit))
		}
		return cached, nil
	}
	if err := ctx.Err(); err != nil {
		if span != nil && span.IsRecording() {
			span.SetAttributes(attribute.String("cache.result", "canceled"))
		}
		return nil, err
	}
	logx.SetCacheResult(ctx, result)

	// shared 丢掉：每个请求在进 singleflight 之前已经按自己的读取结果记过数；等待者通过 Span Link 关联领头回源 span。
	var leader atomic.Bool
	res, err, shared := doTyped[singleflightResult](ctx, &r.group, redisKey, func() (singleflightResult, error) {
		leader.Store(true)
		fetchCtx, cancel := fetchContext(ctx, r.fetchTimeout)
		defer cancel()

		var (
			fetchSpan trace.Span
			originSC  trace.SpanContext
		)
		if traceOn {
			fetchCtx, fetchSpan = otel.Tracer(cacheTracerName).Start(fetchCtx, "cache.origin_fetch")
			if fetchSpan.IsRecording() {
				fetchSpan.SetAttributes(attribute.String("cache.path", result))
			}
			originSC = fetchSpan.SpanContext()
			defer fetchSpan.End()
		}

		// 在 singleflight 领头请求回源读库前采样 originSeq 并随结果传给所有等待者，
		// 避免晚到的等待者用失效后新采样的 l1Seq 绕过栅栏将旧快照写回 L1。
		var originSeq uint64
		if r.l1 != nil {
			originSeq = r.l1.snapshotSeq(l1Key)
		}

		found, err := r.readStore(fetchCtx, host, code, result)
		if err != nil && !errors.Is(err, link.ErrNotFound) {
			if fetchSpan != nil && fetchSpan.IsRecording() {
				if shedErr, ok := errors.AsType[fetchShedError](err); ok {
					fetchSpan.SetAttributes(
						attribute.Bool("cache.shed", true),
						attribute.String("cache.shed.path", shedErr.path),
					)
				}
				fetchSpan.RecordError(err)
				fetchSpan.SetStatus(codes.Error, err.Error())
			}
			return singleflightResult{originSpan: originSC, originSeq: originSeq}, err // 真正的错误不写缓存，下次请求应该重试
		}
		/*
			Redis 读失败走降级通道时不再回写同一个不可达的 Redis，
			避免每条降级回源再白等一次写入超时和刷 WARN 日志。
		*/
		if result != resultFallback {
			/*
				回源写缓存必须用 NX：管理写可能已经在数据库提交并覆盖了缓存，
				这个请求读到的旧快照不能把它盖回去。
			*/
			r.writeCacheBestEffort(fetchCtx, redisKey, l1Key, found, writeNX)
		}
		return singleflightResult{link: found, originSpan: originSC, originSeq: originSeq}, err
	})

	isLeader := leader.Load()
	if span != nil && span.IsRecording() {
		span.SetAttributes(
			attribute.String("cache.result", result),
			attribute.Bool("cache.singleflight.shared", shared),
			attribute.Bool("cache.singleflight.leader", isLeader),
		)
		if !isLeader && res.originSpan.IsValid() {
			span.AddLink(trace.Link{
				SpanContext: res.originSpan,
				Attributes:  []attribute.KeyValue{attribute.String("cache.link_reason", "singleflight_waiter")},
			})
		}
	}
	if ctx.Err() == nil {
		if shedErr, ok := errors.AsType[fetchShedError](err); ok {
			r.shed.WithLabelValues(shedErr.path).Inc()
			if span != nil && span.IsRecording() {
				span.SetAttributes(
					attribute.Bool("cache.shed", true),
					attribute.String("cache.shed.path", shedErr.path),
				)
			}
		}
	}
	if span != nil && span.IsRecording() && err != nil && !errors.Is(err, link.ErrNotFound) && !errors.Is(err, context.Canceled) {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	if r.l1 != nil && result != resultFallback {
		if err == nil && res.link != nil && res.link.Servable(time.Now()) {
			r.l1.putIfCurrent(l1Key, res.link, res.originSeq)
		} else if errors.Is(err, link.ErrNotFound) {
			r.l1.putIfCurrent(l1Key, nil, res.originSeq)
		}
	}
	return res.link, err
}

// IsVerifiedDomain 查询自定义域名是否已验证生效（走 L1 有界缓存 + L2 Redis + singleflight 舱壁保护）。
func (r *Reader) IsVerifiedDomain(ctx context.Context, host string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if host == "" {
		return false, nil
	}

	if r.l1 != nil {
		start := time.Now()
		if verified, ok := r.l1.getDomain(host); ok {
			r.finishL1Hit(start)
			return verified, nil
		}
	}

	var l1Seq uint64
	if r.l1 != nil {
		l1Seq = r.l1.snapshotSeq(host)
	}
	redisKey := domainVerifiedRedisKey(host)

	verified, result := r.readDomainCache(ctx, redisKey)
	if result == resultHit {
		if r.l1 != nil {
			r.l1.putDomainIfCurrent(host, verified, l1Seq)
		}
		return verified, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	res, err, _ := doTyped[domainSingleflightResult](ctx, &r.group, redisKey, func() (domainSingleflightResult, error) {
		var originSeq uint64
		if r.l1 != nil {
			originSeq = r.l1.snapshotSeq(host)
		}
		fetchCtx, cancel := fetchContext(ctx, r.fetchTimeout)
		defer cancel()
		ok, err := r.readDomainStore(fetchCtx, host, result)
		if err != nil {
			return domainSingleflightResult{originSeq: originSeq}, err
		}
		if result != resultFallback {
			rawVal := "0"
			ttl := domainNegativeTTL
			if ok {
				rawVal = "1"
				ttl = domainPositiveTTL
			}
			_ = r.rdb.SetNX(fetchCtx, redisKey, rawVal, jitteredTTL(ttl)).Err()
		}
		return domainSingleflightResult{verified: ok, originSeq: originSeq}, nil
	})
	if ctx.Err() == nil {
		if shedErr, ok := errors.AsType[fetchShedError](err); ok {
			r.shed.WithLabelValues(shedErr.path).Inc()
		}
	}
	if err != nil {
		return false, err
	}
	if r.l1 != nil && result != resultFallback {
		r.l1.putDomainIfCurrent(host, res.verified, res.originSeq)
	}
	return res.verified, nil
}

func (r *Reader) finishL1Hit(start time.Time) {
	r.l1MetricsOnce.Do(func() {
		r.getsL1Hit = r.gets.WithLabelValues(resultL1Hit)
		r.durGetL1Hit = r.duration.WithLabelValues(operationGet, resultL1Hit)
	})
	r.getsL1Hit.Inc()
	r.durGetL1Hit.Observe(time.Since(start).Seconds())
}

/*
List 和 GetForTenant 直接透传，不读也不写缓存。
管理视角包含过期链接和实时计数，缓存里只有跳转可见的 Link。
*/
func (s *Store) List(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
	return s.next.List(ctx, opts)
}

func (s *Store) GetForTenant(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error) {
	return s.next.GetForTenant(ctx, tenantID, code, domainID)
}

/*
Update 先提交数据库，再无条件覆盖缓存：
不可跳转（已过期、已停用或已封禁）写负缓存，可跳转写正缓存。
回源使用 SET NX 防止在途旧快照回盖；Redis 写失败只影响一致性，最长保留到 positiveTTL（5 分钟）。
*/
func (s *Store) Update(ctx context.Context, tenantID int64, code string, domainID *int64, u link.Update) (*link.AdminLink, error) {
	updated, err := s.next.Update(ctx, tenantID, code, domainID, u)
	if err != nil {
		return nil, err
	}
	if !hasCacheTarget(&updated.Link) {
		return updated, nil
	}
	var val *link.Link
	if updated.Servable(time.Now()) {
		val = &updated.Link
	}
	s.writeCommitted(ctx, linkRedisKey(updated.DomainHost, updated.Code), linkL1Key(updated.DomainHost, updated.Code), val)
	return updated, nil
}

/*
Delete 先提交数据库，再无条件写负缓存，盖掉旧的正缓存。
删除不是强撤销：已经在途的跳转仍可能返回 302，之后的新请求才会 404。
若短链归属已软删自定义域名（cacheable=false），则跳过写缓存防污染他租户或默认域缓存。
*/
func (s *Store) Delete(ctx context.Context, tenantID int64, code string, domainID *int64) (string, error) {
	if d, ok := s.next.(cacheTargetDeleter); ok {
		target, cacheable, err := d.DeleteWithCacheTarget(ctx, tenantID, code, domainID)
		if err != nil {
			return "", err
		}
		if cacheable {
			s.writeCommitted(ctx, linkRedisKey(target.Host, target.Code), linkL1Key(target.Host, target.Code), nil)
		}
		return target.Host, nil
	}
	host, err := s.next.Delete(ctx, tenantID, code, domainID)
	if err != nil {
		return "", err
	}
	if domainID != nil && *domainID > 0 && host == "" {
		return host, nil
	}
	s.writeCommitted(ctx, linkRedisKey(host, code), linkL1Key(host, code), nil)
	return host, nil
}

// Restore 将回收站短链恢复为可管理状态并刷新缓存：可跳转回填正缓存，过期/停用保持负缓存。
func (s *Store) Restore(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error) {
	restored, err := s.next.Restore(ctx, tenantID, code, domainID)
	if err != nil {
		return nil, err
	}
	if !hasCacheTarget(&restored.Link) {
		return restored, nil
	}
	var cached *link.Link
	if restored.Servable(time.Now()) {
		l := restored.Link
		cached = &l
	}
	s.writeCommitted(ctx, linkRedisKey(restored.DomainHost, restored.Code), linkL1Key(restored.DomainHost, restored.Code), cached)
	return restored, nil
}

// PermanentDelete 永久删除回收站短链并覆写负缓存，防止残留旧命中；已软删自定义域名短链跳过写缓存。
func (s *Store) PermanentDelete(ctx context.Context, tenantID int64, code string, domainID *int64) (string, error) {
	if d, ok := s.next.(cacheTargetDeleter); ok {
		target, cacheable, err := d.PermanentDeleteWithCacheTarget(ctx, tenantID, code, domainID)
		if err != nil {
			return "", err
		}
		if cacheable {
			s.writeCommitted(ctx, linkRedisKey(target.Host, target.Code), linkL1Key(target.Host, target.Code), nil)
		}
		return target.Host, nil
	}
	host, err := s.next.PermanentDelete(ctx, tenantID, code, domainID)
	if err != nil {
		return "", err
	}
	if domainID != nil && *domainID > 0 && host == "" {
		return host, nil
	}
	s.writeCommitted(ctx, linkRedisKey(host, code), linkL1Key(host, code), nil)
	return host, nil
}

const maxInvalidatePipelineBatch = 500

type pipelineCacheItem struct {
	key    string
	invTok string
	val    *link.Link
}

// BulkAction 先提交数据库批量操作，再在有界超时内通过单次 Pipeline 覆盖或写负缓存；纯标签调整不进入跳转缓存。
func (s *Store) BulkAction(ctx context.Context, tenantID int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
	res, err := s.next.BulkAction(ctx, tenantID, req)
	if err != nil {
		return nil, err
	}
	if res == nil || len(res.Succeeded) == 0 || req.Action.NeedsTags() {
		return res, nil
	}
	now := time.Now()
	items := make([]pipelineCacheItem, 0, len(res.Succeeded))
	for i := range res.Succeeded {
		item := res.Succeeded[i]
		if !hasCacheTarget(&item) {
			continue
		}
		var val *link.Link
		switch req.Action {
		case link.BulkActionEnable, link.BulkActionRestore:
			if item.Servable(now) {
				l := item
				val = &l
			}
		case link.BulkActionDisable, link.BulkActionDelete, link.BulkActionPermanentDelete:
			val = nil
		}
		items = append(items, pipelineCacheItem{
			key:    linkRedisKey(item.DomainHost, item.Code),
			invTok: linkL1Key(item.DomainHost, item.Code),
			val:    val,
		})
	}
	s.writePipeline(ctx, items, "bulk")
	return res, nil
}

// InvalidateTargets 在组织解散等批量下线场景后分批将受影响 (host, code) 覆盖为负缓存，失败仅记节流告警，不阻塞主流程。
func (r *Reader) InvalidateTargets(ctx context.Context, targets []link.CacheTarget) {
	if len(targets) == 0 {
		return
	}
	for start := 0; start < len(targets); start += maxInvalidatePipelineBatch {
		end := min(start+maxInvalidatePipelineBatch, len(targets))
		items := make([]pipelineCacheItem, 0, end-start)
		for _, target := range targets[start:end] {
			if target.Code == "" {
				continue
			}
			items = append(items, pipelineCacheItem{
				key:    linkRedisKey(target.Host, target.Code),
				invTok: linkL1Key(target.Host, target.Code),
				val:    nil,
			})
		}
		r.writePipeline(ctx, items, "invalidate")
	}
}

// InvalidateDomain 在域名删除、验证失败或组织解散时同步驱逐受影响短链缓存，
// 并以无条件 SET 写入权威 "0" 封堵在途 IsVerifiedDomain 的 SetNX 脏回填，同时广播 L1 失效。
func (r *Reader) InvalidateDomain(ctx context.Context, host string, activeCodes []string) {
	r.SetDomainVerified(ctx, host, false, activeCodes)
}

/*
SetDomainVerified 在域名验证态变更或删除后以无条件 SET 写入权威值（"1"/"0"）并广播 L1 失效：
用 SET 而非 DEL 保证 Redis 键存在，在途读到旧库快照的 IsVerifiedDomain 回源 SetNX 无法反手回盖；
当 verified=false 且传入 activeCodes 时，先关闭域名验证门禁并广播 L1 失效，再批量将受影响短链覆写为负缓存，
防止在批量清理期间有在途请求继续命中旧的 domain:verified="1" 并回填短链正缓存。
*/
func (r *Reader) SetDomainVerified(ctx context.Context, host string, verified bool, activeCodes []string) {
	if host == "" {
		return
	}
	rawVal := "0"
	ttl := domainNegativeTTL
	if verified {
		rawVal = "1"
		ttl = domainPositiveTTL
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), committedWriteTimeout)
	defer cancel()
	pipe := r.rdb.Pipeline()
	setCmd := pipe.Set(writeCtx, domainVerifiedRedisKey(host), rawVal, jitteredTTL(ttl))
	pubCmd := pipe.Publish(writeCtx, invalidationChannel, domainInvPrefix+host)
	_, _ = pipe.Exec(writeCtx)
	if setCmd.Err() != nil {
		r.warnWriteCache(writeCtx, "set domain verified cache", domainVerifiedRedisKey(host), setCmd.Err())
	} else if pubCmd.Err() != nil {
		r.warnWriteCache(writeCtx, "publish domain l1 invalidation", domainVerifiedRedisKey(host), pubCmd.Err())
	}
	if r.l1 != nil {
		r.l1.invalidateDomain(host, invReasonLocalWrite)
	}
	if !verified && len(activeCodes) > 0 {
		targets := make([]link.CacheTarget, 0, len(activeCodes))
		for _, code := range activeCodes {
			if code == "" {
				continue
			}
			targets = append(targets, link.CacheTarget{Host: host, Code: code})
		}
		r.InvalidateTargets(ctx, targets)
	}
}

func (r *Reader) writePipeline(ctx context.Context, items []pipelineCacheItem, opLabel string) {
	if len(items) == 0 {
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*committedWriteTimeout)
	defer cancel()

	type queuedWrite struct {
		key string
		cmd *redis.StatusCmd
	}
	pipe := r.rdb.Pipeline()
	queued := make([]queuedWrite, 0, len(items))
	invTokens := make([]string, 0, len(items))
	for _, item := range items {
		data, ttl, _, ok, prepErr := prepareWritePayload(item.val, writeOverwrite)
		if prepErr != nil {
			r.writes.WithLabelValues(writeError).Inc()
			r.warnWriteCache(writeCtx, opLabel+" prepare cache", item.key, prepErr)
			continue
		}
		if !ok {
			continue
		}
		queued = append(queued, queuedWrite{
			key: item.key,
			cmd: pipe.Set(writeCtx, item.key, data, jitteredTTL(ttl)),
		})
		if item.invTok != "" {
			invTokens = append(invTokens, item.invTok)
		}
	}
	if len(queued) == 0 {
		return
	}
	var pubCmd *redis.IntCmd
	if len(invTokens) > 0 {
		pubCmd = pipe.Publish(writeCtx, invalidationChannel, strings.Join(invTokens, " "))
	}

	start := time.Now()
	_, pipeErr := pipe.Exec(writeCtx)
	elapsed := time.Since(start).Seconds()

	var (
		failedCount int
		firstKey    string
		firstErr    error
	)
	for _, q := range queued {
		if cmdErr := q.cmd.Err(); cmdErr != nil {
			r.writes.WithLabelValues(writeError).Inc()
			failedCount++
			if firstErr == nil {
				firstKey = q.key
				firstErr = cmdErr
			}
			continue
		}
		r.writes.WithLabelValues(writeSuccess).Inc()
	}
	if r.l1 != nil {
		for _, tok := range invTokens {
			r.l1.invalidateToken(tok, invReasonLocalWrite)
		}
	}
	if pubCmd != nil && pubCmd.Err() != nil && failedCount == 0 {
		r.warnWriteCache(writeCtx, opLabel+" publish l1 invalidation", queued[0].key, pubCmd.Err())
	}

	if failedCount > 0 {
		r.duration.WithLabelValues(operationSet, writeError).Observe(elapsed)
		r.warnWriteCache(writeCtx, fmt.Sprintf("%s write cache (%d/%d failed)", opLabel, failedCount, len(queued)), firstKey, firstErr)
		return
	}
	if pipeErr != nil && !errors.Is(pipeErr, redis.Nil) {
		r.duration.WithLabelValues(operationSet, writeError).Observe(elapsed)
		r.warnWriteCache(writeCtx, opLabel+" write cache", queued[0].key, pipeErr)
		return
	}
	r.duration.WithLabelValues(operationSet, writeSuccess).Observe(elapsed)
}

/*
Ban 先封禁数据库，再无条件写负缓存，盖掉旧的正缓存。

下游错误原样返回（link.ErrNotFound 可以被 errors.Is 认出），这时缓存不动。
数据库写成功、负缓存没写上时，返回数据库里的 Link 和一个包装 ErrNotUpdated 的错误；
调用方重跑同一条命令即可，封禁幂等。缓存包不在这里记日志：错误交给调用方处理。
*/
func (s *Store) Ban(ctx context.Context, host, code string, reason link.BanReason, source link.BanSource) (*link.Link, error) {
	banned, err := s.next.Ban(ctx, host, code, reason, source)
	if err != nil {
		return nil, err
	}
	if banned != nil && !hasCacheTarget(banned) {
		return banned, nil
	}
	h := host
	c := code
	if banned != nil {
		h = banned.DomainHost
		c = banned.Code
	}
	if err := s.writeCommittedResult(ctx, linkRedisKey(h, c), linkL1Key(h, c), nil); err != nil {
		return banned, notUpdated("ban link", err)
	}
	return banned, nil
}

/*
BanIfURL 供异步风控按链接 ID 与期望 URL 条件封禁，并写负缓存。
链接已删除（link.ErrNotFound）或 URL 已变更（link.ErrURLChanged）时缓存不动；
若链接所属自定义域名已软删（DomainID != nil 且 DomainHost == ""），跳过写缓存防污染他租户或默认域缓存；
数据库已封禁但负缓存写失败时返回包装 ErrNotUpdated 的错误，由 worker 自动退避重试自愈。
*/
func (s *Store) BanIfURL(ctx context.Context, linkID int64, expectedURL string, reason link.BanReason, source link.BanSource) (*link.Link, error) {
	banned, err := s.next.BanIfURL(ctx, linkID, expectedURL, reason, source)
	if err != nil {
		return nil, err
	}
	if !hasCacheTarget(banned) {
		return banned, nil
	}
	if err := s.writeCommittedResult(ctx, linkRedisKey(banned.DomainHost, banned.Code), linkL1Key(banned.DomainHost, banned.Code), nil); err != nil {
		return banned, notUpdated("ban link", err)
	}
	return banned, nil
}

/*
Unban 先解封数据库，再按返回链接的 Servable 决定写正缓存还是负缓存：
解封了但仍然停用或已过期时写负缓存。
数据库写成功但缓存没写上时返回数据库里的 Link 和包装 ErrNotUpdated 的错误（详见 docs/domains/links.md）。
*/
func (s *Store) Unban(ctx context.Context, host, code string) (*link.Link, error) {
	unbanned, err := s.next.Unban(ctx, host, code)
	if err != nil {
		return nil, err
	}
	if !hasCacheTarget(unbanned) {
		return unbanned, nil
	}
	val := unbanned
	if !unbanned.Servable(time.Now()) {
		val = nil
	}
	if err := s.writeCommittedResult(ctx, linkRedisKey(unbanned.DomainHost, unbanned.Code), linkL1Key(unbanned.DomainHost, unbanned.Code), val); err != nil {
		return unbanned, notUpdated("unban link", err)
	}
	return unbanned, nil
}

/*
doTyped 把 singleflight.DoChan 的 any 收成 T，并尊重当前等待方的 ctx 取消：
领头请求的后台 fn 若使用独立的 fetchContext，不会因单个调用方取消而被打断，
而等待方能立刻脱身并返回 ctx.Err()，避免在阻塞槽位上空等。
*/
func doTyped[T any](ctx context.Context, g *singleflight.Group, key string, fn func() (T, error)) (T, error, bool) {
	ch := g.DoChan(key, func() (any, error) {
		return fn()
	})
	select {
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err(), false
	case res := <-ch:
		return res.Val.(T), res.Err, res.Shared
	}
}

/*
readCache 在调用方 ctx 已结束时返回 resultSkipped，不计数也不记耗时，
不把断开记成降级。

看 ctx.Err()，不看错误里的 DeadlineExceeded：go-redis 拨号用子 context，
超时也是这个错误，但调用方的 ctx 还活着，那是 Redis 没连上。
坏数据删掉后按未命中，让回源重新写入。合法 JSON 缺字段不会报错，
字段名也不区分大小写，所以 URL 为空或 Code 对不上也算坏数据。
*/
func (r *Reader) readCache(ctx context.Context, key, host, code string, traceOn bool) (cached *link.Link, result string) {
	readCtx := ctx
	var span trace.Span
	if traceOn {
		readCtx, span = otel.Tracer(cacheTracerName).Start(ctx, "redis.get",
			trace.WithSpanKind(trace.SpanKindClient),
		)
		if span.IsRecording() {
			span.SetAttributes(
				attribute.String("db.system.name", "redis"),
				attribute.String("db.operation.name", "GET"),
			)
		}
	}
	start := time.Now()

	data, err := r.rdb.Get(readCtx, key).Bytes()
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &cached); err != nil || !usableCachedLink(cached, host, code) {
			_ = r.rdb.Del(readCtx, key).Err()
			r.finishReadCache(start, resultMiss, span)
			return nil, resultMiss
		}
		r.finishReadCache(start, resultHit, span)
		return cached, resultHit
	case errors.Is(err, redis.Nil):
		r.finishReadCache(start, resultMiss, span)
		return nil, resultMiss
	case ctx.Err() != nil:
		r.finishReadCache(start, resultSkipped, span)
		return nil, resultSkipped
	default:
		if span != nil && span.IsRecording() {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		r.finishReadCache(start, resultFallback, span)
		return nil, resultFallback
	}
}

func (r *Reader) readDomainCache(ctx context.Context, key string) (verified bool, result string) {
	start := time.Now()
	val, err := r.rdb.Get(ctx, key).Result()
	switch {
	case err == nil:
		switch val {
		case "1":
			r.finishReadCache(start, resultHit, nil)
			return true, resultHit
		case "0":
			r.finishReadCache(start, resultHit, nil)
			return false, resultHit
		default:
			_ = r.rdb.Del(ctx, key).Err()
			r.finishReadCache(start, resultMiss, nil)
			return false, resultMiss
		}
	case errors.Is(err, redis.Nil):
		r.finishReadCache(start, resultMiss, nil)
		return false, resultMiss
	case ctx.Err() != nil:
		r.finishReadCache(start, resultSkipped, nil)
		return false, resultSkipped
	default:
		r.finishReadCache(start, resultFallback, nil)
		return false, resultFallback
	}
}

func (r *Reader) finishReadCache(start time.Time, result string, span trace.Span) {
	if result == resultHit {
		r.hitMetricsOnce.Do(func() {
			r.getsHit = r.gets.WithLabelValues(resultHit)
			r.durGetHit = r.duration.WithLabelValues(operationGet, resultHit)
		})
		r.getsHit.Inc()
		r.durGetHit.Observe(time.Since(start).Seconds())
	} else if result != resultSkipped {
		r.gets.WithLabelValues(result).Inc()
		r.duration.WithLabelValues(operationGet, result).Observe(time.Since(start).Seconds())
	}
	if span != nil {
		if span.IsRecording() {
			if result != resultSkipped {
				span.SetAttributes(attribute.String("cache.result", result))
			} else {
				span.SetAttributes(attribute.String("cache.result", "canceled"))
			}
		}
		span.End()
	}
}

/*
usableCachedLink 判断命中的值能不能用。
JSON null 是负缓存，解出来是 nil。
缺少有效 ID 会导致跳转后静默漏记点击；零值 URL、域名或短码不匹配则属于坏数据。
*/
func usableCachedLink(cached *link.Link, host, code string) bool {
	if cached == nil {
		return true
	}
	return cached.ID > 0 && cached.URL != "" && cached.Code == code && cached.DomainHost == host
}

/*
writeCommitted 在数据库提交之后尽力更新缓存，失败只记日志和指标。
用于创建、修改、删除和回源，接受最长到 TTL 的最终一致。
请求 ctx 可能已经取消：客户端断开，或者请求超时发生在提交之后。
WithoutCancel 丢掉取消和 deadline，只留日志要用的 value；
再套一段独立超时，避免 Redis 卡住时这个 handler 一直不返回。
*/
func (r *Reader) writeCommitted(ctx context.Context, key, invTok string, l *link.Link) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), committedWriteTimeout)
	defer cancel()
	r.writeCacheBestEffort(writeCtx, key, invTok, l, writeOverwrite)
}

/*
writeCommittedResult 和 writeCommitted 一样脱离请求取消，但把失败返回给调用方。
Ban、Unban 用它：封禁的对象往往不能再多跳一小时，缓存没写上必须让操作的人知道。
这条路径不在这里记日志，由调用方处理一次。
*/
func (r *Reader) writeCommittedResult(ctx context.Context, key, invTok string, l *link.Link) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), committedWriteTimeout)
	defer cancel()
	return r.writeCache(writeCtx, key, invTok, l, writeOverwrite)
}

// writeCacheBestEffort 写失败只记日志和指标，调用方不受影响。
func (r *Reader) writeCacheBestEffort(ctx context.Context, key, invTok string, l *link.Link, mode writeMode) {
	if err := r.writeCache(ctx, key, invTok, l, mode); err != nil {
		r.warnWriteCache(ctx, "write cache", key, err)
	}
}

func (r *Reader) warnWriteCache(ctx context.Context, msg, key string, err error) {
	allowed, suppressed := r.warnThrottle.Allow()
	if !allowed {
		return
	}
	if suppressed > 0 {
		r.logger.WarnContext(ctx, msg, "key", key, "err", err, "suppressed", suppressed)
		return
	}
	r.logger.WarnContext(ctx, msg, "key", key, "err", err)
}

/*
writeCache 写一次缓存，返回这次写入算不算失败。

管理写（无条件 SET）没写上返回非 nil：ctx 已结束、序列化失败或 Redis 报错。
回源填充（SET NX）被跳过、或调用方已取消，都不算失败，返回 nil。
调用方决定怎么处理：Create、Update、Delete 和回源只记日志和指标，
Ban、Unban 返回给上层（详见 docs/domains/links.md）。

mode 决定写入方式，不能只按 l 是否为 nil 判断：
回源的正、负缓存都用 SET NX，管理写（包括删除的负缓存）都用无条件 SET。
SET NX 没写进去说明已经有更新的值，记 skipped 而不是 success。

TTL 向下随机抖动，避免同一批写入的 key 集中过期。
*/
func prepareWritePayload(l *link.Link, mode writeMode) (data []byte, ttl time.Duration, negative, ok bool, err error) {
	ttl = negativeTTL
	if l != nil {
		ttl = cacheTTL(l)
		// go-redis 的 Set 在 duration <= 0 时不带过期时间，key 会一直留着；
		// writeOverwrite 遇已过期链接改写负缓存覆盖旧正缓存，writeNX 则直接跳过。
		if ttl <= 0 {
			if mode != writeOverwrite {
				return nil, 0, false, false, nil
			}
			l = nil
			ttl = negativeTTL
		}
	}
	data, err = json.Marshal(l)
	if err != nil {
		return nil, 0, false, false, fmt.Errorf("marshal cache value: %w", err)
	}
	return data, ttl, l == nil, true, nil
}

func (r *Reader) writeCache(ctx context.Context, key, invTok string, l *link.Link, mode writeMode) error {
	if ctx.Err() != nil {
		if mode == writeNX {
			return nil
		}
		r.writes.WithLabelValues(writeError).Inc()
		return ctx.Err()
	}

	data, ttl, negative, ok, prepErr := prepareWritePayload(l, mode)
	if prepErr != nil {
		r.writes.WithLabelValues(writeError).Inc()
		return prepErr
	}
	if !ok {
		return nil
	}

	writeCtx := ctx
	var span trace.Span
	if tracingActive() {
		opName := "SET"
		spanName := "redis.set"
		if mode == writeNX {
			opName = "SETNX"
			spanName = "redis.setnx"
		}
		writeCtx, span = otel.Tracer(cacheTracerName).Start(ctx, spanName,
			trace.WithSpanKind(trace.SpanKindClient),
		)
		if span.IsRecording() {
			span.SetAttributes(
				attribute.String("db.system.name", "redis"),
				attribute.String("db.operation.name", opName),
				attribute.Bool("cache.negative", negative),
			)
		}
		defer span.End()
	}

	start := time.Now()
	var (
		written bool
		setErr  error
	)
	if mode == writeNX {
		written, setErr = r.rdb.SetNX(writeCtx, key, data, jitteredTTL(ttl)).Result()
	} else {
		// 将管理写 SET 与跨副本 L1 失效 PUBLISH 打包在同一 Pipeline 单次往返内，零额外网络 RTT。
		pipe := r.rdb.Pipeline()
		setCmd := pipe.Set(writeCtx, key, data, jitteredTTL(ttl))
		var pubCmd *redis.IntCmd
		if invTok != "" {
			pubCmd = pipe.Publish(writeCtx, invalidationChannel, invTok)
		}
		_, _ = pipe.Exec(writeCtx)
		setErr = setCmd.Err()
		written = setErr == nil
		if setErr == nil {
			if pubCmd != nil && pubCmd.Err() != nil {
				r.warnWriteCache(writeCtx, "publish l1 invalidation", key, pubCmd.Err())
			}
			if r.l1 != nil && invTok != "" {
				r.l1.invalidateToken(invTok, invReasonLocalWrite)
			}
		}
	}
	/*
		回源填充被调用方取消时不记。拨号超时不会让 ctx.Err() 非空，仍记成 error。
		管理写的 ctx 是独立超时；这段超时也算没写上缓存，要记下来。
	*/
	if setErr != nil && ctx.Err() != nil && mode == writeNX {
		if span != nil && span.IsRecording() {
			span.SetAttributes(attribute.String("cache.write_result", "canceled"))
		}
		return nil
	}
	result := writeSuccess
	switch {
	case setErr != nil:
		result = writeError
	case !written:
		result = writeSkipped
	}
	r.writes.WithLabelValues(result).Inc()
	r.duration.WithLabelValues(operationSet, result).Observe(time.Since(start).Seconds())
	if span != nil && span.IsRecording() {
		span.SetAttributes(attribute.String("cache.write_result", result))
		if setErr != nil {
			span.RecordError(setErr)
			span.SetStatus(codes.Error, setErr.Error())
		}
	}
	if setErr != nil {
		return fmt.Errorf("set cache: %w", setErr)
	}
	return nil
}

// notUpdated 给「库写成功、缓存没更新」的错误加上操作名和哨兵。
func notUpdated(operation string, err error) error {
	return fmt.Errorf("%s: %w: %w", operation, ErrNotUpdated, err)
}

/*
fetchContext 给 singleflight 的共享回源派生独立 ctx 和独立超时。
WithoutCancel 去掉取消信号、保留 value；deadline 用回源超时，
不再借用请求的 REQUEST_TIMEOUT。领头请求取消时，等待者仍能拿到结果；
排队等待数据库的时间也不会再挂满整个请求时限。
*/
func fetchContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

/*
readStore 回源。path 决定走哪条限流：普通 miss 用 missSlots，
Redis 读失败（fallback）用 fallbackSlots。两条路径分开，
Redis 故障不会把正常回源的配额占满。

抢不到许可立即返回临时过载错误，不排队：长尾短码或 Redis 故障时
让请求快速失败，比把数据库连接池排满后一起超时好。
许可只包住数据库调用，写缓存不占着它。
*/
func (r *Reader) readStore(ctx context.Context, host, code, path string) (*link.Link, error) {
	slots := r.missSlots
	if path == resultFallback {
		slots = r.fallbackSlots
	} else {
		path = resultMiss
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		return nil, fetchShedError{path: path}
	}
	return r.next.GetByHostCode(ctx, host, code)
}

func (r *Reader) readDomainStore(ctx context.Context, host, path string) (bool, error) {
	slots := r.missSlots
	if path == resultFallback {
		slots = r.fallbackSlots
	} else {
		path = resultMiss
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		return false, fetchShedError{path: path}
	}
	return r.next.IsVerifiedDomain(ctx, host)
}

/*
DeleteTargets 批量物理删除指定 (host, code) 对应的跳转读缓存键（不写入负缓存），
供演示环境重置等已同步重建底层库行的场景直接驱逐旧缓存，维持缓存键前缀单一事实来源。
*/
func DeleteTargets(ctx context.Context, rdb *redis.Client, targets []link.CacheTarget) error {
	if rdb == nil || len(targets) == 0 {
		return nil
	}
	keys := make([]string, 0, len(targets))
	invTokens := make([]string, 0, len(targets))
	for _, t := range targets {
		if t.Code == "" {
			continue
		}
		keys = append(keys, linkRedisKey(t.Host, t.Code))
		invTokens = append(invTokens, linkL1Key(t.Host, t.Code))
	}
	if len(keys) == 0 {
		return nil
	}
	pipe := rdb.Pipeline()
	delCmd := pipe.Del(ctx, keys...)
	pipe.Publish(ctx, invalidationChannel, strings.Join(invTokens, " "))
	_, _ = pipe.Exec(ctx)
	return delCmd.Err()
}

/*
cacheTTL 是这条正缓存能放多久。
没有到期时间时用 positiveTTL（5 分钟）；有的话不能比链接本身活得更久。
*/
func cacheTTL(l *link.Link) time.Duration {
	if l.ExpiresAt == nil {
		return positiveTTL
	}
	remaining := time.Until(*l.ExpiresAt)
	if remaining < positiveTTL {
		return remaining
	}
	return positiveTTL
}

/*
jitteredTTL 把 TTL 向下随机缩短最多 10%。
同一批写入的 key 不会在同一秒集中失效，TTL 又不会超过调用方给的上限。
*/
func jitteredTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return ttl
	}
	step := ttl / 10
	if step <= 0 {
		return ttl
	}
	return ttl - rand.N(step)
}

/*
fetchShedError 表示回源并发已达上限。path 区分普通未命中和 Redis 故障降级。
Temporary 让 HTTP 层返回 503 而不是 500：这是临时过载，不是程序错误。
*/
type fetchShedError struct {
	path string
}

func (e fetchShedError) Error() string {
	return "cache " + e.path + " fetch concurrency limit reached"
}

func (fetchShedError) Temporary() bool { return true }
