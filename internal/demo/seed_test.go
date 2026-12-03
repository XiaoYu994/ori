package demo

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"ori/internal/analytics"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/platform/pgdb"
)

func TestDemoSpecsValidity(t *testing.T) {
	seenCodes := make(map[string]struct{}, len(demoLinkSpecs))
	for _, sp := range demoLinkSpecs {
		if !link.ValidCode(sp.Code) {
			t.Errorf("invalid demo code %q", sp.Code)
		}
		if _, dup := seenCodes[sp.Code]; dup {
			t.Errorf("duplicate demo code %q", sp.Code)
		}
		seenCodes[sp.Code] = struct{}{}

		if _, err := link.ValidateURL(sp.URL); err != nil {
			t.Errorf("invalid demo URL %q (%s): %v", sp.URL, sp.Code, err)
		}
		if _, err := link.ValidateTitle(sp.Title); err != nil {
			t.Errorf("invalid demo title %q (%s): %v", sp.Title, sp.Code, err)
		}
		if sp.BannedOff != nil && sp.DeletedOff != nil {
			t.Errorf("demo link %q must not be both banned and deleted", sp.Code)
		}
	}

	personas := LoginPersonas()
	if len(personas) != 3 {
		t.Fatalf("LoginPersonas() len = %d, want 3", len(personas))
	}
	wantRoles := []string{"owner", "admin", "member"}
	for i, want := range wantRoles {
		if string(personas[i].Role) != want {
			t.Errorf("LoginPersonas()[%d].Role = %q, want %q", i, personas[i].Role, want)
		}
	}
}

func TestDistributeInvariants(t *testing.T) {
	parts := distribute(101, []int{32, 22, 18, 12, 10, 6})
	var sum int64
	for _, p := range parts {
		if p < 0 {
			t.Fatalf("negative part %d", p)
		}
		sum += p
	}
	if sum != 101 {
		t.Fatalf("distribute sum = %d, want 101", sum)
	}

	caps := []int64{10, 20, 5, 15}
	botParts := distributeCapped(8, caps)
	var botSum int64
	for i, bp := range botParts {
		if bp < 0 || bp > caps[i] {
			t.Fatalf("botParts[%d] = %d out of [0, %d]", i, bp, caps[i])
		}
		botSum += bp
	}
	if botSum != 8 {
		t.Fatalf("distributeCapped sum = %d, want 8", botSum)
	}
}

func openTestDB(t *testing.T) *sql.DB {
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
		t.Fatalf("refusing to touch non-test database %q: name must end with _test", dbName)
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
    webhooks, webhook_deliveries, otp_challenges, idempotency_keys, import_jobs, import_job_errors
    RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate test tables: %v", err)
	}
	return db
}

func TestSeedIdempotencyResetIsolationAndMathConsistency(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// 种入一条非演示组织、用户与短链，验证 --reset 绝不误删。
	var nonDemoTenantID, nonDemoUserID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('keep-non-demo') RETURNING id`).Scan(&nonDemoTenantID); err != nil {
		t.Fatalf("insert non-demo tenant: %v", err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO users (email, name) VALUES ('keep@example.com', 'Keep User') RETURNING id`).Scan(&nonDemoUserID); err != nil {
		t.Fatalf("insert non-demo user: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO links (tenant_id, code, url) VALUES ($1, 'Keep1234', 'https://example.com/keep')`, nonDemoTenantID); err != nil {
		t.Fatalf("insert non-demo link: %v", err)
	}

	fixedNow := func() time.Time {
		return time.Date(2026, 12, 2, 10, 30, 0, 0, time.UTC)
	}

	// 1. 首次 Seed。
	res1, err := Seed(ctx, db, SeedOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("Seed(1): %v", err)
	}
	if res1.AlreadySeeded || res1.ResetPerformed {
		t.Fatalf("unexpected flags on first seed: %+v", res1)
	}
	if len(res1.Orgs) != 2 || res1.LinksSeeded != len(demoLinkSpecs) || res1.TotalClicks <= 0 || res1.TotalUV <= 0 {
		t.Fatalf("unexpected Seed(1) result: %+v", res1)
	}

	// 2. 数学一致性校验：links.clicks/unique_visitors、link_clicks_daily、link_visitors_daily 与维度表严格一致。
	var mismatchCount int
	if err := db.QueryRowContext(ctx, `
SELECT count(*)
FROM links l
JOIN tenants t ON t.id = l.tenant_id
LEFT JOIN (
    SELECT link_id,
           COALESCE(sum(clicks), 0)::bigint AS sum_clicks,
           COALESCE(sum(unique_visitors), 0)::bigint AS sum_uv
    FROM link_clicks_daily
    GROUP BY link_id
) d ON d.link_id = l.id
WHERE t.external_id = ANY($1)
  AND (l.clicks <> COALESCE(d.sum_clicks, 0) OR l.unique_visitors <> COALESCE(d.sum_uv, 0))`,
		[]string{TeamOrgExternalID, PersonalOrgExternalID},
	).Scan(&mismatchCount); err != nil {
		t.Fatalf("check links vs daily consistency: %v", err)
	}
	if mismatchCount != 0 {
		t.Fatalf("found %d demo links whose clicks/uv do not match link_clicks_daily", mismatchCount)
	}

	var uvMismatch int
	if err := db.QueryRowContext(ctx, `
SELECT count(*)
FROM link_clicks_daily d
JOIN links l ON l.id = d.link_id
JOIN tenants t ON t.id = l.tenant_id
LEFT JOIN (
    SELECT link_id, day, count(*)::bigint AS cnt
    FROM link_visitors_daily
    GROUP BY link_id, day
) v ON v.link_id = d.link_id AND v.day = d.day
WHERE t.external_id = ANY($1)
  AND d.unique_visitors <> COALESCE(v.cnt, 0)`,
		[]string{TeamOrgExternalID, PersonalOrgExternalID},
	).Scan(&uvMismatch); err != nil {
		t.Fatalf("check daily uv vs visitors table: %v", err)
	}
	if uvMismatch != 0 {
		t.Fatalf("found %d daily rows where unique_visitors != count(link_visitors_daily)", uvMismatch)
	}

	// 校验单链统计与组织概览可正常聚合。
	anStore := analytics.NewStore(db)
	teamOrgID := res1.Orgs[0].ID
	ov, err := anStore.OrgOverview(ctx, teamOrgID, analytics.OrgOverviewOptions{Days: 30, Now: fixedNow()})
	if err != nil {
		t.Fatalf("OrgOverview: %v", err)
	}
	if ov.Summary.Clicks <= 0 || ov.Summary.UniqueVisitors <= 0 || len(ov.TopLinks) == 0 || len(ov.Tags) == 0 {
		t.Fatalf("OrgOverview returned empty metrics: %+v", ov.Summary)
	}
	st, err := anStore.Stats(ctx, teamOrgID, "OriDocs1", analytics.StatsOptions{
		Granularity: analytics.StatsGranularityHour,
		From:        fixedNow().Add(-23 * time.Hour),
		To:          fixedNow(),
	})
	if err != nil {
		t.Fatalf("Stats(hour): %v", err)
	}
	if len(st.HourlyClicks) == 0 {
		t.Fatal("expected hourly clicks for OriDocs1")
	}

	// 3. 再次 Seed（不带 --reset）应幂等退出而不重复建行。
	res2, err := Seed(ctx, db, SeedOptions{Now: fixedNow})
	if err != nil {
		t.Fatalf("Seed(2): %v", err)
	}
	if !res2.AlreadySeeded {
		t.Fatalf("expected AlreadySeeded=true on second seed, got %+v", res2)
	}

	// 4. 构造访客演示期间新建的纯演示临时组织，以及含非演示成员的共享组织，验证 --reset 仅清理前者。
	var demoOwnerID, scratchOrgID, sharedOrgID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM users WHERE email = 'demo-owner@ori.local'`).Scan(&demoOwnerID); err != nil {
		t.Fatalf("find demo owner: %v", err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('visitor-scratch-org') RETURNING id`).Scan(&scratchOrgID); err != nil {
		t.Fatalf("insert scratch org: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'owner')`, demoOwnerID, scratchOrgID); err != nil {
		t.Fatalf("insert scratch membership: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO links (tenant_id, code, url) VALUES ($1, 'Scrt1234', 'https://example.com/scratch')`, scratchOrgID); err != nil {
		t.Fatalf("insert scratch link: %v", err)
	}

	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('shared-with-real-user') RETURNING id`).Scan(&sharedOrgID); err != nil {
		t.Fatalf("insert shared org: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'member'), ($3, $2, 'owner')`, demoOwnerID, sharedOrgID, nonDemoUserID); err != nil {
		t.Fatalf("insert shared memberships: %v", err)
	}

	// 5. --reset 只清理并重建演示数据（含纯演示临时组织），绝不影响非演示行或共享组织。
	res3, err := Seed(ctx, db, SeedOptions{
		Reset:            true,
		WebhookSecretKey: strings.Repeat("ab", 32),
		Now:              fixedNow,
	})
	if err != nil {
		t.Fatalf("Seed(--reset): %v", err)
	}
	if !res3.ResetPerformed || res3.AlreadySeeded || res3.LinksSeeded != len(demoLinkSpecs) {
		t.Fatalf("unexpected Seed(--reset) result: %+v", res3)
	}
	if len(res3.Orgs) != 2 || res3.Orgs[0].LinkQuota != 200 || res3.Orgs[1].LinkQuota != 100 {
		t.Fatalf("unexpected demo quotas after reset: %+v", res3.Orgs)
	}

	var scratchRemaining int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM tenants WHERE id = $1`, scratchOrgID).Scan(&scratchRemaining); err != nil || scratchRemaining != 0 {
		t.Fatalf("scratch org still exists: count=%d, err=%v", scratchRemaining, err)
	}
	var sharedRemaining int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM tenants WHERE id = $1`, sharedOrgID).Scan(&sharedRemaining); err != nil || sharedRemaining != 1 {
		t.Fatalf("shared org unexpectedly removed: count=%d, err=%v", sharedRemaining, err)
	}

	var keptCode string
	if err := db.QueryRowContext(ctx, `SELECT code FROM links WHERE tenant_id = $1`, nonDemoTenantID).Scan(&keptCode); err != nil || keptCode != "Keep1234" {
		t.Fatalf("non-demo link affected after reset: code=%q, err=%v", keptCode, err)
	}
	var keptEmail string
	if err := db.QueryRowContext(ctx, `SELECT email FROM users WHERE id = $1`, nonDemoUserID).Scan(&keptEmail); err != nil || keptEmail != "keep@example.com" {
		t.Fatalf("non-demo user affected after reset: email=%q, err=%v", keptEmail, err)
	}
}

func TestSeedConcurrentIdempotency(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	fixedNow := func() time.Time {
		return time.Date(2026, 12, 2, 10, 30, 0, 0, time.UTC)
	}

	const workers = 4
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		fresh   int
		already int
	)
	errs := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			res, err := Seed(ctx, db, SeedOptions{Now: fixedNow})
			if err != nil {
				errs <- err
				return
			}
			mu.Lock()
			if res.AlreadySeeded {
				already++
			} else {
				fresh++
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Seed failed: %v", err)
	}
	if fresh != 1 || already != workers-1 {
		t.Fatalf("concurrent Seed fresh=%d already=%d, want 1 and %d", fresh, already, workers-1)
	}

	// 验证 DemoIssuer 用户凭据确实写入。
	var idCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM user_identities WHERE issuer = $1`, identity.DemoIssuer).Scan(&idCount); err != nil {
		t.Fatalf("count demo identities: %v", err)
	}
	if idCount != len(demoPersonas) {
		t.Fatalf("demo identities = %d, want %d", idCount, len(demoPersonas))
	}
}
