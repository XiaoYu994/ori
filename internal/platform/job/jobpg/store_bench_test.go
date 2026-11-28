package jobpg

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ori/internal/platform/job"
)

/*
BenchmarkJobClaimSkipLocked 测量空 handler 下 N = 8、32、64 并发 worker
通过 FOR UPDATE SKIP LOCKED 抢占并完成任务的队列吞吐上限。
*/
func BenchmarkJobClaimSkipLocked(b *testing.B) {
	for _, workers := range []int{8, 32, 64} {
		b.Run(fmt.Sprintf("workers_%d", workers), func(b *testing.B) {
			store, tenantID := newTestJobStore(b)
			ctx := context.Background()

			// 批量预置 b.N 条待执行任务，去掉单条入队循环的准备耗时。
			if _, err := store.db.ExecContext(ctx, `INSERT INTO jobs (kind, tenant_id, payload)
SELECT 'link.risk_scan', $1, jsonb_build_object('code', 'bench', 'url', 'https://example.com')
FROM generate_series(1, $2)`, tenantID, b.N); err != nil {
				b.Fatalf("seed jobs: %v", err)
			}

			var processed atomic.Int64
			b.ResetTimer()
			start := time.Now()

			var wg sync.WaitGroup
			for w := range workers {
				wg.Go(func() {
					workerID := fmt.Sprintf("bench-w-%d", w)
					for {
						batch, err := store.Claim(ctx, job.ClaimParams{
							Kinds:        []string{job.KindLinkRiskScan},
							Limit:        1,
							MaxPerTenant: 0, // 压队列本身上限时关闭单租户限并发
							Lease:        time.Minute,
							LockedBy:     workerID,
						})
						if err != nil {
							b.Errorf("Claim: %v", err)
							return
						}
						if len(batch) == 0 {
							return
						}
						if err := store.Complete(ctx, batch[0].ID, workerID, batch[0].LockVersion); err != nil {
							b.Errorf("Complete: %v", err)
							return
						}
						processed.Add(1)
					}
				})
			}
			wg.Wait()
			elapsed := time.Since(start)
			b.StopTimer()

			if got := processed.Load(); got != int64(b.N) {
				b.Fatalf("processed = %d, want %d", got, b.N)
			}
			if elapsed > 0 {
				b.ReportMetric(float64(b.N)/elapsed.Seconds(), "jobs/s")
			}
		})
	}
}
