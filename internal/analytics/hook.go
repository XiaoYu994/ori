package analytics

import (
	"context"
	"database/sql"

	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
)

// PurgeStatsPayload 是 link.purge_stats 异步清理任务的 JSON 载荷。
type PurgeStatsPayload struct {
	LinkID int64 `json:"link_id"`
}

// PurgeHook 返回回收站短链物理删除后异步分批回收日/小时统计表残留行的钩子（详见 docs/domains/links.md）。
func PurgeHook() pgtx.TxHook {
	return func(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
		e, ok := ev.(link.PurgedEvent)
		if !ok {
			return nil
		}
		return pgtx.EnqueueJob(ctx, tx, job.KindLinkPurgeStats, e.TenantID, PurgeStatsPayload{LinkID: e.LinkID})
	}
}
