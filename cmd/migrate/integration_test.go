package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"ori/internal/platform/pgdb"
	"ori/migrations"
)

func openMigrateTestDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	name, err := databaseName(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	if name != "ori_test" && (!strings.HasPrefix(name, "ori_") || !strings.HasSuffix(name, "_test")) {
		t.Fatalf("refusing non-test database %q: must be ori_test or ori_*_test", name)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := pgdb.Open(ctx, dsn, pgdb.DefaultPoolConfig())
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	release, err := pgdb.HoldTestDBLock(ctx, db)
	if err != nil {
		_ = db.Close()
		t.Fatalf("hold test db lock: %v", err)
	}
	// LIFO：子测试注册的恢复函数先执行（仍在锁保护内），再释放咨询锁，最后关连接池。
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(release)
	return dsn, db
}

func ensureLatestCleanSchema(t *testing.T, dsn string, db *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var ver int
	var dirty bool
	err := db.QueryRowContext(ctx, `SELECT version, dirty FROM schema_migrations LIMIT 1`).Scan(&ver, &dirty)
	if err == nil && dirty {
		if _, fErr := applyMigrations(migrateOptions{
			op:           opForce,
			dsn:          dsn,
			forceVersion: ver,
		}); fErr != nil {
			t.Errorf("restore force %d: %v", ver, fErr)
		}
	}
	if _, upErr := applyMigrations(migrateOptions{
		op:               opUp,
		dsn:              dsn,
		lockTimeout:      defaultLockTimeout,
		statementTimeout: defaultStatementTimeout,
	}); upErr != nil {
		t.Errorf("restore up: %v", upErr)
	}
}

func TestMigrateIntegrationEmbedStepsForce(t *testing.T) {
	dsn, db := openMigrateTestDB(t)
	ensureLatestCleanSchema(t, dsn, db)
	t.Cleanup(func() {
		ensureLatestCleanSchema(t, dsn, db)
	})

	// 离开仓库根目录运行，验证 //go:embed 彻底脱离工作目录依赖。
	t.Chdir(t.TempDir())
	// MIGRATE_DATABASE_URL 优先级高于 DATABASE_URL。
	t.Setenv("MIGRATE_DATABASE_URL", dsn)
	t.Setenv("DATABASE_URL", "postgres://localhost/other_db")

	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	latest := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".up.sql") {
			latest++
		}
	}
	if latest < 27 {
		t.Fatalf("embedded up migrations = %d, want >= 27", latest)
	}
	prev := latest - 1

	runCLI := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if err := run(args, &stdout, &stderr, applyMigrations); err != nil {
			t.Fatalf("run(%v) error = %v (stderr=%s)", args, err, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}

	if got := runCLI("version"); got != "schema version: "+strconv.Itoa(latest) {
		t.Fatalf("initial version = %q, want %d", got, latest)
	}
	if got := runCLI("steps", "-n", "-1"); got != "schema version: "+strconv.Itoa(prev) {
		t.Fatalf("after steps -1 = %q, want %d", got, prev)
	}
	if got := runCLI("steps", "-n", "1"); got != "schema version: "+strconv.Itoa(latest) {
		t.Fatalf("after steps +1 = %q, want %d", got, latest)
	}

	// 模拟迁移中途失败标 dirty，验证 version 报错及 force -yes 修复闭环。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `UPDATE schema_migrations SET dirty = true`); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if err := run([]string{"version"}, &stdout, &stderr, applyMigrations); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("version on dirty schema = %v, want dirty error", err)
	}
	if got := runCLI("force", "-v", strconv.Itoa(latest), "-yes"); got != "schema version: "+strconv.Itoa(latest) {
		t.Fatalf("after force = %q, want %d", got, latest)
	}
}

func TestMigrateIntegrationTimeoutsAndNonTx(t *testing.T) {
	dsn, db := openMigrateTestDB(t)
	ctx := context.Background()

	// 1. 验证连接器级会话超时注入（有界与 0 不限制）。
	for _, tc := range []struct {
		lockT    time.Duration
		stmtT    time.Duration
		wantLock string
		wantStmt string
	}{
		{lockT: 250 * time.Millisecond, stmtT: 5 * time.Second, wantLock: "250ms", wantStmt: "5s"},
		{lockT: 0, stmtT: 0, wantLock: "0", wantStmt: "0"},
	} {
		mDB, mConn, err := openMigrationConn(ctx, dsn, tc.lockT, tc.stmtT)
		if err != nil {
			t.Fatalf("openMigrationConn(%v, %v): %v", tc.lockT, tc.stmtT, err)
		}
		var gotLock, gotStmt string
		if err := mConn.QueryRowContext(ctx, `SHOW lock_timeout`).Scan(&gotLock); err != nil {
			_ = mConn.Close()
			_ = mDB.Close()
			t.Fatalf("SHOW lock_timeout: %v", err)
		}
		if err := mConn.QueryRowContext(ctx, `SHOW statement_timeout`).Scan(&gotStmt); err != nil {
			_ = mConn.Close()
			_ = mDB.Close()
			t.Fatalf("SHOW statement_timeout: %v", err)
		}
		_ = mConn.Close()
		_ = mDB.Close()
		if gotLock != tc.wantLock || gotStmt != tc.wantStmt {
			t.Fatalf("session timeouts = (%q, %q), want (%q, %q)", gotLock, gotStmt, tc.wantLock, tc.wantStmt)
		}
	}

	/*
		2. 验证单文件单语句可在 PostgreSQL 非事务模式运行，且多语句会自动触发隐式事务限制：
		   VACUUM 与 CREATE INDEX CONCURRENTLY 命中完全相同的 PreventInTransactionBlock 检查，
		   同时避免并发 go test ./... 下同库其他包等待 pg_advisory_lock 产生的活跃 VirtualXID 导致 CONCURRENTLY 互锁。
	*/
	const (
		tmpTable = "ori_migrate_it_tmp"
		tmpMig   = "schema_migrations_it_test"
	)
	dropTmp := func() {
		_, _ = db.ExecContext(ctx, `DROP TABLE IF EXISTS `+tmpTable)
		_, _ = db.ExecContext(ctx, `DROP TABLE IF EXISTS `+tmpMig)
	}
	dropTmp()
	t.Cleanup(dropTmp)

	if _, err := db.ExecContext(ctx, `CREATE TABLE `+tmpTable+` (id BIGINT PRIMARY KEY, val TEXT)`); err != nil {
		t.Fatalf("create tmp table: %v", err)
	}

	fsys := fstest.MapFS{
		"001_non_tx.up.sql": &fstest.MapFile{
			Data: []byte(`VACUUM ori_migrate_it_tmp;`),
		},
		"001_non_tx.down.sql": &fstest.MapFile{
			Data: []byte(`SELECT 1;`),
		},
	}
	ver, err := applyMigrationsWithFS(migrateOptions{
		op:               opUp,
		dsn:              dsn,
		lockTimeout:      2 * time.Second,
		statementTimeout: 10 * time.Second,
	}, fsys, tmpMig)
	if err != nil {
		t.Fatalf("apply non-tx migration: %v", err)
	}
	if ver != "1" {
		t.Fatalf("version after non-tx = %q, want 1", ver)
	}

	// 同文件放两条语句时 PG 会包进隐式事务并拒绝对话（正是 concurrently-single-stmt 守门的原因）。
	fsys["002_multi_non_tx.up.sql"] = &fstest.MapFile{
		Data: []byte("SET lock_timeout = '2s';\nVACUUM ori_migrate_it_tmp;"),
	}
	fsys["002_multi_non_tx.down.sql"] = &fstest.MapFile{
		Data: []byte(`SELECT 1;`),
	}
	_, err = applyMigrationsWithFS(migrateOptions{
		op:               opUp,
		dsn:              dsn,
		lockTimeout:      2 * time.Second,
		statementTimeout: 10 * time.Second,
	}, fsys, tmpMig)
	if err == nil || !strings.Contains(err.Error(), "cannot run inside a transaction block") {
		t.Fatalf("multi-statement non-tx err = %v, want 'cannot run inside a transaction block'", err)
	}
	if _, err := applyMigrationsWithFS(migrateOptions{
		op:           opForce,
		dsn:          dsn,
		forceVersion: 1,
	}, fsys, tmpMig); err != nil {
		t.Fatalf("force clean tmp migrations: %v", err)
	}
	delete(fsys, "002_multi_non_tx.up.sql")
	delete(fsys, "002_multi_non_tx.down.sql")

	// 持有 ACCESS EXCLUSIVE 锁模拟在线大表冲突，验证 lock_timeout 在 200ms 左右快速失败而非无限等待。
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `LOCK TABLE `+tmpTable+` IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatalf("lock tmp table: %v", err)
	}

	fsys["002_add_col.up.sql"] = &fstest.MapFile{
		Data: []byte(`ALTER TABLE ori_migrate_it_tmp ADD COLUMN note TEXT;`),
	}
	fsys["002_add_col.down.sql"] = &fstest.MapFile{
		Data: []byte(`ALTER TABLE ori_migrate_it_tmp DROP COLUMN IF EXISTS note;`),
	}
	start := time.Now()
	_, err = applyMigrationsWithFS(migrateOptions{
		op:               opUp,
		dsn:              dsn,
		lockTimeout:      200 * time.Millisecond,
		statementTimeout: 5 * time.Second,
	}, fsys, tmpMig)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected lock_timeout error while table is exclusively locked")
	}
	if !strings.Contains(err.Error(), "lock timeout") && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected error = %v, want lock timeout", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("lock_timeout took %v, expected < 2s", elapsed)
	}
}
