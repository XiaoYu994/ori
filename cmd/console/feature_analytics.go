package main

import (
	"context"
	"errors"
	"time"

	"ori/internal/analytics"
	"ori/internal/console"
	"ori/internal/platform/job"
)

type statsMaintenanceStore interface {
	PurgeLinkStatsBatch(ctx context.Context, linkID int64, limit int) (int64, error)
	EnsureStatsPartitions(ctx context.Context, now time.Time, monthsAhead int) (int, error)
	DropExpiredStatsPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error)
	DropExpiredHourlyStatsPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error)
}

// analyticsConsoleModule 按 FEATURE_ANALYTICS 返回点击统计 HTTP 模块（关闭时返回 nil）。
func analyticsConsoleModule(enabled bool, store analytics.StatsReader) console.Module {
	if !enabled {
		return nil
	}
	return analytics.NewStatsModule(store)
}

// overviewConsoleModule 按 FEATURE_ANALYTICS 返回组织级宏观数据看板模块（关闭时返回 nil）。
func overviewConsoleModule(enabled bool, store analytics.OverviewReader) console.Module {
	if !enabled {
		return nil
	}
	return analytics.NewOverviewModule(store)
}

/*
analyticsWorkerModule 收口点击统计特性的后台生命周期：
启动期预建统计月分区、消费 link.purge_stats 分批清理与定期淘汰过期统计分区；
关闭特性时仅注册 link.purge_stats 的 disabledSkipHandler。
*/
type analyticsWorkerModule struct {
	enabled             bool
	store               statsMaintenanceStore
	olapPurge           func(ctx context.Context, tenantID, linkID int64) error
	cleanupInterval     time.Duration
	retentionDays       int
	hourlyRetentionDays int
}

func (m analyticsWorkerModule) Name() string { return "analytics" }

func (m analyticsWorkerModule) RegisterWorker(r WorkerRegistrar) error {
	if !m.enabled {
		r.HandleDisabled(job.KindLinkPurgeStats, m.Name())
		return nil
	}
	if m.store == nil {
		return errors.New("stats maintenance store is nil")
	}
	r.OnStart("stats_partitions.ensure", func(ctx context.Context) error {
		_, err := m.store.EnsureStatsPartitions(ctx, time.Now().UTC(), partitionMonthsAhead)
		return err
	})
	r.Handle(job.KindLinkPurgeStats, job.JSONHandler(func(ctx context.Context, j job.Job, p analytics.PurgeStatsPayload) error {
		if p.LinkID <= 0 {
			return job.Permanent(errors.New("link.purge_stats payload missing link_id"))
		}
		if m.olapPurge != nil && (j.TenantID == nil || *j.TenantID <= 0) {
			return job.Permanent(errors.New("link.purge_stats job missing tenant_id for olap purge"))
		}
		for range maxPurgeStatsBatchesPerRun {
			n, err := m.store.PurgeLinkStatsBatch(ctx, p.LinkID, purgeStatsBatchLimit)
			if err != nil {
				return err
			}
			if n < purgeStatsBatchLimit {
				if m.olapPurge != nil {
					return m.olapPurge(ctx, *j.TenantID, p.LinkID)
				}
				return nil
			}
		}
		return job.Defer(purgeStatsDeferDelay, "more link stats remain to purge")
	}))
	r.Periodic(job.PeriodicTask{
		Name:     "stats_partitions.maintain",
		Interval: m.cleanupInterval,
		Run: func(ctx context.Context) (int64, error) {
			now := time.Now().UTC()
			_, ensureErr := m.store.EnsureStatsPartitions(ctx, now, partitionMonthsAhead)
			if err := ctx.Err(); err != nil {
				return 0, errors.Join(ensureErr, err)
			}
			droppedDaily, dailyErr := m.store.DropExpiredStatsPartitions(ctx, now, m.retentionDays)
			if err := ctx.Err(); err != nil {
				return droppedDaily, errors.Join(ensureErr, dailyErr, err)
			}
			droppedHourly, hourlyErr := m.store.DropExpiredHourlyStatsPartitions(ctx, now, m.hourlyRetentionDays)
			return droppedDaily + droppedHourly, errors.Join(ensureErr, dailyErr, hourlyErr)
		},
	})
	return nil
}
