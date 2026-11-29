package risk

import (
	"context"
	"database/sql"

	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
)

// ScanHook 返回异步 URL 风控入队钩子：响应短链创建、修改目标 URL 与从回收站恢复。
func ScanHook() pgtx.TxHook {
	return func(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
		switch e := ev.(type) {
		case link.CreatedEvent:
			return pgtx.EnqueueJob(ctx, tx, job.KindLinkRiskScan, e.Link.TenantID, ScanPayload{
				LinkID: e.Link.ID,
				Code:   e.Link.Code,
				URL:    e.Link.URL,
			})
		case link.BulkCreatedEvent:
			if len(e.Links) == 0 {
				return nil
			}
			payloads := make([]ScanPayload, 0, len(e.Links))
			for _, l := range e.Links {
				payloads = append(payloads, ScanPayload{
					LinkID: l.ID,
					Code:   l.Code,
					URL:    l.URL,
				})
			}
			return pgtx.EnqueueJobsBatch(ctx, tx, job.KindLinkRiskScan, e.TenantID, payloads)
		case link.UpdatedEvent:
			if !e.URLChanged {
				return nil
			}
			return pgtx.EnqueueJob(ctx, tx, job.KindLinkRiskScan, e.Link.TenantID, ScanPayload{
				LinkID: e.Link.ID,
				Code:   e.Link.Code,
				URL:    e.Link.URL,
			})
		case link.RestoredEvent:
			return pgtx.EnqueueJob(ctx, tx, job.KindLinkRiskScan, e.Link.TenantID, ScanPayload{
				LinkID: e.Link.ID,
				Code:   e.Link.Code,
				URL:    e.Link.URL,
			})
		default:
			return nil
		}
	}
}
