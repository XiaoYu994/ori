package linkpg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"ori/internal/audit"
	"ori/internal/audit/auditpg"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
)

func execExpectDenied(t *testing.T, ctx context.Context, tx *sql.Tx, label, query string, args ...any) {
	t.Helper()
	if _, err := tx.ExecContext(ctx, `SAVEPOINT rls_deny`); err != nil {
		t.Fatalf("%s: SAVEPOINT: %v", label, err)
	}
	_, execErr := tx.ExecContext(ctx, query, args...)
	if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT rls_deny`); err != nil {
		t.Fatalf("%s: ROLLBACK TO SAVEPOINT: %v", label, err)
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT rls_deny`); err != nil {
		t.Fatalf("%s: RELEASE SAVEPOINT: %v", label, err)
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](execErr)
	if !ok || pgErr.Code != "42501" {
		t.Fatalf("%s: err = %v, want SQLSTATE 42501 (insufficient_privilege)", label, execErr)
	}
}

func queryExpectDenied(t *testing.T, ctx context.Context, tx *sql.Tx, label, query string, args ...any) {
	t.Helper()
	if _, err := tx.ExecContext(ctx, `SAVEPOINT rls_deny_q`); err != nil {
		t.Fatalf("%s: SAVEPOINT: %v", label, err)
	}
	var dummy int
	qErr := tx.QueryRowContext(ctx, query, args...).Scan(&dummy)
	if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT rls_deny_q`); err != nil {
		t.Fatalf("%s: ROLLBACK TO SAVEPOINT: %v", label, err)
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT rls_deny_q`); err != nil {
		t.Fatalf("%s: RELEASE SAVEPOINT: %v", label, err)
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](qErr)
	if !ok || pgErr.Code != "42501" {
		t.Fatalf("%s: err = %v, want SQLSTATE 42501 (insufficient_privilege)", label, qErr)
	}
}

func countTableRowsTx(t *testing.T, ctx context.Context, tx *sql.Tx, table string) (total int, distinctTenants []int64) {
	t.Helper()
	col := "tenant_id"
	if table == "tenants" {
		col = "id"
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+col+` FROM `+table)
	if err != nil {
		t.Fatalf("SELECT %s: %v", table, err)
	}
	defer func() { _ = rows.Close() }()

	seen := map[int64]bool{}
	for rows.Next() {
		var tid int64
		if err := rows.Scan(&tid); err != nil {
			t.Fatalf("scan %s.%s: %v", table, col, err)
		}
		total++
		if !seen[tid] {
			seen[tid] = true
			distinctTenants = append(distinctTenants, tid)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %s: %v", table, err)
	}
	return total, distinctTenants
}

func explainTxQuery(t *testing.T, ctx context.Context, tx *sql.Tx, sqlText string, args ...any) string {
	t.Helper()
	rows, err := tx.QueryContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\n"+sqlText, args...)
	if err != nil {
		t.Fatalf("explain query: %v\n%s", err, sqlText)
	}
	defer func() { _ = rows.Close() }()

	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan explain row: %v", err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate explain rows: %v", err)
	}
	return strings.Join(lines, "\n")
}

func TestRLSTenantIsolationOnAllProtectedTables(t *testing.T) {
	store, tenantA := newTestStore(t)
	ctx := context.Background()

	var (
		tenantB                int64
		userA, userB           int64
		domainAID, domainBID   int64
		linkAID, linkBID       int64
		tagAID, tagBID         int64
		keyAID, keyBID         int64
		invAID, invBID         int64
		webhookAID, webhookBID int64
		importAID, importBID   int64
	)
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('tenant-b') RETURNING id`).Scan(&tenantB); err != nil {
		t.Fatalf("insert tenantB: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `INSERT INTO users (email, name) VALUES ('a@example.com', 'A') RETURNING id`).Scan(&userA); err != nil {
		t.Fatalf("insert userA: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `INSERT INTO users (email, name) VALUES ('b@example.com', 'B') RETURNING id`).Scan(&userB); err != nil {
		t.Fatalf("insert userB: %v", err)
	}

	seedTenant := func(tid, uid int64, suffix string) (domainID, linkID, tagID, keyID, invID, whID, importID int64) {
		if err := store.db.QueryRowContext(ctx,
			`INSERT INTO domains (tenant_id, host, status, verification_token) VALUES ($1, $2, 'verified', $3) RETURNING id`,
			tid, "go-"+suffix+".example.com", "ori-verify="+strings.Repeat("01", 16),
		).Scan(&domainID); err != nil {
			t.Fatalf("seed domain %s: %v", suffix, err)
		}
		if err := store.db.QueryRowContext(ctx,
			`INSERT INTO links (domain_id, code, url, tenant_id) VALUES ($1, $2, $3, $4) RETURNING id`,
			domainID, "rls000"+suffix, "https://example.com/"+suffix, tid,
		).Scan(&linkID); err != nil {
			t.Fatalf("seed link %s: %v", suffix, err)
		}
		if err := store.db.QueryRowContext(ctx,
			`INSERT INTO tags (tenant_id, name, color) VALUES ($1, $2, 'mint') RETURNING id`,
			tid, "tag-"+suffix,
		).Scan(&tagID); err != nil {
			t.Fatalf("seed tag %s: %v", suffix, err)
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO link_tags (tenant_id, link_id, tag_id) VALUES ($1, $2, $3)`,
			tid, linkID, tagID,
		); err != nil {
			t.Fatalf("seed link_tag %s: %v", suffix, err)
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks) VALUES ($1, $2, '2026-11-28', 5)`,
			tid, linkID,
		); err != nil {
			t.Fatalf("seed link_clicks_daily %s: %v", suffix, err)
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO tenant_dimension_daily (tenant_id, day, dimension, value, clicks) VALUES ($1, '2026-11-28', 'country', 'CN', 5)`,
			tid,
		); err != nil {
			t.Fatalf("seed tenant_dimension_daily %s: %v", suffix, err)
		}
		if err := store.db.QueryRowContext(ctx,
			`INSERT INTO api_keys (tenant_id, key_hash, scopes) VALUES ($1, decode(repeat($2, 32), 'hex'), ARRAY['links:read']) RETURNING id`,
			tid, suffix,
		).Scan(&keyID); err != nil {
			t.Fatalf("seed api_key %s: %v", suffix, err)
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'owner')`,
			uid, tid,
		); err != nil {
			t.Fatalf("seed membership %s: %v", suffix, err)
		}
		if err := store.db.QueryRowContext(ctx,
			`INSERT INTO invitations (tenant_id, email, role) VALUES ($1, $2, 'member') RETURNING id`,
			tid, "inv-"+suffix+"@example.com",
		).Scan(&invID); err != nil {
			t.Fatalf("seed invitation %s: %v", suffix, err)
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO audit_logs (tenant_id, actor_kind, action, target_type, target_id, request_id, metadata) VALUES ($1, 'system', 'link.create', 'link', $2, 'req-1', '{}'::jsonb)`,
			tid, "code"+suffix,
		); err != nil {
			t.Fatalf("seed audit_log %s: %v", suffix, err)
		}
		if err := store.db.QueryRowContext(ctx,
			`INSERT INTO webhooks (tenant_id, url, events, secret_ciphertext, secret_prefix) VALUES ($1, $2, ARRAY['link.created'], decode(repeat('ab', 40), 'hex'), 'whsec_test01') RETURNING id`,
			tid, "https://hooks.example.com/"+suffix,
		).Scan(&whID); err != nil {
			t.Fatalf("seed webhook %s: %v", suffix, err)
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO webhook_deliveries (tenant_id, webhook_id, job_id, delivery_id, event, attempt, status, duration_ms) VALUES ($1, $2, $3, $4, 'link.created', 1, 'success', 10)`,
			tid, whID, whID+100, "dlv_"+suffix,
		); err != nil {
			t.Fatalf("seed delivery %s: %v", suffix, err)
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO idempotency_keys (scope_kind, scope_id, tenant_id, method_route, key_hash, request_hash, status, expires_at)
			 VALUES ('tenant', $1, $1, 'POST /api/v1/links', decode(repeat($2, 32), 'hex'), decode(repeat($2, 32), 'hex'), 'in_progress', now() + interval '1 hour')`,
			tid, suffix,
		); err != nil {
			t.Fatalf("seed idempotency_key %s: %v", suffix, err)
		}
		if err := store.db.QueryRowContext(ctx,
			`INSERT INTO import_jobs (tenant_id, created_by, actor_kind, actor_id, filename, status, total_rows, processed_rows, succeeded_rows, failed_rows)
			 VALUES ($1, $2, 'user', $2, $3, 'pending', 1, 0, 0, 0) RETURNING id`,
			tid, uid, "seed-"+suffix+".csv",
		).Scan(&importID); err != nil {
			t.Fatalf("seed import_job %s: %v", suffix, err)
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO import_job_errors (tenant_id, import_job_id, row_number, raw_url, error_code, error_message)
			 VALUES ($1, $2, 1, 'bad-url', 'INVALID_URL', 'invalid url')`,
			tid, importID,
		); err != nil {
			t.Fatalf("seed import_job_error %s: %v", suffix, err)
		}
		return domainID, linkID, tagID, keyID, invID, whID, importID
	}

	domainAID, linkAID, tagAID, keyAID, invAID, webhookAID, importAID = seedTenant(tenantA, userA, "aa")
	domainBID, linkBID, tagBID, keyBID, invBID, webhookBID, importBID = seedTenant(tenantB, userB, "bb")
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO idempotency_keys (scope_kind, scope_id, tenant_id, method_route, key_hash, request_hash, status, expires_at)
		 VALUES ('user', $1, NULL, 'POST /api/v1/orgs', decode(repeat('cc', 32), 'hex'), decode(repeat('cc', 32), 'hex'), 'in_progress', now() + interval '1 hour')`,
		userA,
	); err != nil {
		t.Fatalf("seed user-scoped idempotency_key: %v", err)
	}

	var jobAID int64
	if err := store.db.QueryRowContext(ctx,
		`INSERT INTO jobs (kind, tenant_id, payload) VALUES ('link.risk_scan', $1, '{}'::jsonb) RETURNING id`, tenantA,
	).Scan(&jobAID); err != nil {
		t.Fatalf("seed jobA: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO jobs (kind, tenant_id, payload) VALUES ('link.risk_scan', $1, '{}'::jsonb), ('links.cleanup_trashed', NULL, '{}'::jsonb)`, tenantB,
	); err != nil {
		t.Fatalf("seed jobB and platform job: %v", err)
	}

	err := store.withTenantTx(ctx, tenantA, nil, func(tx *sql.Tx) error {
		// 1. 故意不写 WHERE tenant_id：16 张业务行受保护表都只能读出 tenantA 自己的行（user 级 tenant_id IS NULL 行亦不可见）。
		expectedCounts := map[string]int{
			"tenants":                1,
			"domains":                1,
			"links":                  1,
			"link_clicks_daily":      1,
			"tenant_dimension_daily": 1,
			"tags":                   1,
			"link_tags":              1,
			"api_keys":               1,
			"memberships":            1,
			"invitations":            1,
			"audit_logs":             1,
			"webhooks":               1,
			"webhook_deliveries":     1,
			"idempotency_keys":       1,
			"import_jobs":            1,
			"import_job_errors":      1,
		}
		for table, wantCount := range expectedCounts {
			total, tenantsSeen := countTableRowsTx(t, ctx, tx, table)
			if total != wantCount || len(tenantsSeen) != 1 || tenantsSeen[0] != tenantA {
				t.Fatalf("%s bare SELECT under tenantA = (total=%d, tenants=%v), want (%d, [%d])", table, total, tenantsSeen, wantCount, tenantA)
			}
		}

		// jobs 仅向 ori_tenant 开放受限列读（不暴露 payload/last_error），且受 RLS 按租户隔离（不可见他租户与平台级 NULL 任务）。
		visibleJobIDs := func() []int64 {
			jobRows, err := tx.QueryContext(ctx, `SELECT id FROM jobs`)
			if err != nil {
				t.Fatalf("SELECT id FROM jobs: %v", err)
			}
			defer func() { _ = jobRows.Close() }()

			var ids []int64
			for jobRows.Next() {
				var jid int64
				if err := jobRows.Scan(&jid); err != nil {
					t.Fatalf("scan jobs.id: %v", err)
				}
				ids = append(ids, jid)
			}
			if err := jobRows.Err(); err != nil {
				t.Fatalf("iterate jobs: %v", err)
			}
			return ids
		}()
		if len(visibleJobIDs) != 1 || visibleJobIDs[0] != jobAID {
			t.Fatalf("jobs bare SELECT under tenantA = %v, want [%d]", visibleJobIDs, jobAID)
		}
		queryExpectDenied(t, ctx, tx, "select jobs payload", `SELECT payload FROM jobs`)
		var insertedTenantAJobID int64
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO jobs (kind, tenant_id, payload) VALUES ('link.risk_scan', $1, '{}'::jsonb) RETURNING id`, tenantA,
		).Scan(&insertedTenantAJobID); err != nil || insertedTenantAJobID <= 0 {
			t.Fatalf("insert jobs tenantA = (%d, %v), want success", insertedTenantAJobID, err)
		}

		// 2. 故意不带 tenant_id 的 UPDATE/DELETE 指向 tenantB 主键：影响行数必须为 0。
		zeroUpdates := []struct {
			label string
			sql   string
			args  []any
		}{
			{"update tenants B", `UPDATE tenants SET name = 'evil-tenant' WHERE id = $1`, []any{tenantB}},
			{"update domains B", `UPDATE domains SET host = 'evil.example.com' WHERE id = $1`, []any{domainBID}},
			{"update links B", `UPDATE links SET url = 'https://evil.example' WHERE id = $1`, []any{linkBID}},
			{"update tags B", `UPDATE tags SET name = 'evil-tag' WHERE id = $1`, []any{tagBID}},
			{"delete link_tags B", `DELETE FROM link_tags WHERE link_id = $1 AND tag_id = $2`, []any{linkBID, tagBID}},
			{"delete api_keys B", `DELETE FROM api_keys WHERE id = $1`, []any{keyBID}},
			{"delete memberships B", `DELETE FROM memberships WHERE user_id = $1`, []any{userB}},
			{"delete invitations B", `DELETE FROM invitations WHERE id = $1`, []any{invBID}},
			{"update webhooks B", `UPDATE webhooks SET url = 'https://evil.example' WHERE id = $1`, []any{webhookBID}},
			{"delete idempotency_keys B", `DELETE FROM idempotency_keys WHERE tenant_id = $1`, []any{tenantB}},
			{"update import_jobs B", `UPDATE import_jobs SET filename = 'evil.csv' WHERE id = $1`, []any{importBID}},
		}
		for _, tc := range zeroUpdates {
			res, err := tx.ExecContext(ctx, tc.sql, tc.args...)
			if err != nil {
				t.Fatalf("%s failed: %v", tc.label, err)
			}
			if n, _ := res.RowsAffected(); n != 0 {
				t.Fatalf("%s RowsAffected = %d, want 0", tc.label, n)
			}
		}

		// 3. 越权 INSERT tenantB 行与把 tenantA 行的 tenant_id 改成 tenantB 均须报 42501。
		execExpectDenied(t, ctx, tx, "insert domains B",
			`INSERT INTO domains (tenant_id, host, status, verification_token) VALUES ($1, 'evil-b.example.com', 'pending', 'ori-verify=0123456789abcdef0123456789abcdef')`, tenantB)
		execExpectDenied(t, ctx, tx, "insert links B",
			`INSERT INTO links (code, url, tenant_id) VALUES ('evilcode', 'https://evil.example', $1)`, tenantB)
		execExpectDenied(t, ctx, tx, "insert tags B",
			`INSERT INTO tags (tenant_id, name, color) VALUES ($1, 'eviltag', 'slate')`, tenantB)
		execExpectDenied(t, ctx, tx, "insert link_tags B",
			`INSERT INTO link_tags (tenant_id, link_id, tag_id) VALUES ($1, $2, $3)`, tenantB, linkAID, tagAID)
		execExpectDenied(t, ctx, tx, "insert api_keys B",
			`INSERT INTO api_keys (tenant_id, key_hash, scopes) VALUES ($1, decode(repeat('cc', 32), 'hex'), ARRAY['links:read'])`, tenantB)
		execExpectDenied(t, ctx, tx, "insert memberships B",
			`INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'admin')`, userA, tenantB)
		execExpectDenied(t, ctx, tx, "insert invitations B",
			`INSERT INTO invitations (tenant_id, email, role) VALUES ($1, 'evil@example.com', 'member')`, tenantB)
		execExpectDenied(t, ctx, tx, "insert audit_logs B",
			`INSERT INTO audit_logs (tenant_id, actor_kind, action, target_type, target_id, request_id, metadata) VALUES ($1, 'system', 'link.create', 'link', 'x', 'r1', '{}'::jsonb)`, tenantB)
		execExpectDenied(t, ctx, tx, "insert webhooks B",
			`INSERT INTO webhooks (tenant_id, url, events, secret_ciphertext, secret_prefix) VALUES ($1, 'https://evil.example', ARRAY['link.created'], decode(repeat('ab', 40), 'hex'), 'whsec_test02')`, tenantB)
		execExpectDenied(t, ctx, tx, "insert webhook_deliveries B",
			`INSERT INTO webhook_deliveries (tenant_id, webhook_id, job_id, delivery_id, event, attempt, status, duration_ms) VALUES ($1, $2, 999, 'dlv_evil', 'link.created', 1, 'success', 5)`, tenantB, webhookBID)
		execExpectDenied(t, ctx, tx, "insert idempotency_keys B",
			`INSERT INTO idempotency_keys (scope_kind, scope_id, tenant_id, method_route, key_hash, request_hash, status, expires_at) VALUES ('tenant', $1, $1, 'POST /api/v1/links', decode(repeat('dd', 32), 'hex'), decode(repeat('dd', 32), 'hex'), 'in_progress', now() + interval '1 hour')`, tenantB)
		execExpectDenied(t, ctx, tx, "insert user idempotency_key as tenant role",
			`INSERT INTO idempotency_keys (scope_kind, scope_id, tenant_id, method_route, key_hash, request_hash, status, expires_at) VALUES ('user', $1, NULL, 'POST /api/v1/orgs', decode(repeat('ee', 32), 'hex'), decode(repeat('ee', 32), 'hex'), 'in_progress', now() + interval '1 hour')`, userA)
		execExpectDenied(t, ctx, tx, "insert import_jobs B",
			`INSERT INTO import_jobs (tenant_id, actor_kind, actor_id, filename) VALUES ($1, 'user', $2, 'evil.csv')`, tenantB, userA)
		execExpectDenied(t, ctx, tx, "insert import_job_errors B",
			`INSERT INTO import_job_errors (tenant_id, import_job_id, row_number, raw_url, error_code, error_message) VALUES ($1, $2, 2, 'bad', 'INVALID_URL', 'invalid')`, tenantB, importBID)
		execExpectDenied(t, ctx, tx, "insert jobs B",
			`INSERT INTO jobs (kind, tenant_id, payload) VALUES ('link.risk_scan', $1, '{}'::jsonb)`, tenantB)
		execExpectDenied(t, ctx, tx, "insert platform job as tenant role",
			`INSERT INTO jobs (kind, tenant_id, payload) VALUES ('links.cleanup_trashed', NULL, '{}'::jsonb)`)

		execExpectDenied(t, ctx, tx, "steal domain tenant_id", `UPDATE domains SET tenant_id = $1 WHERE id = $2`, tenantB, domainAID)
		execExpectDenied(t, ctx, tx, "steal link tenant_id", `UPDATE links SET tenant_id = $1 WHERE id = $2`, tenantB, linkAID)
		execExpectDenied(t, ctx, tx, "steal tag tenant_id", `UPDATE tags SET tenant_id = $1 WHERE id = $2`, tenantB, tagAID)
		execExpectDenied(t, ctx, tx, "steal link_tag tenant_id", `UPDATE link_tags SET tenant_id = $1 WHERE link_id = $2 AND tag_id = $3`, tenantB, linkAID, tagAID)
		execExpectDenied(t, ctx, tx, "steal api_key tenant_id", `UPDATE api_keys SET tenant_id = $1 WHERE id = $2`, tenantB, keyAID)
		execExpectDenied(t, ctx, tx, "steal membership tenant_id", `UPDATE memberships SET tenant_id = $1 WHERE user_id = $2`, tenantB, userA)
		execExpectDenied(t, ctx, tx, "steal invitation tenant_id", `UPDATE invitations SET tenant_id = $1 WHERE id = $2`, tenantB, invAID)
		execExpectDenied(t, ctx, tx, "steal webhook tenant_id", `UPDATE webhooks SET tenant_id = $1 WHERE id = $2`, tenantB, webhookAID)
		execExpectDenied(t, ctx, tx, "steal idempotency tenant_id", `UPDATE idempotency_keys SET scope_id = $1, tenant_id = $1 WHERE tenant_id = $2`, tenantB, tenantA)
		execExpectDenied(t, ctx, tx, "steal import_jobs tenant_id", `UPDATE import_jobs SET tenant_id = $1 WHERE id = $2`, tenantB, importAID)
		execExpectDenied(t, ctx, tx, "steal import_job_errors tenant_id", `UPDATE import_job_errors SET tenant_id = $1 WHERE import_job_id = $2`, tenantB, importAID)

		// 4. 最小权限矩阵：audit_logs / webhook_deliveries / import_job_errors 不可改删，import_jobs 不可删，sessions / user_identities 不可读，link_clicks_hourly / link_clicks_daily 只读。
		var hourlyCnt int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM link_clicks_hourly`).Scan(&hourlyCnt); err != nil {
			t.Fatalf("select link_clicks_hourly as tenant role: %v", err)
		}
		execExpectDenied(t, ctx, tx, "insert link_clicks_hourly",
			`INSERT INTO link_clicks_hourly (link_id, hour, clicks) VALUES ($1, '2026-11-28T00:00:00Z', 1)`, linkAID)
		execExpectDenied(t, ctx, tx, "insert link_clicks_daily",
			`INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks) VALUES ($1, $2, '2026-11-28', 1)`, tenantA, linkAID)
		execExpectDenied(t, ctx, tx, "insert tenant_dimension_daily",
			`INSERT INTO tenant_dimension_daily (tenant_id, day, dimension, value, clicks) VALUES ($1, '2026-11-28', 'country', 'US', 1)`, tenantA)
		execExpectDenied(t, ctx, tx, "update audit_logs", `UPDATE audit_logs SET target_id = 'tamper'`)
		execExpectDenied(t, ctx, tx, "delete webhook_deliveries", `DELETE FROM webhook_deliveries`)
		execExpectDenied(t, ctx, tx, "delete import_jobs", `DELETE FROM import_jobs`)
		execExpectDenied(t, ctx, tx, "update import_job_errors", `UPDATE import_job_errors SET error_code = 'TAMPER'`)
		execExpectDenied(t, ctx, tx, "delete import_job_errors", `DELETE FROM import_job_errors`)
		queryExpectDenied(t, ctx, tx, "select sessions", `SELECT count(*) FROM sessions`)
		queryExpectDenied(t, ctx, tx, "select user_identities", `SELECT count(*) FROM user_identities`)
		return nil
	})
	if err != nil {
		t.Fatalf("withTenantTx error = %v", err)
	}

	// 5. 事务外使用 store.db 复核：被拦截的跨租户写/改/删均未产生任何持久化副作用。
	var gotTenantBName string
	if err := store.db.QueryRowContext(ctx, `SELECT name FROM tenants WHERE id = $1`, tenantB).Scan(&gotTenantBName); err != nil {
		t.Fatalf("verify tenantB name intact: %v", err)
	}
	if gotTenantBName != "tenant-b" {
		t.Fatalf("tenantB name = %q, want %q", gotTenantBName, "tenant-b")
	}
	var gotLinkURL string
	if err := store.db.QueryRowContext(ctx, `SELECT url FROM links WHERE id = $1`, linkBID).Scan(&gotLinkURL); err != nil {
		t.Fatalf("verify tenantB link intact: %v", err)
	}
	if gotLinkURL != "https://example.com/bb" {
		t.Fatalf("tenantB link url = %q, want %q", gotLinkURL, "https://example.com/bb")
	}
	var gotWebhookURL string
	if err := store.db.QueryRowContext(ctx, `SELECT url FROM webhooks WHERE id = $1`, webhookBID).Scan(&gotWebhookURL); err != nil {
		t.Fatalf("verify tenantB webhook intact: %v", err)
	}
	if gotWebhookURL != "https://hooks.example.com/bb" {
		t.Fatalf("tenantB webhook url = %q, want %q", gotWebhookURL, "https://hooks.example.com/bb")
	}
	for _, check := range []struct {
		label string
		sql   string
		args  []any
		want  int
	}{
		{"tenantB tag intact", `SELECT count(*) FROM tags WHERE id = $1 AND tenant_id = $2`, []any{tagBID, tenantB}, 1},
		{"tenantB link_tag intact", `SELECT count(*) FROM link_tags WHERE link_id = $1 AND tag_id = $2 AND tenant_id = $3`, []any{linkBID, tagBID, tenantB}, 1},
		{"tenantB api_key intact", `SELECT count(*) FROM api_keys WHERE id = $1 AND tenant_id = $2`, []any{keyBID, tenantB}, 1},
		{"tenantB membership intact", `SELECT count(*) FROM memberships WHERE user_id = $1 AND tenant_id = $2`, []any{userB, tenantB}, 1},
		{"tenantB invitation intact", `SELECT count(*) FROM invitations WHERE id = $1 AND tenant_id = $2`, []any{invBID, tenantB}, 1},
		{"tenantB import_job intact", `SELECT count(*) FROM import_jobs WHERE id = $1 AND tenant_id = $2 AND filename = 'seed-bb.csv'`, []any{importBID, tenantB}, 1},
		{"tenantB import_job_error intact", `SELECT count(*) FROM import_job_errors WHERE import_job_id = $1 AND tenant_id = $2`, []any{importBID, tenantB}, 1},
		{"no evil link inserted", `SELECT count(*) FROM links WHERE code = 'evilcode'`, nil, 0},
		{"no evil webhook delivery inserted", `SELECT count(*) FROM webhook_deliveries WHERE delivery_id = 'dlv_evil'`, nil, 0},
		{"no tampered audit log", `SELECT count(*) FROM audit_logs WHERE target_id = 'tamper'`, nil, 0},
	} {
		var cnt int
		if err := store.db.QueryRowContext(ctx, check.sql, check.args...).Scan(&cnt); err != nil {
			t.Fatalf("%s query: %v", check.label, err)
		}
		if cnt != check.want {
			t.Fatalf("%s count = %d, want %d", check.label, cnt, check.want)
		}
	}
}

func TestRLSFailClosedWithoutTenantSetting(t *testing.T) {
	store, tenantA := newTestStore(t)
	ctx := context.Background()

	var seededLinkID, seededTagID int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO links (code, url, tenant_id) VALUES ('rlsfail1', 'https://example.com/1', $1) RETURNING id`, tenantA).Scan(&seededLinkID); err != nil {
		t.Fatalf("seed link: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tags (tenant_id, name, color) VALUES ($1, 'rlsfailtag', 'slate') RETURNING id`, tenantA).Scan(&seededTagID); err != nil {
		t.Fatalf("seed tag: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO link_tags (tenant_id, link_id, tag_id) VALUES ($1, $2, $3)`, tenantA, seededLinkID, seededTagID); err != nil {
		t.Fatalf("seed link_tag: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks) VALUES ($1, $2, '2026-11-28', 1)`, tenantA, seededLinkID); err != nil {
		t.Fatalf("seed link_clicks_daily: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tenant_dimension_daily (tenant_id, day, dimension, value, clicks) VALUES ($1, '2026-11-28', 'country', 'CN', 1)`, tenantA); err != nil {
		t.Fatalf("seed tenant_dimension_daily: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO audit_logs (tenant_id, actor_kind, action, target_type, target_id, request_id, metadata) VALUES ($1, 'system', 'link.create', 'link', 'rlsfail1', 'req-1', '{}'::jsonb)`, tenantA); err != nil {
		t.Fatalf("seed audit: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO idempotency_keys (scope_kind, scope_id, tenant_id, method_route, key_hash, request_hash, status, expires_at) VALUES ('tenant', $1, $1, 'POST /api/v1/links', decode(repeat('ff', 32), 'hex'), decode(repeat('ff', 32), 'hex'), 'in_progress', now() + interval '1 hour')`, tenantA); err != nil {
		t.Fatalf("seed tenant idempotency_key: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO idempotency_keys (scope_kind, scope_id, tenant_id, method_route, key_hash, request_hash, status, expires_at) VALUES ('user', 1, NULL, 'POST /api/v1/orgs', decode(repeat('ef', 32), 'hex'), decode(repeat('ef', 32), 'hex'), 'in_progress', now() + interval '1 hour')`); err != nil {
		t.Fatalf("seed user idempotency_key: %v", err)
	}
	var failJobID int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO import_jobs (tenant_id, actor_kind, actor_id, filename) VALUES ($1, 'user', 1, 'fail.csv') RETURNING id`, tenantA).Scan(&failJobID); err != nil {
		t.Fatalf("seed import_job: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO import_job_errors (tenant_id, import_job_id, row_number, raw_url, error_code, error_message) VALUES ($1, $2, 1, 'bad', 'INVALID_URL', 'invalid')`, tenantA, failJobID); err != nil {
		t.Fatalf("seed import_job_error: %v", err)
	}

	for _, emptyFirst := range []bool{false, true} {
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE ori_tenant`); err != nil {
			_ = tx.Rollback()
			t.Fatalf("SET LOCAL ROLE: %v", err)
		}
		if emptyFirst {
			if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, ""); err != nil {
				_ = tx.Rollback()
				t.Fatalf("set empty app.tenant_id: %v", err)
			}
		}

		for _, table := range []string{"tenants", "links", "link_clicks_daily", "tenant_dimension_daily", "tags", "link_tags", "api_keys", "memberships", "invitations", "audit_logs", "webhooks", "webhook_deliveries", "idempotency_keys", "import_jobs", "import_job_errors"} {
			total, _ := countTableRowsTx(t, ctx, tx, table)
			if total != 0 {
				_ = tx.Rollback()
				t.Fatalf("%s visible rows without tenant_id = %d, want 0 (fail-closed)", table, total)
			}
		}
		var jobsVisible int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs`).Scan(&jobsVisible); err != nil {
			_ = tx.Rollback()
			t.Fatalf("count jobs without tenant_id: %v", err)
		}
		if jobsVisible != 0 {
			_ = tx.Rollback()
			t.Fatalf("jobs visible rows without tenant_id = %d, want 0 (fail-closed)", jobsVisible)
		}
		execExpectDenied(t, ctx, tx, "insert jobs fail-closed",
			`INSERT INTO jobs (kind, tenant_id, payload) VALUES ('link.risk_scan', $1, '{}'::jsonb)`, tenantA)
		execExpectDenied(t, ctx, tx, "insert links fail-closed",
			`INSERT INTO links (code, url, tenant_id) VALUES ('rlsfail2', 'https://example.com/2', $1)`, tenantA)
		execExpectDenied(t, ctx, tx, "insert webhooks fail-closed",
			`INSERT INTO webhooks (tenant_id, url, events, secret_ciphertext, secret_prefix) VALUES ($1, 'https://hooks.example.com/a', ARRAY['link.created'], decode(repeat('ab', 40), 'hex'), 'whsec_fail01')`, tenantA)
		execExpectDenied(t, ctx, tx, "insert import_jobs fail-closed",
			`INSERT INTO import_jobs (tenant_id, actor_kind, actor_id, filename) VALUES ($1, 'user', 1, 'fail2.csv')`, tenantA)

		_ = tx.Rollback()
	}
}

func TestRLSAuditLogsDynamicPartitions(t *testing.T) {
	store, tenantA := newTestStore(t)
	ctx := context.Background()

	var tenantB int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('part-b') RETURNING id`).Scan(&tenantB); err != nil {
		t.Fatalf("insert tenantB: %v", err)
	}

	now := time.Now().UTC()
	if _, err := auditpg.NewStore(store.db).EnsureAuditPartitions(ctx, now, 2); err != nil {
		t.Fatalf("EnsureAuditPartitions: %v", err)
	}

	timestamps := []time.Time{
		now, // 当月分区
		pgtx.UTCMonthStart(now).AddDate(0, 2, 10),    // EnsureAuditPartitions 动态新建的未来月分区
		time.Date(2099, 1, 15, 0, 0, 0, 0, time.UTC), // audit_logs_default 兜底分区
	}
	for i, ts := range timestamps {
		for _, tid := range []int64{tenantA, tenantB} {
			if _, err := store.db.ExecContext(ctx,
				`INSERT INTO audit_logs (tenant_id, actor_kind, action, target_type, target_id, request_id, metadata, created_at) VALUES ($1, 'system', 'link.create', 'link', $2, 'req-part', '{}'::jsonb, $3)`,
				tid, fmt.Sprintf("part_%d_%d", tid, i), ts,
			); err != nil {
				t.Fatalf("insert audit_log (%d, %v): %v", tid, ts, err)
			}
		}
	}

	err := store.withTenantReadTx(ctx, tenantA, func(tx *sql.Tx) error {
		total, seen := countTableRowsTx(t, ctx, tx, "audit_logs")
		if total != len(timestamps) || len(seen) != 1 || seen[0] != tenantA {
			t.Fatalf("audit_logs bare SELECT across partitions = (total=%d, seen=%v), want (%d, [%d])", total, seen, len(timestamps), tenantA)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("withTenantReadTx: %v", err)
	}
}

func TestRLSPoolConnectionNoLeak(t *testing.T) {
	store, tenantA := newTestStore(t)
	ctx := context.Background()
	dsn := os.Getenv("TEST_DATABASE_URL")

	var tenantB int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('pool-b') RETURNING id`).Scan(&tenantB); err != nil {
		t.Fatalf("insert tenantB: %v", err)
	}

	singleDB, err := pgdb.Open(ctx, dsn, pgdb.PoolConfig{
		MaxOpenConns:    1,
		MaxIdleConns:    1,
		ConnMaxLifetime: time.Minute,
		ConnMaxIdleTime: time.Minute,
	})
	if err != nil {
		t.Fatalf("open single-conn pool: %v", err)
	}
	t.Cleanup(func() { _ = singleDB.Close() })
	singleStore := NewStore(singleDB)

	assertReset := func(step string) {
		t.Helper()
		var curUser, setting string
		if err := singleDB.QueryRowContext(ctx, `SELECT current_user, COALESCE(current_setting('app.tenant_id', true), '')`).Scan(&curUser, &setting); err != nil {
			t.Fatalf("%s inspect conn: %v", step, err)
		}
		if curUser == pgtx.TenantRLSRole || setting != "" {
			t.Fatalf("%s leaked connection state: current_user=%q app.tenant_id=%q", step, curUser, setting)
		}
	}

	if err := singleStore.withTenantReadTx(ctx, tenantA, func(tx *sql.Tx) error {
		var curUser, setting string
		if err := tx.QueryRowContext(ctx, `SELECT current_user, current_setting('app.tenant_id', true)`).Scan(&curUser, &setting); err != nil {
			return err
		}
		if curUser != pgtx.TenantRLSRole || setting != fmt.Sprintf("%d", tenantA) {
			t.Fatalf("in tenantA tx: user=%q setting=%q", curUser, setting)
		}
		return nil
	}); err != nil {
		t.Fatalf("tenantA tx: %v", err)
	}
	assertReset("after tenantA commit")

	if err := singleStore.withTenantReadTx(ctx, tenantB, func(tx *sql.Tx) error {
		var setting string
		if err := tx.QueryRowContext(ctx, `SELECT current_setting('app.tenant_id', true)`).Scan(&setting); err != nil {
			return err
		}
		if setting != fmt.Sprintf("%d", tenantB) {
			t.Fatalf("in tenantB tx: setting=%q, want %d", setting, tenantB)
		}
		return nil
	}); err != nil {
		t.Fatalf("tenantB tx: %v", err)
	}
	assertReset("after tenantB commit")

	sentinelErr := errors.New("intentional rollback")
	if err := singleStore.withTenantTx(ctx, tenantA, nil, func(tx *sql.Tx) error {
		return sentinelErr
	}); !errors.Is(err, sentinelErr) {
		t.Fatalf("rolled-back tx err = %v, want %v", err, sentinelErr)
	}
	assertReset("after tenantA rollback")
}

func TestRLSExplainPlansPreserveIndexes(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := context.Background()
	// LIFO：在 newTestStore 注册的 release/db.Close 之前清空合成数据，避免污染同一 TEST_DATABASE_URL 上后续运行的冒烟测试。
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `TRUNCATE domains, links, memberships, audit_logs, webhooks, webhook_deliveries RESTART IDENTITY`)
	})

	if _, err := store.db.ExecContext(ctx, `
INSERT INTO domains (tenant_id, host, status, verification_token)
SELECT (g % 200) + 1,
       'go-' || g || '.example.com',
       'verified',
       'ori-verify=' || lpad(g::text, 32, '0')
FROM generate_series(1, 2000) AS g;

INSERT INTO links (domain_id, code, url, tenant_id)
SELECT CASE WHEN g % 4 = 0 THEN (g % 2000) + 1 ELSE NULL END,
       'rl' || lpad(g::text, 6, '0'),
       'https://example.com/' || g,
       (g % 200) + 1
FROM generate_series(1, 10000) AS g;

INSERT INTO memberships (user_id, tenant_id, role)
SELECT g, (g % 200) + 1, 'member'
FROM generate_series(1, 5000) AS g;

INSERT INTO webhooks (tenant_id, url, events, secret_ciphertext, secret_prefix, enabled, disabled_reason, disabled_at)
SELECT (g % 200) + 1,
       'https://hooks.example.com/' || g,
       ARRAY['link.created', 'link.updated'],
       decode(repeat('ab', 40), 'hex'),
       'whsec_aabbcc',
       (g % 2 = 0),
       CASE WHEN g % 2 = 0 THEN '' ELSE 'manual' END,
       CASE WHEN g % 2 = 0 THEN NULL ELSE now() END
FROM generate_series(1, 1000) AS g;

INSERT INTO webhook_deliveries (tenant_id, webhook_id, job_id, delivery_id, event, attempt, status, duration_ms)
SELECT (g % 200) + 1, (g % 500) + 1, g, 'dlv_' || g, 'link.created', 1, 'success', 15
FROM generate_series(1, 30000) AS g;

ANALYZE domains;
ANALYZE links;
ANALYZE memberships;
ANALYZE webhooks;
ANALYZE webhook_deliveries;
`); err != nil {
		t.Fatalf("seed synthetic RLS data: %v", err)
	}

	targetTenant := tenantID + 6
	var targetDomainID int64
	if err := store.db.QueryRowContext(ctx, `SELECT id FROM domains WHERE tenant_id = $1 AND deleted_at IS NULL ORDER BY id DESC LIMIT 1`, targetTenant).Scan(&targetDomainID); err != nil {
		t.Fatalf("find targetDomainID: %v", err)
	}

	defaultScope := int64(0)
	domainScopes := []struct {
		name              string
		domainID          *int64
		allowDomainActive bool
	}{
		{name: "unscoped", domainID: nil},
		{name: "default domain", domainID: &defaultScope},
		{name: "custom domain", domainID: &targetDomainID, allowDomainActive: true},
	}

	assertTenantCodeIndex := func(label, plan string, allowDomainActive bool) {
		t.Helper()
		hitCode := strings.Contains(plan, "idx_links_tenant_code")
		hitDomain := allowDomainActive && strings.Contains(plan, "idx_links_tenant_domain_id")
		if (!hitCode && !hitDomain) || strings.Contains(plan, "Seq Scan on links") || strings.Contains(plan, "Bitmap Heap Scan on links") {
			t.Errorf("%s missed idx_links_tenant_code under RLS:\n%s", label, plan)
		}
	}

	err := store.withTenantReadTx(ctx, targetTenant, func(tx *sql.Tx) error {
		linksQuery, linksArgs, err := buildListLinksQuery(link.SortID, nil, targetTenant, 20, "", nil, "", nil, false, nil, "", true)
		if err != nil {
			return err
		}
		linksPlan := explainTxQuery(t, ctx, tx, linksQuery, linksArgs...)
		if !strings.Contains(linksPlan, "idx_links_tenant_id") || strings.Contains(linksPlan, "Seq Scan on links") {
			t.Errorf("links list query missed idx_links_tenant_id under RLS:\n%s", linksPlan)
		}

		domainLinksQuery, domainLinksArgs, err := buildListLinksQuery(link.SortID, nil, targetTenant, 20, "", &targetDomainID, "", nil, false, nil, "", true)
		if err != nil {
			return err
		}
		domainLinksPlan := explainTxQuery(t, ctx, tx, domainLinksQuery, domainLinksArgs...)
		if !strings.Contains(domainLinksPlan, "idx_links_tenant_domain_id") || strings.Contains(domainLinksPlan, "Seq Scan on links") {
			t.Errorf("links domain list query missed idx_links_tenant_domain_id under RLS:\n%s", domainLinksPlan)
		}

		for _, tc := range domainScopes {
			getQ, getArgs, err := buildGetForTenantQuery("rl000004", targetTenant, tc.domainID, true)
			if err != nil {
				return err
			}
			getPlan := explainTxQuery(t, ctx, tx, getQ, getArgs...)
			assertTenantCodeIndex("GetForTenant("+tc.name+")", getPlan, tc.allowDomainActive)
		}

		hooksPlan := explainTxQuery(t, ctx, tx, `SELECT id FROM webhooks WHERE tenant_id = $1 AND enabled = TRUE AND 'link.created' = ANY(events)`, targetTenant)
		if !strings.Contains(hooksPlan, "idx_webhooks_tenant_enabled") || strings.Contains(hooksPlan, "Seq Scan on webhooks") {
			t.Errorf("webhooks fanout query missed idx_webhooks_tenant_enabled under RLS:\n%s", hooksPlan)
		}

		dlvPlan := explainTxQuery(t, ctx, tx, `SELECT id, tenant_id, webhook_id, job_id, delivery_id, event, attempt, status, http_status, duration_ms, error_message, response_snippet, created_at FROM webhook_deliveries WHERE tenant_id = $1 AND webhook_id = $2 ORDER BY id DESC LIMIT $3`, targetTenant, 7, 20)
		if !strings.Contains(dlvPlan, "idx_webhook_deliveries_tenant_webhook_id") || strings.Contains(dlvPlan, "Seq Scan on webhook_deliveries") {
			t.Errorf("webhook_deliveries query missed idx_webhook_deliveries_tenant_webhook_id under RLS:\n%s", dlvPlan)
		}

		memPlan := explainTxQuery(t, ctx, tx, `SELECT m.user_id, u.email, u.name, m.role, m.created_at FROM memberships m JOIN users u ON u.id = m.user_id WHERE m.tenant_id = $1 ORDER BY m.created_at, m.user_id`, targetTenant)
		if !strings.Contains(memPlan, "idx_memberships_tenant_id") || strings.Contains(memPlan, "Seq Scan on memberships") {
			t.Errorf("memberships list query missed idx_memberships_tenant_id under RLS:\n%s", memPlan)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("withTenantReadTx: %v", err)
	}

	// FOR UPDATE 写锁查询必须在读写事务内执行 EXPLAIN (ANALYZE)，否则 PG 返回 SQLSTATE 25006。
	if err := store.withTenantTx(ctx, targetTenant, nil, func(tx *sql.Tx) error {
		for _, tc := range domainScopes {
			lockUpdQ, lockUpdArgs, err := buildLockLinkForTenantQuery(lockLinkForTenantUpdateBaseSQL, "rl000004", targetTenant, tc.domainID, true)
			if err != nil {
				return err
			}
			lockUpdPlan := explainTxQuery(t, ctx, tx, lockUpdQ, lockUpdArgs...)
			assertTenantCodeIndex("lockLinkForTenantUpdate("+tc.name+")", lockUpdPlan, tc.allowDomainActive)

			lockLifeQ, lockLifeArgs, err := buildLockLinkForTenantQuery(lockActiveLinkForTenantLifecycleBaseSQL, "rl000004", targetTenant, tc.domainID, true)
			if err != nil {
				return err
			}
			lockLifePlan := explainTxQuery(t, ctx, tx, lockLifeQ, lockLifeArgs...)
			assertTenantCodeIndex("lockActiveLinkForTenantLifecycle("+tc.name+")", lockLifePlan, tc.allowDomainActive)

			lockTrashQ, lockTrashArgs, err := buildLockLinkForTenantQuery(lockTrashedLinkForTenantLifecycleBaseSQL, "rl000004", targetTenant, tc.domainID, true)
			if err != nil {
				return err
			}
			lockTrashPlan := explainTxQuery(t, ctx, tx, lockTrashQ, lockTrashArgs...)
			if (!strings.Contains(lockTrashPlan, "idx_links_tenant_code") && !strings.Contains(lockTrashPlan, "idx_links_tenant_deleted")) || strings.Contains(lockTrashPlan, "Seq Scan on links") {
				t.Errorf("lockTrashedLinkForTenantLifecycle(%s) missed idx_links_tenant_code/idx_links_tenant_deleted under RLS:\n%s", tc.name, lockTrashPlan)
			}

			bulkQ, bulkArgs, err := buildLockLinksForBulkQuery(targetTenant, []string{"rl000004", "rl000005"}, tc.domainID, false)
			if err != nil {
				return err
			}
			bulkPlan := explainTxQuery(t, ctx, tx, bulkQ, bulkArgs...)
			assertTenantCodeIndex("BulkAction(active/"+tc.name+")", bulkPlan, tc.allowDomainActive)
		}
		return nil
	}); err != nil {
		t.Fatalf("withTenantTx write-lock plans: %v", err)
	}

	if err := store.withTx(ctx, nil, func(tx *sql.Tx) error {
		domainHostPlan := explainTxQuery(t, ctx, tx, lockVerifiedDomainByHostForShareSQL, "go-1.example.com")
		if !strings.Contains(domainHostPlan, "uq_domains_verified_host") || strings.Contains(domainHostPlan, "Seq Scan on domains") {
			t.Errorf("lockVerifiedDomainByHostForShareSQL missed uq_domains_verified_host:\n%s", domainHostPlan)
		}
		lockDefPlan := explainTxQuery(t, ctx, tx, lockDefaultLinkForUpdateSQL, "rl000004")
		if !strings.Contains(lockDefPlan, "uq_links_domain_code") || strings.Contains(lockDefPlan, "Seq Scan on links") {
			t.Errorf("lockDefaultLinkForUpdateSQL missed uq_links_domain_code:\n%s", lockDefPlan)
		}
		lockCusPlan := explainTxQuery(t, ctx, tx, lockCustomLinkForUpdateSQL, targetDomainID, "rl000004")
		if !strings.Contains(lockCusPlan, "uq_links_domain_code") || strings.Contains(lockCusPlan, "Seq Scan on links") {
			t.Errorf("lockCustomLinkForUpdateSQL missed uq_links_domain_code:\n%s", lockCusPlan)
		}
		return nil
	}); err != nil {
		t.Fatalf("withTx domain host plan: %v", err)
	}
}

func TestWithTenantTxGuardrails(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := context.Background()

	for _, badTenantID := range []int64{0, -1} {
		calls := 0
		err := store.withTenantTx(ctx, badTenantID, nil, func(*sql.Tx) error {
			calls++
			return nil
		})
		if err == nil {
			t.Fatalf("withTenantTx(%d) error = nil, want error", badTenantID)
		}
		if calls != 0 {
			t.Fatalf("withTenantTx(%d) callback calls = %d, want 0", badTenantID, calls)
		}
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	calls := 0
	err := store.withTenantTx(canceledCtx, tenantID, nil, func(*sql.Tx) error {
		calls++
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("withTenantTx(canceled) error = %v, want context.Canceled", err)
	}
	if calls != 0 {
		t.Fatalf("withTenantTx(canceled) callback calls = %d, want 0", calls)
	}

	for _, table := range []string{"tenants", "domains", "links", "link_clicks_daily", "tenant_dimension_daily", "tags", "link_tags", "api_keys", "memberships", "invitations", "audit_logs", "webhooks", "webhook_deliveries", "idempotency_keys", "import_jobs", "import_job_errors", "jobs"} {
		var rlsEnabled, rlsForced bool
		if err := store.db.QueryRowContext(ctx,
			`SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = to_regclass($1)`,
			"public."+table,
		).Scan(&rlsEnabled, &rlsForced); err != nil {
			t.Fatalf("inspect pg_class %s: %v", table, err)
		}
		if !rlsEnabled || rlsForced {
			t.Fatalf("%s RLS flags = (enabled=%v, forced=%v), want (true, false)", table, rlsEnabled, rlsForced)
		}
	}
}

func TestRLSSearchCandidateFunctionsFailClosedAndIsolation(t *testing.T) {
	store, tenantA := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	tenantB := insertTenant(t, store, "rls-probe-tenant-b")

	linkA := &link.Link{URL: "https://tenant-a-only.example.com/secret-promo", Title: "Alpha secret-promo", TenantID: tenantA}
	linkB := &link.Link{URL: "https://tenant-b-only.example.com/other", Title: "Beta Public", TenantID: tenantB}
	if err := store.Create(ctx, linkA); err != nil {
		t.Fatalf("create linkA: %v", err)
	}
	if err := store.Create(ctx, linkB); err != nil {
		t.Fatalf("create linkB: %v", err)
	}
	newURLA := "https://tenant-a-only.example.com/v2"
	if _, err := store.Update(ctx, tenantA, linkA.Code, nil, link.Update{URL: &newURLA}); err != nil {
		t.Fatalf("update linkA: %v", err)
	}

	// 1. 以 ori_tenant 运行但未设置 app.tenant_id 时，SECURITY DEFINER 探针必须 fail-closed 返回 0 行。
	txNoTenant, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin txNoTenant: %v", err)
	}
	defer func() { _ = txNoTenant.Rollback() }()
	if _, err := txNoTenant.ExecContext(ctx, `SET LOCAL ROLE ori_tenant`); err != nil {
		t.Fatalf("SET LOCAL ROLE ori_tenant: %v", err)
	}
	var linkCnt int
	if err := txNoTenant.QueryRowContext(ctx, `SELECT count(*) FROM ori_search_link_ids($1, false, 1001)`, `%secret-promo%`).Scan(&linkCnt); err != nil {
		t.Fatalf("ori_search_link_ids without tenant: %v", err)
	}
	if linkCnt != 0 {
		t.Fatalf("fail-closed violation without app.tenant_id: linkCnt=%d, want 0", linkCnt)
	}
	_ = txNoTenant.Rollback()

	// 2. 设为 tenantB 时，检索 tenantA 的专有关键词必须返回 0 行（零跨租户泄漏）。
	if err := store.withTenantReadTx(ctx, tenantB, func(tx *sql.Tx) error {
		ids, useCand, err := probeSearchLinkIDsTx(ctx, tx, "secret-promo", false)
		if err != nil {
			return err
		}
		if !useCand || len(ids) != 0 {
			t.Fatalf("tenantB link probe on tenantA keyword = (%v, %v), want empty", ids, useCand)
		}
		return nil
	}); err != nil {
		t.Fatalf("tenantB withTenantReadTx: %v", err)
	}

	// 3. 设为 tenantA 时，Store.List 与 auditpg.Store.ListAuditLogs 均可命中自身数据并返回正确结果。
	gotLinks, err := store.List(ctx, link.ListOptions{TenantID: tenantA, Limit: 10, Sort: link.SortID, Query: "secret-promo"})
	if err != nil || len(gotLinks) != 1 || gotLinks[0].Code != linkA.Code {
		t.Fatalf("tenantA Store.List fuzzy = %+v, err=%v", gotLinks, err)
	}
	gotAudits, err := auditpg.NewStore(store.db).ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantA,
		MetaKey:   audit.MetaKeyPreviousURL,
		MetaValue: "https://tenant-a-only.example.com/secret-promo",
		Limit:     10,
	})
	if err != nil || len(gotAudits) != 1 || gotAudits[0].TargetID != linkA.Code {
		t.Fatalf("tenantA Store.ListAuditLogs jsonb = %+v, err=%v", gotAudits, err)
	}
}
