package redirect

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/platform/pgdb"
)

func openTestRedirectStore(t *testing.T) (*Store, *sql.DB, int64) {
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

	if _, err := db.ExecContext(ctx, `TRUNCATE links, domains, api_keys, tenants,
    link_clicks_daily, link_clicks_hourly, link_dimension_daily, link_visitors_daily, tenant_dimension_daily,
    users, user_identities, memberships, sessions, invitations, jobs, audit_logs,
    webhooks, webhook_deliveries RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	var tenantID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('test') RETURNING id`).Scan(&tenantID); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	return NewStore(db), db, tenantID
}

func TestGetByCodeAndStates(t *testing.T) {
	store, db, tenantID := openTestRedirectStore(t)
	ctx := context.Background()

	var activeID int64
	if err := db.QueryRowContext(ctx,
		`INSERT INTO links (code, url, tenant_id) VALUES ('active01', 'https://example.com/active', $1) RETURNING id`,
		tenantID,
	).Scan(&activeID); err != nil {
		t.Fatalf("insert active link: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO links (code, url, tenant_id, expires_at) VALUES ('expir001', 'https://example.com/exp', $1, now() - interval '1 minute')`,
		tenantID,
	); err != nil {
		t.Fatalf("insert expired link: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO links (code, url, tenant_id, disabled_at) VALUES ('disab001', 'https://example.com/dis', $1, now())`,
		tenantID,
	); err != nil {
		t.Fatalf("insert disabled link: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO links (code, url, tenant_id, banned_at, ban_reason, ban_source) VALUES ('bannd001', 'https://example.com/ban', $1, now(), 'phishing', 'operator')`,
		tenantID,
	); err != nil {
		t.Fatalf("insert banned link: %v", err)
	}

	got, err := store.GetByHostCode(ctx, "", "active01")
	if err != nil {
		t.Fatalf("GetByHostCode active: %v", err)
	}
	if got.ID != activeID || got.Code != "active01" || got.URL != "https://example.com/active" || got.TenantID != tenantID || got.DomainID != nil || got.DomainHost != "" {
		t.Fatalf("got = %+v", got)
	}
	for _, hidden := range []string{"missing1", "expir001", "disab001", "bannd001"} {
		if _, err := store.GetByHostCode(ctx, "", hidden); !errors.Is(err, link.ErrNotFound) {
			t.Errorf("GetByHostCode(%q) err = %v, want ErrNotFound", hidden, err)
		}
	}

	// 自定义域名：仅 verified 且未删除域名可跳转，跨域名同短码隔离。
	var verifiedDomainID, pendingDomainID int64
	if err := db.QueryRowContext(ctx,
		`INSERT INTO domains (tenant_id, host, status, verification_token, verified_at) VALUES ($1, 'go.acme.com', 'verified', 'ori-verify=1111111111111111', now()) RETURNING id`,
		tenantID,
	).Scan(&verifiedDomainID); err != nil {
		t.Fatalf("insert verified domain: %v", err)
	}
	if err := db.QueryRowContext(ctx,
		`INSERT INTO domains (tenant_id, host, status, verification_token) VALUES ($1, 'pending.acme.com', 'pending', 'ori-verify=2222222222222222') RETURNING id`,
		tenantID,
	).Scan(&pendingDomainID); err != nil {
		t.Fatalf("insert pending domain: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO links (code, domain_id, url, tenant_id) VALUES ('launch', $1, 'https://acme.example/launch', $2), ('active01', $1, 'https://acme.example/custom-active', $2), ('pend01', $3, 'https://acme.example/pending', $2)`,
		verifiedDomainID, tenantID, pendingDomainID,
	); err != nil {
		t.Fatalf("insert domain links: %v", err)
	}
	if ok, err := store.IsVerifiedDomain(ctx, "go.acme.com"); err != nil || !ok {
		t.Fatalf("IsVerifiedDomain(go.acme.com) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.IsVerifiedDomain(ctx, "pending.acme.com"); err != nil || ok {
		t.Fatalf("IsVerifiedDomain(pending.acme.com) = (%v, %v), want (false, nil)", ok, err)
	}
	domLink, err := store.GetByHostCode(ctx, "go.acme.com", "active01")
	if err != nil {
		t.Fatalf("GetByHostCode(go.acme.com, active01): %v", err)
	}
	if domLink.URL != "https://acme.example/custom-active" || domLink.DomainHost != "go.acme.com" || domLink.DomainID == nil || *domLink.DomainID != verifiedDomainID {
		t.Fatalf("domain link = %+v", domLink)
	}
	if _, err := store.GetByHostCode(ctx, "", "launch"); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("default host should not resolve custom-domain slug, got %v", err)
	}
	if _, err := store.GetByHostCode(ctx, "pending.acme.com", "pend01"); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("pending domain should not redirect, got %v", err)
	}

	// 软删除所属租户后，即使链接行本身尚未标记 deleted_at 也必须立即停止跳转。
	if _, err := db.ExecContext(ctx, `UPDATE tenants SET deleted_at = now() WHERE id = $1`, tenantID); err != nil {
		t.Fatalf("soft delete tenant: %v", err)
	}
	if _, err := store.GetByHostCode(ctx, "", "active01"); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("GetByHostCode(active01) after tenant soft delete = %v, want ErrNotFound", err)
	}
	if ok, err := store.IsVerifiedDomain(ctx, "go.acme.com"); err != nil || ok {
		t.Errorf("IsVerifiedDomain after tenant soft delete = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestRecordClicksAggregates(t *testing.T) {
	store, db, tenantID := openTestRedirectStore(t)
	ctx := context.Background()

	var linkID int64
	if err := db.QueryRowContext(ctx,
		`INSERT INTO links (code, url, tenant_id) VALUES ('click001', 'https://example.com/click', $1) RETURNING id`,
		tenantID,
	).Scan(&linkID); err != nil {
		t.Fatalf("insert link: %v", err)
	}

	day := time.Date(2026, 11, 10, 12, 15, 0, 0, time.UTC)
	hash := []byte("0123456789abcdef")
	if err := store.RecordClicks(ctx, []click.Click{
		{
			LinkID: linkID, At: day, Referrer: "example.com", Device: click.DeviceDesktop,
			OS: click.OSMacOS, Browser: click.BrowserChrome, Country: "US", Trigger: click.TriggerClick,
			VisitorHash: hash,
		},
		{
			LinkID: linkID, At: day.Add(time.Minute), Referrer: "example.com", Device: click.DeviceDesktop,
			OS: click.OSMacOS, Browser: click.BrowserChrome, Country: "US", Trigger: click.TriggerQR,
			VisitorHash: hash,
		},
		{
			LinkID: linkID, At: day.Add(2 * time.Minute), IsBot: true, Device: click.DeviceBot,
			Referrer: "evil.example", Country: "US", VisitorHash: hash,
		},
	}); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	var (
		total, totalUV, daily, dailyBot, dailyUV, hourly, hourlyBot, visitors int64
		lastClickedAt                                                         sql.NullTime
	)
	if err := db.QueryRowContext(ctx, `SELECT clicks, unique_visitors, last_clicked_at FROM links WHERE id = $1`, linkID).Scan(&total, &totalUV, &lastClickedAt); err != nil {
		t.Fatalf("select total clicks: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT clicks, bot_clicks, unique_visitors FROM link_clicks_daily WHERE link_id = $1 AND day = '2026-11-10'`, linkID).Scan(&daily, &dailyBot, &dailyUV); err != nil {
		t.Fatalf("select daily clicks: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT clicks, bot_clicks FROM link_clicks_hourly WHERE link_id = $1 AND hour = '2026-11-10T12:00:00Z'`, linkID).Scan(&hourly, &hourlyBot); err != nil {
		t.Fatalf("select hourly clicks: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM link_visitors_daily WHERE link_id = $1 AND day = '2026-11-10'`, linkID).Scan(&visitors); err != nil {
		t.Fatalf("count visitors: %v", err)
	}
	if total != 3 || totalUV != 1 || daily != 3 || dailyBot != 1 || dailyUV != 1 || hourly != 3 || hourlyBot != 1 || visitors != 1 {
		t.Fatalf("counts = (total=%d uv=%d daily=%d/%d/uv=%d hourly=%d/%d visitors=%d), want (3, 1, 3/1/1, 3/1, 1)",
			total, totalUV, daily, dailyBot, dailyUV, hourly, hourlyBot, visitors)
	}
	wantLast := day.Add(2 * time.Minute)
	if !lastClickedAt.Valid || !lastClickedAt.Time.UTC().Equal(wantLast) {
		t.Fatalf("last_clicked_at = %v, want %v", lastClickedAt, wantLast)
	}
}

// BenchmarkAggregateClicks 只量 Go 里的去重聚合，不连数据库。
func BenchmarkAggregateClicks(b *testing.B) {
	at := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	clicks := make([]click.Click, 0, 100)
	for i := range 100 {
		clicks = append(clicks, click.Click{
			LinkID:      int64(i%50 + 1),
			At:          at,
			Referrer:    "news.ycombinator.com",
			Device:      click.DeviceDesktop,
			OS:          click.OSWindows,
			Browser:     click.BrowserChrome,
			Country:     "US",
			Trigger:     click.TriggerClick,
			VisitorHash: fmt.Appendf(nil, "visitor-%08d", i),
		})
	}
	b.ReportAllocs()
	for b.Loop() {
		aggregateClicks(clicks, time.Now().UTC())
	}
}

func TestRedirectSQLIndexAndLockOrderInvariants(t *testing.T) {
	if !strings.Contains(getDefaultLinkSQL, "COALESCE(l.domain_id, 0) = 0") || !strings.Contains(getDefaultLinkSQL, "l.code = $1") {
		t.Fatalf("getDefaultLinkSQL must match uq_links_domain_code expression index:\n%s", getDefaultLinkSQL)
	}
	if !strings.Contains(getDomainLinkSQL, "COALESCE(l.domain_id, 0) = d.id") || !strings.Contains(getDomainLinkSQL, "l.code = $2") {
		t.Fatalf("getDomainLinkSQL must match uq_links_domain_code expression index:\n%s", getDomainLinkSQL)
	}
	if !strings.Contains(recordTenantDimensionSQL, "ORDER BY 1 ASC, 2 ASC, 3 ASC, 4 ASC") {
		t.Fatalf("recordTenantDimensionSQL missing collation-consistent SQL ORDER BY:\n%s", recordTenantDimensionSQL)
	}
}

func TestRedirectQueriesHitDomainCodeIndex(t *testing.T) {
	_, db, tenantID := openTestRedirectStore(t)
	ctx := context.Background()

	seedStmts := []struct {
		query string
		args  []any
	}{
		{
			query: `INSERT INTO tenants (name) SELECT 'redir-tenant-' || g FROM generate_series(1, 50) AS g`,
		},
		{
			query: `INSERT INTO domains (tenant_id, host, status, verification_token, verified_at)
SELECT ((g - 1) % 50) + $1, 'go-' || g || '.redir.example.com', 'verified', 'ori-verify=' || lpad(g::text, 32, '0'), now()
FROM generate_series(1, 2000) AS g`,
			args: []any{tenantID},
		},
		{
			query: `INSERT INTO links (domain_id, code, url, tenant_id)
SELECT CASE WHEN g % 2 = 0 THEN ((g - 1) % 2000) + 1 ELSE NULL END,
       'rd' || lpad(g::text, 6, '0'),
       'https://example.com/' || g,
       ((g - 1) % 50) + $1
FROM generate_series(1, 6000) AS g`,
			args: []any{tenantID},
		},
		{query: `ANALYZE domains`},
		{query: `ANALYZE links`},
	}
	for _, stmt := range seedStmts {
		if _, err := db.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			t.Fatalf("seed redirect synthetic data (%s): %v", stmt.query, err)
		}
	}

	explain := func(query string, args ...any) string {
		t.Helper()
		rows, err := db.QueryContext(ctx, "EXPLAIN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN %s: %v", query, err)
		}
		defer func() { _ = rows.Close() }()
		var lines []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("scan explain: %v", err)
			}
			lines = append(lines, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows explain: %v", err)
		}
		return strings.Join(lines, "\n")
	}

	defPlan := explain(getDefaultLinkSQL, "rd000001")
	if !strings.Contains(defPlan, "uq_links_domain_code") || strings.Contains(defPlan, "Seq Scan on links") {
		t.Errorf("getDefaultLinkSQL missed uq_links_domain_code:\n%s", defPlan)
	}
	domPlan := explain(getDomainLinkSQL, "go-2.redir.example.com", "rd000002")
	if !strings.Contains(domPlan, "uq_links_domain_code") || strings.Contains(domPlan, "Seq Scan on links") || !strings.Contains(domPlan, "uq_domains_verified_host") {
		t.Errorf("getDomainLinkSQL missed uq_links_domain_code or uq_domains_verified_host:\n%s", domPlan)
	}
	verPlan := explain(isVerifiedDomainSQL, "go-2.redir.example.com")
	if !strings.Contains(verPlan, "uq_domains_verified_host") || strings.Contains(verPlan, "Seq Scan on domains") {
		t.Errorf("isVerifiedDomainSQL missed uq_domains_verified_host:\n%s", verPlan)
	}
}
