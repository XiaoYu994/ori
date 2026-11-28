package postgres

import (
	"context"
	"database/sql"

	"ori/internal/pgtx"
)

func applyTenantRLSContext(ctx context.Context, tx *sql.Tx, tenantID int64) error {
	return pgtx.ApplyTenantRLSContext(ctx, tx, tenantID)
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
