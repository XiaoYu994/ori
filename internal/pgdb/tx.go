package pgdb

import (
	"context"
	"database/sql"
	"fmt"
)

// Querier 抽象 *sql.DB 与 *sql.Tx 共有的多行查询能力。
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// RowScanner 让 *sql.Row 与 *sql.Rows 共用单行扫描函数。
type RowScanner interface {
	Scan(dest ...any) error
}

/*
WithTx 统一管理非租户事务的生命周期：
前置检查 ctx.Err()、开启事务、defer 兜底回滚并在回调成功时提交。
租户业务读写仍必须使用 postgres.Store.withTenantTx 以强制绑定 RLS 上下文（ADR 0028）。
*/
func WithTx(ctx context.Context, db *sql.DB, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

// QueryAll 执行查询并用 scan 逐行映射为强类型切片，统一处理 rows.Close 与 rows.Err。
func QueryAll[T any](ctx context.Context, q Querier, scan func(RowScanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
