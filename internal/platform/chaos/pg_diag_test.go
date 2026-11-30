package chaos

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"ori/internal/platform/pgdb"
)

func TestPostgresLocksIdleInTransactionBlocksDDL(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	db, err := pgdb.Open(context.Background(), dsn, pgdb.PoolConfig{
		MaxOpenConns:    6,
		MaxIdleConns:    4,
		ConnMaxLifetime: time.Minute,
		ConnMaxIdleTime: time.Minute,
	})
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	defer func() { _ = db.Close() }()

	release, err := pgdb.HoldTestDBLock(context.Background(), db)
	if err != nil {
		t.Fatalf("hold test db lock: %v", err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Session A：开启事务执行普通 SELECT 后挂起为 idle in transaction（持有 links 的 AccessShareLock）。
	connA, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("connA: %v", err)
	}
	defer func() { _ = connA.Close() }()

	txA, err := connA.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin txA: %v", err)
	}
	defer func() { _ = txA.Rollback() }()

	var pidA int
	var cnt int64
	if err := txA.QueryRowContext(ctx, "SELECT pg_backend_pid(), (SELECT count(*) FROM links)").Scan(&pidA, &cnt); err != nil {
		t.Fatalf("session A select: %v", err)
	}

	// Session B：模拟在线 DDL 申请 ACCESS EXCLUSIVE 锁（配 3s lock_timeout 防真卡死）。
	connB, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("connB: %v", err)
	}
	defer func() { _ = connB.Close() }()

	txB, err := connB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin txB: %v", err)
	}
	defer func() { _ = txB.Rollback() }()

	var pidB int
	if err := txB.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pidB); err != nil {
		t.Fatalf("session B pid: %v", err)
	}
	if _, err := txB.ExecContext(ctx, "SET LOCAL lock_timeout = '3s'"); err != nil {
		t.Fatalf("set lock_timeout: %v", err)
	}

	lockErrCh := make(chan error, 1)
	go func() {
		_, lockErr := txB.ExecContext(ctx, "LOCK TABLE links IN ACCESS EXCLUSIVE MODE")
		lockErrCh <- lockErr
	}()

	// Session C：轮询 pg_stat_activity + pg_blocking_pids + pg_locks 精确定位阻塞源 PID。
	var (
		foundBlocking bool
		blockerState  string
		waitType      string
		lockReport    string
	)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var (
			waitEvType sql.NullString
			waitEv     sql.NullString
			blockerPID sql.NullInt64
			bState     sql.NullString
			bQuery     sql.NullString
		)
		qErr := db.QueryRowContext(ctx, `
			SELECT
				blocked.wait_event_type,
				blocked.wait_event,
				blocker.pid,
				blocker.state,
				blocker.query
			FROM pg_stat_activity blocked
			CROSS JOIN LATERAL unnest(pg_blocking_pids(blocked.pid)) AS blocker_id
			JOIN pg_stat_activity blocker ON blocker.pid = blocker_id
			WHERE blocked.pid = $1 AND blocker.pid = $2
		`, pidB, pidA).Scan(&waitEvType, &waitEv, &blockerPID, &bState, &bQuery)
		if qErr == nil && blockerPID.Valid && int(blockerPID.Int64) == pidA {
			foundBlocking = true
			blockerState = bState.String
			waitType = waitEvType.String

			rows, lErr := db.QueryContext(ctx, `
				SELECT pid, locktype, relation::regclass::text, mode, granted
				FROM pg_locks
				WHERE pid IN ($1, $2) AND locktype = 'relation'
				ORDER BY pid, granted DESC
			`, pidA, pidB)
			if lErr == nil {
				lockReport = func() string {
					defer func() { _ = rows.Close() }()
					var sb strings.Builder
					for rows.Next() {
						var (
							pid     int
							ltype   string
							rel     sql.NullString
							mode    string
							granted bool
						)
						if sErr := rows.Scan(&pid, &ltype, &rel, &mode, &granted); sErr == nil {
							fmt.Fprintf(&sb, "pid=%d rel=%s mode=%s granted=%v; ", pid, rel.String, mode, granted)
						}
					}
					if rErr := rows.Err(); rErr != nil {
						t.Fatalf("pg_locks rows err: %v", rErr)
					}
					return sb.String()
				}()
			}
			t.Logf("Lock diagnosis: blocked_pid=%d wait=%s/%s blocker_pid=%d blocker_state=%q blocker_last_query=%q locks=[%s]",
				pidB, waitEvType.String, waitEv.String, blockerPID.Int64, bState.String, bQuery.String, lockReport)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 释放阻塞源 Session A，验证 Session B 立刻拿到锁并继续完成。
	if err := txA.Rollback(); err != nil {
		t.Fatalf("rollback txA: %v", err)
	}
	if lockErr := <-lockErrCh; lockErr != nil {
		t.Fatalf("session B LOCK TABLE failed after blocker released: %v", lockErr)
	}
	_ = txB.Rollback()

	if !foundBlocking {
		t.Fatalf("failed to observe pidA (%d) blocking pidB (%d) in pg_stat_activity", pidA, pidB)
	}
	if waitType != "Lock" {
		t.Errorf("wait_event_type = %q, want Lock", waitType)
	}
	if blockerState != "idle in transaction" {
		t.Errorf("blocker state = %q, want \"idle in transaction\"", blockerState)
	}
}

func TestPostgresPgxGenericVsCustomPlan(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	db, err := pgdb.Open(ctx, dsn, pgdb.PoolConfig{
		MaxOpenConns:    2,
		MaxIdleConns:    2,
		ConnMaxLifetime: time.Minute,
		ConnMaxIdleTime: time.Minute,
	})
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	defer func() { _ = db.Close() }()

	// 固定在单条连接上，确保命中同一连接内的 pgx Statement Cache 与服务端 pg_prepared_statements。
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("db.Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `
		CREATE TEMP TABLE tmp_skew_links (
			id BIGINT PRIMARY KEY,
			tenant_id BIGINT NOT NULL,
			code TEXT NOT NULL
		);
		CREATE INDEX idx_tmp_skew_tenant ON tmp_skew_links (tenant_id);
		INSERT INTO tmp_skew_links (id, tenant_id, code)
		SELECT g, CASE WHEN g <= 19800 THEN 1 ELSE 2 END, 'c' || g::text
		FROM generate_series(1, 20000) AS g;
		ANALYZE tmp_skew_links;
	`); err != nil {
		t.Fatalf("seed temp skew table: %v", err)
	}

	// 1. 均匀主键等值查询：连续执行 8 次，PostgreSQL 默认 plan_cache_mode=auto 前 5 次走 custom_plans，第 6 次起切入 generic_plans。
	const pkQuery = "SELECT code FROM tmp_skew_links WHERE id = $1"
	for i := range 8 {
		var code string
		if err := conn.QueryRowContext(ctx, pkQuery, int64(i+1)).Scan(&code); err != nil {
			t.Fatalf("pkQuery run %d: %v", i+1, err)
		}
	}

	var customPlans, genericPlans int64
	if err := conn.QueryRowContext(ctx, `
		SELECT custom_plans, generic_plans
		FROM pg_prepared_statements
		WHERE statement = $1
	`, pkQuery).Scan(&customPlans, &genericPlans); err != nil {
		t.Fatalf("inspect pg_prepared_statements for pkQuery: %v", err)
	}
	t.Logf("pgx prepared pkQuery after 8 runs: custom_plans=%d generic_plans=%d", customPlans, genericPlans)
	if customPlans != 5 || genericPlans < 3 {
		t.Errorf("pkQuery plans = (custom=%d, generic=%d), want custom=5 and generic>=3", customPlans, genericPlans)
	}

	// 2. 严重偏斜列查询：tenant_id=1（19,800 行，99%）vs tenant_id=2（200 行，1%）。
	const skewQuery = "SELECT count(*) FROM tmp_skew_links WHERE tenant_id = $1"
	for i := range 8 {
		tid := int64(2)
		if i%2 == 1 {
			tid = 1
		}
		var count int64
		if err := conn.QueryRowContext(ctx, skewQuery, tid).Scan(&count); err != nil {
			t.Fatalf("skewQuery run %d: %v", i+1, err)
		}
	}

	var skewCustom, skewGeneric int64
	if err := conn.QueryRowContext(ctx, `
		SELECT custom_plans, generic_plans
		FROM pg_prepared_statements
		WHERE statement = $1
	`, skewQuery).Scan(&skewCustom, &skewGeneric); err != nil {
		t.Fatalf("inspect pg_prepared_statements for skewQuery: %v", err)
	}

	explainMode := func(mode string, tid int64) string {
		tx, txErr := conn.BeginTx(ctx, nil)
		if txErr != nil {
			t.Fatalf("begin explain tx: %v", txErr)
		}
		defer func() { _ = tx.Rollback() }()
		if _, setErr := tx.ExecContext(ctx, "SET LOCAL plan_cache_mode = "+mode); setErr != nil {
			t.Fatalf("set plan_cache_mode=%s: %v", mode, setErr)
		}
		if _, prepErr := tx.ExecContext(ctx, "PREPARE p_skew (bigint) AS SELECT count(*) FROM tmp_skew_links WHERE tenant_id = $1"); prepErr != nil {
			t.Fatalf("prepare p_skew: %v", prepErr)
		}
		rows, expErr := tx.QueryContext(ctx, fmt.Sprintf("EXPLAIN (ANALYZE, BUFFERS) EXECUTE p_skew(%d)", tid))
		if expErr != nil {
			t.Fatalf("explain execute: %v", expErr)
		}
		lines := func() []string {
			defer func() { _ = rows.Close() }()
			var out []string
			for rows.Next() {
				var line string
				if sErr := rows.Scan(&line); sErr != nil {
					t.Fatalf("scan explain: %v", sErr)
				}
				out = append(out, line)
			}
			if rErr := rows.Err(); rErr != nil {
				t.Fatalf("explain rows err: %v", rErr)
			}
			return out
		}()
		_, _ = tx.ExecContext(ctx, "DEALLOCATE p_skew")
		return strings.Join(lines, "\n")
	}

	customBig := explainMode("force_custom_plan", 1)
	customSmall := explainMode("force_custom_plan", 2)
	genericBig := explainMode("force_generic_plan", 1)
	t.Logf("skewQuery prepared stats (8 runs): custom=%d generic=%d", skewCustom, skewGeneric)
	t.Logf("EXPLAIN force_custom_plan(tenant=1, 99%%):\n%s", customBig)
	t.Logf("EXPLAIN force_custom_plan(tenant=2, 1%%):\n%s", customSmall)
	t.Logf("EXPLAIN force_generic_plan(tenant=1, 99%%):\n%s", genericBig)

	if !strings.Contains(customSmall, "Index Only Scan") && !strings.Contains(customSmall, "Index Scan") {
		t.Errorf("expected custom plan for small tenant (1%%) to use Index Scan, got:\n%s", customSmall)
	}
	if !strings.Contains(customBig, "Seq Scan") {
		t.Errorf("expected custom plan for huge tenant (99%%) to use Seq Scan, got:\n%s", customBig)
	}
}

func TestPostgresStatStatementsAvailable(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := pgdb.Open(ctx, dsn, pgdb.PoolConfig{
		MaxOpenConns:    2,
		MaxIdleConns:    1,
		ConnMaxLifetime: time.Minute,
		ConnMaxIdleTime: time.Minute,
	})
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	defer func() { _ = db.Close() }()

	var installed int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM pg_extension WHERE extname = 'pg_stat_statements'").Scan(&installed); err != nil {
		t.Fatalf("check pg_stat_statements extension: %v", err)
	}
	if installed == 0 {
		t.Skip("pg_stat_statements extension is not enabled on TEST_DATABASE_URL (requires shared_preload_libraries=pg_stat_statements)")
	}

	rows, err := db.QueryContext(ctx, `
		SELECT calls, total_exec_time, left(query, 80)
		FROM pg_stat_statements
		ORDER BY total_exec_time DESC
		LIMIT 5
	`)
	if err != nil {
		t.Fatalf("query pg_stat_statements: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var calls int64
		var totalMs float64
		var q string
		if err := rows.Scan(&calls, &totalMs, &q); err != nil {
			t.Fatalf("scan pg_stat_statements: %v", err)
		}
		t.Logf("pg_stat_statements: calls=%d total_ms=%.2f query=%q", calls, totalMs, q)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}
}
