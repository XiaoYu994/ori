/*
Package pgtx 提供控制面与垂直业务模块共用的 PostgreSQL 应用事务原语：

1. 租户行级安全（RLS）降权事务上下文（WithTenantTx / WithTenantReadTx）；
2. fail-closed 不可变审计落库（InsertAuditLog / RequireAuditMeta）；
3. Outbox 异步任务事务内入队（EnqueueJob / TraceparentFromContext）；
4. 事务内领域事件钩子（TxHook / TxEvent / DispatchHooks）；
5. 按月范围分区表 DDL 维护（EnsureMonthlyPartitions / DropExpiredMonthlyPartitions）与批删清理。
*/
package pgtx

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"ori/internal/pgdb"
)

const (
	// TenantRLSRole 是租户业务读写在事务内 SET LOCAL ROLE 切换的受限数据库角色名。
	TenantRLSRole    = "ori_tenant"
	setTenantRoleSQL = `SET LOCAL ROLE ` + TenantRLSRole
	setTenantIDSQL   = `SELECT set_config('app.tenant_id', $1, true)`
)

// WithTx 管理非租户或跨租户数据库事务的生命周期，委托给底层 pgdb.WithTx。
func WithTx(ctx context.Context, db *sql.DB, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	return pgdb.WithTx(ctx, db, opts, fn)
}

/*
ApplyTenantRLSContext 在当前数据库事务内降权为受限角色 ori_tenant 并绑定事务级租户上下文。
SET LOCAL 与 set_config(..., is_local=true) 只在当前事务内生效，Commit/Rollback 后物理连接归还池前自动清除，
避免复用连接时把上一个租户的上下文泄漏给后续请求。
*/
func ApplyTenantRLSContext(ctx context.Context, tx *sql.Tx, tenantID int64) error {
	if tenantID <= 0 {
		return fmt.Errorf("tenant rls context: tenant id must be positive, got %d", tenantID)
	}
	if _, err := tx.ExecContext(ctx, setTenantRoleSQL); err != nil {
		return fmt.Errorf("set tenant rls role: %w", err)
	}
	if _, err := tx.ExecContext(ctx, setTenantIDSQL, strconv.FormatInt(tenantID, 10)); err != nil {
		return fmt.Errorf("set tenant rls id: %w", err)
	}
	return nil
}

// WithTenantTx 开启带租户 RLS 上下文的读写事务。
func WithTenantTx(ctx context.Context, db *sql.DB, tenantID int64, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if tenantID <= 0 {
		return fmt.Errorf("tenant rls context: tenant id must be positive, got %d", tenantID)
	}
	return WithTx(ctx, db, opts, func(tx *sql.Tx) error {
		if err := ApplyTenantRLSContext(ctx, tx, tenantID); err != nil {
			return err
		}
		return fn(tx)
	})
}

// WithTenantReadTx 开启带租户 RLS 上下文的只读事务。
func WithTenantReadTx(ctx context.Context, db *sql.DB, tenantID int64, fn func(*sql.Tx) error) error {
	return WithTenantTx(ctx, db, tenantID, &sql.TxOptions{ReadOnly: true}, fn)
}

// ExecRetentionCleanup 执行按保留期（微秒参数 $1）与单批上限（$2）分批清理历史数据的 SQL。
func ExecRetentionCleanup(ctx context.Context, db *sql.DB, op, query string, retention time.Duration, limit int) (int64, error) {
	if retention < 0 {
		return 0, fmt.Errorf("%s: retention must not be negative", op)
	}
	if limit <= 0 {
		return 0, fmt.Errorf("%s: limit must be positive", op)
	}
	res, err := db.ExecContext(ctx, query, retention.Microseconds(), limit)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", op, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("%s: %w", op, err)
	}
	return n, nil
}
