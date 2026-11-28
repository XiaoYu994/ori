package postgres

import (
	"context"
	"time"

	"ori/internal/pgtx"
)

var (
	dailyStatsPartitionSpecs = []pgtx.PartitionSpec{
		pgtx.NewPartitionSpec("link_clicks_daily", pgtx.PartitionKeyDate),
		pgtx.NewPartitionSpec("link_dimension_daily", pgtx.PartitionKeyDate),
		pgtx.NewPartitionSpec("link_visitors_daily", pgtx.PartitionKeyDate),
	}
	hourlyStatsPartitionSpecs = []pgtx.PartitionSpec{
		pgtx.NewPartitionSpec("link_clicks_hourly", pgtx.PartitionKeyTimestamptz),
	}
	auditPartitionSpecs = []pgtx.PartitionSpec{
		pgtx.NewPartitionSpec("audit_logs", pgtx.PartitionKeyTimestamptz),
	}
)

// EnsureStatsPartitions 为点击日统计表与小时统计表预创建从当月起到未来 monthsAhead 个月的月分区。
func (s *Store) EnsureStatsPartitions(ctx context.Context, now time.Time, monthsAhead int) (int, error) {
	dailyCreated, err := pgtx.EnsureMonthlyPartitions(ctx, s.db, dailyStatsPartitionSpecs, now, monthsAhead)
	if err != nil {
		return dailyCreated, err
	}
	hourlyCreated, err := pgtx.EnsureMonthlyPartitions(ctx, s.db, hourlyStatsPartitionSpecs, now, monthsAhead)
	return dailyCreated + hourlyCreated, err
}

// EnsureAuditPartitions 为审计日志分区表 audit_logs 预创建从当月起到未来 monthsAhead 个月的月分区。
// 与统计分区拆开，使关闭 FEATURE_ANALYTICS 时审计分区仍持续自动维护。
func (s *Store) EnsureAuditPartitions(ctx context.Context, now time.Time, monthsAhead int) (int, error) {
	return pgtx.EnsureMonthlyPartitions(ctx, s.db, auditPartitionSpecs, now, monthsAhead)
}

// DropExpiredStatsPartitions 按天数保留期整月 DROP TABLE 过期日统计分区（link_clicks_daily、link_dimension_daily、link_visitors_daily）。
func (s *Store) DropExpiredStatsPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error) {
	return pgtx.DropExpiredMonthlyPartitions(ctx, s.db, dailyStatsPartitionSpecs, now, retentionDays)
}

// DropExpiredHourlyStatsPartitions 按独立保留期整月 DROP TABLE 过期小时统计分区（link_clicks_hourly）。
func (s *Store) DropExpiredHourlyStatsPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error) {
	return pgtx.DropExpiredMonthlyPartitions(ctx, s.db, hourlyStatsPartitionSpecs, now, retentionDays)
}

// DropExpiredAuditPartitions 按天数保留期整月 DROP TABLE 过期审计分区（audit_logs）。
func (s *Store) DropExpiredAuditPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error) {
	return pgtx.DropExpiredMonthlyPartitions(ctx, s.db, auditPartitionSpecs, now, retentionDays)
}
