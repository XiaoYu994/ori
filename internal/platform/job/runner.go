package job

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	randv2 "math/rand/v2"
	"os"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"ori/internal/platform/logx"
)

const (
	jobTracerName = "ori/job"

	DefaultConcurrency     = 8
	DefaultMaxPerTenant    = 4
	DefaultPollInterval    = 200 * time.Millisecond
	DefaultLeaseDuration   = 30 * time.Second
	DefaultJobTimeout      = 20 * time.Second
	DefaultReapInterval    = 15 * time.Second
	DefaultBaseBackoff     = 2 * time.Second
	DefaultMaxBackoff      = 5 * time.Minute
	DefaultShutdownTimeout = 10 * time.Second
	DefaultMetricsInterval = 5 * time.Second

	processedMetricName           = "ori_jobs_processed_total"
	durationMetricName            = "ori_job_duration_seconds"
	inFlightMetricName            = "ori_jobs_in_flight"
	reapedMetricName              = "ori_jobs_reaped_total"
	oldestPendingAgeName          = "ori_jobs_oldest_pending_age_seconds"
	periodicRunsMetricName        = "ori_periodic_task_runs_total"
	periodicLastSuccessMetricName = "ori_periodic_task_last_success_timestamp_seconds"
	periodicIntervalMetricName    = "ori_periodic_task_interval_seconds"

	resultDone        = "done"
	resultSkipped     = "skipped"
	resultDeferred    = "deferred"
	resultRetry       = "retry"
	resultDead        = "dead"
	resultRequeued    = "requeued"
	resultLeaseLost   = "lease_lost"
	resultCommitError = "commit_error"

	// CommitTimeout 是任务执行结束后写回队列状态的数据库超时上限；配置校验需保证其与 JobTimeout 之和不超过 LeaseDuration。
	CommitTimeout = 5 * time.Second
	// DefaultPeriodicTimeout 是单次周期任务执行的总超时上限，作为配置校验与运行期的单一事实来源。
	DefaultPeriodicTimeout = 30 * time.Second
	reapQueryLimit         = 5 * time.Second
	maxReapBatchesPerTick  = 20
	maxReapedSampleIDs     = 10
	maxClaimErrorBackoff   = 5 * time.Second
	claimErrorLogInterval  = 10 * time.Second
	metricsErrLogInterval  = 30 * time.Second
)

// 覆盖 1ms 到约 65s，适配空 handler 到 5s+ 外部抓取任务耗时。
var jobDurationBuckets = prometheus.ExponentialBuckets(0.001, 2, 17)

/*
Options 控制 Runner 的并发、轮询、租约、退避和周期维护任务。
多数零值字段会填入默认值；MaxPerTenant 为 0 表示不限制单租户并发（LoadWorkerConfig 默认设为 DefaultMaxPerTenant）。
*/
type Options struct {
	WorkerID        string
	Concurrency     int
	MaxPerTenant    int
	PollInterval    time.Duration
	LeaseDuration   time.Duration
	JobTimeout      time.Duration
	ReapInterval    time.Duration
	ReapBatchSize   int
	BaseBackoff     time.Duration
	MaxBackoff      time.Duration
	ShutdownTimeout time.Duration
	MetricsInterval time.Duration
	PeriodicTasks   []PeriodicTask
}

func (o Options) withDefaults() Options {
	if o.WorkerID == "" {
		o.WorkerID = defaultWorkerID()
	}
	if o.Concurrency <= 0 {
		o.Concurrency = DefaultConcurrency
	}
	if o.MaxPerTenant < 0 {
		o.MaxPerTenant = 0
	}
	if o.PollInterval <= 0 {
		o.PollInterval = DefaultPollInterval
	}
	if o.LeaseDuration <= 0 {
		o.LeaseDuration = DefaultLeaseDuration
	}
	if o.JobTimeout <= 0 {
		o.JobTimeout = min(DefaultJobTimeout, o.LeaseDuration)
	}
	if o.ReapInterval <= 0 {
		o.ReapInterval = DefaultReapInterval
	}
	if o.ReapBatchSize <= 0 {
		o.ReapBatchSize = DefaultReapBatchSize
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = DefaultBaseBackoff
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = DefaultMaxBackoff
	}
	if o.MaxBackoff < o.BaseBackoff {
		o.MaxBackoff = o.BaseBackoff
	}
	if o.ShutdownTimeout <= 0 {
		o.ShutdownTimeout = DefaultShutdownTimeout
	}
	if o.MetricsInterval <= 0 {
		o.MetricsInterval = DefaultMetricsInterval
	}
	return o
}

func defaultWorkerID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "worker"
	}
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Sprintf("%s-%d", host, os.Getpid())
	}
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(suffix[:]))
}

/*
Runner 协调后台任务的抢占、并发执行、租约回收、周期维护与优雅退出。

必须用指针：内部持有并发槽位、指标和同步状态。
抢占前先占用空槽位，确保不会把已抢占的任务积压在内存通道里白白消耗租约。
*/
type Runner struct {
	queue    Queue
	handlers map[string]Handler
	kinds    []string
	logger   *slog.Logger
	opts     Options

	processed           *prometheus.CounterVec
	duration            *prometheus.HistogramVec
	inFlight            *prometheus.GaugeVec
	reaped              *prometheus.CounterVec
	oldestPending       *prometheus.GaugeVec
	periodicRuns        *prometheus.CounterVec
	periodicLastSuccess *prometheus.GaugeVec
	periodicInterval    *prometheus.GaugeVec

	mu        sync.Mutex
	seenKinds map[string]struct{}
}

// New 构造 Runner 并将任务指标注册到 registry。registry 为 nil 时跳过注册。
func New(queue Queue, handlers map[string]Handler, logger *slog.Logger, registry *prometheus.Registry, opts Options) *Runner {
	opts = opts.withDefaults()
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	} else {
		logger = slog.New(logx.WrapContext(logger.Handler()))
	}
	copiedHandlers := make(map[string]Handler, len(handlers))
	kinds := make([]string, 0, len(handlers))
	seen := make(map[string]struct{}, len(handlers))
	for kind, h := range handlers {
		if kind == "" || h == nil {
			continue
		}
		copiedHandlers[kind] = h
		kinds = append(kinds, kind)
		seen[kind] = struct{}{}
	}
	slices.Sort(kinds)

	r := &Runner{
		queue:     queue,
		handlers:  copiedHandlers,
		kinds:     kinds,
		logger:    logger,
		opts:      opts,
		seenKinds: seen,
		processed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: processedMetricName,
			Help: "Total number of background jobs processed by kind and result.",
		}, []string{"kind", "result"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    durationMetricName,
			Help:    "Background job execution duration in seconds by kind.",
			Buckets: jobDurationBuckets,
		}, []string{"kind"}),
		inFlight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: inFlightMetricName,
			Help: "Current number of in-flight background jobs by kind.",
		}, []string{"kind"}),
		reaped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: reapedMetricName,
			Help: "Total number of expired background job leases reaped by kind.",
		}, []string{"kind"}),
		oldestPending: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: oldestPendingAgeName,
			Help: "Age in seconds of the oldest pending background job by kind.",
		}, []string{"kind"}),
		periodicRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: periodicRunsMetricName,
			Help: "Total number of periodic maintenance task runs by task and result.",
		}, []string{"task", "result"}),
		periodicLastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: periodicLastSuccessMetricName,
			Help: "Unix timestamp in seconds of the last successful run of each periodic maintenance task.",
		}, []string{"task"}),
		periodicInterval: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: periodicIntervalMetricName,
			Help: "Configured execution interval in seconds of each periodic maintenance task.",
		}, []string{"task"}),
	}

	// 预热已知 kind 与周期任务的零值序列，启动后 /metrics 就能直接看到，保证 Prometheus increase() 首次故障即可触发告警。
	for kind := range copiedHandlers {
		for _, res := range []string{resultDone, resultSkipped, resultRetry, resultDead, resultLeaseLost, resultCommitError} {
			r.processed.WithLabelValues(kind, res)
		}
		r.inFlight.WithLabelValues(kind).Set(0)
		r.oldestPending.WithLabelValues(kind).Set(0)
		r.reaped.WithLabelValues(kind)
	}
	for _, task := range opts.PeriodicTasks {
		if task.Run == nil || task.Interval <= 0 || task.Name == "" {
			continue
		}
		for _, res := range []string{"success", "error", "panic"} {
			r.periodicRuns.WithLabelValues(task.Name, res)
		}
		r.periodicLastSuccess.WithLabelValues(task.Name).Set(0)
		r.periodicInterval.WithLabelValues(task.Name).Set(task.Interval.Seconds())
	}
	if registry != nil {
		registry.MustRegister(
			r.processed,
			r.duration,
			r.inFlight,
			r.reaped,
			r.oldestPending,
			r.periodicRuns,
			r.periodicLastSuccess,
			r.periodicInterval,
		)
	}
	return r
}

/*
Run 启动轮询抢占、租约回收、指标采样与周期维护任务，直到 ctx 取消并排空在途任务。

ctx 取消后不再抢占新任务，给在途任务最多 ShutdownTimeout 完成执行并写回状态；
超时后取消在途任务的 context 并等待全部 goroutine 退出再返回，确保调用方随后关闭
数据库连接池时不会打断正在收尾的协程。
*/
func (r *Runner) Run(ctx context.Context) error {
	r.logger.Info("worker started",
		"worker_id", r.opts.WorkerID,
		"concurrency", r.opts.Concurrency,
		"max_per_tenant", r.opts.MaxPerTenant,
		"kinds", r.kinds,
	)

	inFlightCtx, cancelInFlight := context.WithCancel(context.Background())
	defer cancelInFlight()

	var (
		bgWG     sync.WaitGroup
		workerWG sync.WaitGroup
	)

	bgWG.Go(func() { r.reapLoop(ctx) })
	bgWG.Go(func() { r.metricsLoop(ctx) })
	for _, task := range r.opts.PeriodicTasks {
		if task.Run == nil || task.Interval <= 0 {
			continue
		}
		bgWG.Go(func() { r.periodicLoop(ctx, task) })
	}

	// sem 的容量等于最大并发数；只有拿到空槽位才向数据库抢占对应条数。
	sem := make(chan struct{}, r.opts.Concurrency)
	r.pollLoop(ctx, inFlightCtx, sem, &workerWG)

	r.logger.Info("worker stopping, waiting for in-flight jobs", "timeout", r.opts.ShutdownTimeout)

	// 从进入停机排空那一刻起计总超时，统一约束后台周期协程（bgWG）与在途任务（workerWG），
	// 避免某个长周期任务阻塞 bgWG.Wait() 导致停机超时计时器迟迟无法启动。
	drained := make(chan struct{})
	go func() {
		bgWG.Wait()
		workerWG.Wait()
		close(drained)
	}()

	timer := time.NewTimer(r.opts.ShutdownTimeout)
	defer timer.Stop()

	var shutdownErr error
	select {
	case <-drained:
	case <-timer.C:
		shutdownErr = fmt.Errorf("worker shutdown: %w", context.DeadlineExceeded)
		r.logger.Warn("worker shutdown timeout reached, canceling in-flight jobs")
		cancelInFlight()
		<-drained
	}

	r.logger.Info("worker stopped", "worker_id", r.opts.WorkerID)
	return shutdownErr
}

func (r *Runner) pollLoop(ctx, inFlightCtx context.Context, sem chan struct{}, wg *sync.WaitGroup) {
	if len(r.kinds) == 0 {
		<-ctx.Done()
		return
	}

	timer := time.NewTimer(0)
	defer timer.Stop()

	/*
		slotFreed 在任意在途任务提交终态并归还信号量后发非阻塞唤醒信号：
		单租户积压且 MaxPerTenant < Concurrency 时，单次 Claim 受单租户上限截断返回 len(jobs) < slots，
		若仅依赖 PollInterval 休眠会把单租户吞吐锁死在 MaxPerTenant / PollInterval。
		仅在无抢占错误退避时监听 slotFreed，确保数据库故障退避不被在途任务收尾打断。
	*/
	slotFreed := make(chan struct{}, 1)

	var claimErrBackoff time.Duration
	claimErrThrottle := logx.NewThrottler(claimErrorLogInterval)

	for {
		var wakeCh <-chan struct{}
		if claimErrBackoff == 0 {
			wakeCh = slotFreed
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-wakeCh:
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}

		// 在获取槽位与抢占前清空已到达的释放信号；抢占期间及之后新释放的槽位保留在缓冲中，保证不丢唤醒。
		drainSignal(slotFreed)

		slots := acquireAvailable(sem, r.opts.Concurrency)
		if slots == 0 {
			timer.Reset(r.opts.PollInterval)
			continue
		}

		claimCtx, claimCancel := context.WithTimeout(ctx, reapQueryLimit)
		jobs, err := r.queue.Claim(claimCtx, ClaimParams{
			Kinds:        r.kinds,
			Limit:        slots,
			MaxPerTenant: r.opts.MaxPerTenant,
			Lease:        r.opts.LeaseDuration,
			LockedBy:     r.opts.WorkerID,
		})
		claimCancel()
		if err != nil {
			releaseSlots(sem, slots)
			if ctx.Err() != nil {
				return
			}
			if claimErrBackoff == 0 {
				claimErrBackoff = r.opts.PollInterval
			} else {
				claimErrBackoff = min(claimErrBackoff*2, max(maxClaimErrorBackoff, r.opts.PollInterval))
			}
			if allowed, suppressed := claimErrThrottle.Allow(); allowed {
				attrs := []any{"err", err, "backoff", claimErrBackoff}
				if suppressed > 0 {
					attrs = append(attrs, "suppressed", suppressed)
				}
				r.logger.Error("claim jobs", attrs...)
			}
			timer.Reset(claimErrBackoff)
			continue
		}
		claimErrBackoff = 0

		if len(jobs) < slots {
			releaseSlots(sem, slots-len(jobs))
		}
		for _, j := range jobs {
			wg.Go(func() {
				defer func() {
					<-sem
					notifySlotFreed(slotFreed)
				}()
				r.executeJob(inFlightCtx, j)
			})
		}

		// 满批说明队列里可能还有积压，立刻复探；未满批按 PollInterval 兜底休眠，期间若有任务释放槽位会经 slotFreed 立刻唤醒。
		if len(jobs) == slots {
			timer.Reset(0)
		} else {
			timer.Reset(r.opts.PollInterval)
		}
	}
}

func notifySlotFreed(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func drainSignal(ch <-chan struct{}) {
	select {
	case <-ch:
	default:
	}
}

func acquireAvailable(sem chan struct{}, maxSlots int) int {
	n := 0
	for n < maxSlots {
		select {
		case sem <- struct{}{}:
			n++
		default:
			return n
		}
	}
	return n
}

func releaseSlots(sem chan struct{}, n int) {
	for range n {
		<-sem
	}
}

func (r *Runner) executeJob(parentCtx context.Context, j Job) {
	r.inFlight.WithLabelValues(j.Kind).Inc()
	defer r.inFlight.WithLabelValues(j.Kind).Dec()

	baseCtx, jobEv := logx.WithJobEvent(logx.WithJob(parentCtx, j.ID, j.Kind, jobTenantID(j)))
	execCtx, span, sourceTraceID := startJobSpan(baseCtx, j)
	defer span.End()

	start := time.Now()
	panicked, panicStack, err := r.invokeHandler(execCtx, j)
	dur := time.Since(start)
	r.duration.WithLabelValues(j.Kind).Observe(dur.Seconds())

	// 回写结果脱离 inFlightCtx 的普通取消，给数据库短超时收尾，同时保留任务关联字段与 trace span。
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(execCtx), CommitTimeout)
	defer cancel()

	switch {
	case err == nil:
		if cerr := r.queue.Complete(commitCtx, j.ID, r.opts.WorkerID, j.LockVersion); cerr != nil {
			r.handleCommitError(commitCtx, span, "complete job", j, dur, jobEv, sourceTraceID, panicked, panicStack, cerr)
			return
		}
		span.SetAttributes(attribute.String("ori.job.result", resultDone))
		r.processed.WithLabelValues(j.Kind, resultDone).Inc()
		r.emitJobLog(commitCtx, j, jobEv, jobLogSummary{
			level:         slog.LevelInfo,
			result:        resultDone,
			dur:           dur,
			sourceTraceID: sourceTraceID,
		})

	case IsSkipped(err):
		if cerr := r.queue.Complete(commitCtx, j.ID, r.opts.WorkerID, j.LockVersion); cerr != nil {
			r.handleCommitError(commitCtx, span, "complete skipped job", j, dur, jobEv, sourceTraceID, panicked, panicStack, cerr)
			return
		}
		span.SetAttributes(attribute.String("ori.job.result", resultSkipped))
		r.processed.WithLabelValues(j.Kind, resultSkipped).Inc()
		r.emitJobLog(commitCtx, j, jobEv, jobLogSummary{
			level:         slog.LevelInfo,
			result:        resultSkipped,
			dur:           dur,
			skipReason:    skipReason(err),
			sourceTraceID: sourceTraceID,
		})

	case isDeferred(err):
		delay, _ := DeferDelay(err)
		if rerr := r.queue.Retry(commitCtx, RetryParams{
			ID:             j.ID,
			LockedBy:       r.opts.WorkerID,
			LockVersion:    j.LockVersion,
			Delay:          delay,
			LastError:      err.Error(),
			ConsumeAttempt: false,
		}); rerr != nil {
			r.handleCommitError(commitCtx, span, "defer job", j, dur, jobEv, sourceTraceID, panicked, panicStack, rerr)
			return
		}
		span.SetAttributes(attribute.String("ori.job.result", resultRetry))
		r.processed.WithLabelValues(j.Kind, resultRetry).Inc()
		r.emitJobLog(commitCtx, j, jobEv, jobLogSummary{
			level:         slog.LevelDebug,
			result:        resultDeferred,
			dur:           dur,
			delay:         delay,
			hasDelay:      true,
			sourceTraceID: sourceTraceID,
		})

	case !panicked && parentCtx.Err() != nil && !IsPermanent(err):
		if rerr := r.queue.Retry(commitCtx, RetryParams{
			ID:             j.ID,
			LockedBy:       r.opts.WorkerID,
			LockVersion:    j.LockVersion,
			Delay:          0,
			LastError:      "worker shutdown canceled in-flight job",
			ConsumeAttempt: false,
		}); rerr != nil {
			r.handleCommitError(commitCtx, span, "requeue job on shutdown", j, dur, jobEv, sourceTraceID, panicked, panicStack, rerr)
			return
		}
		span.SetAttributes(attribute.String("ori.job.result", resultRetry))
		r.processed.WithLabelValues(j.Kind, resultRetry).Inc()
		r.emitJobLog(commitCtx, j, jobEv, jobLogSummary{
			level:         slog.LevelWarn,
			result:        resultRequeued,
			dur:           dur,
			sourceTraceID: sourceTraceID,
		})

	case IsPermanent(err) || j.Attempts >= j.MaxAttempts:
		if derr := r.queue.Dead(commitCtx, j.ID, r.opts.WorkerID, j.LockVersion, err.Error()); derr != nil {
			r.handleCommitError(commitCtx, span, "mark job dead", j, dur, jobEv, sourceTraceID, panicked, panicStack, derr)
			return
		}
		span.SetAttributes(attribute.String("ori.job.result", resultDead))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		r.processed.WithLabelValues(j.Kind, resultDead).Inc()
		// 无论是否 panic，任务彻底进入死信（不再重试）均升级为 ERROR，避免按 level=ERROR 排障时漏掉死信任务。
		r.emitJobLog(commitCtx, j, jobEv, jobLogSummary{
			level:         slog.LevelError,
			result:        resultDead,
			dur:           dur,
			err:           err,
			panicked:      panicked,
			stack:         panicStack,
			sourceTraceID: sourceTraceID,
		})

	default:
		delay, customDelay := RetryAfterDelay(err)
		if !customDelay {
			delay = Backoff(j.Attempts, r.opts.BaseBackoff, r.opts.MaxBackoff)
		}
		if rerr := r.queue.Retry(commitCtx, RetryParams{
			ID:             j.ID,
			LockedBy:       r.opts.WorkerID,
			LockVersion:    j.LockVersion,
			Delay:          delay,
			LastError:      err.Error(),
			ConsumeAttempt: true,
		}); rerr != nil {
			r.handleCommitError(commitCtx, span, "retry job", j, dur, jobEv, sourceTraceID, panicked, panicStack, rerr)
			return
		}
		span.SetAttributes(attribute.String("ori.job.result", resultRetry))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		r.processed.WithLabelValues(j.Kind, resultRetry).Inc()
		r.emitJobLog(commitCtx, j, jobEv, jobLogSummary{
			level:         failureLogLevel(panicked),
			result:        resultRetry,
			dur:           dur,
			delay:         delay,
			hasDelay:      true,
			err:           err,
			panicked:      panicked,
			stack:         panicStack,
			sourceTraceID: sourceTraceID,
		})
	}
}

func startJobSpan(ctx context.Context, j Job) (context.Context, trace.Span, string) {
	attrs := make([]attribute.KeyValue, 0, 5)
	attrs = append(attrs,
		attribute.Int64("ori.job.id", j.ID),
		attribute.String("ori.job.kind", j.Kind),
		attribute.Int("ori.job.attempt", j.Attempts),
	)
	if tid := jobTenantID(j); tid > 0 {
		attrs = append(attrs, attribute.Int64("ori.tenant_id", tid))
	}

	spanOpts := []trace.SpanStartOption{
		trace.WithNewRoot(),
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(attrs...),
	}
	var sourceTraceID string
	if j.Traceparent != "" {
		extracted := propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{"traceparent": j.Traceparent})
		if producerSC := trace.SpanContextFromContext(extracted); producerSC.IsValid() {
			sourceTraceID = producerSC.TraceID().String()
			spanOpts = append(spanOpts,
				trace.WithLinks(trace.Link{SpanContext: producerSC}),
				trace.WithAttributes(attribute.String("ori.job.source_trace_id", sourceTraceID)),
			)
		}
	}
	spanCtx, span := otel.Tracer(jobTracerName).Start(ctx, "job.process "+j.Kind, spanOpts...)
	return spanCtx, span, sourceTraceID
}

type jobLogSummary struct {
	level         slog.Level
	result        string
	dur           time.Duration
	delay         time.Duration
	hasDelay      bool
	skipReason    string
	op            string
	leaseLost     bool
	panicked      bool
	stack         string
	sourceTraceID string
	err           error
}

func failureLogLevel(panicked bool) slog.Level {
	if panicked {
		return slog.LevelError
	}
	return slog.LevelWarn
}

/*
handleCommitError 统一记录任务终态回写失败的指标、Span 与日志。

为什么将 ErrLeaseLost 记为 lease_lost 而非 commit_error：
  - ErrLeaseLost 表示租约已过期并被 Reaper 回收，陈旧回写被 Fencing Token 正常拦截，数据库本身未故障；
    若将其混入 result="commit_error"，单次慢任务失守就会立刻误报 Critical 级 OriJobCommitErrors 告警
    （租约频繁超时已有 OriJobReapedSpike 告警覆盖）。
  - 其他回写失败属于真实数据库或连接池异常，递增 result="commit_error" 触发 OriJobCommitErrors。
*/
func (r *Runner) handleCommitError(ctx context.Context, span trace.Span, op string, j Job, dur time.Duration, jobEv *logx.JobEvent, sourceTraceID string, panicked bool, panicStack string, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	leaseLost := errors.Is(err, ErrLeaseLost)
	metricResult := resultCommitError
	level := slog.LevelError
	if leaseLost {
		metricResult = resultLeaseLost
		if !panicked {
			level = slog.LevelWarn
		}
	}
	span.SetAttributes(attribute.String("ori.job.result", metricResult))
	r.processed.WithLabelValues(j.Kind, metricResult).Inc()
	r.emitJobLog(ctx, j, jobEv, jobLogSummary{
		level:         level,
		result:        metricResult,
		dur:           dur,
		op:            op,
		leaseLost:     leaseLost,
		panicked:      panicked,
		stack:         panicStack,
		sourceTraceID: sourceTraceID,
		err:           err,
	})
}

func (r *Runner) emitJobLog(ctx context.Context, j Job, jobEv *logx.JobEvent, s jobLogSummary) {
	if !r.logger.Enabled(ctx, s.level) {
		return
	}
	extra := jobEv.Attrs()
	attrs := make([]slog.Attr, 0, 13+len(extra))
	attrs = append(attrs,
		slog.String("result", s.result),
		slog.Float64("duration_ms", durationMillis(s.dur)),
		slog.Int("attempts", j.Attempts),
		slog.Int("max_attempts", j.MaxAttempts),
		slog.String("worker_id", r.opts.WorkerID),
	)
	if s.sourceTraceID != "" {
		attrs = append(attrs, slog.String("source_trace_id", s.sourceTraceID))
	}
	if s.hasDelay {
		attrs = append(attrs, slog.Duration("delay", s.delay))
	}
	if s.skipReason != "" {
		attrs = append(attrs, slog.String("skip_reason", s.skipReason))
	}
	if s.op != "" {
		attrs = append(attrs, slog.String("op", s.op))
	}
	if s.leaseLost {
		attrs = append(attrs, slog.Int64("lock_version", j.LockVersion))
	}
	if s.panicked {
		attrs = append(attrs, slog.Bool("panic", true))
		if s.stack != "" {
			attrs = append(attrs, slog.String("stack", s.stack))
		}
	}
	if s.err != nil {
		attrs = append(attrs, slog.Any("err", s.err))
	}
	for _, a := range extra {
		if !isReservedJobLogKey(a.Key) {
			attrs = append(attrs, a)
		}
	}
	r.logger.LogAttrs(ctx, s.level, "job", attrs...)
}

func isReservedJobLogKey(key string) bool {
	switch key {
	case "", "result", "duration_ms", "attempts", "max_attempts", "worker_id", "source_trace_id",
		"delay", "skip_reason", "op", "lock_version", "panic", "stack", "err",
		"job_id", "job_kind", "tenant_id", "trace_id", "span_id", "trace_sampled":
		return true
	default:
		return false
	}
}

func skipReason(err error) string {
	if se, ok := errors.AsType[skipError](err); ok {
		return se.reason
	}
	return ""
}

func durationMillis(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}

func jobTenantID(j Job) int64 {
	if j.TenantID == nil {
		return 0
	}
	return *j.TenantID
}

func isDeferred(err error) bool {
	_, ok := DeferDelay(err)
	return ok
}

/*
invokeHandler 在独立超时和 recover 保护下执行任务处理器。
handler panic 不会拖垮整个 worker 进程，而是转换成普通错误并携带栈帧交由单条 Canonical Job Completion Log 输出。
*/
func (r *Runner) invokeHandler(execCtx context.Context, j Job) (panicked bool, stack string, err error) {
	handler, ok := r.handlers[j.Kind]
	if !ok {
		// 纵深防御：正常情况 Claim 已按 r.kinds 过滤；若自定义队列越界返回未知 kind，
		// 走可重试错误按退避与 MaxAttempts 兜底，绝不绕过重试直接秒杀进 dead。
		return false, "", fmt.Errorf("unknown job kind %q", j.Kind)
	}

	jobCtx, cancel := context.WithTimeout(execCtx, r.opts.JobTimeout)
	defer cancel()

	defer func() {
		if rec := recover(); rec != nil {
			panicked = true
			stack = string(debug.Stack())
			err = fmt.Errorf("handler panic: %v", rec)
		}
	}()
	return false, "", handler(jobCtx, j)
}

func (r *Runner) reapLoop(ctx context.Context) {
	ticker := time.NewTicker(r.opts.ReapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.reapOnce(ctx)
		}
	}
}

func (r *Runner) reapOnce(ctx context.Context) {
	totalReaped := 0
	deadCount := 0
	var byKind map[string]int
	var sampleIDs []int64
	for range maxReapBatchesPerTick {
		if ctx.Err() != nil {
			break
		}
		qctx, cancel := context.WithTimeout(ctx, reapQueryLimit)
		records, err := r.queue.ReapExpired(qctx, r.opts.BaseBackoff, r.opts.ReapBatchSize)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				r.logger.Error("reap expired jobs", "err", err)
			}
			break
		}
		for _, rec := range records {
			r.reaped.WithLabelValues(rec.Kind).Inc()
			if byKind == nil {
				byKind = make(map[string]int)
			}
			byKind[rec.Kind]++
			if rec.ID > 0 && len(sampleIDs) < maxReapedSampleIDs {
				sampleIDs = append(sampleIDs, rec.ID)
			}
			if rec.Status == StatusDead {
				deadCount++
				r.processed.WithLabelValues(rec.Kind, resultDead).Inc()
			}
		}
		totalReaped += len(records)
		if len(records) < r.opts.ReapBatchSize {
			break
		}
	}
	if totalReaped > 0 {
		attrs := make([]any, 0, 8)
		attrs = append(attrs, "count", totalReaped, "dead", deadCount, "by_kind", byKind)
		if len(sampleIDs) > 0 {
			attrs = append(attrs, "sample_job_ids", sampleIDs)
		}
		r.logger.Warn("reaped expired job leases", attrs...)
	}
}

func (r *Runner) metricsLoop(ctx context.Context) {
	errThrottle := logx.NewThrottler(metricsErrLogInterval)
	r.refreshOldestPending(ctx, errThrottle)

	ticker := time.NewTicker(r.opts.MetricsInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.refreshOldestPending(ctx, errThrottle)
		}
	}
}

func (r *Runner) refreshOldestPending(ctx context.Context, errThrottle *logx.Throttler) {
	qctx, cancel := context.WithTimeout(ctx, reapQueryLimit)
	defer cancel()

	ages, err := r.queue.OldestPendingAges(qctx)
	if err != nil {
		if ctx.Err() == nil {
			if allowed, suppressed := errThrottle.Allow(); allowed {
				if suppressed > 0 {
					r.logger.Warn("refresh oldest pending job age", "err", err, "suppressed", suppressed)
				} else {
					r.logger.Warn("refresh oldest pending job age", "err", err)
				}
			}
		}
		return
	}

	r.mu.Lock()
	for kind := range ages {
		r.seenKinds[kind] = struct{}{}
	}
	for kind := range r.seenKinds {
		r.oldestPending.WithLabelValues(kind).Set(ages[kind].Seconds())
	}
	r.mu.Unlock()
}

func (r *Runner) periodicLoop(ctx context.Context, task PeriodicTask) {
	if task.RunOnStart {
		if ctx.Err() != nil {
			return
		}
		r.runPeriodicTask(ctx, task)
		if ctx.Err() != nil {
			return
		}
	}

	// 启动首次执行在 [Interval/2, Interval) 内均匀抖动，避免多副本同频启动对齐惊群。
	firstDelay := task.Interval
	if half := task.Interval / 2; half > 0 {
		firstDelay = half + randv2.N(task.Interval-half)
	}
	timer := time.NewTimer(firstDelay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return
	case <-timer.C:
		r.runPeriodicTask(ctx, task)
	}

	ticker := time.NewTicker(task.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.runPeriodicTask(ctx, task)
		}
	}
}

func (r *Runner) runPeriodicTask(ctx context.Context, task PeriodicTask) {
	tctx, cancel := context.WithTimeout(ctx, DefaultPeriodicTimeout)
	defer cancel()
	tctx, jobEv := logx.WithJobEvent(tctx)

	start := time.Now()
	defer func() {
		if rec := recover(); rec != nil {
			if task.Name != "" {
				r.periodicRuns.WithLabelValues(task.Name, "panic").Inc()
			}
			r.logger.Error("periodic task panic",
				"task", task.Name, "duration_ms", durationMillis(time.Since(start)), "panic", rec, "stack", string(debug.Stack()))
		}
	}()

	n, err := task.Run(tctx)
	durMs := durationMillis(time.Since(start))
	if err != nil {
		if ctx.Err() == nil {
			if task.Name != "" {
				r.periodicRuns.WithLabelValues(task.Name, "error").Inc()
			}
			attrs := appendPeriodicExtraAttrs([]slog.Attr{
				slog.String("task", task.Name),
				slog.Float64("duration_ms", durMs),
				slog.Any("err", err),
			}, jobEv.Attrs())
			r.logger.LogAttrs(tctx, slog.LevelError, "periodic task failed", attrs...)
		}
		return
	}
	if task.Name != "" {
		r.periodicRuns.WithLabelValues(task.Name, "success").Inc()
		r.periodicLastSuccess.WithLabelValues(task.Name).Set(float64(time.Now().Unix()))
	}
	if n > 0 {
		attrs := appendPeriodicExtraAttrs([]slog.Attr{
			slog.String("task", task.Name),
			slog.Int64("affected", n),
			slog.Float64("duration_ms", durMs),
		}, jobEv.Attrs())
		r.logger.LogAttrs(tctx, slog.LevelInfo, "periodic task completed", attrs...)
	}
}

func appendPeriodicExtraAttrs(base, extra []slog.Attr) []slog.Attr {
	if len(extra) == 0 {
		return base
	}
	attrs := make([]slog.Attr, len(base), len(base)+len(extra))
	copy(attrs, base)
	for _, a := range extra {
		if !isReservedPeriodicLogKey(a.Key) {
			attrs = append(attrs, a)
		}
	}
	return attrs
}

func isReservedPeriodicLogKey(key string) bool {
	switch key {
	case "", "task", "affected", "duration_ms", "err", "panic", "stack":
		return true
	default:
		return false
	}
}
