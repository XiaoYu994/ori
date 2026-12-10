package pgtx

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

	"ori/internal/audit"
	"ori/internal/platform/pgdb"
)

func TestRequireAuditMetaFailClosedAndFallback(t *testing.T) {
	ctx := context.Background()

	if _, _, _, err := RequireAuditMeta(ctx); !errors.Is(err, audit.ErrMissingMeta) {
		t.Fatalf("RequireAuditMeta(empty) = %v, want ErrMissingMeta", err)
	}

	invalidCtx := audit.WithMeta(ctx, audit.Meta{ActorKind: audit.ActorKind("rogue")})
	if _, _, _, err := RequireAuditMeta(invalidCtx); err == nil {
		t.Fatal("RequireAuditMeta(invalid) = nil, want error")
	}

	userCtx := audit.WithMeta(ctx, audit.UserMeta(42, "req-1"))
	kind, actorID, reqID, err := RequireAuditMeta(userCtx)
	if err != nil || kind != string(audit.ActorUser) || !actorID.Valid || actorID.Int64 != 42 || reqID != "req-1" {
		t.Fatalf("RequireAuditMeta(user) = (%q, %+v, %q, %v)", kind, actorID, reqID, err)
	}

	// RequireAuditMetaOrUser 仅在 ctx 无元数据时回退到显式 userID；ctx 中非法元数据绝不回退掩盖。
	if _, _, _, err := RequireAuditMetaOrUser(invalidCtx, 42); err == nil {
		t.Fatal("RequireAuditMetaOrUser(invalid ctx, explicit user) = nil, want error")
	}
	if _, _, _, err := RequireAuditMetaOrUser(ctx, 0); !errors.Is(err, audit.ErrMissingMeta) {
		t.Fatalf("RequireAuditMetaOrUser(empty, 0) = %v, want ErrMissingMeta", err)
	}
	fbKind, fbID, fbReq, err := RequireAuditMetaOrUser(ctx, 99)
	if err != nil || fbKind != string(audit.ActorUser) || !fbID.Valid || fbID.Int64 != 99 || fbReq != "" {
		t.Fatalf("RequireAuditMetaOrUser(fallback) = (%q, %+v, %q, %v)", fbKind, fbID, fbReq, err)
	}
}

type testTxEvent string

func (e testTxEvent) TxEventName() string { return string(e) }

func TestDispatchHooksOrderShortCircuitAndNil(t *testing.T) {
	var order []string
	wantErr := errors.New("boom")

	err := DispatchHooks(context.Background(), nil, []TxHook{
		nil,
		func(_ context.Context, _ *sql.Tx, ev TxEvent) error {
			order = append(order, "h1:"+ev.TxEventName())
			return nil
		},
		func(_ context.Context, _ *sql.Tx, _ TxEvent) error {
			order = append(order, "h2")
			return wantErr
		},
		func(_ context.Context, _ *sql.Tx, _ TxEvent) error {
			order = append(order, "h3")
			return nil
		},
	}, testTxEvent("link.created"))

	if !errors.Is(err, wantErr) {
		t.Fatalf("DispatchHooks err = %v, want %v", err, wantErr)
	}
	if len(order) != 2 || order[0] != "h1:link.created" || order[1] != "h2" {
		t.Fatalf("DispatchHooks execution order = %v, want [h1:link.created h2]", order)
	}
}

func TestParseMonthlyPartitionProtectsDefaultAndBadNames(t *testing.T) {
	spec := NewPartitionSpec("audit_logs", PartitionKeyTimestamptz)

	for _, skip := range []string{
		"audit_logs_default",
		"audit_logs_2026_00",
		"audit_logs_2026_13",
		"audit_logs_2026_1",
		"other_2026_11",
		"audit_logs_2026_11_extra",
	} {
		if _, _, _, ok := parseMonthlyPartition(spec.pattern, skip); ok {
			t.Errorf("parseMonthlyPartition(%q) = true, want false", skip)
		}
	}

	gotYear, gotMonth, gotDec, ok := parseMonthlyPartition(spec.pattern, "audit_logs_2026_12")
	wantDec := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	if !ok || gotYear != 2026 || gotMonth != 12 || !gotDec.Equal(wantDec) {
		t.Fatalf("parseMonthlyPartition(2026_12) = (%d, %d, %v, %v), want (2026, 12, %v, true)", gotYear, gotMonth, gotDec, ok, wantDec)
	}
}

func TestEnqueueJobsBatchValidation(t *testing.T) {
	ctx := context.Background()
	if err := EnqueueJobsBatch[int](ctx, nil, "link.risk_scan", 1, nil); err != nil {
		t.Fatalf("empty EnqueueJobsBatch = %v, want nil", err)
	}
	if err := EnqueueJobsBatch(ctx, nil, "link.risk_scan", 1, []int{1}); err == nil {
		t.Fatal("nil tx with non-empty payloads = nil, want error")
	}
}

func TestPartitionValidationAndConcurrency(t *testing.T) {
	ctx := context.Background()
	specs := []PartitionSpec{NewPartitionSpec("audit_logs", PartitionKeyTimestamptz)}
	now := time.Now().UTC()

	if _, err := EnsureMonthlyPartitions(ctx, nil, specs, now, -1); err == nil {
		t.Fatal("EnsureMonthlyPartitions(-1) = nil, want error")
	}
	if _, err := DropExpiredMonthlyPartitions(ctx, nil, specs, now, 0); err == nil {
		t.Fatal("DropExpiredMonthlyPartitions(0) = nil, want error")
	}

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		return
	}
	db, err := pgdb.Open(ctx, dsn, pgdb.PoolConfig{ApplicationName: "pgtx-test"})
	if err != nil {
		t.Fatalf("pgdb.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	release, err := pgdb.HoldTestDBLock(ctx, db)
	if err != nil {
		t.Fatalf("hold test db lock: %v", err)
	}
	defer release()

	// EnsureMonthlyPartitions 应允许多个并发副本同时调用而不会触发建表竞争错误。
	const workers = 4
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Go(func() {
			<-start
			_, ensureErr := EnsureMonthlyPartitions(ctx, db, specs, now.AddDate(0, 1, 0), 2)
			errCh <- ensureErr
		})
	}
	close(start)
	wg.Wait()
	close(errCh)

	for ensureErr := range errCh {
		if ensureErr != nil {
			t.Fatalf("concurrent EnsureMonthlyPartitions error: %v", ensureErr)
		}
	}
}

func TestPartitionMaintenanceAsNonOwnerAppRoleAndDeniedForTenant(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	adminDB, err := pgdb.Open(ctx, dsn, pgdb.PoolConfig{ApplicationName: "pgtx-role-test"})
	if err != nil {
		t.Fatalf("pgdb.Open: %v", err)
	}
	defer func() { _ = adminDB.Close() }()

	release, err := pgdb.HoldTestDBLock(ctx, adminDB)
	if err != nil {
		t.Fatalf("hold test db lock: %v", err)
	}
	defer release()

	const (
		roleName = "ori_app_partition_it_test"
		rolePass = "ori_app_partition_it_pass"
		testPart = "audit_logs_2001_07"
	)

	// 若当前测试连接不具备 CREATEROLE 权限，跳过角色建删（本地开发与 CI 均具备）。
	var canCreateRole bool
	if err := adminDB.QueryRowContext(ctx, `SELECT rolsuper OR rolcreaterole FROM pg_roles WHERE rolname = current_user`).Scan(&canCreateRole); err != nil {
		t.Fatalf("check role privileges: %v", err)
	}
	if !canCreateRole {
		t.Skip("current test database user cannot create temporary test role")
	}

	cleanup := func() {
		_, _ = adminDB.ExecContext(ctx, `DROP TABLE IF EXISTS `+testPart)
		_, _ = adminDB.ExecContext(ctx, `REVOKE ALL ON FUNCTION ori_ensure_monthly_partition(TEXT, INT, INT) FROM `+roleName)
		_, _ = adminDB.ExecContext(ctx, `REVOKE ALL ON FUNCTION ori_drop_monthly_partition(TEXT, INT, INT) FROM `+roleName)
		_, _ = adminDB.ExecContext(ctx, `REVOKE USAGE ON SCHEMA public FROM `+roleName)
		_, _ = adminDB.ExecContext(ctx, `DROP ROLE IF EXISTS `+roleName)
	}
	cleanup()
	t.Cleanup(cleanup)

	if _, err := adminDB.ExecContext(ctx, `CREATE ROLE `+roleName+` LOGIN PASSWORD '`+rolePass+`' NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT`); err != nil {
		t.Fatalf("create non-owner role: %v", err)
	}
	if _, err := adminDB.ExecContext(ctx, `GRANT USAGE ON SCHEMA public TO `+roleName); err != nil {
		t.Fatalf("grant schema usage: %v", err)
	}
	if _, err := adminDB.ExecContext(ctx, `GRANT EXECUTE ON FUNCTION ori_ensure_monthly_partition(TEXT, INT, INT), ori_drop_monthly_partition(TEXT, INT, INT) TO `+roleName); err != nil {
		t.Fatalf("grant execute on partition helpers: %v", err)
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	u.User = url.UserPassword(roleName, rolePass)
	appDB, err := pgdb.Open(ctx, u.String(), pgdb.PoolConfig{ApplicationName: "pgtx-nonowner-app"})
	if err != nil {
		t.Fatalf("open db as non-owner %s: %v", roleName, err)
	}
	defer func() { _ = appDB.Close() }()

	specs := []PartitionSpec{NewPartitionSpec("audit_logs", PartitionKeyTimestamptz)}
	// 使用历史年份 2001-07（远早于当前 2026 分区），避免 DropExpiredMonthlyPartitions 误删测试库的当前月分区。
	targetMonth := time.Date(2001, time.July, 15, 0, 0, 0, 0, time.UTC)

	// 1. 非表属主、无任何 DDL 权限的运行角色通过 SECURITY DEFINER 助手函数可预建与删除过期月分区。
	created, err := EnsureMonthlyPartitions(ctx, appDB, specs, targetMonth, 0)
	if err != nil || created != 1 {
		t.Fatalf("non-owner EnsureMonthlyPartitions = (%d, %v), want (1, nil)", created, err)
	}
	// 幂等重复调用返回 0 且无错误。
	createdAgain, err := EnsureMonthlyPartitions(ctx, appDB, specs, targetMonth, 0)
	if err != nil || createdAgain != 0 {
		t.Fatalf("non-owner EnsureMonthlyPartitions(2nd) = (%d, %v), want (0, nil)", createdAgain, err)
	}
	dropped, err := DropExpiredMonthlyPartitions(ctx, appDB, specs, time.Date(2001, time.September, 1, 0, 0, 0, 0, time.UTC), 1)
	if err != nil || dropped != 1 {
		t.Fatalf("non-owner DropExpiredMonthlyPartitions = (%d, %v), want (1, nil)", dropped, err)
	}
	var reg sql.NullString
	if err := adminDB.QueryRowContext(ctx, `SELECT to_regclass($1)`, testPart).Scan(&reg); err != nil || reg.Valid {
		t.Fatalf("expected %s dropped by non-owner role, reg=%v err=%v", testPart, reg, err)
	}

	// 2. 禁止未在白名单内的任意表名被助手函数操作。
	var dummy bool
	if err := appDB.QueryRowContext(ctx, `SELECT ori_drop_monthly_partition('links', 2026, 1)`).Scan(&dummy); err == nil || !strings.Contains(err.Error(), "unsupported partitioned parent table") {
		t.Fatalf("non-allowlisted table err = %v, want unsupported partitioned parent table", err)
	}

	// 3. 租户受限角色 ori_tenant 绝不得具备调用分区维护函数的权限（42501）。
	err = WithTenantTx(ctx, adminDB, 1, nil, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT ori_ensure_monthly_partition('audit_logs', 2001, 8)`).Scan(&dummy)
	})
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("ori_tenant calling ori_ensure_monthly_partition err = %v, want permission denied", err)
	}
}
