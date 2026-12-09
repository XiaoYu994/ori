package bulkimport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/platform/events"
	"ori/internal/platform/job"
	"ori/internal/platform/logx"
	"ori/internal/tenant"
)

const (
	defaultDeferDelay      = 50 * time.Millisecond
	defaultCleanupInterval = 10 * time.Minute
	defaultCleanupBatch    = 200

	jobsMetricName = "ori_bulk_import_jobs_total"
	rowsMetricName = "ori_bulk_import_rows_total"
)

// WorkerStore 定义 link.bulk_import 后台处理器所需的持久化能力，由 *Store 实现。
type WorkerStore interface {
	GetImportJobForWorker(ctx context.Context, jobID int64) (ImportJob, []byte, error)
	ProcessChunk(ctx context.Context, tenantID, jobID int64, chunk []ParsedRow, isFinalChunk bool, now time.Time) (ImportJob, ChunkOutcome, error)
	FailImportJob(ctx context.Context, tenantID, jobID int64, errMsg string) (ImportJob, bool, error)
}

// CleanupStore 定义 stale/expired 导入作业周期维护任务所需的仓储能力。
type CleanupStore interface {
	CleanupStaleImportJobs(ctx context.Context, staleBefore time.Time, limit int) (int64, error)
	CleanupExpiredImportJobs(ctx context.Context, expiredBefore time.Time, limit int) (int64, error)
}

// WorkerHandlerOptions 配置 CSV 批量导入 worker 的分块节奏、SSE 通知与 Prometheus 指标。
type WorkerHandlerOptions struct {
	Store           WorkerStore
	Events          events.Publisher
	ChunkSize       int
	MaxChunksPerRun int
	DeferDelay      time.Duration
	Registry        *prometheus.Registry
	Logger          *slog.Logger
	Now             func() time.Time
}

type workerMetrics struct {
	jobs *prometheus.CounterVec
	rows *prometheus.CounterVec
}

func newWorkerMetrics(registry *prometheus.Registry) *workerMetrics {
	m := &workerMetrics{
		jobs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: jobsMetricName,
			Help: "Total number of bulk CSV link import jobs finished by terminal status.",
		}, []string{"status"}),
		rows: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: rowsMetricName,
			Help: "Total number of processed bulk CSV link import rows by outcome.",
		}, []string{"outcome"}),
	}
	for _, st := range []string{"completed", "failed", "skipped"} {
		m.jobs.WithLabelValues(st)
	}
	for _, out := range []string{"succeeded", "failed"} {
		m.rows.WithLabelValues(out)
	}
	if registry != nil {
		registry.MustRegister(m.jobs, m.rows)
	}
	return m
}

/*
NewWorkerHandler 构造消费 link.bulk_import 任务的 job.Handler：
1. 从 import_jobs 回表读取最新断点（last_processed_row）与 source_csv，若任务已终态或不存在则返回 job.Skip；
2. 每次最多连续处理 MaxChunksPerRun（默认 10）个 200 行分块并推送 progress SSE；仍有剩余行时返回 job.Defer 让渡租约不消耗重试次数；
3. 全部分块完成或遇不可恢复永久错误时更新终态、发 completed/failed SSE 并记录指标。
*/
func NewWorkerHandler(opts WorkerHandlerOptions) job.Handler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	maxChunks := opts.MaxChunksPerRun
	if maxChunks <= 0 {
		maxChunks = MaxChunksPerWorkerRun
	}
	deferDelay := opts.DeferDelay
	if deferDelay <= 0 {
		deferDelay = defaultDeferDelay
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	metrics := newWorkerMetrics(opts.Registry)

	return job.JSONHandler(func(ctx context.Context, j job.Job, p JobPayload) error {
		if opts.Store == nil {
			return job.Permanent(errors.New("bulkimport worker store is nil"))
		}
		if p.ImportJobID <= 0 || p.TenantID <= 0 {
			return job.Permanent(errors.New("link.bulk_import payload missing import_job_id or tenant_id"))
		}
		logx.AddJobAttrs(ctx, slog.Int64("import_job_id", p.ImportJobID))

		cur, rawCSV, err := opts.Store.GetImportJobForWorker(ctx, p.ImportJobID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				metrics.jobs.WithLabelValues("skipped").Inc()
				return job.Skip("import job not found")
			}
			failJobOnFinalAttempt(ctx, opts.Store, opts.Events, logger, metrics, ImportJob{ID: p.ImportJobID, TenantID: p.TenantID}, j, err)
			return err
		}
		logx.AddJobAttrs(ctx, slog.Int("total_rows", cur.TotalRows))
		if cur.TenantID != p.TenantID {
			return job.Permanent(errors.New("import job tenant mismatch"))
		}
		if cur.Status.Terminal() {
			metrics.jobs.WithLabelValues("skipped").Inc()
			return job.Skip("import job already terminal")
		}

		rows, parseErr := ParseCSV(rawCSV)
		if parseErr == nil && len(rows) != cur.TotalRows {
			parseErr = fmt.Errorf("%w: parsed row count (%d) does not match job total_rows (%d)", ErrInvalidCSV, len(rows), cur.TotalRows)
		}
		if parseErr != nil {
			failedJob, transitioned, failErr := opts.Store.FailImportJob(ctx, cur.TenantID, cur.ID, parseErr.Error())
			if failErr != nil {
				return failErr
			}
			if transitioned {
				metrics.jobs.WithLabelValues("failed").Inc()
				publishImportEvent(ctx, opts.Events, logger, events.EventLinkBulkImportFailed, failedJob)
			}
			return job.Permanent(parseErr)
		}

		offset := 0
		for offset < len(rows) && rows[offset].RowNumber <= cur.LastProcessedRow {
			offset++
		}

		if offset >= len(rows) {
			updated, outcome, finErr := opts.Store.ProcessChunk(ctx, cur.TenantID, cur.ID, nil, true, nowFn().UTC())
			if finErr != nil {
				return handleChunkError(ctx, opts.Store, opts.Events, logger, metrics, cur, j, finErr)
			}
			logx.AddJobAttrs(ctx,
				slog.Int("processed_rows", updated.ProcessedRows),
				slog.Int("succeeded_rows", updated.SucceededRows),
				slog.Int("failed_rows", updated.FailedRows),
			)
			recordOutcomeMetrics(metrics, updated, outcome)
			publishImportTerminalOrProgress(ctx, opts.Events, logger, updated, outcome)
			return nil
		}

		for chunkIdx := 0; chunkIdx < maxChunks && offset < len(rows); chunkIdx++ {
			end := min(offset+chunkSize, len(rows))
			isFinal := end == len(rows)

			updated, outcome, chunkErr := opts.Store.ProcessChunk(ctx, cur.TenantID, cur.ID, rows[offset:end], isFinal, nowFn().UTC())
			if chunkErr != nil {
				return handleChunkError(ctx, opts.Store, opts.Events, logger, metrics, cur, j, chunkErr)
			}
			logx.AddJobAttrs(ctx,
				slog.Int("processed_rows", updated.ProcessedRows),
				slog.Int("succeeded_rows", updated.SucceededRows),
				slog.Int("failed_rows", updated.FailedRows),
			)
			recordOutcomeMetrics(metrics, updated, outcome)
			publishImportTerminalOrProgress(ctx, opts.Events, logger, updated, outcome)

			if updated.Status.Terminal() {
				return nil
			}
			offset = end
		}

		if offset < len(rows) {
			return job.Defer(deferDelay, "more bulk import chunks remaining")
		}
		return nil
	})
}

func handleChunkError(
	ctx context.Context,
	store WorkerStore,
	pub events.Publisher,
	logger *slog.Logger,
	metrics *workerMetrics,
	cur ImportJob,
	j job.Job,
	err error,
) error {
	if errors.Is(err, ErrNotFound) {
		metrics.jobs.WithLabelValues("skipped").Inc()
		return job.Skip("import job not found")
	}
	if errors.Is(err, tenant.ErrNotFound) || errors.Is(err, ErrInvalidCSV) {
		failedJob, transitioned, failErr := store.FailImportJob(ctx, cur.TenantID, cur.ID, err.Error())
		if failErr != nil {
			return failErr
		}
		if transitioned {
			metrics.jobs.WithLabelValues("failed").Inc()
			publishImportEvent(ctx, pub, logger, events.EventLinkBulkImportFailed, failedJob)
		}
		return job.Permanent(err)
	}
	failJobOnFinalAttempt(ctx, store, pub, logger, metrics, cur, j, err)
	return err
}

func failJobOnFinalAttempt(
	ctx context.Context,
	store WorkerStore,
	pub events.Publisher,
	logger *slog.Logger,
	metrics *workerMetrics,
	cur ImportJob,
	j job.Job,
	err error,
) {
	if j.MaxAttempts <= 0 || j.Attempts < j.MaxAttempts {
		return
	}
	// 停机取消场景由 job runner 重放任务，不能将导入任务提前标记为 failed。
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	failedJob, transitioned, failErr := store.FailImportJob(failCtx, cur.TenantID, cur.ID, err.Error())
	if failErr != nil {
		logger.WarnContext(ctx, "bulk import final attempt failed to mark job failed",
			slog.Int64("import_job_id", cur.ID),
			slog.Any("err", failErr),
		)
		return
	}
	if transitioned {
		metrics.jobs.WithLabelValues("failed").Inc()
		publishImportEvent(failCtx, pub, logger, events.EventLinkBulkImportFailed, failedJob)
	}
}

func recordOutcomeMetrics(metrics *workerMetrics, updated ImportJob, outcome ChunkOutcome) {
	if outcome.Succeeded > 0 {
		metrics.rows.WithLabelValues("succeeded").Add(float64(outcome.Succeeded))
	}
	if outcome.Failed > 0 {
		metrics.rows.WithLabelValues("failed").Add(float64(outcome.Failed))
	}
	if outcome.Transitioned {
		switch updated.Status {
		case StatusCompleted:
			metrics.jobs.WithLabelValues("completed").Inc()
		case StatusFailed:
			metrics.jobs.WithLabelValues("failed").Inc()
		}
	}
}

func publishImportTerminalOrProgress(ctx context.Context, pub events.Publisher, logger *slog.Logger, j ImportJob, outcome ChunkOutcome) {
	switch j.Status {
	case StatusCompleted:
		if outcome.Transitioned {
			publishImportEvent(ctx, pub, logger, events.EventLinkBulkImportCompleted, j)
		}
	case StatusFailed:
		if outcome.Transitioned {
			publishImportEvent(ctx, pub, logger, events.EventLinkBulkImportFailed, j)
		}
	default:
		publishImportEvent(ctx, pub, logger, events.EventLinkBulkImportProgress, j)
	}
}

func publishImportEvent(ctx context.Context, pub events.Publisher, logger *slog.Logger, evType events.EventType, j ImportJob) {
	if pub == nil || j.TenantID <= 0 {
		return
	}
	data := map[string]any{
		"import_job_id":  j.ID,
		"filename":       j.Filename,
		"status":         string(j.Status),
		"total_rows":     j.TotalRows,
		"processed_rows": j.ProcessedRows,
		"succeeded_rows": j.SucceededRows,
		"failed_rows":    j.FailedRows,
	}
	var summary string
	switch evType {
	case events.EventLinkBulkImportCompleted:
		summary = fmt.Sprintf("批量导入 %s 已完成：成功 %d 条，失败 %d 条", j.Filename, j.SucceededRows, j.FailedRows)
	case events.EventLinkBulkImportFailed:
		if j.ErrorMessage != "" {
			data["error_message"] = j.ErrorMessage
		}
		summary = fmt.Sprintf("批量导入 %s 失败", j.Filename)
	default:
		summary = fmt.Sprintf("批量导入 %s 处理中：%d/%d", j.Filename, j.ProcessedRows, j.TotalRows)
	}

	events.PublishBestEffort(ctx, pub, logger, events.Event{
		Type:         evType,
		TenantID:     j.TenantID,
		ResourceType: events.ResourceImportJob,
		ResourceID:   strconv.FormatInt(j.ID, 10),
		Summary:      summary,
		Data:         data,
	})
}

// CleanupOptions 配置过期/卡死导入任务清理周期任务参数。
type CleanupOptions struct {
	Interval     time.Duration
	StaleTimeout time.Duration
	Retention    time.Duration
	BatchLimit   int
	Now          func() time.Time
}

// NewCleanupTask 构造定期超时失败卡死任务并按保留期清理终态导入作业及失败明细的 PeriodicTask。
func NewCleanupTask(store CleanupStore, opts CleanupOptions) job.PeriodicTask {
	interval := opts.Interval
	if interval <= 0 {
		interval = defaultCleanupInterval
	}
	staleTimeout := opts.StaleTimeout
	if staleTimeout <= 0 {
		staleTimeout = DefaultStaleTimeout
	}
	retention := opts.Retention
	if retention <= 0 {
		retention = DefaultRetention
	}
	limit := opts.BatchLimit
	if limit <= 0 {
		limit = defaultCleanupBatch
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return job.PeriodicTask{
		Name:     "import_jobs.cleanup",
		Interval: interval,
		Run: func(ctx context.Context) (int64, error) {
			if store == nil {
				return 0, errors.New("bulkimport cleanup store is nil")
			}
			nowUTC := nowFn().UTC()
			staleCount, err := store.CleanupStaleImportJobs(ctx, nowUTC.Add(-staleTimeout), limit)
			if err != nil {
				return staleCount, err
			}
			expiredCount, err := store.CleanupExpiredImportJobs(ctx, nowUTC.Add(-retention), limit)
			return staleCount + expiredCount, err
		},
	}
}
