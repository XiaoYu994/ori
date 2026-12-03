package bulkimport

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"ori/internal/audit"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
	"ori/internal/tenant"
)

func openTestDB(t testing.TB) (*sql.DB, int64, int64) {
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

	ctx := audit.WithMeta(context.Background(), audit.SystemMeta("test"))
	db, err := pgdb.Open(ctx, dsn, pgdb.DefaultPoolConfig())
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	release, err := pgdb.HoldTestDBLock(ctx, db)
	if err != nil {
		t.Fatalf("hold test db lock: %v", err)
	}
	t.Cleanup(release)

	if _, err := db.ExecContext(ctx, `TRUNCATE domains, links, tags, link_tags, api_keys, tenants,
    link_clicks_daily, link_clicks_hourly, link_dimension_daily, link_visitors_daily, tenant_dimension_daily,
    users, user_identities, memberships, sessions, invitations, jobs, audit_logs,
    webhooks, webhook_deliveries, otp_challenges, idempotency_keys,
    import_jobs, import_job_errors RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	var t1, t2 int64
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name, link_quota) VALUES ('org-one', 4) RETURNING id`).Scan(&t1); err != nil {
		t.Fatalf("insert tenant 1: %v", err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name, link_quota) VALUES ('org-two', 100) RETURNING id`).Scan(&t2); err != nil {
		t.Fatalf("insert tenant 2: %v", err)
	}
	return db, t1, t2
}

func explainText(t *testing.T, ctx context.Context, db *sql.DB, sqlText string, args ...any) string {
	t.Helper()
	rows, err := db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		t.Fatalf("explain query %q: %v", sqlText, err)
	}
	defer func() { _ = rows.Close() }()

	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan explain: %v", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows explain: %v", err)
	}
	return strings.Join(lines, "\n")
}

func TestStoreLifecycleQuotaTagsHooksAuditAndResume(t *testing.T) {
	db, tenantID, otherTenantID := openTestDB(t)

	var (
		hookCalled int
		hookLinks  []link.Link
	)
	store := NewStore(db, WithTxHooks(func(_ context.Context, _ *sql.Tx, ev pgtx.TxEvent) error {
		if bc, ok := ev.(link.BulkCreatedEvent); ok {
			hookCalled++
			hookLinks = append(hookLinks, bc.Links...)
		}
		return nil
	}))

	ctx := context.Background()
	var userID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO users (email, name) VALUES ('alice@example.com', 'Alice') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO tags (tenant_id, name, color) VALUES ($1, 'VIP', 'yellow'), ($1, 'Promo', 'mint')`, tenantID); err != nil {
		t.Fatalf("insert tags: %v", err)
	}

	initiatorCtx := audit.WithMeta(ctx, audit.UserMeta(userID, "req-import-123"))

	// Create 3 active jobs to test tenant.DefaultMaxActiveImports = 3 enforcement on 4th.
	for i := range tenant.DefaultMaxActiveImports {
		if _, err := store.CreateImportJob(initiatorCtx, tenantID, "extra.csv", []byte("url\nhttps://example.com\n"), 1); err != nil {
			t.Fatalf("CreateImportJob %d: %v", i, err)
		}
	}
	if _, err := store.CreateImportJob(initiatorCtx, tenantID, "overflow.csv", []byte("url\nhttps://example.com\n"), 1); !errors.Is(err, ErrActiveLimitExceeded) {
		t.Fatalf("4th active job err = %v, want ErrActiveLimitExceeded", err)
	}

	// Mark 1 of the active jobs failed to free a concurrency slot, verifying FailImportJob clears source_csv & writes audit.
	workerCtx := audit.WithMeta(ctx, audit.SystemMeta("job:cleanup-test"))
	failedJob, transitioned, err := store.FailImportJob(workerCtx, tenantID, 3, "superseded by test")
	if err != nil || !transitioned || failedJob.Status != StatusFailed {
		t.Fatalf("FailImportJob = (%+v, %v, %v)", failedJob, transitioned, err)
	}
	var srcBytesAfterFail int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(octet_length(source_csv), -1) FROM import_jobs WHERE id = 3`).Scan(&srcBytesAfterFail); err != nil {
		t.Fatalf("check failed source_csv: %v", err)
	}
	if srcBytesAfterFail != -1 {
		t.Fatalf("expected source_csv NULL on failed job, got %d bytes", srcBytesAfterFail)
	}

	// Create target job with 5 rows (tenant quota = 4, 1 row has invalid URL, 1 missing tag, 3 valid -> 2 quota overflow? Wait: 1 bad url, 1 bad tag, remaining 4 valid: wait — put 2 valid + 1 bad url + 1 missing tag + 2 more valid = wait let's send 6 rows: 2 valid chunk 1, then chunk 2 has 1 bad url, 1 missing tag, 3 valid -> quota 4 takes 2 and fails 1 with LINK_QUOTA_EXCEEDED).
	expires := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	rawCSV := []byte("url,title,expires_at,tags\n" +
		"https://example.com/1,One," + expires.Format(time.RFC3339) + ",vip;promo\n" +
		"https://example.com/2,Two,,\n" +
		"javascript:alert(1),BadURL,,\n" +
		"https://example.com/3,MissingTag,,unknown_tag\n" +
		"https://example.com/4,Four,,VIP\n" +
		"https://example.com/5,OverQuota1,,\n" +
		"https://example.com/6,OverQuota2,,\n")

	rows, err := ParseCSV(rawCSV)
	if err != nil {
		t.Fatalf("ParseCSV: %v", err)
	}
	createdJob, err := store.CreateImportJob(initiatorCtx, tenantID, "campaign.csv", rawCSV, len(rows))
	if err != nil {
		t.Fatalf("CreateImportJob: %v", err)
	}
	if createdJob.TotalRows != 7 || createdJob.Status != StatusPending {
		t.Fatalf("createdJob = %+v", createdJob)
	}

	// RLS isolation check on GetImportJob and ListImportJobs.
	if _, err := store.GetImportJob(ctx, otherTenantID, createdJob.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant GetImportJob err = %v, want ErrNotFound", err)
	}
	otherJobs, err := store.ListImportJobs(ctx, ListJobsOptions{TenantID: otherTenantID, Limit: 10})
	if err != nil || len(otherJobs) != 0 {
		t.Fatalf("cross-tenant ListImportJobs = (%+v, %v)", otherJobs, err)
	}

	now := time.Now().UTC()

	// Chunk 1: rows 1..3 (2 valid + 1 invalid URL).
	j1, out1, err := store.ProcessChunk(workerCtx, tenantID, createdJob.ID, rows[:3], false, now)
	if err != nil {
		t.Fatalf("ProcessChunk 1: %v", err)
	}
	if j1.Status != StatusRunning || j1.SucceededRows != 2 || j1.FailedRows != 1 || j1.LastProcessedRow != 3 || out1.Completed {
		t.Fatalf("after chunk 1: job=%+v outcome=%+v", j1, out1)
	}

	// Simulate crash-resume replay with overlapping chunk rows[:4] -> row 1..3 ignored, only row 4 (missing tag) processed!
	j1b, out1b, err := store.ProcessChunk(workerCtx, tenantID, createdJob.ID, rows[:4], false, now)
	if err != nil {
		t.Fatalf("ProcessChunk resume overlap: %v", err)
	}
	if out1b.Succeeded != 0 || out1b.Failed != 1 || j1b.ProcessedRows != 4 || j1b.FailedRows != 2 || j1b.LastProcessedRow != 4 {
		t.Fatalf("after overlap chunk: job=%+v outcome=%+v", j1b, out1b)
	}

	// Chunk 2 (final): rows 5..7 (row 5 & 6 fit quota=4 -> usage=4; row 7 fails LINK_QUOTA_EXCEEDED).
	j2, out2, err := store.ProcessChunk(workerCtx, tenantID, createdJob.ID, rows[4:], true, now)
	if err != nil {
		t.Fatalf("ProcessChunk final: %v", err)
	}
	if !out2.Completed || j2.Status != StatusCompleted || j2.SucceededRows != 4 || j2.FailedRows != 3 || j2.ProcessedRows != 7 {
		t.Fatalf("after final chunk: job=%+v outcome=%+v", j2, out2)
	}

	// Idempotent replay of final chunk must do nothing.
	_, outReplay, err := store.ProcessChunk(workerCtx, tenantID, createdJob.ID, rows[4:], true, now)
	if err != nil || outReplay.Processed != 0 || !outReplay.Completed {
		t.Fatalf("idempotent terminal chunk = (%+v, %v)", outReplay, err)
	}

	// Verify source_csv cleared on completion, link_usage == 4, hooks fired twice (chunk1 & chunk2) with 4 links total.
	var srcLenAfterDone int
	var usage int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(octet_length(source_csv), -1) FROM import_jobs WHERE id = $1`, createdJob.ID).Scan(&srcLenAfterDone); err != nil {
		t.Fatalf("check completed source_csv: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT link_usage FROM tenants WHERE id = $1`, tenantID).Scan(&usage); err != nil {
		t.Fatalf("check link_usage: %v", err)
	}
	if srcLenAfterDone != -1 || usage != 4 || hookCalled != 2 || len(hookLinks) != 4 {
		t.Fatalf("post-completion state: srcLen=%d usage=%d hookCalled=%d hookLinks=%d", srcLenAfterDone, usage, hookCalled, len(hookLinks))
	}

	// Verify 3 import_job_errors persisted with Keyset paging.
	errsPage1, err := store.ListImportJobErrors(ctx, tenantID, createdJob.ID, 0, 2)
	if err != nil || len(errsPage1) != 2 || errsPage1[0].ErrorCode != "INVALID_URL" || errsPage1[1].ErrorCode != "TAG_NOT_FOUND" {
		t.Fatalf("errors page 1 = (%+v, %v)", errsPage1, err)
	}
	errsPage2, err := store.ListImportJobErrors(ctx, tenantID, createdJob.ID, errsPage1[1].RowNumber, 2)
	if err != nil || len(errsPage2) != 1 || errsPage2[0].ErrorCode != "LINK_QUOTA_EXCEEDED" || errsPage2[0].RowNumber != 7 {
		t.Fatalf("errors page 2 = (%+v, %v)", errsPage2, err)
	}

	// Verify summary audit log restored original user initiator + request_id (not worker SystemMeta!).
	var auditActorKind, auditReqID string
	var auditActorID int64
	if err := db.QueryRowContext(ctx, `
SELECT actor_kind, actor_id, request_id
FROM audit_logs
WHERE tenant_id = $1 AND action = $2 AND target_type = $3 AND target_id = $4`,
		tenantID, string(audit.ActionLinkBulkImport), string(audit.TargetImportJob), strconv.FormatInt(createdJob.ID, 10),
	).Scan(&auditActorKind, &auditActorID, &auditReqID); err != nil {
		t.Fatalf("query audit log: %v", err)
	}
	if auditActorKind != string(audit.ActorUser) || auditActorID != userID || auditReqID != "req-import-123" {
		t.Fatalf("audit actor = (%s, %d, %s), want (user, %d, req-import-123)", auditActorKind, auditActorID, auditReqID, userID)
	}
}

func TestStoreCleanupStaleAndExpiredAndExplainAnalyze(t *testing.T) {
	db, tenantID, _ := openTestDB(t)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `TRUNCATE import_jobs, import_job_errors RESTART IDENTITY`)
	})
	store := NewStore(db)
	ctx := context.Background()

	// Seed synthetic import_jobs across 50 tenants + import_job_errors so PostgreSQL uses indexes cleanly.
	if _, err := db.ExecContext(ctx, `
INSERT INTO import_jobs (
    tenant_id, actor_kind, actor_id, filename, status, total_rows, processed_rows, succeeded_rows, failed_rows,
    last_processed_row, source_csv, updated_at, finished_at
)
SELECT
    (g % 50) + 1,
    'system',
    NULL,
    'file-' || g || '.csv',
    CASE
        WHEN g <= 20 THEN 'running'
        ELSE 'completed'
    END,
    10,
    CASE WHEN g <= 20 THEN 0 ELSE 10 END,
    CASE WHEN g <= 20 THEN 0 ELSE 8 END,
    CASE WHEN g <= 20 THEN 0 ELSE 2 END,
    CASE WHEN g <= 20 THEN 0 ELSE 10 END,
    CASE WHEN g <= 20 THEN convert_to('url' || chr(10) || 'https://a.com', 'UTF8') ELSE NULL END,
    CASE
        WHEN g <= 10 THEN now() - interval '3 hours'
        ELSE now()
    END,
    CASE
        WHEN g <= 20 THEN NULL
        WHEN g <= 35 THEN now() - interval '45 days'
        ELSE now() - interval '1 day'
    END
FROM generate_series(1, 1000) AS g;

INSERT INTO import_job_errors (
    tenant_id, import_job_id, row_number, raw_url, error_code, error_message
)
SELECT
    ((g / 20) % 50) + 1,
    (g % 500) + 21,
    g,
    'https://bad.example/' || g,
    'INVALID_URL',
    'bad url'
FROM generate_series(1, 2000) AS g;

ANALYZE import_jobs;
ANALYZE import_job_errors;
`); err != nil {
		t.Fatalf("seed synthetic import data: %v", err)
	}

	now := time.Now().UTC()

	// Verify EXPLAIN (ANALYZE, BUFFERS) on all 4 migration 028 indexes before mutating synthetic rows.
	plans := []struct {
		name      string
		sql       string
		args      []any
		wantIndex string
		noSeqTbl  string
	}{
		{
			name:      "list_jobs_cursor",
			sql:       "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\n" + listImportJobsCursorSQL,
			args:      []any{tenantID, 950, 20},
			wantIndex: "idx_import_jobs_tenant_id",
			noSeqTbl:  "Seq Scan on import_jobs",
		},
		{
			name:      "list_errors_cursor",
			sql:       "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\n" + listImportJobErrorsCursorSQL,
			args:      []any{tenantID, 30, 5, 20},
			wantIndex: "idx_import_job_errors_tenant_job_row",
			noSeqTbl:  "Seq Scan on import_job_errors",
		},
		{
			name:      "cleanup_stale_active",
			sql:       "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\nSELECT id FROM import_jobs WHERE status IN ('pending', 'running') AND updated_at < $1 ORDER BY updated_at ASC, id ASC LIMIT $2",
			args:      []any{now.Add(-DefaultStaleTimeout), 50},
			wantIndex: "idx_import_jobs_active_updated",
			noSeqTbl:  "Seq Scan on import_jobs",
		},
		{
			name:      "cleanup_expired_terminal",
			sql:       "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\nSELECT id FROM import_jobs WHERE finished_at IS NOT NULL AND finished_at < $1 ORDER BY finished_at ASC, id ASC LIMIT $2",
			args:      []any{now.Add(-DefaultRetention), 50},
			wantIndex: "idx_import_jobs_finished_at",
			noSeqTbl:  "Seq Scan on import_jobs",
		},
	}

	for _, tc := range plans {
		plan := explainText(t, ctx, db, tc.sql, tc.args...)
		if !strings.Contains(plan, tc.wantIndex) || strings.Contains(plan, tc.noSeqTbl) {
			t.Errorf("%s missed %s:\n%s", tc.name, tc.wantIndex, plan)
		}
	}

	staleCount, err := store.CleanupStaleImportJobs(ctx, now.Add(-DefaultStaleTimeout), 50)
	if err != nil || staleCount != 10 {
		t.Fatalf("CleanupStaleImportJobs = (%d, %v), want 10", staleCount, err)
	}
	var staleAuditCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'link.bulk_import' AND target_type = 'import_job' AND metadata->>'reason' = 'stale_timeout'`).Scan(&staleAuditCount); err != nil {
		t.Fatalf("check stale audit logs: %v", err)
	}
	if staleAuditCount != 10 {
		t.Fatalf("stale audit log count = %d, want 10", staleAuditCount)
	}

	expiredCount, err := store.CleanupExpiredImportJobs(ctx, now.Add(-DefaultRetention), 50)
	if err != nil || expiredCount != 15 {
		t.Fatalf("CleanupExpiredImportJobs = (%d, %v), want 15", expiredCount, err)
	}

	// Verify expired job errors were deleted atomically (jobs 21..35 had finished_at 45 days ago).
	var remainingOrphanErrors int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM import_job_errors WHERE import_job_id BETWEEN 21 AND 35`).Scan(&remainingOrphanErrors); err != nil {
		t.Fatalf("check orphan errors: %v", err)
	}
	if remainingOrphanErrors != 0 {
		t.Fatalf("remaining orphan errors = %d, want 0", remainingOrphanErrors)
	}
}
