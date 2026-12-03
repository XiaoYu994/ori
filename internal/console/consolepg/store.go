// Package consolepg 提供控制面基础设施（Idempotency-Key 幂等状态机与清理）的 PostgreSQL 实现。
package consolepg

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"ori/internal/console"
	"ori/internal/pgtx"
)

const (
	deleteExpiredIdempotencyKeySQL = `DELETE FROM idempotency_keys
WHERE scope_kind = $1
  AND scope_id = $2
  AND method_route = $3
  AND key_hash = $4
  AND expires_at <= now()`

	insertIdempotencyKeySQL = `INSERT INTO idempotency_keys (
    scope_kind, scope_id, tenant_id, method_route, key_hash, request_hash, status, expires_at
)
VALUES ($1, $2, $3, $4, $5, $6, 'in_progress', now() + ($7::bigint * interval '1 microsecond'))
ON CONFLICT (scope_kind, scope_id, method_route, key_hash) DO NOTHING
RETURNING id`

	selectIdempotencyKeySQL = `SELECT request_hash, status, response_status, response_headers, response_body, expires_at <= now()
FROM idempotency_keys
WHERE scope_kind = $1
  AND scope_id = $2
  AND method_route = $3
  AND key_hash = $4`

	completeIdempotencyKeySQL = `UPDATE idempotency_keys
SET status = 'completed',
    response_status = $1,
    response_headers = $2::jsonb,
    response_body = $3,
    updated_at = now(),
    expires_at = now() + ($4::bigint * interval '1 microsecond')
WHERE id = $5
  AND scope_kind = $6
  AND scope_id = $7
  AND status = 'in_progress'`

	releaseIdempotencyKeySQL = `DELETE FROM idempotency_keys
WHERE id = $1
  AND scope_kind = $2
  AND scope_id = $3
  AND status = 'in_progress'`

	cleanupExpiredIdempotencyKeysSQL = `DELETE FROM idempotency_keys
WHERE id IN (
    SELECT id
    FROM idempotency_keys
    WHERE expires_at <= now()
    ORDER BY expires_at ASC
    LIMIT $1
)`

	purgeTenantIdempotencyKeysBatchSQL = `DELETE FROM idempotency_keys
WHERE id IN (
    SELECT id FROM idempotency_keys WHERE scope_kind = 'tenant' AND scope_id = $1 ORDER BY id ASC LIMIT $2
)`
)

// IdempotencyStore 实现 console.IdempotencyStore 与过期幂等键分批清理。
type IdempotencyStore struct {
	db *sql.DB
}

// NewIdempotencyStore 构造幂等键 PostgreSQL 仓储。
func NewIdempotencyStore(db *sql.DB) *IdempotencyStore {
	return &IdempotencyStore{db: db}
}

/*
BeginIdempotency 原子抢占幂等键的 in_progress 租约，或在命中已有有效记录时返回冲突/已缓存响应。
tenant 作用域全程在 pgtx.WithTenantTx（ori_tenant + app.tenant_id）下执行，
user 作用域（如 POST /api/v1/orgs，尚无 tenant_id）在 pgtx.WithTx 下执行。
*/
func (s *IdempotencyStore) BeginIdempotency(ctx context.Context, params console.IdempotencyBeginParams) (console.IdempotencyBeginResult, error) {
	if err := ctx.Err(); err != nil {
		return console.IdempotencyBeginResult{}, err
	}
	tenantCol, err := idempotencyScopeTenantID("begin idempotency key", params.ScopeKind, params.ScopeID)
	if err != nil {
		return console.IdempotencyBeginResult{}, err
	}
	if len(params.MethodRoute) == 0 || len(params.MethodRoute) > 128 {
		return console.IdempotencyBeginResult{}, errors.New("begin idempotency key: invalid method route length")
	}
	if len(params.KeyHash) != 32 || len(params.RequestHash) != 32 {
		return console.IdempotencyBeginResult{}, errors.New("begin idempotency key: invalid hash length")
	}
	if params.LeaseTTL < time.Microsecond {
		return console.IdempotencyBeginResult{}, errors.New("begin idempotency key: lease ttl must be positive")
	}

	var out console.IdempotencyBeginResult
	err = s.runIdempotencyTx(ctx, params.ScopeKind, params.ScopeID, func(tx *sql.Tx) error {
		for range 2 {
			if _, err := tx.ExecContext(ctx, deleteExpiredIdempotencyKeySQL,
				string(params.ScopeKind), params.ScopeID, params.MethodRoute, params.KeyHash,
			); err != nil {
				return fmt.Errorf("begin idempotency key: delete expired: %w", err)
			}

			var recordID int64
			err := tx.QueryRowContext(ctx, insertIdempotencyKeySQL,
				string(params.ScopeKind),
				params.ScopeID,
				tenantCol,
				params.MethodRoute,
				params.KeyHash,
				params.RequestHash,
				params.LeaseTTL.Microseconds(),
			).Scan(&recordID)
			if err == nil {
				out = console.IdempotencyBeginResult{
					Outcome:  console.IdempotencyOutcomeAcquired,
					RecordID: recordID,
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("begin idempotency key: insert: %w", err)
			}

			var (
				reqHash     []byte
				status      string
				respStatus  sql.NullInt32
				headersJSON []byte
				respBody    []byte
				expired     bool
			)
			err = tx.QueryRowContext(ctx, selectIdempotencyKeySQL,
				string(params.ScopeKind), params.ScopeID, params.MethodRoute, params.KeyHash,
			).Scan(&reqHash, &status, &respStatus, &headersJSON, &respBody, &expired)
			if errors.Is(err, sql.ErrNoRows) || expired {
				continue
			}
			if err != nil {
				return fmt.Errorf("begin idempotency key: select existing: %w", err)
			}

			if !bytes.Equal(reqHash, params.RequestHash) {
				out = console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeHashMismatch}
				return nil
			}
			if status == "in_progress" {
				out = console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeInProgress}
				return nil
			}
			if status == "completed" {
				if !respStatus.Valid {
					return errors.New("begin idempotency key: completed row missing response_status")
				}
				headers := make(map[string]string)
				if len(headersJSON) > 0 {
					if err := json.Unmarshal(headersJSON, &headers); err != nil {
						return fmt.Errorf("begin idempotency key: unmarshal headers: %w", err)
					}
				}
				bodyCopy := make([]byte, len(respBody))
				copy(bodyCopy, respBody)
				out = console.IdempotencyBeginResult{
					Outcome: console.IdempotencyOutcomeCompleted,
					Response: &console.IdempotencyResponse{
						StatusCode: int(respStatus.Int32),
						Headers:    headers,
						Body:       bodyCopy,
					},
				}
				return nil
			}
			return fmt.Errorf("begin idempotency key: unknown status %q", status)
		}
		return errors.New("begin idempotency key: exhausted retries after concurrent modification")
	})
	if err != nil {
		return console.IdempotencyBeginResult{}, err
	}
	return out, nil
}

// CompleteIdempotency 把已抢占的 in_progress 记录推进为 completed 并保存白名单响应快照。
func (s *IdempotencyStore) CompleteIdempotency(
	ctx context.Context,
	scopeKind console.IdempotencyScope,
	scopeID, recordID int64,
	resp console.IdempotencyResponse,
	ttl time.Duration,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := idempotencyScopeTenantID("complete idempotency key", scopeKind, scopeID); err != nil {
		return err
	}
	if recordID <= 0 {
		return errors.New("complete idempotency key: invalid record id")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("complete idempotency key: status %d must be 2xx", resp.StatusCode)
	}
	if ttl < time.Microsecond {
		return errors.New("complete idempotency key: ttl must be positive")
	}

	headers := resp.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	headersJSON, err := json.Marshal(headers)
	if err != nil {
		return fmt.Errorf("complete idempotency key: marshal headers: %w", err)
	}
	body := resp.Body
	if body == nil {
		body = []byte{}
	}

	return s.runIdempotencyTx(ctx, scopeKind, scopeID, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, completeIdempotencyKeySQL,
			resp.StatusCode, string(headersJSON), body, ttl.Microseconds(),
			recordID, string(scopeKind), scopeID,
		)
		if err != nil {
			return fmt.Errorf("complete idempotency key: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("complete idempotency key rows: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("complete idempotency key %d: in_progress lease missing or expired", recordID)
		}
		return nil
	})
}

// ReleaseIdempotency 在请求失败、取消或 panic 时立刻删除 in_progress 占用行，允许客户端修参后立即重试同一键。
func (s *IdempotencyStore) ReleaseIdempotency(ctx context.Context, scopeKind console.IdempotencyScope, scopeID, recordID int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := idempotencyScopeTenantID("release idempotency key", scopeKind, scopeID); err != nil {
		return err
	}
	if recordID <= 0 {
		return errors.New("release idempotency key: invalid record id")
	}

	return s.runIdempotencyTx(ctx, scopeKind, scopeID, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, releaseIdempotencyKeySQL, recordID, string(scopeKind), scopeID); err != nil {
			return fmt.Errorf("release idempotency key: %w", err)
		}
		return nil
	})
}

// CleanupExpiredIdempotencyKeys 沿 idx_idempotency_keys_expires_at 分批删除已过期幂等键记录。
func (s *IdempotencyStore) CleanupExpiredIdempotencyKeys(ctx context.Context, limit int) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if limit <= 0 {
		return 0, errors.New("cleanup expired idempotency keys: limit must be positive")
	}

	var deleted int64
	if err := pgtx.WithTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, cleanupExpiredIdempotencyKeysSQL, limit)
		if err != nil {
			return fmt.Errorf("cleanup expired idempotency keys: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("cleanup expired idempotency keys rows: %w", err)
		}
		deleted = n
		return nil
	}); err != nil {
		return 0, err
	}
	return deleted, nil
}

// PurgeTenantBatch 分批物理删除已解散租户作用域（scope_kind='tenant'）下的幂等键记录。
// 调用方须先通过 identitypg.EnsureTenantSoftDeleted 校验目标组织已软删。
func (s *IdempotencyStore) PurgeTenantBatch(ctx context.Context, tenantID int64, limit int) (int64, error) {
	return pgtx.PurgeTenantBatchSQL(ctx, s.db, "purge idempotency tenant batch", []string{
		purgeTenantIdempotencyKeysBatchSQL,
	}, tenantID, limit)
}

func (s *IdempotencyStore) runIdempotencyTx(ctx context.Context, scopeKind console.IdempotencyScope, scopeID int64, fn func(*sql.Tx) error) error {
	if scopeKind == console.IdempotencyScopeTenant {
		return pgtx.WithTenantTx(ctx, s.db, scopeID, nil, fn)
	}
	return pgtx.WithTx(ctx, s.db, nil, fn)
}

func idempotencyScopeTenantID(op string, scopeKind console.IdempotencyScope, scopeID int64) (sql.NullInt64, error) {
	if scopeID <= 0 {
		return sql.NullInt64{}, fmt.Errorf("%s: invalid scope id %d", op, scopeID)
	}
	switch scopeKind {
	case console.IdempotencyScopeTenant:
		return sql.NullInt64{Int64: scopeID, Valid: true}, nil
	case console.IdempotencyScopeUser:
		return sql.NullInt64{}, nil
	default:
		return sql.NullInt64{}, fmt.Errorf("%s: unsupported scope kind %q", op, scopeKind)
	}
}
