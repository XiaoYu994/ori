package pgdb

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestHoldTestDBLockCanceledContextReturnsEarly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// db 为 nil 时若未在入口拦截 ctx.Err()，db.Conn 会立即 panic。
	release, err := HoldTestDBLock(ctx, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("HoldTestDBLock(canceled) = %v, want context.Canceled", err)
	}
	if release != nil {
		t.Fatal("expected nil release func on canceled context")
	}
}

func TestHoldTestDBLockPollLifecycle(t *testing.T) {
	t.Run("retries until acquired then unlocks once on release", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts, unlocks, closes int
			start := time.Now()
			release, err := holdTestDBLock(
				t.Context(),
				func(context.Context) (bool, error) {
					attempts++
					return attempts >= 3, nil
				},
				func() error {
					unlocks++
					return nil
				},
				func() error {
					closes++
					return nil
				},
			)
			if err != nil {
				t.Fatalf("holdTestDBLock: %v", err)
			}
			if attempts != 3 {
				t.Fatalf("attempts = %d, want 3", attempts)
			}
			if got := time.Since(start); got != 2*testDBLockPollInterval {
				t.Fatalf("elapsed = %v, want %v", got, 2*testDBLockPollInterval)
			}
			if unlocks != 0 || closes != 0 {
				t.Fatalf("before release: unlocks=%d closes=%d, want 0/0", unlocks, closes)
			}
			release()
			if unlocks != 1 || closes != 1 {
				t.Fatalf("after release: unlocks=%d closes=%d, want 1/1", unlocks, closes)
			}
		})
	})

	t.Run("context canceled while polling closes conn without unlock", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), testDBLockPollInterval+testDBLockPollInterval/2)
			defer cancel()

			var attempts, unlocks, closes int
			release, err := holdTestDBLock(
				ctx,
				func(context.Context) (bool, error) {
					attempts++
					return false, nil
				},
				func() error {
					unlocks++
					return nil
				},
				func() error {
					closes++
					return nil
				},
			)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", err)
			}
			if release != nil {
				t.Fatal("expected nil release func on timeout")
			}
			if attempts != 2 {
				t.Fatalf("attempts = %d, want 2", attempts)
			}
			if unlocks != 0 || closes != 1 {
				t.Fatalf("unlocks=%d closes=%d, want 0/1", unlocks, closes)
			}
		})
	})

	t.Run("tryLock error closes conn without unlock", func(t *testing.T) {
		wantErr := errors.New("boom")
		var unlocks, closes int
		release, err := holdTestDBLock(
			t.Context(),
			func(context.Context) (bool, error) {
				return false, wantErr
			},
			func() error {
				unlocks++
				return nil
			},
			func() error {
				closes++
				return nil
			},
		)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if release != nil {
			t.Fatal("expected nil release func on error")
		}
		if unlocks != 0 || closes != 1 {
			t.Fatalf("unlocks=%d closes=%d, want 0/1", unlocks, closes)
		}
	})
}

func TestHoldTestDBLockDoesNotBlockConcurrentIndex(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if dbName != "ori_test" && (!strings.HasPrefix(dbName, "ori_") || !strings.HasSuffix(dbName, "_test")) {
		t.Fatalf("refusing non-test database %q: must be ori_test or ori_*_test", dbName)
	}

	openCtx, cancelOpen := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelOpen()

	db1, err := Open(openCtx, dsn, DefaultPoolConfig())
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	t.Cleanup(func() { _ = db1.Close() })

	const waiterAppName = "ori-testlock-waiter"
	waiterCfg := DefaultPoolConfig()
	waiterCfg.ApplicationName = waiterAppName
	db2, err := Open(openCtx, dsn, waiterCfg)
	if err != nil {
		t.Fatalf("open db2: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	const (
		tmpTable = "ori_testlock_concurrent_idx_tmp"
		tmpIdx   = "idx_ori_testlock_concurrent_tmp_val"
	)
	dropTmp := func() {
		_, _ = db1.ExecContext(context.Background(), `DROP TABLE IF EXISTS `+tmpTable)
	}

	release1, err := HoldTestDBLock(t.Context(), db1)
	if err != nil {
		t.Fatalf("hold lock on db1: %v", err)
	}
	released1 := false
	release1Once := func() {
		if !released1 {
			released1 = true
			dropTmp()
			release1()
		}
	}
	t.Cleanup(release1Once)

	dropTmp()
	if _, err := db1.ExecContext(t.Context(), `CREATE TABLE `+tmpTable+` (id BIGINT PRIMARY KEY, val TEXT)`); err != nil {
		t.Fatalf("create tmp table: %v", err)
	}

	// 启动并发等待者，验证轮询等锁期间不会占用活跃 VirtualXID 阻塞 CONCURRENTLY DDL。
	type lockResult struct {
		release func()
		err     error
	}
	waitCh := make(chan lockResult, 1)
	waitCtx, cancelWait := context.WithCancel(t.Context())
	waitDone := false
	go func() {
		rel, lockErr := HoldTestDBLock(waitCtx, db2)
		waitCh <- lockResult{release: rel, err: lockErr}
	}()
	t.Cleanup(func() {
		cancelWait()
		if !waitDone {
			res := <-waitCh
			if res.release != nil {
				res.release()
			}
		}
	})

	// 确认等待者连接已实际发起 advisory_lock 查询，避免被 Open 建连 Ping 提前放行。
	deadline := time.Now().Add(2 * time.Second)
	for {
		var count int
		if err := db1.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND application_name = $1 AND query LIKE '%advisory_lock%'`,
			waiterAppName,
		).Scan(&count); err != nil {
			t.Fatalf("query pg_stat_activity: %v", err)
		}
		if count > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for db2 waiter session to execute advisory_lock")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 验证在等待者处于轮询期间，持锁方可执行带 lock_timeout 的 CREATE/DROP INDEX CONCURRENTLY。
	ddlConn, err := db1.Conn(t.Context())
	if err != nil {
		t.Fatalf("acquire ddl conn: %v", err)
	}
	defer func() {
		_, _ = ddlConn.ExecContext(context.Background(), `RESET lock_timeout`)
		_ = ddlConn.Close()
	}()

	if _, err := ddlConn.ExecContext(t.Context(), `SET lock_timeout = '1500ms'`); err != nil {
		t.Fatalf("set lock_timeout: %v", err)
	}
	if _, err := ddlConn.ExecContext(t.Context(), `CREATE INDEX CONCURRENTLY `+tmpIdx+` ON `+tmpTable+` (val)`); err != nil {
		t.Fatalf("CREATE INDEX CONCURRENTLY blocked by waiting HoldTestDBLock: %v", err)
	}
	if _, err := ddlConn.ExecContext(t.Context(), `DROP INDEX CONCURRENTLY `+tmpIdx); err != nil {
		t.Fatalf("DROP INDEX CONCURRENTLY blocked by waiting HoldTestDBLock: %v", err)
	}

	// 持锁期间等待者绝不能误获锁。
	select {
	case res := <-waitCh:
		waitDone = true
		if res.release != nil {
			res.release()
		}
		t.Fatalf("waiter returned prematurely while lock still held: err=%v", res.err)
	default:
	}

	// 验证另一个等待者在超时取消时会及时退出且不返回释放函数。
	shortCtx, cancelShort := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancelShort()
	if rel, err := HoldTestDBLock(shortCtx, db2); !errors.Is(err, context.DeadlineExceeded) || rel != nil {
		if rel != nil {
			rel()
		}
		t.Fatalf("short waiter = (rel!=nil:%v, err:%v), want (false, DeadlineExceeded)", rel != nil, err)
	}

	// 清理临时表并释放 db1 锁，确认 db2 等待者随后立即成功获锁。
	release1Once()

	select {
	case res := <-waitCh:
		waitDone = true
		if res.err != nil {
			t.Fatalf("waiter failed after lock release: %v", res.err)
		}
		if res.release == nil {
			t.Fatal("waiter returned nil release func")
		}
		res.release()
	case <-time.After(2 * time.Second):
		cancelWait()
		t.Fatal("timed out waiting for db2 to acquire lock after db1 released")
	}
}
