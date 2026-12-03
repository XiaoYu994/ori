/*
Package pgtx 提供控制面与垂直业务模块共用的 PostgreSQL 应用事务原语：

1. 租户行级安全（RLS）降权事务上下文（WithTenantTx / WithTenantReadTx）；
2. fail-closed 不可变审计落库（InsertAuditLog / RequireAuditMeta）；
3. Outbox 异步任务事务内入队（EnqueueJob / TraceparentFromContext）；
4. 事务内领域事件钩子（TxHook / TxEvent / DispatchHooks）；
5. 按月范围分区表 DDL 维护（EnsureMonthlyPartitions / DropExpiredMonthlyPartitions）。
*/
package pgtx

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"ori/internal/platform/pgdb"
)

const (
	// TenantRLSRole 是租户业务读写在事务内 SET LOCAL ROLE 切换的受限数据库角色名。
	TenantRLSRole    = "ori_tenant"
	setTenantRoleSQL = `SET LOCAL ROLE ` + TenantRLSRole
	setTenantIDSQL   = `SELECT set_config('app.tenant_id', $1, true)`

	/*
		CurrentMonthSQL 取数据库时钟的 UTC 月界。console 多副本时各自的系统时钟可能不同，
		而跳转判断过期用的也是数据库时钟，所以月份也交给数据库算。
		AT TIME ZONE 'UTC' 先把时刻换成 UTC 的墙上时间再截断，结果不依赖会话时区。
	*/
	CurrentMonthSQL = `date_trunc('month', now() AT TIME ZONE 'UTC')::date`

	/*
		EffectiveLinkUsageSQL 是「有效已用量」：记录的月份早于当前月时按 0 算。
		跨月重置不依赖定时任务，读和写都必须用这个表达式；直接读 link_usage
		会在跨月后、当月第一次创建前看到上个月的数。
		月份在创建语句里用 GREATEST 只前进不后退，时钟回拨时不会把已经
		记到新月份的用量再当成旧月份清一次。
	*/
	EffectiveLinkUsageSQL = `CASE WHEN link_usage_month < ` + CurrentMonthSQL + `
    THEN 0 ELSE link_usage END`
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

// PurgeTenantBatchSQL 按固定表顺序执行带 LIMIT $2 的分批删除 SQL（参数固定为 tenantID, remaining），
// 在单次预算 limit 耗尽或所有表都清空时返回累计删除行数，供各业务域实现 TenantPurgeStep 复用。
func PurgeTenantBatchSQL(ctx context.Context, db *sql.DB, op string, queries []string, tenantID int64, limit int) (int64, error) {
	if tenantID <= 0 || limit <= 0 {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var deleted int64
	for _, query := range queries {
		remaining := limit - int(deleted)
		if remaining <= 0 {
			break
		}
		res, err := db.ExecContext(ctx, query, tenantID, remaining)
		if err != nil {
			return deleted, fmt.Errorf("%s: %w", op, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deleted, fmt.Errorf("%s rows: %w", op, err)
		}
		deleted += n
	}
	return deleted, nil
}
