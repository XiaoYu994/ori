package auditpg

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"ori/internal/audit"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
)

func newTestAuditStore(t testing.TB) (*Store, int64) {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if !strings.HasSuffix(dbName, "_test") {
		t.Fatalf("refusing to truncate non-test database %q: name must end with _test", dbName)
	}

	ctx := context.Background()
	db, err := pgdb.Open(ctx, dsn, pgdb.DefaultPoolConfig())
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	release, err := pgdb.HoldTestDBLock(ctx, db)
	if err != nil {
		t.Fatalf("lock test database: %v", err)
	}
	t.Cleanup(release)

	if _, err := db.ExecContext(ctx, `TRUNCATE domains, links, tags, link_tags, api_keys, tenants,
    link_clicks_daily, link_clicks_hourly, link_dimension_daily, link_visitors_daily, tenant_dimension_daily,
    users, user_identities, memberships, sessions, invitations, jobs, audit_logs,
    webhooks, webhook_deliveries, otp_challenges, idempotency_keys RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	tenantID := insertTestTenant(t, db, "test")
	return NewStore(db), tenantID
}

func insertTestTenant(t testing.TB, db *sql.DB, name string) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`INSERT INTO tenants (name) VALUES ($1) RETURNING id`, name).Scan(&id); err != nil {
		t.Fatalf("insert tenant %q: %v", name, err)
	}
	return id
}

func explainQuery(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatalf("explain query: %v", err)
	}
	defer func() { _ = rows.Close() }()
	return collectExplainLines(t, rows)
}

func explainTxQuery(t *testing.T, ctx context.Context, tx *sql.Tx, query string, args ...any) string {
	t.Helper()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatalf("explain query in tx: %v", err)
	}
	defer func() { _ = rows.Close() }()
	return collectExplainLines(t, rows)
}

func collectExplainLines(t *testing.T, rows *sql.Rows) string {
	t.Helper()
	var sb strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan explain line: %v", err)
		}
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate explain rows: %v", err)
	}
	return sb.String()
}

func TestEnsureAndDropMonthlyAuditPartitions(t *testing.T) {
	store, _ := newTestAuditStore(t)
	ctx := context.Background()

	// 审计表分区预创建未来 5 个月，且二次调用幂等返回 0。
	now := time.Now().UTC()
	createdAudit, err := store.EnsureAuditPartitions(ctx, now, 5)
	if err != nil {
		t.Fatalf("EnsureAuditPartitions(5): %v", err)
	}
	if createdAudit == 0 {
		t.Fatalf("EnsureAuditPartitions(5) created = 0, want > 0 for future months +3..+5")
	}
	createdAuditAgain, err := store.EnsureAuditPartitions(ctx, now, 5)
	if err != nil {
		t.Fatalf("EnsureAuditPartitions(5) repeat: %v", err)
	}
	if createdAuditAgain != 0 {
		t.Fatalf("EnsureAuditPartitions repeat created = %d, want 0", createdAuditAgain)
	}

	if _, err := store.db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS audit_logs_2019_01 PARTITION OF audit_logs FOR VALUES FROM ('2019-01-01 00:00:00+00') TO ('2019-02-01 00:00:00+00')`,
	); err != nil {
		t.Fatalf("create old test audit partition: %v", err)
	}
	t.Cleanup(func() {
		base := pgtx.UTCMonthStart(now)
		for offset := 3; offset <= 5; offset++ {
			m := base.AddDate(0, offset, 0)
			_, _ = store.db.ExecContext(context.Background(), "DROP TABLE IF EXISTS audit_logs_"+m.Format("2006_01"))
		}
		_, _ = store.db.ExecContext(context.Background(), "DROP TABLE IF EXISTS audit_logs_2019_01")
	})

	droppedAudit, err := store.DropExpiredAuditPartitions(ctx, now, 180)
	if err != nil {
		t.Fatalf("DropExpiredAuditPartitions: %v", err)
	}
	if droppedAudit < 1 {
		t.Fatalf("droppedAudit = %d, want >= 1", droppedAudit)
	}

	curSuffix := pgtx.UTCMonthStart(now).Format("2006_01")
	for _, mustExist := range []string{"audit_logs_default", "audit_logs_" + curSuffix} {
		var reg *string
		if err := store.db.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, mustExist).Scan(&reg); err != nil {
			t.Fatalf("check %s: %v", mustExist, err)
		}
		if reg == nil {
			t.Errorf("%s was unexpectedly dropped", mustExist)
		}
	}
	var oldReg *string
	if err := store.db.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, "audit_logs_2019_01").Scan(&oldReg); err != nil {
		t.Fatalf("check old partition audit_logs_2019_01: %v", err)
	}
	if oldReg != nil {
		t.Errorf("audit_logs_2019_01 still exists after expiration drop")
	}
}

/*
TestAuditPartitionQueriesExplainAnalyze 写入跨多月合成审计日志并运行真实 EXPLAIN (ANALYZE, BUFFERS)，
验证：(1) audit_logs 按日期范围查询命中分区裁剪；
(2) audit_logs Keyset 游标、target_type+target_id 与 request_id 查询分别命中对应复合索引与部分索引。
*/
func TestAuditPartitionQueriesExplainAnalyze(t *testing.T) {
	store, tenantID := newTestAuditStore(t)
	ctx := context.Background()

	now := time.Now().UTC()
	curMonth := pgtx.UTCMonthStart(now)
	prevMonth := curMonth.AddDate(0, -1, 0)
	prev2Month := curMonth.AddDate(0, -2, 0)

	const targetCode = "ExPlA1n0"
	noiseTenant := insertTestTenant(t, store.db, "explain-noise")

	for _, m := range []time.Time{prev2Month, prevMonth, curMonth} {
		// 为 tenantID 写 100 条（> LIMIT 20，确保走有序 Index Scan 而非 Bitmap Sort）、为 noiseTenant 写 1,000 条 audit_logs。
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO audit_logs (tenant_id, actor_kind, actor_id, action, target_type, target_id, request_id, metadata, created_at)
             SELECT $1, 'system', NULL, $2, 'link', CASE WHEN g <= 5 THEN $3 ELSE 'other-' || g END, CASE WHEN g <= 5 THEN 'req-explain' ELSE '' END, '{}'::jsonb, $4::timestamptz + (g * interval '1 second')
             FROM generate_series(1, 100) AS g`,
			tenantID, string(audit.ActionLinkCreate), targetCode, m.AddDate(0, 0, 1)); err != nil {
			t.Fatalf("seed target audit_logs: %v", err)
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO audit_logs (tenant_id, actor_kind, actor_id, action, target_type, target_id, request_id, metadata, created_at)
             SELECT $1, 'system', NULL, $2, 'link', 'noise000', 'req-noise', '{}'::jsonb, $3::timestamptz + (g * interval '1 second')
             FROM generate_series(1, 1000) AS g`,
			noiseTenant, string(audit.ActionLinkCreate), m.AddDate(0, 0, 1)); err != nil {
			t.Fatalf("seed noise audit_logs: %v", err)
		}
	}

	if _, err := store.db.ExecContext(ctx, `ANALYZE audit_logs;`); err != nil {
		t.Fatalf("ANALYZE audit_logs: %v", err)
	}

	curSuffix := curMonth.Format("2006_01")
	prevSuffix := prevMonth.Format("2006_01")
	prev2Suffix := prev2Month.Format("2006_01")

	curEnd := curMonth.AddDate(0, 1, 0)
	auditPlan := explainQuery(t, ctx, store.db,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT id, action FROM audit_logs
         WHERE tenant_id = $1
           AND created_at >= $2
           AND created_at < $3
         ORDER BY created_at DESC, id DESC
         LIMIT 20`,
		tenantID, curMonth, curEnd)
	t.Logf("audit_logs windowed list plan:\n%s", auditPlan)
	if (!strings.Contains(auditPlan, "Index Scan") && !strings.Contains(auditPlan, "Index Only Scan")) ||
		!strings.Contains(auditPlan, "audit_logs_"+curSuffix+"_tenant_id_created_at_id_idx") {
		t.Errorf("expected Index Scan on audit_logs_%s_tenant_id_created_at_id_idx:\n%s", curSuffix, auditPlan)
	}
	if strings.Contains(auditPlan, "audit_logs_"+prev2Suffix) {
		t.Errorf("stale audit partition %s was NOT pruned:\n%s", prev2Suffix, auditPlan)
	}

	// 验证复合游标收紧独立 upperBound 后，当游标落入上月分区时当月分区也被裁剪。
	cursorUpper := prevMonth.AddDate(0, 0, 2)
	auditCursorPlan := explainQuery(t, ctx, store.db,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT id, action FROM audit_logs
         WHERE tenant_id = $1
           AND created_at >= $2
           AND created_at <= $3
           AND (created_at, id) < ($3, $4)
         ORDER BY created_at DESC, id DESC
         LIMIT 20`,
		tenantID, prev2Month, cursorUpper, int64(999999999))
	t.Logf("audit_logs composite cursor plan:\n%s", auditCursorPlan)
	if strings.Contains(auditCursorPlan, "audit_logs_"+curSuffix) {
		t.Errorf("future-relative partition %s was NOT pruned by cursor upper bound:\n%s", curSuffix, auditCursorPlan)
	}
	if !strings.Contains(auditCursorPlan, "audit_logs_"+prevSuffix+"_tenant_id_created_at_id_idx") {
		t.Errorf("expected prev partition %s composite index in plan:\n%s", prevSuffix, auditCursorPlan)
	}

	auditTargetPlan := explainQuery(t, ctx, store.db,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT id, action FROM audit_logs
         WHERE tenant_id = $1
           AND created_at >= $2
           AND created_at < $3
           AND target_type = 'link'
           AND target_id = $4
         ORDER BY created_at DESC, id DESC
         LIMIT 20`,
		tenantID, curMonth, curEnd, targetCode)
	t.Logf("audit_logs target lookup plan:\n%s", auditTargetPlan)
	if !strings.Contains(auditTargetPlan, "target_type_target_id_created_") || strings.Contains(auditTargetPlan, "audit_logs_"+prev2Suffix) {
		t.Errorf("audit target query missed index or failed partition pruning:\n%s", auditTargetPlan)
	}

	// 用 buildListAuditLogsQuery 真实 SQL + 绑定参数 + force_generic_plan 验证部分索引 idx_audit_logs_tenant_request_id 在通用计划下不退化。
	reqQuery, reqArgs := buildListAuditLogsQuery(audit.ListOptions{
		TenantID:  tenantID,
		From:      &curMonth,
		To:        &curEnd,
		RequestID: "req-explain",
		Limit:     20,
	}, &curEnd, nil, nil, nil, false)
	var auditReqPlan string
	if err := pgtx.WithTx(ctx, store.db, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT) `+reqQuery, reqArgs...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			lines = append(lines, line)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		auditReqPlan = strings.Join(lines, "\n")
		return nil
	}); err != nil {
		t.Fatalf("explain generic request_id query: %v", err)
	}
	t.Logf("audit_logs request_id generic plan:\n%s", auditReqPlan)
	if !strings.Contains(auditReqPlan, "request_id_created_at_id_idx") || strings.Contains(auditReqPlan, "audit_logs_"+prev2Suffix) {
		t.Errorf("audit request_id generic query missed partial index or failed partition pruning:\n%s", auditReqPlan)
	}
}

func TestAuditLogsRLSExplainAndProbeIsolation(t *testing.T) {
	store, tenantA := newTestAuditStore(t)
	ctx := context.Background()
	tenantB := insertTestTenant(t, store.db, "audit-rls-b")

	// 1. 插入合成数据验证 RLS 下 audit_logs 列表查询仍命中分区索引，绝不退化为 Seq Scan。
	for tid := range int64(8) {
		tenant := tenantA + tid
		if tenant > tenantA && tenant != tenantB {
			tenant = insertTestTenant(t, store.db, "rls-noise-"+string(rune('0'+tid)))
		}
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO audit_logs (tenant_id, actor_kind, action, target_type, target_id, request_id, metadata)
             SELECT $1, 'system', 'link.create', 'link', 'rls-' || g, 'req-' || g, jsonb_build_object('url', 'https://noise.example/' || g)
             FROM generate_series(1, 200) AS g`,
			tenant); err != nil {
			t.Fatalf("seed audit_logs for tenant %d: %v", tenant, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `ANALYZE audit_logs`); err != nil {
		t.Fatalf("ANALYZE audit_logs: %v", err)
	}

	targetTenant := tenantB
	if err := pgtx.WithTenantReadTx(ctx, store.db, targetTenant, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		monthEnd := monthStart.AddDate(0, 1, 0).Add(-time.Microsecond)
		auditQuery, auditArgs := buildListAuditLogsQuery(audit.ListOptions{
			TenantID: targetTenant,
			From:     &monthStart,
			To:       &monthEnd,
			Limit:    20,
		}, &monthEnd, nil, nil, nil, false)
		auditPlan := explainTxQuery(t, ctx, tx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\n"+auditQuery, auditArgs...)
		if !strings.Contains(auditPlan, "_tenant_id_created_at_id_idx") || !strings.Contains(auditPlan, "Index Scan using audit_logs_") || strings.Contains(auditPlan, "Seq Scan on audit_logs") {
			t.Errorf("audit_logs list query missed partition tenant_id_created_at_id_idx under RLS:\n%s", auditPlan)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithTenantReadTx explain: %v", err)
	}

	// 2. 写入 tenantA 独有的 previous_url 记录，验证 ori_search_audit_log_ids 无上下文 fail-closed 与跨租户零泄漏。
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO audit_logs (tenant_id, actor_kind, action, target_type, target_id, request_id, metadata)
         VALUES ($1, 'system', 'link.update', 'link', 'SecretCode', 'req-sec', '{"previous_url":"https://tenant-a-only.example.com/secret-promo"}'::jsonb)`,
		tenantA); err != nil {
		t.Fatalf("seed tenantA audit secret row: %v", err)
	}

	txNoTenant, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin txNoTenant: %v", err)
	}
	defer func() { _ = txNoTenant.Rollback() }()
	if _, err := txNoTenant.ExecContext(ctx, `SET LOCAL ROLE ori_tenant`); err != nil {
		t.Fatalf("SET LOCAL ROLE ori_tenant: %v", err)
	}
	var auditCnt int
	if err := txNoTenant.QueryRowContext(ctx, `SELECT count(*) FROM ori_search_audit_log_ids(NULL, NULL, $1::jsonb, 1001)`, `{"previous_url":"https://tenant-a-only.example.com/secret-promo"}`).Scan(&auditCnt); err != nil {
		t.Fatalf("ori_search_audit_log_ids without tenant: %v", err)
	}
	if auditCnt != 0 {
		t.Fatalf("fail-closed violation without app.tenant_id: auditCnt=%d, want 0", auditCnt)
	}
	_ = txNoTenant.Rollback()

	if err := pgtx.WithTenantReadTx(ctx, store.db, tenantB, func(tx *sql.Tx) error {
		aIDs, aTimes, aUse, err := probeSearchAuditLogIDsTx(ctx, tx, nil, nil, []byte(`{"previous_url":"https://tenant-a-only.example.com/secret-promo"}`))
		if err != nil {
			return err
		}
		if !aUse || len(aIDs) != 0 || len(aTimes) != 0 {
			t.Fatalf("tenantB audit probe on tenantA metadata = (%v, %v), want empty", aIDs, aUse)
		}
		return nil
	}); err != nil {
		t.Fatalf("tenantB WithTenantReadTx: %v", err)
	}

	gotA, err := store.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantA,
		MetaKey:   audit.MetaKeyPreviousURL,
		MetaValue: "https://tenant-a-only.example.com/secret-promo",
		Limit:     10,
	})
	if err != nil || len(gotA) != 1 || gotA[0].TargetID != "SecretCode" {
		t.Fatalf("tenantA ListAuditLogs jsonb = %+v, err=%v", gotA, err)
	}
}

func TestListAuditLogsFilteringCursorValidationAndCanceled(t *testing.T) {
	store, tenantA := newTestAuditStore(t)
	ctx := context.Background()
	tenantB := insertTestTenant(t, store.db, "audit-filter-b")

	var userID, apiKeyID int64
	if err := store.db.QueryRowContext(ctx,
		`INSERT INTO users (email, name) VALUES ('audit-user@example.com', 'Audit User') RETURNING id`,
	).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := store.db.QueryRowContext(ctx,
		`INSERT INTO api_keys (tenant_id, key_hash, name, scopes) VALUES ($1, decode(repeat('aa', 32), 'hex'), 'CI Deploy', ARRAY['links:read']) RETURNING id`,
		tenantA,
	).Scan(&apiKeyID); err != nil {
		t.Fatalf("insert api key: %v", err)
	}

	sameTS := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Hour)
	oldTS := sameTS.Add(-40 * 24 * time.Hour)
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO audit_logs (tenant_id, actor_kind, actor_id, action, target_type, target_id, request_id, metadata, created_at)
VALUES
    ($1, 'user', $2, 'link.update', 'link', 'TieCode1', 'req-tie-1', '{"previous_url":"https://v1.example.com/landing","url":"https://v2.example.com/promo"}'::jsonb, $4),
    ($1, 'api_key', $3, 'link.create', 'link', 'ApiCode1', 'req-api-1', '{"url":"https://api.example.com"}'::jsonb, $4),
    ($1, 'system', NULL, 'link.ban', 'link', 'TieCode2', 'req-tie-2', '{"reason":"phishing"}'::jsonb, $4),
    ($1, 'system', NULL, 'link.ban', 'link', 'TieCode3', 'req-tie-3', '{"reason":"phishing"}'::jsonb, $4),
    ($1, 'system', NULL, 'link.ban', 'link', 'TieCode4', 'req-tie-4', '{"reason":"phishing"}'::jsonb, $4),
    ($1, 'system', NULL, 'link.ban', 'link', 'OldCode0', 'req-old-0', '{"reason":"phishing"}'::jsonb, $5),
    ($6, 'system', NULL, 'link.ban', 'link', 'OtherTenant', 'req-other', '{"reason":"phishing"}'::jsonb, $4)`,
		tenantA, userID, apiKeyID, sameTS, oldTS, tenantB); err != nil {
		t.Fatalf("seed audit rows: %v", err)
	}

	// 1. user & api_key 元数据联表回填 + actor_kind/actor_id 过滤 + 跨租户隔离。
	allA, err := store.ListAuditLogs(ctx, audit.ListOptions{TenantID: tenantA, Limit: 20})
	if err != nil || len(allA) != 6 {
		t.Fatalf("tenantA ListAuditLogs = (%d, %v), want 6", len(allA), err)
	}
	apiKeyEvents, err := store.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:        tenantA,
		ActorKind:       audit.ActorAPIKey,
		ActorID:         &apiKeyID,
		MetaKey:         audit.MetaKeyURL,
		MetaValue:       "https://api.example.com",
		SkipSearchProbe: true,
		Limit:           10,
	})
	if err != nil || len(apiKeyEvents) != 1 || apiKeyEvents[0].ActorName != "CI Deploy" || apiKeyEvents[0].TargetID != "ApiCode1" {
		t.Fatalf("apiKeyEvents = %+v, err=%v", apiKeyEvents, err)
	}
	for _, ev := range allA {
		if ev.TenantID != tenantA {
			t.Fatalf("cross-tenant event = %+v", ev)
		}
	}
	metaMatched, err := store.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantA,
		MetaKey:   audit.MetaKeyPreviousURL,
		MetaValue: "https://v1.example.com/landing",
		Limit:     10,
	})
	if err != nil || len(metaMatched) != 1 || metaMatched[0].ActorEmail != "audit-user@example.com" || metaMatched[0].ActorName != "Audit User" {
		t.Fatalf("metaMatched = %+v, err=%v", metaMatched, err)
	}
	var updMeta map[string]any
	if err := json.Unmarshal(metaMatched[0].Metadata, &updMeta); err != nil {
		t.Fatalf("unmarshal update metadata: %v", err)
	}
	if updMeta["previous_url"] != "https://v1.example.com/landing" || updMeta["url"] != "https://v2.example.com/promo" {
		t.Fatalf("update metadata = %+v", updMeta)
	}

	// 2. 不存在的元数据键快速短路返回非 nil 空切片。
	emptyMeta, err := store.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantA,
		MetaKey:   audit.MetaKeyReason,
		MetaValue: "non-existent-reason",
		Limit:     10,
	})
	if err != nil || emptyMeta == nil || len(emptyMeta) != 0 {
		t.Fatalf("emptyMeta = (%#v, %v), want non-nil empty slice", emptyMeta, err)
	}

	// 3. action / target / request_id 与同时间戳 (created_at, id) 复合游标翻页。
	reqFiltered, err := store.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantA,
		RequestID: "req-tie-2",
		Limit:     10,
	})
	if err != nil || len(reqFiltered) != 1 || reqFiltered[0].TargetID != "TieCode2" {
		t.Fatalf("reqFiltered = %+v, err=%v", reqFiltered, err)
	}

	winFrom := sameTS.Add(-time.Minute)
	winTo := sameTS.Add(time.Minute)
	p1, err := store.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantA,
		Action:    audit.ActionLinkBan,
		From:      &winFrom,
		To:        &winTo,
		MetaKey:   audit.MetaKeyReason,
		MetaValue: "phishing",
		Limit:     2,
	})
	if err != nil || len(p1) != 2 || p1[0].TargetID != "TieCode4" || p1[1].TargetID != "TieCode3" {
		t.Fatalf("composite page 1 = %+v, err=%v", p1, err)
	}
	p2, err := store.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantA,
		Action:    audit.ActionLinkBan,
		From:      &winFrom,
		To:        &winTo,
		MetaKey:   audit.MetaKeyReason,
		MetaValue: "phishing",
		Limit:     2,
		Cursor:    &audit.ListCursor{CreatedAt: p1[1].CreatedAt, ID: p1[1].ID},
	})
	if err != nil || len(p2) != 1 || p2[0].TargetID != "TieCode2" {
		t.Fatalf("composite page 2 = %+v, err=%v (must exclude OldCode0)", p2, err)
	}

	// 4. 参数护栏与已取消 ctx 短路。
	badFrom := winTo.Add(time.Second)
	for _, tc := range []struct {
		name string
		opts audit.ListOptions
	}{
		{"non-positive tenant", audit.ListOptions{TenantID: 0, Limit: 10}},
		{"non-positive limit", audit.ListOptions{TenantID: tenantA, Limit: 0}},
		{"invalid action", audit.ListOptions{TenantID: tenantA, Action: audit.Action("bad.op"), Limit: 10}},
		{"target_id without target_type", audit.ListOptions{TenantID: tenantA, TargetID: "TieCode1", Limit: 10}},
		{"invalid target_type", audit.ListOptions{TenantID: tenantA, TargetType: audit.TargetType("bad"), Limit: 10}},
		{"meta_key without value", audit.ListOptions{TenantID: tenantA, MetaKey: audit.MetaKeyURL, Limit: 10}},
		{"meta_value without key", audit.ListOptions{TenantID: tenantA, MetaValue: "x", Limit: 10}},
		{"invalid meta_key", audit.ListOptions{TenantID: tenantA, MetaKey: audit.MetaFilterKey("ip"), MetaValue: "1.1.1.1", Limit: 10}},
		{"from after to", audit.ListOptions{TenantID: tenantA, From: &badFrom, To: &winTo, Limit: 10}},
		{"cursor id zero", audit.ListOptions{TenantID: tenantA, Limit: 10, Cursor: &audit.ListCursor{CreatedAt: sameTS, ID: 0}}},
		{"cursor zero created_at", audit.ListOptions{TenantID: tenantA, Limit: 10, Cursor: &audit.ListCursor{ID: 1}}},
	} {
		if _, err := store.ListAuditLogs(ctx, tc.opts); err == nil {
			t.Errorf("%s: got nil error, want validation error", tc.name)
		}
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	// nil db 若未在入口检查 ctx.Err()，WithTenantReadTx 会触发 nil 解引用；这里同时验证纯单测即可跑通短路保护。
	if _, err := NewStore(nil).ListAuditLogs(canceledCtx, audit.ListOptions{TenantID: tenantA, Limit: 10}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListAuditLogs(canceled) = %v, want context.Canceled", err)
	}
}

func TestPrepareAndBuildListAuditLogsQueryUnit(t *testing.T) {
	posID := int64(42)
	zeroID := int64(0)
	negID := int64(-1)

	for _, tc := range []struct {
		name    string
		opts    audit.ListOptions
		wantErr bool
	}{
		{name: "valid user with actor_id", opts: audit.ListOptions{TenantID: 1, Limit: 10, ActorKind: audit.ActorUser, ActorID: &posID}},
		{name: "valid api_key with actor_id", opts: audit.ListOptions{TenantID: 1, Limit: 10, ActorKind: audit.ActorAPIKey, ActorID: &posID}},
		{name: "valid system without actor_id", opts: audit.ListOptions{TenantID: 1, Limit: 10, ActorKind: audit.ActorSystem}},
		{name: "invalid actor_kind", opts: audit.ListOptions{TenantID: 1, Limit: 10, ActorKind: audit.ActorKind("bot")}, wantErr: true},
		{name: "actor_id without actor_kind", opts: audit.ListOptions{TenantID: 1, Limit: 10, ActorID: &posID}, wantErr: true},
		{name: "actor_id with system", opts: audit.ListOptions{TenantID: 1, Limit: 10, ActorKind: audit.ActorSystem, ActorID: &posID}, wantErr: true},
		{name: "actor_id with operator", opts: audit.ListOptions{TenantID: 1, Limit: 10, ActorKind: audit.ActorOperator, ActorID: &posID}, wantErr: true},
		{name: "non-positive actor_id zero", opts: audit.ListOptions{TenantID: 1, Limit: 10, ActorKind: audit.ActorAPIKey, ActorID: &zeroID}, wantErr: true},
		{name: "non-positive actor_id negative", opts: audit.ListOptions{TenantID: 1, Limit: 10, ActorKind: audit.ActorUser, ActorID: &negID}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := prepareAuditListQuery(tc.opts)
			if (err != nil) != tc.wantErr {
				t.Fatalf("prepareAuditListQuery(%+v) err = %v, wantErr=%v", tc.opts, err, tc.wantErr)
			}
		})
	}

	opts := audit.ListOptions{
		TenantID:        5,
		Limit:           20,
		ActorKind:       audit.ActorAPIKey,
		ActorID:         &posID,
		MetaKey:         audit.MetaKeyReason,
		MetaValue:       "phishing",
		SkipSearchProbe: true,
	}
	metaJSON, upperBound, err := prepareAuditListQuery(opts)
	if err != nil {
		t.Fatalf("prepareAuditListQuery: %v", err)
	}
	query, args := buildListAuditLogsQuery(opts, upperBound, metaJSON, nil, nil, false)
	for _, substr := range []string{
		"LEFT JOIN api_keys ak ON a.actor_kind = 'api_key' AND ak.id = a.actor_id",
		"COALESCE(NULLIF(u.name, ''), NULLIF(ak.name, ''), '')",
		"AND a.actor_kind = $2",
		"AND a.actor_id = $3",
		"AND a.metadata @> $4::jsonb",
	} {
		if !strings.Contains(query, substr) {
			t.Errorf("query missing %q:\n%s", substr, query)
		}
	}
	if len(args) != 5 || args[0] != int64(5) || args[1] != "api_key" || args[2] != int64(42) || args[4] != 20 {
		t.Fatalf("args = %#v, want [5 api_key 42 metaJSON 20]", args)
	}
}
