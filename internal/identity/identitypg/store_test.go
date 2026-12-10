package identitypg

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	"ori/internal/audit"
	"ori/internal/identity/invitejob"
	"ori/internal/link"
	"ori/internal/link/linkmem"
	"ori/internal/platform/pgdb"
)

var isUniqueViolation = pgdb.IsUniqueViolation

func testAuditCtx(ctx context.Context) context.Context {
	return audit.WithMeta(ctx, audit.SystemMeta("test"))
}

func newTestStore(t testing.TB) (*Store, int64) {
	t.Helper()
	return newTestStoreWithOptions(t, WithTxHooks(invitejob.InvitationEmailHook()))
}

func newTestStoreWithOptions(t testing.TB, opts ...Option) (*Store, int64) {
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

	ctx := testAuditCtx(context.Background())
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
	var tenantID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('test') RETURNING id`).Scan(&tenantID); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	return NewStore(db, opts...), tenantID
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

func countJobsByKind(t *testing.T, store *Store, kind string) int {
	t.Helper()
	var n int
	if err := store.db.QueryRow(`SELECT count(*) FROM jobs WHERE kind = $1`, kind).Scan(&n); err != nil {
		t.Fatalf("count jobs(%s): %v", kind, err)
	}
	return n
}

type seamLinkStore struct {
	*linkmem.Store
}

func newSeamLinkStore() seamLinkStore {
	return seamLinkStore{Store: linkmem.New()}
}

func (seamLinkStore) List(context.Context, link.ListOptions) ([]link.AdminLink, error) {
	return []link.AdminLink{}, nil
}
func (seamLinkStore) GetForTenant(context.Context, int64, string, *int64) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (seamLinkStore) Update(context.Context, int64, string, *int64, link.Update) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (seamLinkStore) Delete(context.Context, int64, string, *int64) (link.DeleteResult, error) {
	return link.DeleteResult{}, link.ErrNotFound
}
func (seamLinkStore) Restore(context.Context, int64, string, *int64) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (seamLinkStore) PermanentDelete(context.Context, int64, string, *int64) (link.DeleteResult, error) {
	return link.DeleteResult{}, link.ErrNotFound
}
func (seamLinkStore) BulkAction(context.Context, int64, link.BulkActionRequest) (*link.BulkActionResult, error) {
	return &link.BulkActionResult{}, nil
}
