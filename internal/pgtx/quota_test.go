package pgtx

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"ori/internal/platform/pgdb"
	"ori/internal/tenant"
)

func TestLinkQuotaSnapshotRemaining(t *testing.T) {
	cases := []struct {
		name string
		snap LinkQuotaSnapshot
		want int64
	}{
		{name: "available", snap: LinkQuotaSnapshot{Limit: 10, Used: 3}, want: 7},
		{name: "exact", snap: LinkQuotaSnapshot{Limit: 10, Used: 10}, want: 0},
		{name: "overused", snap: LinkQuotaSnapshot{Limit: 10, Used: 12}, want: 0},
	}
	for _, tc := range cases {
		if got := tc.snap.Remaining(); got != tc.want {
			t.Errorf("%s: Remaining() = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestMonthlyColumnQuotaAllocatorInputValidation(t *testing.T) {
	ctx := t.Context()
	var alloc MonthlyColumnQuotaAllocator

	if err := alloc.ConsumeBatch(ctx, nil, 1, 0); err != nil {
		t.Fatalf("ConsumeBatch(0) = %v, want nil", err)
	}
	if err := alloc.ConsumeBatch(ctx, nil, 1, -1); err == nil {
		t.Fatal("ConsumeBatch(-1) = nil, want error")
	}
	if err := alloc.ConsumeBatch(ctx, nil, 0, 1); !errors.Is(err, tenant.ErrNotFound) {
		t.Fatalf("ConsumeBatch(tenantID=0) = %v, want %v", err, tenant.ErrNotFound)
	}
	if err := alloc.ReserveOne(ctx, nil, 0); !errors.Is(err, tenant.ErrNotFound) {
		t.Fatalf("ReserveOne(tenantID=0) = %v, want %v", err, tenant.ErrNotFound)
	}
	if _, err := alloc.LockSnapshot(ctx, nil, 0); !errors.Is(err, tenant.ErrNotFound) {
		t.Fatalf("LockSnapshot(tenantID=0) = %v, want %v", err, tenant.ErrNotFound)
	}
}

func TestMonthlyColumnQuotaAllocatorPG(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	db, err := pgdb.Open(ctx, dsn, pgdb.PoolConfig{ApplicationName: "pgtx-quota-test"})
	if err != nil {
		t.Fatalf("pgdb.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	release, err := pgdb.HoldTestDBLock(ctx, db)
	if err != nil {
		t.Fatalf("hold test db lock: %v", err)
	}
	defer release()

	var alloc MonthlyColumnQuotaAllocator

	insertTenant := func(name string, quota int64) int64 {
		t.Helper()
		var id int64
		if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name, link_quota) VALUES ($1, $2) RETURNING id`, name, quota).Scan(&id); err != nil {
			t.Fatalf("insert tenant: %v", err)
		}
		t.Cleanup(func() {
			_, _ = db.ExecContext(context.Background(), `DELETE FROM tenants WHERE id = $1`, id)
		})
		return id
	}

	t.Run("reserve_one_exceeded_missing_soft_deleted_and_rollover", func(t *testing.T) {
		tid := insertTenant("quota-reserve-test", 2)

		for range 2 {
			err := WithTenantTx(ctx, db, tid, nil, func(tx *sql.Tx) error {
				return alloc.ReserveOne(ctx, tx, tid)
			})
			if err != nil {
				t.Fatalf("ReserveOne within quota: %v", err)
			}
		}

		err := WithTenantTx(ctx, db, tid, nil, func(tx *sql.Tx) error {
			return alloc.ReserveOne(ctx, tx, tid)
		})
		if !errors.Is(err, tenant.ErrQuotaExceeded) {
			t.Fatalf("ReserveOne over quota = %v, want %v", err, tenant.ErrQuotaExceeded)
		}

		// 模拟跨月：把用量月份拨回上个月，有效已用量应归零并允许再次扣减。
		if _, err := db.ExecContext(ctx, `
UPDATE tenants
SET link_usage_month = (`+CurrentMonthSQL+` - interval '1 month')::date
WHERE id = $1`, tid); err != nil {
			t.Fatalf("set previous month: %v", err)
		}

		err = WithTenantTx(ctx, db, tid, nil, func(tx *sql.Tx) error {
			return alloc.ReserveOne(ctx, tx, tid)
		})
		if err != nil {
			t.Fatalf("ReserveOne after month rollover: %v", err)
		}

		var usage int64
		if err := db.QueryRowContext(ctx, `SELECT link_usage FROM tenants WHERE id = $1`, tid).Scan(&usage); err != nil {
			t.Fatalf("read usage after rollover: %v", err)
		}
		if usage != 1 {
			t.Fatalf("usage after rollover = %d, want 1", usage)
		}

		// 不存在租户返回 ErrNotFound。
		err = WithTx(ctx, db, nil, func(tx *sql.Tx) error {
			return alloc.ReserveOne(ctx, tx, 999999999)
		})
		if !errors.Is(err, tenant.ErrNotFound) {
			t.Fatalf("ReserveOne missing tenant = %v, want %v", err, tenant.ErrNotFound)
		}

		// 已软删租户返回 ErrNotFound，不能继续消耗配额。
		if _, err := db.ExecContext(ctx, `UPDATE tenants SET deleted_at = now() WHERE id = $1`, tid); err != nil {
			t.Fatalf("soft delete tenant: %v", err)
		}
		err = WithTenantTx(ctx, db, tid, nil, func(tx *sql.Tx) error {
			return alloc.ReserveOne(ctx, tx, tid)
		})
		if !errors.Is(err, tenant.ErrNotFound) {
			t.Fatalf("ReserveOne soft-deleted tenant = %v, want %v", err, tenant.ErrNotFound)
		}
	})

	t.Run("lock_snapshot_and_consume_batch", func(t *testing.T) {
		tid := insertTenant("quota-batch-test", 5)
		if _, err := db.ExecContext(ctx, `
UPDATE tenants
SET link_usage = 9,
    link_usage_month = (`+CurrentMonthSQL+` - interval '1 month')::date
WHERE id = $1`, tid); err != nil {
			t.Fatalf("seed previous month usage: %v", err)
		}

		err := WithTenantTx(ctx, db, tid, nil, func(tx *sql.Tx) error {
			snap, err := alloc.LockSnapshot(ctx, tx, tid)
			if err != nil {
				return err
			}
			if snap.Limit != 5 || snap.Used != 0 || snap.Remaining() != 5 {
				t.Fatalf("unexpected snapshot after rollover: %+v", snap)
			}
			if err := alloc.ConsumeBatch(ctx, tx, tid, 3); err != nil {
				return err
			}
			after, err := alloc.LockSnapshot(ctx, tx, tid)
			if err != nil {
				return err
			}
			if after.Used != 3 || after.Remaining() != 2 {
				t.Fatalf("unexpected snapshot after ConsumeBatch: %+v", after)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("batch tx failed: %v", err)
		}

		// 软删租户应拒绝 LockSnapshot 与 ConsumeBatch。
		if _, err := db.ExecContext(ctx, `UPDATE tenants SET deleted_at = now() WHERE id = $1`, tid); err != nil {
			t.Fatalf("soft delete tenant: %v", err)
		}
		err = WithTenantTx(ctx, db, tid, nil, func(tx *sql.Tx) error {
			_, lockErr := alloc.LockSnapshot(ctx, tx, tid)
			return lockErr
		})
		if !errors.Is(err, tenant.ErrNotFound) {
			t.Fatalf("LockSnapshot soft-deleted = %v, want %v", err, tenant.ErrNotFound)
		}
		err = WithTenantTx(ctx, db, tid, nil, func(tx *sql.Tx) error {
			return alloc.ConsumeBatch(ctx, tx, tid, 1)
		})
		if !errors.Is(err, tenant.ErrNotFound) {
			t.Fatalf("ConsumeBatch soft-deleted = %v, want %v", err, tenant.ErrNotFound)
		}
	})
}
