package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"ori/internal/identity"
)

func testSHA256(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

func TestIdempotencyAcquireCompleteReplayAndScopeIsolation(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := context.Background()

	var otherTenantID int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('idem-other') RETURNING id`).Scan(&otherTenantID); err != nil {
		t.Fatalf("insert other tenant: %v", err)
	}
	var userID int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO users (email, name) VALUES ('idem@example.com', 'Idem') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	keyHash := testSHA256("key-1")
	reqHash := testSHA256("POST\nPOST /api/v1/links\n{\"url\":\"https://example.com\"}")

	// 1. tenantA 首次抢占成功。
	begin1, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     tenantID,
		MethodRoute: "POST /api/v1/links",
		KeyHash:     keyHash,
		RequestHash: reqHash,
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("BeginIdempotency 1: %v", err)
	}
	if begin1.Outcome != identity.IdempotencyOutcomeAcquired || begin1.RecordID <= 0 {
		t.Fatalf("begin1 = %+v, want acquired with positive RecordID", begin1)
	}

	// 2. 并发进行中同键同载荷返回 in_progress；不同载荷返回 hash_mismatch。
	concurrentSame, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     tenantID,
		MethodRoute: "POST /api/v1/links",
		KeyHash:     keyHash,
		RequestHash: reqHash,
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("concurrent same: %v", err)
	}
	if concurrentSame.Outcome != identity.IdempotencyOutcomeInProgress {
		t.Fatalf("concurrentSame.Outcome = %q, want %q", concurrentSame.Outcome, identity.IdempotencyOutcomeInProgress)
	}

	concurrentMismatch, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     tenantID,
		MethodRoute: "POST /api/v1/links",
		KeyHash:     keyHash,
		RequestHash: testSHA256("POST\nPOST /api/v1/links\n{\"url\":\"https://other.example\"}"),
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("concurrent mismatch: %v", err)
	}
	if concurrentMismatch.Outcome != identity.IdempotencyOutcomeHashMismatch {
		t.Fatalf("concurrentMismatch.Outcome = %q, want %q", concurrentMismatch.Outcome, identity.IdempotencyOutcomeHashMismatch)
	}

	// 3. 不同租户使用相同 Idempotency-Key 与载荷互不干扰。
	otherTenantBegin, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     otherTenantID,
		MethodRoute: "POST /api/v1/links",
		KeyHash:     keyHash,
		RequestHash: reqHash,
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("other tenant begin: %v", err)
	}
	if otherTenantBegin.Outcome != identity.IdempotencyOutcomeAcquired {
		t.Fatalf("otherTenantBegin.Outcome = %q, want %q", otherTenantBegin.Outcome, identity.IdempotencyOutcomeAcquired)
	}

	// 4. 完成后写入 201 响应快照并可重放。
	wantBody := []byte(`{"code":"AbCd1234","url":"https://example.com"}`)
	wantHeaders := map[string]string{
		"Content-Type": "application/json; charset=utf-8",
		"Location":     "/r/AbCd1234",
	}
	if err := store.CompleteIdempotency(ctx, identity.IdempotencyScopeTenant, tenantID, begin1.RecordID, identity.IdempotencyResponse{
		StatusCode: 201,
		Headers:    wantHeaders,
		Body:       wantBody,
	}, 24*time.Hour); err != nil {
		t.Fatalf("CompleteIdempotency: %v", err)
	}

	replay, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     tenantID,
		MethodRoute: "POST /api/v1/links",
		KeyHash:     keyHash,
		RequestHash: reqHash,
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("replay begin: %v", err)
	}
	if replay.Outcome != identity.IdempotencyOutcomeCompleted || replay.Response == nil {
		t.Fatalf("replay = %+v, want completed", replay)
	}
	if replay.Response.StatusCode != 201 || !bytes.Equal(replay.Response.Body, wantBody) {
		t.Fatalf("replay response = (%d, %q), want (201, %q)", replay.Response.StatusCode, replay.Response.Body, wantBody)
	}
	if replay.Response.Headers["Location"] != "/r/AbCd1234" || replay.Response.Headers["Content-Type"] != "application/json; charset=utf-8" {
		t.Fatalf("replay headers = %#v, want %#v", replay.Response.Headers, wantHeaders)
	}

	// 5. Completed 后使用不同载荷仍报 hash_mismatch。
	replayMismatch, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     tenantID,
		MethodRoute: "POST /api/v1/links",
		KeyHash:     keyHash,
		RequestHash: testSHA256("different payload"),
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("replay mismatch: %v", err)
	}
	if replayMismatch.Outcome != identity.IdempotencyOutcomeHashMismatch {
		t.Fatalf("replayMismatch.Outcome = %q, want %q", replayMismatch.Outcome, identity.IdempotencyOutcomeHashMismatch)
	}

	// 6. User 作用域（POST /api/v1/orgs）也正常抢占、完成与重放，且对 tenant_id 列保持 NULL。
	userBegin, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeUser,
		ScopeID:     userID,
		MethodRoute: "POST /api/v1/orgs",
		KeyHash:     keyHash,
		RequestHash: testSHA256("POST /api/v1/orgs"),
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("user begin: %v", err)
	}
	if userBegin.Outcome != identity.IdempotencyOutcomeAcquired {
		t.Fatalf("userBegin.Outcome = %q, want acquired", userBegin.Outcome)
	}
	var nullTenant sql.NullInt64
	if err := store.db.QueryRowContext(ctx, `SELECT tenant_id FROM idempotency_keys WHERE id = $1`, userBegin.RecordID).Scan(&nullTenant); err != nil {
		t.Fatalf("query user idempotency tenant_id: %v", err)
	}
	if nullTenant.Valid {
		t.Fatalf("user idempotency tenant_id = %d, want NULL", nullTenant.Int64)
	}
}

func TestIdempotencyReleaseExpiredReclaimAndCleanupExplain(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := context.Background()

	keyHash := testSHA256("release-or-expire")
	reqHash := testSHA256("payload-1")

	// 1. 失败释放后同一键立即可再次抢占。
	acq, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     tenantID,
		MethodRoute: "POST /api/v1/tags",
		KeyHash:     keyHash,
		RequestHash: reqHash,
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	if err := store.ReleaseIdempotency(ctx, identity.IdempotencyScopeTenant, tenantID, acq.RecordID); err != nil {
		t.Fatalf("ReleaseIdempotency: %v", err)
	}
	acq2, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     tenantID,
		MethodRoute: "POST /api/v1/tags",
		KeyHash:     keyHash,
		RequestHash: reqHash,
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("acquire 2 after release: %v", err)
	}
	if acq2.Outcome != identity.IdempotencyOutcomeAcquired {
		t.Fatalf("acq2.Outcome = %q, want acquired", acq2.Outcome)
	}

	// 2. 过期记录在 BeginIdempotency 时被回收，允许重新抢占（即使换新载荷）。
	if _, err := store.db.ExecContext(ctx,
		`UPDATE idempotency_keys SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 hour' WHERE id = $1`,
		acq2.RecordID,
	); err != nil {
		t.Fatalf("backdate expires_at: %v", err)
	}
	acq3, err := store.BeginIdempotency(ctx, identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     tenantID,
		MethodRoute: "POST /api/v1/tags",
		KeyHash:     keyHash,
		RequestHash: testSHA256("payload-2-after-expiry"),
		LeaseTTL:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("acquire 3 after expiry: %v", err)
	}
	if acq3.Outcome != identity.IdempotencyOutcomeAcquired {
		t.Fatalf("acq3.Outcome = %q, want acquired", acq3.Outcome)
	}

	// 3. 批量写入历史过期与未过期行，验证 EXPLAIN (ANALYZE, BUFFERS) 走 idx_idempotency_keys_expires_at 且 CleanupExpiredIdempotencyKeys 仅删过期行。
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO idempotency_keys (scope_kind, scope_id, tenant_id, method_route, key_hash, request_hash, status, created_at, updated_at, expires_at)
SELECT 'tenant',
       $1,
       $1,
       'POST /api/v1/links',
       decode(lpad(to_hex(g), 64, '0'), 'hex'),
       decode(lpad(to_hex(g), 64, '0'), 'hex'),
       'in_progress',
       now() - interval '2 hours',
       now() - interval '2 hours',
       CASE WHEN g <= 50 THEN now() - interval '10 minutes' ELSE now() + interval '1 hour' END
FROM generate_series(1, 2000) AS g
`, tenantID); err != nil {
		t.Fatalf("seed synthetic idempotency rows: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `ANALYZE idempotency_keys`); err != nil {
		t.Fatalf("analyze idempotency_keys: %v", err)
	}

	var planLines []string
	if err := store.withTx(ctx, nil, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`EXPLAIN (ANALYZE, BUFFERS) SELECT id FROM idempotency_keys WHERE expires_at <= now() ORDER BY expires_at ASC LIMIT 20`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			planLines = append(planLines, line)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("EXPLAIN cleanup query: %v", err)
	}
	plan := strings.Join(planLines, "\n")
	if !strings.Contains(plan, "idx_idempotency_keys_expires_at") || strings.Contains(plan, "Seq Scan on idempotency_keys") {
		t.Fatalf("cleanup query missed idx_idempotency_keys_expires_at:\n%s", plan)
	}

	deleted1, err := store.CleanupExpiredIdempotencyKeys(ctx, 20)
	if err != nil {
		t.Fatalf("CleanupExpiredIdempotencyKeys batch 1: %v", err)
	}
	if deleted1 != 20 {
		t.Fatalf("deleted1 = %d, want 20", deleted1)
	}
	deleted2, err := store.CleanupExpiredIdempotencyKeys(ctx, 100)
	if err != nil {
		t.Fatalf("CleanupExpiredIdempotencyKeys batch 2: %v", err)
	}
	if deleted2 != 30 {
		t.Fatalf("deleted2 = %d, want 30", deleted2)
	}

	var remaining int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM idempotency_keys WHERE expires_at <= now()`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining expired: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("remaining expired rows = %d, want 0", remaining)
	}

	// 验证无效参数防呆。
	if _, err := store.CleanupExpiredIdempotencyKeys(ctx, 0); err == nil {
		t.Fatal("CleanupExpiredIdempotencyKeys(0) = nil, want error")
	}
	_ = fmt.Sprintf("verified plan length %d", len(plan))
}
