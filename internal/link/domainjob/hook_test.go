package domainjob

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
	"ori/internal/platform/pgdb"
)

func TestVerifyHookManualReverifyNeverDroppedByRunningOrBackoffJob(t *testing.T) {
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
		t.Fatalf("refusing non-test database %q", dbName)
	}

	ctx := context.Background()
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

	if _, err := db.ExecContext(ctx, `TRUNCATE jobs, tenants RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}
	var tenantID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('domainjob-hook-test') RETURNING id`).Scan(&tenantID); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}

	hook := VerifyHook()
	t0 := time.Now().UTC()

	// 1. 首次创建域名入队（Manual=false）带去重键，同一事件重发去重为 1 条 pending 任务。
	for range 2 {
		if err := pgtx.WithTenantTx(ctx, db, tenantID, nil, func(tx *sql.Tx) error {
			return hook(ctx, tx, link.DomainVerifyRequestedEvent{
				TenantID:    tenantID,
				DomainID:    42,
				Host:        "go.hook.example",
				RequestedAt: t0,
				Manual:      false,
			})
		}); err != nil {
			t.Fatalf("initial VerifyHook: %v", err)
		}
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE kind = $1 AND tenant_id = $2`, job.KindDomainVerify, tenantID).Scan(&count); err != nil {
		t.Fatalf("count jobs after create: %v", err)
	}
	if count != 1 {
		t.Fatalf("jobs after duplicate create = %d, want 1", count)
	}

	// 2. 模拟首条任务已进入 running（末次尝试刚把域名写 failed、尚未标记 done）：
	//    此时人工点击重新验证（Manual=true）必须成功插入新 pending 任务，绝不能被 uq_jobs_dedup_active 吞掉。
	if _, err := db.ExecContext(ctx, `UPDATE jobs SET status = 'running', locked_at = now(), locked_until = now() + interval '1 minute', locked_by = 'w1' WHERE kind = $1`, job.KindDomainVerify); err != nil {
		t.Fatalf("mark job running: %v", err)
	}
	if err := pgtx.WithTenantTx(ctx, db, tenantID, nil, func(tx *sql.Tx) error {
		return hook(ctx, tx, link.DomainVerifyRequestedEvent{
			TenantID:    tenantID,
			DomainID:    42,
			Host:        "go.hook.example",
			RequestedAt: t0.Add(time.Second),
			Manual:      true,
		})
	}); err != nil {
		t.Fatalf("manual VerifyHook while running: %v", err)
	}

	var pendingCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE kind = $1 AND tenant_id = $2 AND status = 'pending'`, job.KindDomainVerify, tenantID).Scan(&pendingCount); err != nil {
		t.Fatalf("count pending jobs: %v", err)
	}
	if pendingCount != 1 {
		t.Fatalf("pending jobs after manual reverify during running = %d, want 1", pendingCount)
	}
}
