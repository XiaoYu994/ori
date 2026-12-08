package pgdb

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

/*
testDBLockID 是测试库的会话级咨询锁。
go test 会并行跑不同的包，而这些测试都会清空同一份测试库。
先拿到这把锁再清空，另一个包的测试会等到本次结束。
*/
const (
	testDBLockID           int64 = 7483941
	testDBLockPollInterval       = 25 * time.Millisecond
)

/*
HoldTestDBLock 占住测试库的咨询锁，直到调用方执行返回的释放函数。
锁绑在单独的一条连接上，释放函数会解锁并关掉它；连接断开时锁也会消失。

刻意使用 pg_try_advisory_lock 短轮询而非阻塞式 pg_advisory_lock：
阻塞在 SELECT pg_advisory_lock 上的其他测试包连接会长期占用 PostgreSQL 活跃 VirtualXID，
与当前持锁包内执行的 CREATE/DROP INDEX CONCURRENTLY（等待同库更早 VirtualXID 结束）形成循环等待，
在 lock_timeout 到达后触发并发集成测试互锁失败。非阻塞轮询每次立即结束隐式事务，等待期连接保持 idle，
彻底消除该死锁。生产代码不要调用。
*/
func HoldTestDBLock(ctx context.Context, db *sql.DB) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("hold test database lock: %w", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("hold test database lock: %w", err)
	}
	return holdTestDBLock(
		ctx,
		func(c context.Context) (bool, error) {
			var acquired bool
			err := conn.QueryRowContext(c, `SELECT pg_try_advisory_lock($1)`, testDBLockID).Scan(&acquired)
			return acquired, err
		},
		func() error {
			_, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, testDBLockID)
			return err
		},
		conn.Close,
	)
}

func holdTestDBLock(
	ctx context.Context,
	tryLock func(context.Context) (bool, error),
	unlock func() error,
	closeConn func() error,
) (func(), error) {
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()

	for {
		acquired, err := tryLock(ctx)
		if err != nil {
			_ = closeConn()
			return nil, fmt.Errorf("hold test database lock: %w", err)
		}
		if acquired {
			return func() {
				_ = unlock()
				_ = closeConn()
			}, nil
		}
		if ticker == nil {
			ticker = time.NewTicker(testDBLockPollInterval)
		}
		select {
		case <-ctx.Done():
			_ = closeConn()
			return nil, fmt.Errorf("hold test database lock: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
