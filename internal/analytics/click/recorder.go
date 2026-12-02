package click

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	clickTracerName = "ori/click"

	// DefaultBuffer 是点击有界通道总默认容量（约 1.3 MiB 环形缓冲，按 Shards 均分，可经 redirector.clicks.buffer 调大抗脉冲）。
	DefaultBuffer = 8192
	// DefaultBatchSize 是单分片聚合刷库默认条数（复用 RecordClicks 内存去重与单次 UNNEST，摊薄事务与 fsync 开销）。
	DefaultBatchSize = 1000
	// DefaultShards 是按 LinkID 哈希取模的独立写入分片默认路数：同一短链恒进同一分片，兼顾单链高折叠率与多核零行锁冲突并行落库。
	DefaultShards = 4
	// DefaultAsyncCommit 控制点击落库事务是否默认设置局部 synchronous_commit = off。
	DefaultAsyncCommit = true
	// DefaultFlushInterval 是低流量下保证统计实时可见的定时刷库间隔。
	DefaultFlushInterval = time.Second
	// DefaultWriteTimeout 是运行期单批落库超时（覆盖大批量写入在 PG Checkpoint 期的偶发抖动，且小于默认 10s 关停超时）。
	DefaultWriteTimeout = 5 * time.Second
	flushErrLogInterval = 10 * time.Second

	droppedMetricName = "ori_clicks_dropped_total"
	writtenMetricName = "ori_clicks_written_total"
	stoppedMetricName = "ori_clicks_recorder_stopped"

	resultSuccess = "success"
	resultError   = "error"
)

/*
Store 是 Recorder 要的写能力，定义在使用方。
测试要挡住写入才能把 channel 填满，所以这里用接口，click 不依赖 postgres。
*/
type Store interface {
	RecordClicks(ctx context.Context, clicks []Click) error
}

/*
Options 里的零值会换成默认。
测试可以只改 Buffer 和 BatchSize，其余字段留零。
*/
type Options struct {
	Buffer       int
	BatchSize    int
	Shards       int
	Interval     time.Duration
	WriteTimeout time.Duration
}

func (o Options) withDefaults() Options {
	if o.Buffer <= 0 {
		o.Buffer = DefaultBuffer
	}
	if o.BatchSize <= 0 {
		o.BatchSize = DefaultBatchSize
	}
	if o.Shards <= 0 {
		o.Shards = DefaultShards
	}
	if o.Interval <= 0 {
		o.Interval = DefaultFlushInterval
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = DefaultWriteTimeout
	}
	return o
}

/*
Recorder 按 LinkID 取模路由到多个独立分片缓冲，每个分片攒满一批或到定时周期写库：
同一 LinkID 恒进同一分片，既保持单链高折叠率，又保证各分片在数据库侧主键正交、零行锁冲突。

必须用指针：里面有 channel 和锁，复制之后关闭和发送就不是同一份状态。
*/
type Recorder struct {
	store         Store
	logger        *slog.Logger
	shards        []chan Click
	done          chan struct{}
	activeWorkers atomic.Int32
	dropped       prometheus.Counter
	written       *prometheus.CounterVec
	stoppedGauge  prometheus.Gauge
	batchSize     int
	interval      time.Duration
	writeTimeout  time.Duration

	/*
		mu 保护 stopped、exitCtx 和所有分片 channel 的关闭。
		Record 持有读锁再发送，Close 和 panic 收尾拿写锁后才统一关闭全部 shards。
		发送不阻塞，否则关停会等不到这把写锁。
	*/
	mu      sync.RWMutex
	stopped bool
	exitCtx context.Context

	// errMu 保护多分片并发写排空错误及运行期刷盘错误日志节流状态，避免 click 反向依赖 logx。
	errMu              sync.Mutex
	closeErr           error
	flushErrLast       time.Time
	flushErrSuppressed int64
}

/*
New 注册点击指标并启动全部后台分片 goroutine。
所有分片的退出点都在 loop：Close 关闭全部 channel，排空写完后由最后一个退出的分片关闭 done。
任一分片发生 panic 时立即停止接收并关闭其余分片通道，Close 返回该错误。
*/
func New(store Store, logger *slog.Logger, registry *prometheus.Registry, opts Options) *Recorder {
	opts = opts.withDefaults()
	perShardCap := max(1, (opts.Buffer+opts.Shards-1)/opts.Shards)
	shards := make([]chan Click, opts.Shards)
	for i := range shards {
		shards[i] = make(chan Click, perShardCap)
	}
	r := &Recorder{
		store:  store,
		logger: logger,
		shards: shards,
		done:   make(chan struct{}),
		dropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: droppedMetricName,
			Help: "Clicks dropped because the recorder buffer was full.",
		}),
		written: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: writtenMetricName,
			Help: "Clicks included in a store write, by result.",
		}, []string{"result"}),
		stoppedGauge: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: stoppedMetricName,
			Help: "Whether the click recorder background loop stopped unexpectedly due to a panic (1 = stopped).",
		}),
		batchSize:    opts.BatchSize,
		interval:     opts.Interval,
		writeTimeout: opts.WriteTimeout,
	}
	r.activeWorkers.Store(int32(len(shards)))
	// 先取出两个 label，进程一启动 /metrics 里就是 0。没写出过点击时也能看到这条指标。
	r.written.WithLabelValues(resultSuccess)
	r.written.WithLabelValues(resultError)
	r.stoppedGauge.Set(0)
	registry.MustRegister(r.dropped, r.written, r.stoppedGauge)
	for _, ch := range shards {
		go r.loop(ch)
	}
	return r
}

/*
Record 在对应分片缓冲有空位时放入这次点击，满了就计一次 dropped。

LinkID 小于等于 0 直接丢掉，那是调用方的 bug，不是队列满。
At 为零时补上当前 UTC 时间；记录日期以进入队列的时刻为准，不等到写出。
Close 已经开始，或 worker 因 panic 停下时，也不再放入，并且不计入 dropped：
dropped 只表示缓冲满。
*/
func (r *Recorder) Record(c Click) {
	if c.LinkID <= 0 {
		return
	}
	if c.At.IsZero() {
		c.At = time.Now().UTC()
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.stopped {
		return
	}
	ch := r.shards[uint64(c.LinkID)%uint64(len(r.shards))]
	select {
	case ch <- c:
	default:
		r.dropped.Inc()
	}
}

/*
Close 关闭全部分片 channel 并等待排空结束。

可以多次调用。第一次负责关闭，之后的调用只等待已经退出的 goroutine。
并发或重复调用时以第一次的 ctx 为准，后来的 ctx 不会延长排空时限。

ctx 约束 channel 关闭之后的每一批，包括满批和尾部。
已经开始的普通批次继续用自己的 writeTimeout，这里不取消它，
否则关停会把已经交给数据库的点击丢掉。
ctx 到期后仍会等当前在途批次全部结束再返回，避免调用方关掉还在使用的连接池。
*/
func (r *Recorder) Close(ctx context.Context) error {
	r.mu.Lock()
	if !r.stopped {
		r.stopped = true
		// 先赋值再 close。worker 看到 stopped 时，exitCtx 已经写好。
		r.exitCtx = ctx
		for _, ch := range r.shards {
			close(ch)
		}
	}
	r.mu.Unlock()

	select {
	case <-r.done:
		return r.readCloseErr()
	case <-ctx.Done():
	}
	/*
		排空中的批次用的就是这个 ctx，取消后会结束并让所有分片 loop 退出。
		已经开始的普通批次不在这个 ctx 上，这里仍要等它们写完，
		调用方随后才能关连接池。
	*/
	<-r.done
	if closeErr := r.readCloseErr(); closeErr != nil {
		return closeErr
	}
	return fmt.Errorf("close click recorder: %w", ctx.Err())
}

/*
loop 凑满一批，或间隔到了，就写一次。
channel 关闭后，剩下的满批和尾部都用 exitCtx 写出，错误交给 Close。
*/
func (r *Recorder) loop(ch chan Click) {
	defer func() {
		if r.activeWorkers.Add(-1) == 0 {
			close(r.done)
		}
	}()
	defer r.recoverLoop()

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	batch := make([]Click, 0, r.batchSize)
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				r.flush(batch)
				return
			}
			batch = append(batch, c)
			if len(batch) >= r.batchSize {
				r.flush(batch)
				clear(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			r.flush(batch)
			clear(batch)
			batch = batch[:0]
		}
	}
}

/*
recoverLoop 接住任一分片 loop 的 panic。
Store 的实现出了问题也不能把进程打垮。
停掉之后关闭全部 shards，Record 不再往任何分片放：避免无人消费的分片堆满变成假 dropped。
栈在 panic 现场打一次。错误留给 Close，关停时 main 才能知道记录已经停了。
*/
func (r *Recorder) recoverLoop() {
	rec := recover()
	if rec == nil {
		return
	}
	r.mu.Lock()
	if !r.stopped {
		r.stopped = true
		for _, ch := range r.shards {
			close(ch)
		}
	}
	r.mu.Unlock()
	r.stoppedGauge.Set(1)
	err := fmt.Errorf("click recorder panic: %v", rec)
	r.noteCloseErr(err)
	r.logger.Error("click recorder panic", "err", err, "stack", string(debug.Stack()))
}

/*
flush 在正常运行时用独立的超时，不用请求的 ctx：跳转响应结束时，这批点击还没写。
写失败只打日志。停在这一批上重试会让 channel 堆满，后面的点击变成 dropped。

Close 开始之后改用 exitCtx，错误留给 Close 返回，这里不再打日志。
batch 的底层数组在 write 返回后会被 loop 复用；存储必须同步处理完，
不能把切片留到后台。
*/
func (r *Recorder) flush(batch []Click) {
	if len(batch) == 0 {
		return
	}
	baseCtx := r.draining()
	draining := baseCtx != nil
	var cancel context.CancelFunc
	if !draining {
		baseCtx, cancel = context.WithTimeout(context.Background(), r.writeTimeout)
		defer cancel()
	}
	ctx, span := otel.Tracer(clickTracerName).Start(baseCtx, "click.flush",
		trace.WithAttributes(attribute.Int("click.batch_size", len(batch))),
	)
	err := r.write(ctx, batch)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()

	r.observeWrite(len(batch), err)
	if draining {
		r.noteCloseErr(err)
		return
	}
	if err != nil {
		r.logFlushError(ctx, err, len(batch))
	}
}

func (r *Recorder) logFlushError(ctx context.Context, err error, clicks int) {
	now := time.Now()
	r.errMu.Lock()
	if !r.flushErrLast.IsZero() && now.Sub(r.flushErrLast) < flushErrLogInterval {
		r.flushErrSuppressed++
		r.errMu.Unlock()
		return
	}
	suppressed := r.flushErrSuppressed
	r.flushErrSuppressed = 0
	r.flushErrLast = now
	r.errMu.Unlock()
	if suppressed > 0 {
		r.logger.ErrorContext(ctx, "flush clicks", "err", err, "clicks", clicks, "suppressed", suppressed)
		return
	}
	r.logger.ErrorContext(ctx, "flush clicks", "err", err, "clicks", clicks)
}

/*
draining 在 Close 已经开始时返回那一次的 ctx。
还在正常运行时返回 nil。读锁和 Close 的写锁配对，不会读到写了一半的 exitCtx。
*/
func (r *Recorder) draining() context.Context {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.stopped {
		return nil
	}
	return r.exitCtx
}

// noteCloseErr 并发安全地保留排空或 panic 期间的写入错误，供 Close 在收到 done 后读取。
func (r *Recorder) noteCloseErr(err error) {
	if err == nil {
		return
	}
	r.errMu.Lock()
	r.closeErr = errors.Join(r.closeErr, err)
	r.errMu.Unlock()
}

func (r *Recorder) readCloseErr() error {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.closeErr
}

func (r *Recorder) observeWrite(n int, err error) {
	result := resultSuccess
	if err != nil {
		result = resultError
	}
	r.written.WithLabelValues(result).Add(float64(n))
}

// write 把这一批交给存储。聚合和事务由存储实现负责。
func (r *Recorder) write(ctx context.Context, batch []Click) error {
	if len(batch) == 0 {
		return nil
	}
	if err := r.store.RecordClicks(ctx, batch); err != nil {
		return fmt.Errorf("flush clicks: %w", err)
	}
	return nil
}
