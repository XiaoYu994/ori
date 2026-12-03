package analytics

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/link/redirect"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
	"ori/internal/platform/pgdb"
)

func newTestAnalyticsStore(t testing.TB, opts ...StoreOption) (*Store, int64) {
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
	return NewStore(db, opts...), tenantID
}

func insertTestTenant(t testing.TB, db *sql.DB, name string) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`INSERT INTO tenants (name) VALUES ($1) RETURNING id`, name).Scan(&id); err != nil {
		t.Fatalf("insert tenant %q: %v", name, err)
	}
	return id
}

func seedTestTag(t testing.TB, db *sql.DB, tenantID int64, name string, color link.TagColor) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(
		`INSERT INTO tags (tenant_id, name, color) VALUES ($1, $2, $3) RETURNING id`,
		tenantID, name, string(color),
	).Scan(&id); err != nil {
		t.Fatalf("insert tag %q: %v", name, err)
	}
	return id
}

type seedLinkOpts struct {
	Code       string
	URL        string
	Title      string
	TagIDs     []int64
	DisabledAt *time.Time
	ExpiresAt  *time.Time
	BannedAt   *time.Time
	BanReason  link.BanReason
	BanSource  link.BanSource
	DeletedAt  *time.Time
}

func seedTestLink(t testing.TB, db *sql.DB, tenantID int64, o seedLinkOpts) (int64, string) {
	t.Helper()
	code := o.Code
	if code == "" {
		var seq int64
		if err := db.QueryRow(`SELECT COALESCE(MAX(id), 0) + 1 FROM links`).Scan(&seq); err != nil {
			t.Fatalf("next link seq: %v", err)
		}
		code = fmt.Sprintf("An%06d", seq)
	}
	var id int64
	if err := db.QueryRow(`
INSERT INTO links (tenant_id, code, url, title, expires_at, disabled_at, banned_at, ban_reason, ban_source, deleted_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id`,
		tenantID, code, o.URL, o.Title, o.ExpiresAt, o.DisabledAt, o.BannedAt,
		nullableString(string(o.BanReason)), nullableString(string(o.BanSource)), o.DeletedAt,
	).Scan(&id); err != nil {
		t.Fatalf("insert link %s: %v", code, err)
	}
	if _, err := db.Exec(`
UPDATE tenants
SET link_usage = (`+pgtx.EffectiveLinkUsageSQL+`) + 1,
    link_usage_month = GREATEST(link_usage_month, `+pgtx.CurrentMonthSQL+`)
WHERE id = $1`, tenantID); err != nil {
		t.Fatalf("increment link_usage: %v", err)
	}
	for _, tid := range o.TagIDs {
		if _, err := db.Exec(`INSERT INTO link_tags (tenant_id, link_id, tag_id) VALUES ($1, $2, $3)`, tenantID, id, tid); err != nil {
			t.Fatalf("insert link_tag (%d, %d): %v", id, tid, err)
		}
	}
	return id, code
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func explainAnalyticsQuery(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.QueryContext(ctx, query, args...)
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

func TestStatsAggregates(t *testing.T) {
	store, tenantID := newTestAnalyticsStore(t)
	ctx := context.Background()
	otherTenant := insertTestTenant(t, store.db, "other")

	linkID, linkCode := seedTestLink(t, store.db, tenantID, seedLinkOpts{URL: "https://example.com/stats"})
	day1 := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	visitorA := []byte("0123456789abcdef")
	visitorB := []byte("fedcba9876543210")

	clicks := []click.Click{
		{
			LinkID: linkID, At: day1, Referrer: "a.example", Device: click.DeviceMobile,
			OS: click.OSIOS, Browser: click.BrowserWeChat, Country: "CN", Trigger: click.TriggerQR,
			VisitorHash: visitorA,
		},
		{
			LinkID: linkID, At: day1, Referrer: "a.example", Device: click.DeviceMobile,
			OS: click.OSAndroid, Browser: click.BrowserChrome, Country: "US", Trigger: click.TriggerClick,
			VisitorHash: visitorB,
		},
		{
			LinkID: linkID, At: day1, Referrer: "b.example", Device: click.DeviceDesktop,
			OS: click.OSMacOS, Browser: click.BrowserSafari, Country: "US", Trigger: click.TriggerClick,
			VisitorHash: visitorA,
		},
		{
			LinkID: linkID, At: day2, IsBot: true, Device: click.DeviceBot,
			Referrer: "b.example", VisitorHash: visitorA,
		},
		{
			LinkID: linkID, At: day2, IsBot: true, Device: click.DeviceBot,
			Referrer: "b.example", VisitorHash: visitorA,
		},
	}
	if err := redirect.NewStore(store.db).RecordClicks(ctx, clicks); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	from := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	stats, err := store.Stats(ctx, tenantID, linkCode, StatsOptions{
		From:        from,
		To:          to,
		Granularity: StatsGranularityDay,
	})
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Granularity != StatsGranularityDay || stats.TotalClicks != 5 || stats.RangeClicks != 5 || stats.RangeBotClicks != 2 {
		t.Errorf("summary = %+v, want day/5/5/bot=2", stats)
	}
	if stats.LastClickedAt == nil || !stats.LastClickedAt.Equal(day2) {
		t.Errorf("LastClickedAt = %v, want %v", stats.LastClickedAt, day2)
	}
	if len(stats.Clicks) != 2 || !stats.Clicks[0].Day.Equal(from) || stats.Clicks[0].Clicks != 3 || stats.Clicks[0].BotClicks != 0 ||
		stats.Clicks[1].Day.Format("2006-01-02") != "2026-11-09" || stats.Clicks[1].Clicks != 2 || stats.Clicks[1].BotClicks != 2 {
		t.Errorf("clicks = %+v, want (3,0) on day 1 and (2,2) on day 2", stats.Clicks)
	}
	if stats.UniqueVisitors != 2 {
		t.Errorf("unique visitors = %d, want 2 (bots excluded)", stats.UniqueVisitors)
	}
	if len(stats.DailyVisitors) != 1 || stats.DailyVisitors[0].Visitors != 2 {
		t.Errorf("daily visitors = %+v, want [day1:2]", stats.DailyVisitors)
	}
	if len(stats.Referrers) != 2 || stats.Referrers[0].Value != "a.example" || stats.Referrers[0].Clicks != 2 ||
		stats.Referrers[1].Value != "b.example" || stats.Referrers[1].Clicks != 1 {
		t.Errorf("referrers = %+v, want a.example 2, b.example 1 (bots excluded)", stats.Referrers)
	}
	if len(stats.Countries) != 2 || stats.Countries[0].Value != "US" || stats.Countries[0].Clicks != 2 ||
		stats.Countries[1].Value != "CN" || stats.Countries[1].Clicks != 1 {
		t.Errorf("countries = %+v, want US 2, CN 1", stats.Countries)
	}
	if len(stats.Devices) != 3 {
		t.Errorf("devices = %+v, want 3 categories", stats.Devices)
	}
	if len(stats.OS) != 3 {
		t.Errorf("os = %+v, want 3 categories", stats.OS)
	}
	if len(stats.Browsers) != 3 {
		t.Errorf("browsers = %+v, want 3 categories", stats.Browsers)
	}
	if len(stats.Triggers) != 2 || stats.Triggers[0].Value != click.TriggerClick || stats.Triggers[0].Clicks != 2 ||
		stats.Triggers[1].Value != click.TriggerQR || stats.Triggers[1].Clicks != 1 {
		t.Errorf("triggers = %+v, want click 2, qr 1", stats.Triggers)
	}

	// 其他租户和不存在的短码都返回 link.ErrNotFound。
	if _, err := store.Stats(ctx, otherTenant, linkCode, StatsOptions{From: from, To: to}); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("other tenant error = %v, want ErrNotFound", err)
	}
	if _, err := store.Stats(ctx, tenantID, "missing1", StatsOptions{From: from, To: to}); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("missing link error = %v, want ErrNotFound", err)
	}

	// 时间范围外没有行，统计仍返回链接的终身累计与最后点击时间。
	empty, err := store.Stats(ctx, tenantID, linkCode, StatsOptions{
		From: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("Stats empty range: %v", err)
	}
	if empty.TotalClicks != 5 || empty.RangeClicks != 0 || len(empty.Clicks) != 0 || empty.UniqueVisitors != 0 || empty.LastClickedAt == nil {
		t.Errorf("empty range = %+v, want total 5 and no rows", empty)
	}
}

func TestStatsHourlyGranularityAndCrossDayDimensions(t *testing.T) {
	store, tenantID := newTestAnalyticsStore(t)
	ctx := context.Background()

	linkID, linkCode := seedTestLink(t, store.db, tenantID, seedLinkOpts{URL: "https://example.com/hourly"})
	h1 := time.Date(2026, 11, 8, 22, 15, 0, 0, time.UTC)
	h2 := time.Date(2026, 11, 9, 1, 40, 0, 0, time.UTC)
	outOfWindow := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	visitor := []byte("0123456789abcdef")

	if err := redirect.NewStore(store.db).RecordClicks(ctx, []click.Click{
		{
			LinkID: linkID, At: outOfWindow, Referrer: "early.example", Device: click.DeviceDesktop,
			OS: click.OSLinux, Browser: click.BrowserFirefox, Country: "DE", Trigger: click.TriggerClick,
		},
		{
			LinkID: linkID, At: h1, Referrer: "news.ycombinator.com", Device: click.DeviceMobile,
			OS: click.OSIOS, Browser: click.BrowserWeChat, Country: "CN", Trigger: click.TriggerQR,
			VisitorHash: visitor,
		},
		{
			LinkID: linkID, At: h2, IsBot: true, Device: click.DeviceBot,
		},
	}); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	from := time.Date(2026, 11, 8, 20, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 9, 3, 0, 0, 0, time.UTC)
	stats, err := store.Stats(ctx, tenantID, linkCode, StatsOptions{
		From:        from,
		To:          to,
		Granularity: StatsGranularityHour,
	})
	if err != nil {
		t.Fatalf("Stats hour: %v", err)
	}
	if stats.Granularity != StatsGranularityHour || stats.TotalClicks != 3 || stats.RangeClicks != 2 || stats.RangeBotClicks != 1 {
		t.Fatalf("hourly summary = %+v, want hour/total=3/range=2/bot=1", stats)
	}
	if len(stats.HourlyClicks) != 2 ||
		!stats.HourlyClicks[0].Hour.Equal(link.HourStart(h1)) || stats.HourlyClicks[0].Clicks != 1 || stats.HourlyClicks[0].BotClicks != 0 ||
		!stats.HourlyClicks[1].Hour.Equal(link.HourStart(h2)) || stats.HourlyClicks[1].Clicks != 1 || stats.HourlyClicks[1].BotClicks != 1 {
		t.Errorf("HourlyClicks = %+v, want 22:00 (1,0) and 01:00 (1,1)", stats.HourlyClicks)
	}
	// 维度与访客覆盖 2026-11-08 与 2026-11-09 两个 UTC 自然日。
	if stats.UniqueVisitors != 1 || len(stats.Countries) != 2 {
		t.Errorf("cross-day dimensions = visitors:%d countries:%+v, want 1 visitor and 2 countries", stats.UniqueVisitors, stats.Countries)
	}
}

func TestStatsReferrersTopTen(t *testing.T) {
	store, tenantID := newTestAnalyticsStore(t)
	ctx := context.Background()
	linkID, linkCode := seedTestLink(t, store.db, tenantID, seedLinkOpts{URL: "https://example.com/top"})

	day := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	var clicks []click.Click
	for i := range 12 {
		referrer := fmt.Sprintf("site-%02d.example", i)
		n := 1
		if i == 11 {
			n = 5 // site-11 最容易排第一
		}
		for range n {
			clicks = append(clicks, click.Click{
				LinkID: linkID, At: day, Referrer: referrer,
				Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserChrome,
			})
		}
	}
	if err := redirect.NewStore(store.db).RecordClicks(ctx, clicks); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	stats, err := store.Stats(ctx, tenantID, linkCode, StatsOptions{From: day, To: day})
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if len(stats.Referrers) != 10 {
		t.Fatalf("referrers = %d, want 10", len(stats.Referrers))
	}
	if stats.Referrers[0].Value != "site-11.example" || stats.Referrers[0].Clicks != 5 {
		t.Errorf("top referrer = %+v, want site-11.example 5", stats.Referrers[0])
	}
	// 其余都是 1 次，按取值升序，site-00 到 site-08。
	for i, got := range stats.Referrers[1:] {
		want := fmt.Sprintf("site-%02d.example", i)
		if got.Value != want || got.Clicks != 1 {
			t.Errorf("referrer[%d] = %+v, want %s 1", i+1, got, want)
		}
	}
}

func TestStatsIncludesExpiredLink(t *testing.T) {
	store, tenantID := newTestAnalyticsStore(t)
	ctx := context.Background()
	linkID, linkCode := seedTestLink(t, store.db, tenantID, seedLinkOpts{URL: "https://example.com/expired-stats"})

	day := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	if err := redirect.NewStore(store.db).RecordClicks(ctx, []click.Click{{
		LinkID: linkID, At: day, Referrer: "example.com",
		Device: click.DeviceDesktop, OS: click.OSMacOS, Browser: click.BrowserSafari,
	}}); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}
	if _, err := store.db.Exec(`UPDATE links SET expires_at = now() - interval '1 minute' WHERE id = $1`, linkID); err != nil {
		t.Fatalf("expire link: %v", err)
	}

	stats, err := store.Stats(ctx, tenantID, linkCode, StatsOptions{From: day, To: day})
	if err != nil {
		t.Fatalf("Stats expired link: %v", err)
	}
	if stats.TotalClicks != 1 || stats.RangeClicks != 1 {
		t.Errorf("total/range = %d/%d, want 1/1", stats.TotalClicks, stats.RangeClicks)
	}
}

func TestEnsureAndDropStatsMonthlyPartitions(t *testing.T) {
	store, _ := newTestAnalyticsStore(t)
	ctx := context.Background()

	// 统计表分区预创建未来 5 个月，且二次调用幂等返回 0。
	now := time.Now().UTC()
	createdStats, err := store.EnsureStatsPartitions(ctx, now, 5)
	if err != nil {
		t.Fatalf("EnsureStatsPartitions(5): %v", err)
	}
	if createdStats == 0 {
		t.Fatalf("EnsureStatsPartitions(5) created = 0, want > 0 for future months +3..+5")
	}
	createdStatsAgain, err := store.EnsureStatsPartitions(ctx, now, 5)
	if err != nil {
		t.Fatalf("EnsureStatsPartitions(5) repeat: %v", err)
	}
	if createdStatsAgain != 0 {
		t.Fatalf("EnsureStatsPartitions repeat created = %d, want 0", createdStatsAgain)
	}

	// 手工挂上远古 2019_01 分区验证 DropExpiredMonthlyPartitions，并确认 *_default 与当月分区不被误删。
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS link_clicks_daily_2019_01 PARTITION OF link_clicks_daily FOR VALUES FROM ('2019-01-01') TO ('2019-02-01')`,
		`CREATE TABLE IF NOT EXISTS link_clicks_hourly_2019_01 PARTITION OF link_clicks_hourly FOR VALUES FROM ('2019-01-01 00:00:00+00') TO ('2019-02-01 00:00:00+00')`,
		`CREATE TABLE IF NOT EXISTS link_dimension_daily_2019_01 PARTITION OF link_dimension_daily FOR VALUES FROM ('2019-01-01') TO ('2019-02-01')`,
		`CREATE TABLE IF NOT EXISTS link_visitors_daily_2019_01 PARTITION OF link_visitors_daily FOR VALUES FROM ('2019-01-01') TO ('2019-02-01')`,
		`CREATE TABLE IF NOT EXISTS tenant_dimension_daily_2019_01 PARTITION OF tenant_dimension_daily FOR VALUES FROM ('2019-01-01') TO ('2019-02-01')`,
	} {
		if _, err := store.db.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("create old test partition: %v", err)
		}
	}
	t.Cleanup(func() {
		base := pgtx.UTCMonthStart(now)
		for offset := 3; offset <= 5; offset++ {
			m := base.AddDate(0, offset, 0)
			for _, tbl := range []string{"link_clicks_daily", "link_clicks_hourly", "link_dimension_daily", "link_visitors_daily", "tenant_dimension_daily"} {
				_, _ = store.db.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+tbl+"_"+m.Format("2006_01"))
			}
		}
		for _, tbl := range []string{"link_clicks_daily", "link_clicks_hourly", "link_dimension_daily", "link_visitors_daily", "tenant_dimension_daily"} {
			_, _ = store.db.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+tbl+"_2019_01")
		}
	})

	droppedStats, err := store.DropExpiredStatsPartitions(ctx, now, 90)
	if err != nil {
		t.Fatalf("DropExpiredStatsPartitions: %v", err)
	}
	if droppedStats < 4 {
		t.Fatalf("droppedStats = %d, want >= 4", droppedStats)
	}
	droppedHourly, err := store.DropExpiredHourlyStatsPartitions(ctx, now, 30)
	if err != nil {
		t.Fatalf("DropExpiredHourlyStatsPartitions: %v", err)
	}
	if droppedHourly < 1 {
		t.Fatalf("droppedHourly = %d, want >= 1", droppedHourly)
	}

	curSuffix := pgtx.UTCMonthStart(now).Format("2006_01")
	for _, tbl := range []string{"link_clicks_daily", "link_clicks_hourly", "link_dimension_daily", "link_visitors_daily", "tenant_dimension_daily"} {
		for _, mustExist := range []string{tbl + "_default", tbl + "_" + curSuffix} {
			var reg *string
			if err := store.db.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, mustExist).Scan(&reg); err != nil {
				t.Fatalf("check %s: %v", mustExist, err)
			}
			if reg == nil {
				t.Errorf("%s was unexpectedly dropped", mustExist)
			}
		}
		var oldReg *string
		if err := store.db.QueryRowContext(ctx, `SELECT to_regclass($1)::text`, tbl+"_2019_01").Scan(&oldReg); err != nil {
			t.Fatalf("check old partition %s_2019_01: %v", tbl, err)
		}
		if oldReg != nil {
			t.Errorf("%s_2019_01 still exists after expiration drop", tbl)
		}
	}
}

/*
TestStatsPartitionPruningAndPurgePKExplainAnalyze 验证跨多月统计数据在真实 EXPLAIN (ANALYZE, BUFFERS) 下：
(1) 日/小时统计按时间窗口裁剪历史分区；
(2) PurgeLinkStatsBatch 依据完整主键元组命中索引。
*/
func TestStatsPartitionPruningAndPurgePKExplainAnalyze(t *testing.T) {
	store, tenantID := newTestAnalyticsStore(t)
	ctx := context.Background()

	now := time.Now().UTC()
	curMonth := pgtx.UTCMonthStart(now)
	prevMonth := curMonth.AddDate(0, -1, 0)
	prev2Month := curMonth.AddDate(0, -2, 0)

	lID, _ := seedTestLink(t, store.db, tenantID, seedLinkOpts{URL: "https://example.com/explain-part"})
	otherID, _ := seedTestLink(t, store.db, tenantID, seedLinkOpts{URL: "https://example.com/explain-other"})
	hourlyNoiseID, _ := seedTestLink(t, store.db, tenantID, seedLinkOpts{URL: "https://example.com/explain-hourly-noise"})

	for _, m := range []time.Time{prev2Month, prevMonth, curMonth} {
		for d := range 5 {
			day := m.AddDate(0, 0, d)
			for _, linkID := range []int64{lID, otherID} {
				if _, err := store.db.ExecContext(ctx,
					`INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks) VALUES ($1, $2, $3, 10)`,
					tenantID, linkID, day); err != nil {
					t.Fatalf("seed clicks: %v", err)
				}
				if _, err := store.db.ExecContext(ctx,
					`INSERT INTO link_clicks_hourly (link_id, hour, clicks, bot_clicks) VALUES ($1, $2, 10, 1)`,
					linkID, day); err != nil {
					t.Fatalf("seed hourly clicks: %v", err)
				}
				if _, err := store.db.ExecContext(ctx,
					`INSERT INTO link_dimension_daily (link_id, day, dimension, value, clicks) VALUES ($1, $2, 'referrer', 'example.com', 5)`,
					linkID, day); err != nil {
					t.Fatalf("seed dimension: %v", err)
				}
			}
			if _, err := store.db.ExecContext(ctx,
				`INSERT INTO tenant_dimension_daily (tenant_id, day, dimension, value, clicks) VALUES ($1, $2, 'referrer', 'example.com', 10)`,
				tenantID, day); err != nil {
				t.Fatalf("seed tenant dimension: %v", err)
			}
			for v := range 10 {
				var buf [8]byte
				binary.BigEndian.PutUint64(buf[:], uint64(lID*1000+int64(d)*20+int64(v)))
				h := sha256.Sum256(buf[:])
				if _, err := store.db.ExecContext(ctx,
					`INSERT INTO link_visitors_daily (link_id, day, visitor_hash) VALUES ($1, $2, $3)`,
					lID, day, h[:16]); err != nil {
					t.Fatalf("seed target visitor: %v", err)
				}
			}
		}

		if _, err := store.db.ExecContext(ctx,
			`INSERT INTO link_visitors_daily (link_id, day, visitor_hash)
             SELECT $1, $2::date, decode(lpad(to_hex(g), 32, '0'), 'hex')
             FROM generate_series(1, 1000) AS g`,
			otherID, m.AddDate(0, 0, 1)); err != nil {
			t.Fatalf("seed noise visitors: %v", err)
		}
		for _, noiseID := range []int64{otherID, hourlyNoiseID} {
			if _, err := store.db.ExecContext(ctx,
				`INSERT INTO link_clicks_hourly (link_id, hour, clicks, bot_clicks)
                 SELECT $1, $2::timestamptz + (g * interval '1 hour'), 3, 1
                 FROM generate_series(0, 599) AS g
                 ON CONFLICT DO NOTHING`,
				noiseID, m); err != nil {
				t.Fatalf("seed noise hourly clicks: %v", err)
			}
		}
	}

	if _, err := store.db.ExecContext(ctx, `ANALYZE link_clicks_daily; ANALYZE link_clicks_hourly; ANALYZE link_dimension_daily; ANALYZE link_visitors_daily;`); err != nil {
		t.Fatalf("ANALYZE partitioned tables: %v", err)
	}

	curSuffix := curMonth.Format("2006_01")
	prevSuffix := prevMonth.Format("2006_01")
	prev2Suffix := prev2Month.Format("2006_01")

	clicksPlan := explainAnalyticsQuery(t, ctx, store.db,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT day, clicks FROM link_clicks_daily
         WHERE link_id = $1 AND day >= $2 AND day < $3
         ORDER BY day`,
		lID, curMonth, curMonth.AddDate(0, 1, 0))
	t.Logf("clicks partition pruning plan:\n%s", clicksPlan)
	if !strings.Contains(clicksPlan, "link_clicks_daily_"+curSuffix) {
		t.Errorf("expected current month partition %s in plan:\n%s", curSuffix, clicksPlan)
	}
	if strings.Contains(clicksPlan, "link_clicks_daily_"+prev2Suffix) {
		t.Errorf("stale month partition %s was NOT pruned:\n%s", prev2Suffix, clicksPlan)
	}

	hourlyPlan := explainAnalyticsQuery(t, ctx, store.db,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT hour, clicks, bot_clicks FROM link_clicks_hourly
         WHERE link_id = $1 AND hour >= $2 AND hour < $3
         ORDER BY hour`,
		lID, curMonth, curMonth.AddDate(0, 1, 0))
	t.Logf("hourly clicks partition pruning plan:\n%s", hourlyPlan)
	if !strings.Contains(hourlyPlan, "link_clicks_hourly_"+curSuffix) {
		t.Errorf("expected current month hourly partition %s in plan:\n%s", curSuffix, hourlyPlan)
	}
	if strings.Contains(hourlyPlan, "link_clicks_hourly_"+prevSuffix) {
		t.Errorf("stale month hourly partition %s was NOT pruned:\n%s", prevSuffix, hourlyPlan)
	}

	purgeHourlyPlan := explainAnalyticsQuery(t, ctx, store.db,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT link_id, hour
         FROM link_clicks_hourly
         WHERE link_id = $1
         LIMIT 50`,
		lID)
	t.Logf("purge hourly PK plan:\n%s", purgeHourlyPlan)
	if (!strings.Contains(purgeHourlyPlan, "Index Only Scan") && !strings.Contains(purgeHourlyPlan, "Index Scan")) ||
		!strings.Contains(purgeHourlyPlan, "_pkey") {
		t.Errorf("expected index scan on _pkey in purge hourly PK plan:\n%s", purgeHourlyPlan)
	}

	visitorsPlan := explainAnalyticsQuery(t, ctx, store.db,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT count(*) FROM link_visitors_daily
         WHERE link_id = $1 AND day >= $2 AND day < $3`,
		lID, curMonth, curMonth.AddDate(0, 1, 0))
	t.Logf("visitors partition pruning plan:\n%s", visitorsPlan)
	if !strings.Contains(visitorsPlan, "link_visitors_daily_"+curSuffix) {
		t.Errorf("expected current month visitor partition %s in plan:\n%s", curSuffix, visitorsPlan)
	}
	if strings.Contains(visitorsPlan, "link_visitors_daily_"+prev2Suffix) {
		t.Errorf("stale month visitor partition %s was NOT pruned:\n%s", prev2Suffix, visitorsPlan)
	}

	purgeVisitorsPlan := explainAnalyticsQuery(t, ctx, store.db,
		`EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
         SELECT link_id, day, visitor_hash
         FROM link_visitors_daily
         WHERE link_id = $1
         LIMIT 50`,
		lID)
	t.Logf("purge visitors PK plan:\n%s", purgeVisitorsPlan)
	if (!strings.Contains(purgeVisitorsPlan, "Index Only Scan") && !strings.Contains(purgeVisitorsPlan, "Index Scan")) ||
		!strings.Contains(purgeVisitorsPlan, "_pkey") {
		t.Errorf("expected index scan on _pkey in purge PK plan:\n%s", purgeVisitorsPlan)
	}

	// 验证 PurgeLinkStatsBatch 可彻底清光 lID 在四张统计表的跨月残留行。
	for {
		n, err := store.PurgeLinkStatsBatch(ctx, lID, 100)
		if err != nil {
			t.Fatalf("PurgeLinkStatsBatch: %v", err)
		}
		if n < 100 {
			break
		}
	}
	for _, tbl := range []string{"link_clicks_daily", "link_clicks_hourly", "link_dimension_daily", "link_visitors_daily"} {
		var remain int
		if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM `+tbl+` WHERE link_id = $1`, lID).Scan(&remain); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if remain != 0 {
			t.Errorf("%s remaining rows after purge = %d, want 0", tbl, remain)
		}
	}
	// lID 回收后，tenant_dimension_daily 精确扣减 lID 的 5 次/天，保留同租户 otherID 的 5 次/天（共 15 天 * 5 = 75）。
	var remainTenantDimSum int64
	if err := store.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(clicks), 0) FROM tenant_dimension_daily WHERE tenant_id = $1`, tenantID,
	).Scan(&remainTenantDimSum); err != nil {
		t.Fatalf("sum tenant_dimension_daily after partial purge: %v", err)
	}
	if remainTenantDimSum != 75 {
		t.Fatalf("tenant_dimension_daily sum after purging lID = %d, want 75", remainTenantDimSum)
	}
	for {
		n, err := store.PurgeLinkStatsBatch(ctx, otherID, 200)
		if err != nil {
			t.Fatalf("PurgeLinkStatsBatch(otherID): %v", err)
		}
		if n < 200 {
			break
		}
	}
	var remainTenantDimRows int
	if err := store.db.QueryRowContext(ctx,
		`SELECT count(*) FROM tenant_dimension_daily WHERE tenant_id = $1`, tenantID,
	).Scan(&remainTenantDimRows); err != nil {
		t.Fatalf("count tenant_dimension_daily after full purge: %v", err)
	}
	if remainTenantDimRows != 0 {
		t.Fatalf("tenant_dimension_daily rows after full purge = %d, want 0", remainTenantDimRows)
	}
}

func TestPurgeHookRoutingAndFiltering(t *testing.T) {
	hook := PurgeHook()
	ctx := context.Background()

	ignored := []pgtx.TxEvent{
		link.CreatedEvent{Link: link.Link{ID: 1, TenantID: 1, Code: "AbC12345"}},
		link.DeletedEvent{TenantID: 1, LinkID: 1, Code: "AbC12345"},
		link.RestoredEvent{Link: link.Link{ID: 1, TenantID: 1, Code: "AbC12345"}},
	}
	for _, ev := range ignored {
		if err := hook(ctx, nil, ev); err != nil {
			t.Fatalf("PurgeHook(%s) = %v, want nil skip", ev.TxEventName(), err)
		}
	}

	err := hook(ctx, nil, link.PurgedEvent{TenantID: 2, LinkID: 9, Code: "Purge001"})
	if err == nil || !strings.Contains(err.Error(), job.KindLinkPurgeStats) {
		t.Fatalf("PurgeHook(PurgedEvent) err = %v, want enqueue error naming %q", err, job.KindLinkPurgeStats)
	}
}
