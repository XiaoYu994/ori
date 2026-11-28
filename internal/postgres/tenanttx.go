package postgres

import (
	"context"
	"database/sql"

	"ori/internal/audit"
	"ori/internal/pgtx"
)

func requireAuditMeta(ctx context.Context) (string, sql.NullInt64, string, error) {
	return pgtx.RequireAuditMeta(ctx)
}

func insertAuditLogTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	explicitUserID int64,
	action audit.Action,
	targetType audit.TargetType,
	targetID string,
	metadata map[string]any,
) error {
	return pgtx.InsertAuditLog(ctx, tx, tenantID, explicitUserID, action, targetType, targetID, metadata)
}

func (s *Store) withTx(ctx context.Context, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	return pgtx.WithTx(ctx, s.db, opts, fn)
}

func (s *Store) withTenantTx(ctx context.Context, tenantID int64, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	return pgtx.WithTenantTx(ctx, s.db, tenantID, opts, fn)
}

func (s *Store) withTenantReadTx(ctx context.Context, tenantID int64, fn func(*sql.Tx) error) error {
	return pgtx.WithTenantReadTx(ctx, s.db, tenantID, fn)
}
