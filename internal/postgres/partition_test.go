package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"ori/internal/audit"
	"ori/internal/pgtx"
)

func TestMigration013PartitionedTablesAndDefault(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	for _, table := range []string{
		"link_clicks_daily",
		"link_clicks_hourly",
		"link_dimension_daily",
		"link_visitors_daily",
		"audit_logs",
	} {
		var relKind string
		if err := store.db.QueryRowContext(ctx,
			`SELECT relkind::text FROM pg_class WHERE oid = $1::regclass`, table,
		).Scan(&relKind); err != nil {
			t.Fatalf("query relkind(%s): %v", table, err)
		}
		if relKind != "p" {
			t.Errorf("%s relkind = %q, want 'p' (partitioned table)", table, relKind)
		}

		var hasDefault bool
		if err := store.db.QueryRowContext(ctx,
			`SELECT EXISTS (
                SELECT 1
                FROM pg_inherits i
                JOIN pg_class p ON p.oid = i.inhparent
                JOIN pg_class c ON c.oid = i.inhrelid
                WHERE p.relname = $1 AND c.relname = $2
            )`, table, table+"_default",
		).Scan(&hasDefault); err != nil {
			t.Fatalf("check default partition(%s): %v", table, err)
		}
		if !hasDefault {
			t.Errorf("missing default partition %s_default", table)
		}
	}
}

func TestEnsureAndDropMonthlyAuditPartitions(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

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
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	now := time.Now().UTC()
	curMonth := pgtx.UTCMonthStart(now)
	prevMonth := curMonth.AddDate(0, -1, 0)
	prev2Month := curMonth.AddDate(0, -2, 0)

	l := createLink(t, store, tenantID, "https://example.com/explain-part")
	noiseTenant := insertTenant(t, store, "explain-noise")

	for _, m := range []time.Time{prev2Month, prevMonth, curMonth} {
		// 为 tenantID 写 100 条（> LIMIT 20，确保走有序 Index Scan 而非 Bitmap Sort）、为 noiseTenant 写 1,000 条 audit_logs。
		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO audit_logs (tenant_id, actor_kind, actor_id, action, target_type, target_id, request_id, metadata, created_at)
             SELECT $1, 'system', NULL, $2, 'link', CASE WHEN g <= 5 THEN $3 ELSE 'other-' || g END, CASE WHEN g <= 5 THEN 'req-explain' ELSE '' END, '{}'::jsonb, $4::timestamptz + (g * interval '1 second')
             FROM generate_series(1, 100) AS g`,
			tenantID, string(audit.ActionLinkCreate), l.Code, m.AddDate(0, 0, 1)); err != nil {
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
	auditPlan := explainQuery(t, ctx, store,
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
	auditCursorPlan := explainQuery(t, ctx, store,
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

	auditTargetPlan := explainQuery(t, ctx, store,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT id, action FROM audit_logs
         WHERE tenant_id = $1
           AND created_at >= $2
           AND created_at < $3
           AND target_type = 'link'
           AND target_id = $4
         ORDER BY created_at DESC, id DESC
         LIMIT 20`,
		tenantID, curMonth, curEnd, l.Code)
	t.Logf("audit_logs target lookup plan:\n%s", auditTargetPlan)
	if !strings.Contains(auditTargetPlan, "target_type_target_id_created_") || strings.Contains(auditTargetPlan, "audit_logs_"+prev2Suffix) {
		t.Errorf("audit target query missed index or failed partition pruning:\n%s", auditTargetPlan)
	}

	auditReqPlan := explainQuery(t, ctx, store,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT id, action FROM audit_logs
         WHERE tenant_id = $1
           AND created_at >= $2
           AND created_at < $3
           AND request_id = 'req-explain'
         ORDER BY created_at DESC, id DESC
         LIMIT 20`,
		tenantID, curMonth, curEnd)
	t.Logf("audit_logs request_id lookup plan:\n%s", auditReqPlan)
	if !strings.Contains(auditReqPlan, "request_id_created_at_id_idx") || strings.Contains(auditReqPlan, "audit_logs_"+prev2Suffix) {
		t.Errorf("audit request_id query missed partial index or failed partition pruning:\n%s", auditReqPlan)
	}
}

func explainQuery(t *testing.T, ctx context.Context, store *Store, query string, args ...any) string {
	t.Helper()
	rows, err := store.db.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatalf("explain query: %v", err)
	}
	defer func() { _ = rows.Close() }()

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
