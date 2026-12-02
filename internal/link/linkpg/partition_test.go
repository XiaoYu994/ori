package linkpg

import (
	"context"
	"testing"
)

func TestMigration013PartitionedTablesAndDefault(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	for _, table := range []string{
		"link_clicks_daily",
		"link_clicks_hourly",
		"link_dimension_daily",
		"link_visitors_daily",
		"tenant_dimension_daily",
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
