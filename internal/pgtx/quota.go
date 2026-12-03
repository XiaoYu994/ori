package pgtx

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"ori/internal/tenant"
)

/*
ErrQuotaCheckRaced 表示扣减配额返回 0 行但补查时发现未超额且租户存在：
通常发生在两条语句之间配额被调高，或正好跨越 UTC 月份边界。
调用方应在事务回滚后按需重试。
*/
var ErrQuotaCheckRaced = errors.New("quota check raced")

const (
	claimOneLinkQuotaSQL = `UPDATE tenants
SET link_usage = (` + EffectiveLinkUsageSQL + `) + 1,
    link_usage_month = GREATEST(link_usage_month, ` + CurrentMonthSQL + `)
WHERE id = $1
  AND deleted_at IS NULL
  AND (` + EffectiveLinkUsageSQL + `) < link_quota`

	checkLinkQuotaExceededSQL = `SELECT (` + EffectiveLinkUsageSQL + `) >= link_quota
FROM tenants
WHERE id = $1 AND deleted_at IS NULL`

	lockLinkQuotaSnapshotSQL = `SELECT link_quota, (` + EffectiveLinkUsageSQL + `) AS effective_usage
FROM tenants
WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE`

	consumeLinkQuotaBatchSQL = `UPDATE tenants
SET link_usage = (` + EffectiveLinkUsageSQL + `) + $2,
    link_usage_month = GREATEST(link_usage_month, ` + CurrentMonthSQL + `)
WHERE id = $1 AND deleted_at IS NULL`
)

// LinkQuotaSnapshot 表示在租户事务内加锁读取到的当前月度短链配额与有效已用量。
type LinkQuotaSnapshot struct {
	Limit int64
	Used  int64
}

// Remaining 返回当前周期剩余可用的短链创建配额，永不为负。
func (s LinkQuotaSnapshot) Remaining() int64 {
	if s.Limit <= s.Used {
		return 0
	}
	return s.Limit - s.Used
}

/*
LinkQuotaAllocator 抽象租户月度短链创建配额的事务内占用与扣减策略。
当前默认实现由 tenants.link_quota / link_usage / link_usage_month 驱动，
后续引入不可变额度账本（quota_ledger）时只需替换该策略实现，无需改写 linkpg 与 bulkimport 业务流程。
*/
type LinkQuotaAllocator interface {
	ReserveOne(ctx context.Context, tx *sql.Tx, tenantID int64) error
	LockSnapshot(ctx context.Context, tx *sql.Tx, tenantID int64) (LinkQuotaSnapshot, error)
	ConsumeBatch(ctx context.Context, tx *sql.Tx, tenantID int64, count int) error
}

// MonthlyColumnQuotaAllocator 是基于 tenants 月度用量列的默认 LinkQuotaAllocator 实现。
type MonthlyColumnQuotaAllocator struct{}

// ReserveOne 在同一事务内原子占用 1 个本月短链配额；
// 租户不存在或已软删返回 tenant.ErrNotFound，配额已满返回 tenant.ErrQuotaExceeded，
// 若遇到调额或跨月竞态则返回 ErrQuotaCheckRaced。
func (MonthlyColumnQuotaAllocator) ReserveOne(ctx context.Context, tx *sql.Tx, tenantID int64) error {
	if tenantID <= 0 {
		return tenant.ErrNotFound
	}
	res, err := tx.ExecContext(ctx, claimOneLinkQuotaSQL, tenantID)
	if err != nil {
		return fmt.Errorf("reserve link quota: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("reserve link quota rows: %w", err)
	}
	if n > 0 {
		return nil
	}

	var exceeded bool
	err = tx.QueryRowContext(ctx, checkLinkQuotaExceededSQL, tenantID).Scan(&exceeded)
	if errors.Is(err, sql.ErrNoRows) {
		return tenant.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("check link quota: %w", err)
	}
	if exceeded {
		return tenant.ErrQuotaExceeded
	}
	return ErrQuotaCheckRaced
}

// LockSnapshot 以 FOR UPDATE 锁定租户配额行并返回本周期限额与有效已用量快照。
func (MonthlyColumnQuotaAllocator) LockSnapshot(ctx context.Context, tx *sql.Tx, tenantID int64) (LinkQuotaSnapshot, error) {
	if tenantID <= 0 {
		return LinkQuotaSnapshot{}, tenant.ErrNotFound
	}
	var snap LinkQuotaSnapshot
	if err := tx.QueryRowContext(ctx, lockLinkQuotaSnapshotSQL, tenantID).Scan(&snap.Limit, &snap.Used); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return LinkQuotaSnapshot{}, tenant.ErrNotFound
		}
		return LinkQuotaSnapshot{}, fmt.Errorf("lock link quota snapshot: %w", err)
	}
	return snap, nil
}

// ConsumeBatch 在批量写入成功后累加本周期短链已用量；count == 0 为空操作。
func (MonthlyColumnQuotaAllocator) ConsumeBatch(ctx context.Context, tx *sql.Tx, tenantID int64, count int) error {
	if count == 0 {
		return nil
	}
	if count < 0 {
		return fmt.Errorf("consume link quota batch: negative count %d", count)
	}
	if tenantID <= 0 {
		return tenant.ErrNotFound
	}
	res, err := tx.ExecContext(ctx, consumeLinkQuotaBatchSQL, tenantID, count)
	if err != nil {
		return fmt.Errorf("consume link quota batch: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("consume link quota batch rows: %w", err)
	}
	if n == 0 {
		return tenant.ErrNotFound
	}
	return nil
}
