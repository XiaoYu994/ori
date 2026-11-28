package postgres

import (
	"context"
	"time"

	"ori/internal/pgtx"
)

var auditPartitionSpecs = []pgtx.PartitionSpec{
	pgtx.NewPartitionSpec("audit_logs", pgtx.PartitionKeyTimestamptz),
}

// EnsureAuditPartitions 为审计日志分区表 audit_logs 预创建从当月起到未来 monthsAhead 个月的月分区。
func (s *Store) EnsureAuditPartitions(ctx context.Context, now time.Time, monthsAhead int) (int, error) {
	return pgtx.EnsureMonthlyPartitions(ctx, s.db, auditPartitionSpecs, now, monthsAhead)
}

// DropExpiredAuditPartitions 按天数保留期整月 DROP TABLE 过期审计分区（audit_logs）。
func (s *Store) DropExpiredAuditPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error) {
	return pgtx.DropExpiredMonthlyPartitions(ctx, s.db, auditPartitionSpecs, now, retentionDays)
}
