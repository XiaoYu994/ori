package jobpg

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/platform/job"
	"ori/internal/platform/pgdb"
)

func newTestJobStore(t testing.TB) (*Store, int64) {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if !strings.HasSuffix(dbName, "_test") {
		t.Fatalf("refusing to truncate non-test database %q: name must end with _test", dbName)
	}

	ctx := context.Background()
	db, err := pgdb.Open(ctx, dsn, pgdb.DefaultPoolConfig())
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	release, err := pgdb.HoldTestDBLock(ctx, db)
	if err != nil {
		t.Fatalf("lock test database: %v", err)
	}
	t.Cleanup(release)

	if _, err := db.ExecContext(ctx, `TRUNCATE domains, links, tags, link_tags, api_keys, tenants,
    link_clicks_daily, link_clicks_hourly, link_dimension_daily, link_visitors_daily, tenant_dimension_daily,
    users, user_identities, memberships, sessions, invitations, jobs, audit_logs,
    webhooks, webhook_deliveries, otp_challenges, idempotency_keys RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	tenantID := insertTestTenant(t, db, "test")
	return NewStore(db), tenantID
}

func insertTestTenant(t testing.TB, db *sql.DB, name string) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`INSERT INTO tenants (name) VALUES ($1) RETURNING id`, name).Scan(&id); err != nil {
		t.Fatalf("insert tenant %q: %v", name, err)
	}
	return id
}

func TestJobClaimSkipLockedConcurrentAndFairness(t *testing.T) {
	store, tenantA := newTestJobStore(t)
	ctx := context.Background()
	tenantB := insertTestTenant(t, store.db, "tenant-b")

	// 先给租户 A 灌 6 条，再给租户 B 灌 2 条。
	for range 6 {
		if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantA}); err != nil {
			t.Fatalf("Enqueue A: %v", err)
		}
	}
	for range 2 {
		if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantB}); err != nil {
			t.Fatalf("Enqueue B: %v", err)
		}
	}

	// 每租户软并发上限 2，一次抢 4 条：应拿到 A 2 条 + B 2 条，不能全被 A 占满。
	fairBatch, err := store.Claim(ctx, job.ClaimParams{
		Kinds:        []string{job.KindLinkRiskScan},
		Limit:        4,
		MaxPerTenant: 2,
		Lease:        time.Minute,
		LockedBy:     "fair-worker",
	})
	if err != nil {
		t.Fatalf("Claim fair batch: %v", err)
	}
	if len(fairBatch) != 4 {
		t.Fatalf("fairBatch len = %d, want 4", len(fairBatch))
	}
	counts := map[int64]int{}
	for _, j := range fairBatch {
		counts[*j.TenantID]++
		if err := store.Complete(ctx, j.ID, "fair-worker", j.LockVersion); err != nil {
			t.Fatalf("Complete %d: %v", j.ID, err)
		}
	}
	if counts[tenantA] != 2 || counts[tenantB] != 2 {
		t.Errorf("fairness counts = %v, want A=2 B=2", counts)
	}

	// 多 goroutine 并发 SKIP LOCKED 抢占剩余 4 条，每条只能被抢到一次。
	var (
		mu   sync.Mutex
		seen = map[int64]int{}
		wg   sync.WaitGroup
	)
	for i := range 8 {
		wg.Go(func() {
			workerID := "w-" + string(rune('a'+i))
			for {
				batch, err := store.Claim(ctx, job.ClaimParams{
					Kinds:    []string{job.KindLinkRiskScan},
					Limit:    1,
					Lease:    time.Minute,
					LockedBy: workerID,
				})
				if err != nil {
					t.Errorf("Claim: %v", err)
					return
				}
				if len(batch) == 0 {
					return
				}
				mu.Lock()
				for _, j := range batch {
					seen[j.ID]++
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if len(seen) != 4 {
		t.Fatalf("concurrent claimed unique = %d, want 4", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("job %d claimed %d times, want 1", id, n)
		}
	}
}

func TestJobReapAndCleanup(t *testing.T) {
	store, tenantID := newTestJobStore(t)
	ctx := context.Background()

	// 1. 租约过期回收：未达上限回 pending，达到上限进 dead。
	idRetry, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantID, MaxAttempts: 3})
	if err != nil {
		t.Fatalf("Enqueue retry: %v", err)
	}
	idDead, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantID, MaxAttempts: 1})
	if err != nil {
		t.Fatalf("Enqueue dead: %v", err)
	}
	if _, err := store.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 10, Lease: time.Millisecond, LockedBy: "dead-worker"}); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET locked_until = now() - interval '1 minute' WHERE id IN ($1, $2)`, idRetry, idDead); err != nil {
		t.Fatalf("expire leases: %v", err)
	}

	reaped, err := store.ReapExpired(ctx, 0, 10)
	if err != nil {
		t.Fatalf("ReapExpired: %v", err)
	}
	if len(reaped) != 2 {
		t.Fatalf("reaped = %+v, want 2 records", reaped)
	}

	var statusRetry, statusDead string
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = $1`, idRetry).Scan(&statusRetry)
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = $1`, idDead).Scan(&statusDead)
	if statusRetry != job.StatusPending || statusDead != job.StatusDead {
		t.Errorf("statuses = (%q, %q), want (pending, dead)", statusRetry, statusDead)
	}

	// 2. OldestPendingAges 反映到期 pending 任务等待时长，且忽略未到期的未来任务。
	if _, err := store.Enqueue(ctx, EnqueueParams{Kind: "future.only", TenantID: &tenantID, Delay: time.Hour}); err != nil {
		t.Fatalf("Enqueue future.only: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET run_at = now() - interval '30 seconds' WHERE id = $1`, idRetry); err != nil {
		t.Fatalf("backdate run_at: %v", err)
	}
	ages, err := store.OldestPendingAges(ctx)
	if err != nil {
		t.Fatalf("OldestPendingAges: %v", err)
	}
	if ages[job.KindLinkRiskScan] < 25*time.Second {
		t.Errorf("oldest pending age = %v, want >= 25s", ages[job.KindLinkRiskScan])
	}
	if _, ok := ages["future.only"]; ok {
		t.Errorf("future.only should not appear in OldestPendingAges: %+v", ages)
	}

	// 3. CleanupDoneJobs 只删超保留期的 done 任务，保留 dead 和近期 done。
	claimedRetry, err := store.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 1, Lease: time.Minute, LockedBy: "w"})
	if err != nil || len(claimedRetry) != 1 {
		t.Fatalf("Claim idRetry: got %d err=%v", len(claimedRetry), err)
	}
	if err := store.Complete(ctx, claimedRetry[0].ID, "w", claimedRetry[0].LockVersion); err != nil {
		t.Fatalf("Complete idRetry: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET finished_at = now() - interval '10 days' WHERE id = $1`, idRetry); err != nil {
		t.Fatalf("backdate finished_at: %v", err)
	}
	deletedJobs, err := store.CleanupDoneJobs(ctx, 7*24*time.Hour, 100)
	if err != nil {
		t.Fatalf("CleanupDoneJobs: %v", err)
	}
	if deletedJobs != 1 {
		t.Errorf("deletedJobs = %d, want 1", deletedJobs)
	}
	var deadCount int
	_ = store.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE id = $1`, idDead).Scan(&deadCount)
	if deadCount != 1 {
		t.Errorf("dead job should be preserved, count = %d", deadCount)
	}
}

func TestJobLeaseFencingPreventsSameWorkerABAAndReapBatchLimit(t *testing.T) {
	store, tenantID := newTestJobStore(t)
	ctx := context.Background()

	id, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantID, MaxAttempts: 5})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// 1. 同一 worker 首次抢占，拿到 lock_version = 1。
	first, err := store.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 1, Lease: time.Minute, LockedBy: "same-worker"})
	if err != nil || len(first) != 1 || first[0].LockVersion != 1 {
		t.Fatalf("first Claim = %+v err=%v, want 1 job lockVersion=1", first, err)
	}

	// 2. 模拟租约到期被 Reaper 回收，随后被同一 WorkerID 再次抢占，拿到 lock_version = 2。
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET locked_until = now() WHERE id = $1`, id); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	reaped, err := store.ReapExpired(ctx, 0, 10)
	if err != nil || len(reaped) != 1 {
		t.Fatalf("ReapExpired = %+v err=%v, want 1", reaped, err)
	}
	second, err := store.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 1, Lease: time.Minute, LockedBy: "same-worker"})
	if err != nil || len(second) != 1 || second[0].LockVersion != 2 {
		t.Fatalf("second Claim = %+v err=%v, want 1 job lockVersion=2", second, err)
	}

	// 3. 持有旧 lock_version=1 的陈旧协程调 Complete / Retry / Dead 全部被拒，不能覆盖新租约。
	if err := store.Complete(ctx, id, "same-worker", 1); !errors.Is(err, job.ErrLeaseLost) {
		t.Errorf("stale Complete err = %v, want ErrLeaseLost", err)
	}
	if err := store.Retry(ctx, job.RetryParams{ID: id, LockedBy: "same-worker", LockVersion: 1, LastError: "stale"}); !errors.Is(err, job.ErrLeaseLost) {
		t.Errorf("stale Retry err = %v, want ErrLeaseLost", err)
	}
	if err := store.Dead(ctx, id, "same-worker", 1, "stale"); !errors.Is(err, job.ErrLeaseLost) {
		t.Errorf("stale Dead err = %v, want ErrLeaseLost", err)
	}

	var status string
	var lockVersion int64
	if err := store.db.QueryRowContext(ctx, `SELECT status, lock_version FROM jobs WHERE id = $1`, id).Scan(&status, &lockVersion); err != nil {
		t.Fatalf("select job: %v", err)
	}
	if status != job.StatusRunning || lockVersion != 2 {
		t.Fatalf("job after stale writes = (%q, v%d), want (running, v2)", status, lockVersion)
	}

	// 4. 持有当前 lock_version=2 的协程正常提交成功。
	if err := store.Complete(ctx, id, "same-worker", 2); err != nil {
		t.Fatalf("current Complete: %v", err)
	}

	// 5. ReapExpired 遵守 limit 分批回收上限。
	for range 5 {
		if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantID}); err != nil {
			t.Fatalf("Enqueue batch: %v", err)
		}
	}
	if _, err := store.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 5, Lease: time.Minute, LockedBy: "batch-w"}); err != nil {
		t.Fatalf("Claim batch: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET locked_until = now() - interval '1 second' WHERE status = 'running'`); err != nil {
		t.Fatalf("expire batch leases: %v", err)
	}
	for _, want := range []int{2, 2, 1, 0} {
		got, err := store.ReapExpired(ctx, 0, 2)
		if err != nil {
			t.Fatalf("ReapExpired limit=2: %v", err)
		}
		if len(got) != want {
			t.Fatalf("ReapExpired len = %d, want %d", len(got), want)
		}
	}
}

func TestJobClaimFairnessIncludesPlatformJobsAndSkipsFuture(t *testing.T) {
	store, tenantA := newTestJobStore(t)
	ctx := context.Background()
	tenantB := insertTestTenant(t, store.db, "tenant-fair-b")

	// 租户 A 放 4 条到期 + 2 条未来任务；租户 B 放 1 条到期；平台级（tenant_id=NULL）放 2 条到期。
	for range 4 {
		if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantA}); err != nil {
			t.Fatalf("enqueue A due: %v", err)
		}
	}
	for range 2 {
		if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantA, Delay: time.Hour}); err != nil {
			t.Fatalf("enqueue A future: %v", err)
		}
	}
	if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantB}); err != nil {
		t.Fatalf("enqueue B due: %v", err)
	}
	for range 2 {
		if _, err := store.Enqueue(ctx, EnqueueParams{Kind: "platform.sync", TenantID: nil}); err != nil {
			t.Fatalf("enqueue platform: %v", err)
		}
	}

	batch, err := store.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan, "platform.sync"}, Limit: 10, MaxPerTenant: 2, Lease: time.Minute, LockedBy: "w-fair"})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	// 期望：A 最多 2 条 + B 1 条 + 平台 2 条 = 5 条（不含未来任务，也不超 A 的 2 条上限）。
	if len(batch) != 5 {
		t.Fatalf("claimed len = %d, want 5", len(batch))
	}
	var countA, countB, countPlatform int
	for _, j := range batch {
		switch {
		case j.TenantID == nil:
			countPlatform++
		case *j.TenantID == tenantA:
			countA++
		case *j.TenantID == tenantB:
			countB++
		}
	}
	if countA != 2 || countB != 1 || countPlatform != 2 {
		t.Errorf("counts (A=%d, B=%d, platform=%d), want (2, 1, 2)", countA, countB, countPlatform)
	}
}

func TestCleanupDeadJobs(t *testing.T) {
	store, tenantID := newTestJobStore(t)
	ctx := context.Background()

	// 仅删除早于保留期的 dead 任务，保留近期 dead 任务。
	oldDeadID, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantID, MaxAttempts: 1})
	if err != nil {
		t.Fatalf("Enqueue oldDead: %v", err)
	}
	recentDeadID, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantID, MaxAttempts: 1})
	if err != nil {
		t.Fatalf("Enqueue recentDead: %v", err)
	}
	claimed, err := store.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 10, Lease: time.Minute, LockedBy: "cleanup-w"})
	if err != nil || len(claimed) != 2 {
		t.Fatalf("Claim = %d err=%v, want 2", len(claimed), err)
	}
	for _, j := range claimed {
		if err := store.Dead(ctx, j.ID, "cleanup-w", j.LockVersion, "fatal"); err != nil {
			t.Fatalf("Dead %d: %v", j.ID, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET finished_at = now() - interval '40 days' WHERE id = $1`, oldDeadID); err != nil {
		t.Fatalf("backdate old dead job: %v", err)
	}
	deletedDead, err := store.CleanupDeadJobs(ctx, 30*24*time.Hour, 100)
	if err != nil {
		t.Fatalf("CleanupDeadJobs: %v", err)
	}
	if deletedDead != 1 {
		t.Errorf("deletedDead = %d, want 1", deletedDead)
	}
	var remainID int64
	if err := store.db.QueryRowContext(ctx, `SELECT id FROM jobs WHERE status = 'dead'`).Scan(&remainID); err != nil || remainID != recentDeadID {
		t.Errorf("remaining dead job = (%d, %v), want %d", remainID, err, recentDeadID)
	}
}

func TestJobTraceparentPropagationAndConstraint(t *testing.T) {
	store, tenantID := newTestJobStore(t)
	ctx := context.Background()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(t.Context())
		otel.SetTracerProvider(noop.NewTracerProvider())
	})

	// 1. 无 span 时 traceparent 落库为空串。
	if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantID}); err != nil {
		t.Fatalf("Enqueue without span: %v", err)
	}
	claimedNoSpan, err := store.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 10, Lease: time.Minute, LockedBy: "tp-worker"})
	if err != nil || len(claimedNoSpan) != 1 {
		t.Fatalf("Claim without span = (%d, %v)", len(claimedNoSpan), err)
	}
	if claimedNoSpan[0].Traceparent != "" {
		t.Errorf("Traceparent without span = %q, want empty", claimedNoSpan[0].Traceparent)
	}
	if err := store.Complete(ctx, claimedNoSpan[0].ID, "tp-worker", claimedNoSpan[0].LockVersion); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// 2. 带有效 span 时持久化合法 W3C traceparent，并与 DedupKey 去重兼容。
	tracedCtx, span := otel.Tracer("test").Start(ctx, "enqueue-parent")
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(tracedCtx, carrier)
	wantTP := carrier.Get("traceparent")
	if wantTP == "" {
		t.Fatal("expected non-empty injected traceparent")
	}

	firstID, err := store.Enqueue(tracedCtx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantID, DedupKey: "dedup-tp"})
	if err != nil || firstID <= 0 {
		t.Fatalf("Enqueue traced = (%d, %v)", firstID, err)
	}
	dupID, err := store.Enqueue(tracedCtx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantID, DedupKey: "dedup-tp"})
	if err != nil || dupID != 0 {
		t.Fatalf("Enqueue duplicate = (%d, %v), want (0, nil)", dupID, err)
	}
	span.End()

	claimed, err := store.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 10, Lease: time.Minute, LockedBy: "tp-worker"})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("Claim traced = (%d, %v)", len(claimed), err)
	}
	if claimed[0].Traceparent != wantTP {
		t.Errorf("job traceparent = %q, want %q", claimed[0].Traceparent, wantTP)
	}

	// 3. 超长 traceparent 应触发数据库长度检查约束。
	_, err = store.db.ExecContext(ctx, `INSERT INTO jobs (kind, traceparent) VALUES ('link.risk_scan', repeat('a', 129))`)
	if !pgdb.IsConstraintViolation(err, "23514", "ck_jobs_traceparent_length") {
		t.Errorf("oversized traceparent err = %v, want ck_jobs_traceparent_length", err)
	}
}

func TestJobClaimFiltersByKindsAndIsolatesUnknownBacklog(t *testing.T) {
	for _, maxPerTenant := range []int{0, 2} {
		name := "no_fairness"
		if maxPerTenant > 0 {
			name = "fairness"
		}
		t.Run(name, func(t *testing.T) {
			store, tenantA := newTestJobStore(t)
			ctx := context.Background()
			tenantB := insertTestTenant(t, store.db, "tenant-kind-b")

			// 先塞入更早到期的未知任务 export.csv（含多租户与平台任务），即使更老也不得被老 worker 抢占。
			var unknownIDs []int64
			for _, tid := range []*int64{&tenantA, &tenantB, nil} {
				id, err := store.Enqueue(ctx, EnqueueParams{Kind: "export.csv", TenantID: tid})
				if err != nil {
					t.Fatalf("enqueue export.csv: %v", err)
				}
				unknownIDs = append(unknownIDs, id)
			}
			if _, err := store.db.ExecContext(ctx,
				`UPDATE jobs SET run_at = now() - interval '2 hours' WHERE kind = 'export.csv'`,
			); err != nil {
				t.Fatalf("backdate export.csv: %v", err)
			}

			// 再写入老 worker 认识的已知任务。
			for range 3 {
				if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantA}); err != nil {
					t.Fatalf("enqueue A risk: %v", err)
				}
			}
			if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindLinkRiskScan, TenantID: &tenantB}); err != nil {
				t.Fatalf("enqueue B risk: %v", err)
			}
			if _, err := store.Enqueue(ctx, EnqueueParams{Kind: job.KindInvitationEmail, TenantID: nil}); err != nil {
				t.Fatalf("enqueue platform email: %v", err)
			}

			// 1. Kinds 为空或全空串时，不返回也不修改任何任务。
			for _, empty := range [][]string{nil, {"", ""}} {
				got, err := store.Claim(ctx, job.ClaimParams{
					Kinds:        empty,
					Limit:        10,
					MaxPerTenant: maxPerTenant,
					Lease:        time.Minute,
					LockedBy:     "empty-worker",
				})
				if err != nil || len(got) != 0 {
					t.Fatalf("Claim(empty=%v) = (%d, %v), want (0, nil)", empty, len(got), err)
				}
			}

			// 2. 老 worker 带重复与空串 Kinds 抢占，只拿到已知 kind（fairness 下受 MaxPerTenant=2 约束）。
			claimedOld, err := store.Claim(ctx, job.ClaimParams{
				Kinds:        []string{"", job.KindLinkRiskScan, job.KindLinkRiskScan, job.KindInvitationEmail},
				Limit:        10,
				MaxPerTenant: maxPerTenant,
				Lease:        time.Minute,
				LockedBy:     "old-worker",
			})
			if err != nil {
				t.Fatalf("Claim old worker: %v", err)
			}
			wantOldCount := 5
			if maxPerTenant > 0 {
				wantOldCount = 4 // tenantA 2 + tenantB 1 + platform 1
			}
			if len(claimedOld) != wantOldCount {
				t.Fatalf("claimedOld = %d, want %d", len(claimedOld), wantOldCount)
			}
			for _, j := range claimedOld {
				if j.Kind != job.KindLinkRiskScan && j.Kind != job.KindInvitationEmail {
					t.Fatalf("old worker claimed unexpected kind %q", j.Kind)
				}
			}

			// 确认未知任务 export.csv 完好留在 pending，attempts=0、lock_version=0、locked_by=NULL。
			for _, id := range unknownIDs {
				var (
					status   string
					attempts int
					lockVer  int64
					lockedBy *string
				)
				if err := store.db.QueryRowContext(ctx,
					`SELECT status, attempts, lock_version, locked_by FROM jobs WHERE id = $1`, id,
				).Scan(&status, &attempts, &lockVer, &lockedBy); err != nil {
					t.Fatalf("inspect export.csv %d: %v", id, err)
				}
				if status != job.StatusPending || attempts != 0 || lockVer != 0 || lockedBy != nil {
					t.Fatalf("export.csv %d mutated: status=%q attempts=%d lockVer=%d lockedBy=%v",
						id, status, attempts, lockVer, lockedBy)
				}
			}

			// 3. 新版 worker 带着 export.csv 声明接盘：
			//    fairness 模式下 old-worker 仍在占用 tenantA 全部 2 个运行并发额度，因此先拿 B+平台（2 条）；
			//    释放 old-worker 在途任务后再抢一次，即可拿齐剩余的 tenantA export.csv。
			claimedNew, err := store.Claim(ctx, job.ClaimParams{
				Kinds:        []string{"export.csv"},
				Limit:        10,
				MaxPerTenant: maxPerTenant,
				Lease:        time.Minute,
				LockedBy:     "new-worker",
			})
			if err != nil {
				t.Fatalf("Claim new worker: %v", err)
			}
			wantFirstNew := 3
			if maxPerTenant > 0 {
				wantFirstNew = 2
			}
			if len(claimedNew) != wantFirstNew {
				t.Fatalf("claimedNew = %d, want %d export.csv jobs", len(claimedNew), wantFirstNew)
			}
			for _, j := range claimedNew {
				if j.Kind != "export.csv" {
					t.Errorf("new worker got kind %q, want export.csv", j.Kind)
				}
			}

			for _, j := range claimedOld {
				if err := store.Complete(ctx, j.ID, "old-worker", j.LockVersion); err != nil {
					t.Fatalf("Complete old job %d: %v", j.ID, err)
				}
			}
			if maxPerTenant > 0 {
				claimedNewRest, err := store.Claim(ctx, job.ClaimParams{
					Kinds:        []string{"export.csv"},
					Limit:        10,
					MaxPerTenant: maxPerTenant,
					Lease:        time.Minute,
					LockedBy:     "new-worker",
				})
				if err != nil {
					t.Fatalf("Claim new worker after old complete: %v", err)
				}
				if len(claimedNewRest) != 1 || claimedNewRest[0].Kind != "export.csv" ||
					claimedNewRest[0].TenantID == nil || *claimedNewRest[0].TenantID != tenantA {
					t.Fatalf("claimedNewRest = %+v, want remaining export.csv for tenantA", claimedNewRest)
				}
			}
		})
	}
}

func TestJobInvitationEmailTokenSanitization(t *testing.T) {
	store, tenantID := newTestJobStore(t)
	ctx := context.Background()

	readPayload := func(jobID int64) string {
		t.Helper()
		var raw string
		if err := store.db.QueryRowContext(ctx, `SELECT payload::text FROM jobs WHERE id = $1`, jobID).Scan(&raw); err != nil {
			t.Fatalf("select job %d payload: %v", jobID, err)
		}
		return raw
	}

	// 1. Retry 保留 token 以便退避重试继续发送直兑链接；Complete 后立即剥离 token 并保留 invitation_id。
	idComplete, err := store.Enqueue(ctx, EnqueueParams{
		Kind:        job.KindInvitationEmail,
		TenantID:    &tenantID,
		Payload:     map[string]any{"invitation_id": 101, "token": "orii_secret_complete"},
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("Enqueue complete: %v", err)
	}
	claimed, err := store.Claim(ctx, job.ClaimParams{
		Kinds:    []string{job.KindInvitationEmail},
		Limit:    1,
		Lease:    time.Minute,
		LockedBy: "w-mail",
	})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("Claim complete job = %+v err=%v", claimed, err)
	}
	if err := store.Retry(ctx, job.RetryParams{
		ID:             claimed[0].ID,
		LockedBy:       "w-mail",
		LockVersion:    claimed[0].LockVersion,
		Delay:          0,
		LastError:      "451 temp error",
		ConsumeAttempt: true,
	}); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if afterRetry := readPayload(idComplete); !strings.Contains(afterRetry, "orii_secret_complete") {
		t.Fatalf("payload after Retry lost token: %s", afterRetry)
	}

	claimed2, err := store.Claim(ctx, job.ClaimParams{
		Kinds:    []string{job.KindInvitationEmail},
		Limit:    1,
		Lease:    time.Minute,
		LockedBy: "w-mail",
	})
	if err != nil || len(claimed2) != 1 {
		t.Fatalf("Claim retried job = %+v err=%v", claimed2, err)
	}
	if err := store.Complete(ctx, claimed2[0].ID, "w-mail", claimed2[0].LockVersion); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	afterComplete := readPayload(idComplete)
	if strings.Contains(afterComplete, "token") || !strings.Contains(afterComplete, "101") {
		t.Fatalf("payload after Complete = %s, want token removed and invitation_id kept", afterComplete)
	}

	// 2. Dead 终态同步剥离 token。
	idDead, err := store.Enqueue(ctx, EnqueueParams{
		Kind:        job.KindInvitationEmail,
		TenantID:    &tenantID,
		Payload:     map[string]any{"invitation_id": 102, "token": "orii_secret_dead"},
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("Enqueue dead: %v", err)
	}
	claimedDead, err := store.Claim(ctx, job.ClaimParams{
		Kinds:    []string{job.KindInvitationEmail},
		Limit:    1,
		Lease:    time.Minute,
		LockedBy: "w-mail",
	})
	if err != nil || len(claimedDead) != 1 {
		t.Fatalf("Claim dead job = %+v err=%v", claimedDead, err)
	}
	if err := store.Dead(ctx, claimedDead[0].ID, "w-mail", claimedDead[0].LockVersion, "550 permanent"); err != nil {
		t.Fatalf("Dead: %v", err)
	}
	afterDead := readPayload(idDead)
	if strings.Contains(afterDead, "token") || !strings.Contains(afterDead, "102") {
		t.Fatalf("payload after Dead = %s, want token removed and invitation_id kept", afterDead)
	}

	// 3. ReapExpired 超限转 dead 剥离 token；未超限回 pending 保留 token。
	idReapRetry, err := store.Enqueue(ctx, EnqueueParams{
		Kind:        job.KindInvitationEmail,
		TenantID:    &tenantID,
		Payload:     map[string]any{"invitation_id": 103, "token": "orii_secret_reap_retry"},
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("Enqueue reap retry: %v", err)
	}
	idReapDead, err := store.Enqueue(ctx, EnqueueParams{
		Kind:        job.KindInvitationEmail,
		TenantID:    &tenantID,
		Payload:     map[string]any{"invitation_id": 104, "token": "orii_secret_reap_dead"},
		MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("Enqueue reap dead: %v", err)
	}
	if _, err := store.Claim(ctx, job.ClaimParams{
		Kinds:    []string{job.KindInvitationEmail},
		Limit:    10,
		Lease:    time.Millisecond,
		LockedBy: "crashed-worker",
	}); err != nil {
		t.Fatalf("Claim reap jobs: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET locked_until = now() - interval '1 minute' WHERE id IN ($1, $2)`, idReapRetry, idReapDead); err != nil {
		t.Fatalf("expire leases: %v", err)
	}
	if _, err := store.ReapExpired(ctx, 0, 10); err != nil {
		t.Fatalf("ReapExpired: %v", err)
	}
	if got := readPayload(idReapRetry); !strings.Contains(got, "orii_secret_reap_retry") {
		t.Fatalf("payload after ReapExpired->pending lost token: %s", got)
	}
	if got := readPayload(idReapDead); strings.Contains(got, "token") || !strings.Contains(got, "104") {
		t.Fatalf("payload after ReapExpired->dead = %s, want token removed and invitation_id kept", got)
	}
}
