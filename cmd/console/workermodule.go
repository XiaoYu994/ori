package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/identity/identitypg"
	"ori/internal/platform/job"
	"ori/internal/platform/logx"
)

/*
WorkerRegistrar 向各后台模块提供受控的注册入口，用于声明任务处理器、周期维护任务与启动钩子。
*/
type WorkerRegistrar interface {
	Handle(kind string, h job.Handler)
	HandleDisabled(kind, featureName string)
	Periodic(task job.PeriodicTask)
	OnStart(name string, fn func(context.Context) error)
}

/*
WorkerModule 把一个后台特性的任务处理器、周期维护任务与启动期初始化打包成独立模块。
与抢占期的 ClaimParams.Kinds 白名单隔离分工互补：
  - 滚动发布新增未注册任务类型（如新版本新加 kind）时，旧版 worker 靠 ClaimParams.Kinds 根本不抢，避免误杀进 dead；
  - 明确关闭已知特性的开关时，模块仍通过 HandleDisabled 注册兜底处理器，把历史残留任务记日志并按 job.Skip 排空收尾，避免永久拉高积压告警指标。
*/
type WorkerModule interface {
	Name() string
	RegisterWorker(r WorkerRegistrar) error
}

type workerStartupHook struct {
	name string
	run  func(context.Context) error
}

type assembledWorker struct {
	handlers map[string]job.Handler
	periodic []job.PeriodicTask
	startup  []workerStartupHook
}

func (w assembledWorker) runStartup(ctx context.Context) error {
	var errs []error
	for _, hook := range w.startup {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("startup %s: %w", hook.name, err))
			return errors.Join(errs...)
		}
		if err := hook.run(ctx); err != nil {
			errs = append(errs, fmt.Errorf("startup %s: %w", hook.name, err))
		}
	}
	return errors.Join(errs...)
}

type workerRegistry struct {
	logger   *slog.Logger
	handlers map[string]job.Handler
	periodic []job.PeriodicTask
	startup  []workerStartupHook
}

func (r *workerRegistry) Handle(kind string, h job.Handler) {
	if h == nil {
		return
	}
	r.handlers[kind] = job.Chain(h, withSystemAuditMeta())
}

// withSystemAuditMeta 为后台任务统一注入兜底系统审计上下文（不覆盖上游已有合法元数据）。
func withSystemAuditMeta() job.Middleware {
	return func(next job.Handler) job.Handler {
		return func(ctx context.Context, j job.Job) error {
			ctx = audit.EnsureMeta(ctx, audit.SystemMeta(fmt.Sprintf("job:%d", j.ID)))
			return next(ctx, j)
		}
	}
}

func (r *workerRegistry) HandleDisabled(kind, featureName string) {
	r.handlers[kind] = disabledSkipHandler(r.logger, featureName)
}

func (r *workerRegistry) Periodic(task job.PeriodicTask) {
	r.periodic = append(r.periodic, task)
}

func (r *workerRegistry) OnStart(name string, fn func(context.Context) error) {
	r.startup = append(r.startup, workerStartupHook{name: name, run: fn})
}

// assembleWorkerModules 按注册顺序收集同仓固定模块的 Handler、PeriodicTask 与启动钩子。
func assembleWorkerModules(logger *slog.Logger, modules ...WorkerModule) (assembledWorker, error) {
	if logger != nil {
		logger = slog.New(logx.WrapContext(logger.Handler()))
	}
	reg := &workerRegistry{
		logger:   logger,
		handlers: make(map[string]job.Handler),
	}
	for _, m := range modules {
		if m == nil {
			continue
		}
		if err := m.RegisterWorker(reg); err != nil {
			return assembledWorker{}, fmt.Errorf("worker module %q: %w", m.Name(), err)
		}
	}
	return assembledWorker{
		handlers: reg.handlers,
		periodic: reg.periodic,
		startup:  reg.startup,
	}, nil
}

/*
disabledSkipHandler 为已关闭内置特性的历史/滚动发布期残留任务提供兜底处理器。
记一条信息日志后返回 job.Skip，由 job.Runner 按 result="skipped" 归档为 done，避免打入 dead 触发误告警。
*/
func disabledSkipHandler(logger *slog.Logger, featureName string) job.Handler {
	reason := "feature disabled: " + featureName
	return func(ctx context.Context, _ job.Job) error {
		if logger != nil {
			logger.InfoContext(ctx, "job skipped because feature is disabled", "feature", featureName)
		}
		return job.Skip(reason)
	}
}

type retentionCleanupFunc func(ctx context.Context, retention time.Duration, limit int) (int64, error)

func drainRetentionBatches(ctx context.Context, retention time.Duration, fn retentionCleanupFunc) (int64, error) {
	return drainCleanupBatches(ctx, cleanupBatchLimit, maxCleanupBatchesPerTick, func(ctx context.Context, limit int) (int64, error) {
		return fn(ctx, retention, limit)
	})
}

func cleanupBatchTask(name string, interval, retention time.Duration, fn retentionCleanupFunc) job.PeriodicTask {
	return job.PeriodicTask{
		Name:     name,
		Interval: interval,
		Run: func(ctx context.Context) (int64, error) {
			return drainRetentionBatches(ctx, retention, fn)
		},
	}
}

type coreCleanupStore interface {
	CleanupTrashedLinks(ctx context.Context, retention time.Duration, limit int) (int64, error)
}

type identityCleanupStore interface {
	CleanupExpiredSessionsByExpiry(ctx context.Context, retention time.Duration, limit int) (int64, error)
	CleanupRevokedSessions(ctx context.Context, retention time.Duration, limit int) (int64, error)
	CleanupExpiredInvitationsByExpiry(ctx context.Context, retention time.Duration, limit int) (int64, error)
	CleanupRevokedInvitations(ctx context.Context, retention time.Duration, limit int) (int64, error)
	CleanupSupersededInvitations(ctx context.Context, retention time.Duration, limit int) (int64, error)
	EnsureTenantSoftDeleted(ctx context.Context, tenantID int64) error
}

// TenantPurgeStep 描述已软删除组织异步物理回收的一个有序域步骤。
// 组合根按子表到父表的拓扑顺序显式装配，避免身份域反向硬编码外围业务表 SQL。
type TenantPurgeStep struct {
	Name       string
	PurgeBatch func(ctx context.Context, tenantID int64, limit int) (int64, error)
}

func runTenantPurgeBatch(
	ctx context.Context,
	ensureSoftDeleted func(context.Context, int64) error,
	steps []TenantPurgeStep,
	tenantID int64,
	limit int,
) (int64, error) {
	if tenantID <= 0 || limit <= 0 {
		return 0, nil
	}
	if err := ensureSoftDeleted(ctx, tenantID); err != nil {
		return 0, err
	}
	var deleted int64
	for _, step := range steps {
		remaining := limit - int(deleted)
		if remaining <= 0 {
			break
		}
		n, err := step.PurgeBatch(ctx, tenantID, remaining)
		if err != nil {
			return deleted, fmt.Errorf("purge tenant step %s: %w", step.Name, err)
		}
		deleted += n
	}
	return deleted, nil
}

type jobCleanupStore interface {
	CleanupDoneJobs(ctx context.Context, retention time.Duration, limit int) (int64, error)
	CleanupDeadJobs(ctx context.Context, retention time.Duration, limit int) (int64, error)
}

type idempotencyCleanupStore interface {
	CleanupExpiredIdempotencyKeys(ctx context.Context, limit int) (int64, error)
}

type auditPartitionStore interface {
	EnsureAuditPartitions(ctx context.Context, now time.Time, monthsAhead int) (int, error)
	DropExpiredAuditPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error)
}

type coreWorkerModule struct {
	store                coreCleanupStore
	identity             identityCleanupStore
	tenantPurgeSteps     []TenantPurgeStep
	jobs                 jobCleanupStore
	idempotency          idempotencyCleanupStore
	audit                auditPartitionStore
	cleanupInterval      time.Duration
	sessionRetention     time.Duration
	doneJobRetention     time.Duration
	deadJobRetention     time.Duration
	trashedLinkRetention time.Duration
	invitationRetention  time.Duration
	auditRetentionDays   int
}

func (m coreWorkerModule) Name() string { return "core" }

func (m coreWorkerModule) RegisterWorker(r WorkerRegistrar) error {
	if m.store == nil {
		return errors.New("core cleanup store is nil")
	}
	if m.identity == nil {
		return errors.New("identity cleanup store is nil")
	}
	if len(m.tenantPurgeSteps) == 0 {
		return errors.New("tenant purge steps must not be empty")
	}
	for i, step := range m.tenantPurgeSteps {
		if step.Name == "" || step.PurgeBatch == nil {
			return fmt.Errorf("tenant purge step[%d] is incomplete", i)
		}
	}
	if m.jobs == nil {
		return errors.New("job cleanup store is nil")
	}
	if m.idempotency == nil {
		return errors.New("idempotency cleanup store is nil")
	}
	if m.audit == nil {
		return errors.New("audit partition store is nil")
	}
	r.OnStart("audit_partitions.ensure", func(ctx context.Context) error {
		_, err := m.audit.EnsureAuditPartitions(ctx, time.Now().UTC(), partitionMonthsAhead)
		return err
	})
	r.Handle(job.KindTenantPurge, job.JSONHandler(func(ctx context.Context, _ job.Job, p identity.TenantPurgePayload) error {
		if p.TenantID <= 0 {
			return job.Permanent(errors.New("tenant.purge payload missing tenant_id"))
		}
		for range maxPurgeStatsBatchesPerRun {
			n, err := runTenantPurgeBatch(ctx, m.identity.EnsureTenantSoftDeleted, m.tenantPurgeSteps, p.TenantID, purgeStatsBatchLimit)
			if errors.Is(err, identitypg.ErrTenantNotSoftDeleted) {
				return job.Skip("tenant is active or missing")
			}
			if err != nil {
				return err
			}
			if n < purgeStatsBatchLimit {
				return nil
			}
		}
		return job.Defer(purgeStatsDeferDelay, "more tenant artifacts remain to purge")
	}))
	r.Periodic(cleanupBatchTask("sessions.cleanup_expired", m.cleanupInterval, m.sessionRetention, m.identity.CleanupExpiredSessionsByExpiry))
	r.Periodic(cleanupBatchTask("sessions.cleanup_revoked", m.cleanupInterval, m.sessionRetention, m.identity.CleanupRevokedSessions))
	r.Periodic(cleanupBatchTask("jobs.cleanup_done", m.cleanupInterval, m.doneJobRetention, m.jobs.CleanupDoneJobs))
	r.Periodic(cleanupBatchTask("jobs.cleanup_dead", m.cleanupInterval, m.deadJobRetention, m.jobs.CleanupDeadJobs))
	r.Periodic(cleanupBatchTask("links.cleanup_trashed", m.cleanupInterval, m.trashedLinkRetention, m.store.CleanupTrashedLinks))
	r.Periodic(job.PeriodicTask{
		Name:     "invitations.cleanup",
		Interval: m.cleanupInterval,
		Run: func(ctx context.Context) (int64, error) {
			var total int64
			for _, fn := range []retentionCleanupFunc{
				m.identity.CleanupExpiredInvitationsByExpiry,
				m.identity.CleanupRevokedInvitations,
				m.identity.CleanupSupersededInvitations,
			} {
				n, err := drainRetentionBatches(ctx, m.invitationRetention, fn)
				total += n
				if err != nil {
					return total, err
				}
			}
			return total, nil
		},
	})
	r.Periodic(job.PeriodicTask{
		Name:     "idempotency_keys.cleanup",
		Interval: m.cleanupInterval,
		Run: func(ctx context.Context) (int64, error) {
			return drainCleanupBatches(ctx, cleanupBatchLimit, maxCleanupBatchesPerTick, m.idempotency.CleanupExpiredIdempotencyKeys)
		},
	})
	r.Periodic(job.PeriodicTask{
		Name:     "audit_partitions.maintain",
		Interval: m.cleanupInterval,
		Run: func(ctx context.Context) (int64, error) {
			now := time.Now().UTC()
			_, ensureErr := m.audit.EnsureAuditPartitions(ctx, now, partitionMonthsAhead)
			if err := ctx.Err(); err != nil {
				return 0, errors.Join(ensureErr, err)
			}
			dropped, dropErr := m.audit.DropExpiredAuditPartitions(ctx, now, m.auditRetentionDays)
			return dropped, errors.Join(ensureErr, dropErr)
		},
	})
	return nil
}
