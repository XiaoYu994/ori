package olap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"ori/internal/analytics"
	"ori/internal/analytics/click"
	"ori/internal/analytics/clickkafka"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
)

func TestOLAPEndToEndKafkaClickHousePipeline(t *testing.T) {
	brokersRaw := strings.TrimSpace(os.Getenv("TEST_KAFKA_BROKERS"))
	chDSN := strings.TrimSpace(os.Getenv("TEST_CLICKHOUSE_URL"))
	pgDSN := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if brokersRaw == "" || chDSN == "" || pgDSN == "" {
		t.Skip("TEST_KAFKA_BROKERS, TEST_CLICKHOUSE_URL, and TEST_DATABASE_URL are required for OLAP end-to-end test")
	}

	u, err := url.Parse(pgDSN)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	if dbName := strings.TrimPrefix(u.Path, "/"); !strings.HasSuffix(dbName, "_test") {
		t.Fatalf("refusing to truncate non-test database %q: name must end with _test", dbName)
	}

	ctx := context.Background()
	db, err := pgdb.Open(ctx, pgDSN, pgdb.DefaultPoolConfig())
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
		t.Fatalf("truncate pg: %v", err)
	}

	chConn, err := Open(ctx, chDSN)
	if err != nil {
		t.Fatalf("open clickhouse: %v", err)
	}
	t.Cleanup(func() { _ = chConn.Close() })

	if err := EnsureSchema(ctx, chConn, 90, 30); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	for _, tbl := range []string{"ori_clicks", "ori_tenant_daily_agg", "ori_tenant_dim_daily_agg", "ori_link_hourly_agg"} {
		if err := chConn.Exec(ctx, "TRUNCATE TABLE "+tbl); err != nil {
			t.Fatalf("truncate clickhouse %s: %v", tbl, err)
		}
	}

	var tenantA, tenantB int64
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name, link_quota) VALUES ('olap-a', 20) RETURNING id`).Scan(&tenantA); err != nil {
		t.Fatalf("insert tenant A: %v", err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('olap-b') RETURNING id`).Scan(&tenantB); err != nil {
		t.Fatalf("insert tenant B: %v", err)
	}

	var tagPromoID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO tags (tenant_id, name, color) VALUES ($1, 'Promo', 'peach') RETURNING id`, tenantA).Scan(&tagPromoID); err != nil {
		t.Fatalf("insert tag: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Hour)
	today := link.DayStart(now)
	prevEnd := today.AddDate(0, 0, -7)
	deletedAt := now.Add(-10 * time.Minute)

	seedLink := func(tid int64, code, targetURL, title string, delAt *time.Time, tagIDs ...int64) int64 {
		var id int64
		if err := db.QueryRowContext(ctx, `
INSERT INTO links (tenant_id, code, url, title, deleted_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING id`, tid, code, targetURL, title, delAt).Scan(&id); err != nil {
			t.Fatalf("insert link %s: %v", code, err)
		}
		if _, err := db.ExecContext(ctx, `
UPDATE tenants
SET link_usage = (`+pgtx.EffectiveLinkUsageSQL+`) + 1,
    link_usage_month = GREATEST(link_usage_month, `+pgtx.CurrentMonthSQL+`)
WHERE id = $1`, tid); err != nil {
			t.Fatalf("update link_usage: %v", err)
		}
		for _, tagID := range tagIDs {
			if _, err := db.ExecContext(ctx, `INSERT INTO link_tags (tenant_id, link_id, tag_id) VALUES ($1, $2, $3)`, tid, id, tagID); err != nil {
				t.Fatalf("insert link_tag: %v", err)
			}
		}
		return id
	}

	l1ID := seedLink(tenantA, "Olap0001", "https://example.com/1", "Main Link", nil, tagPromoID)
	l2ID := seedLink(tenantA, "Olap0002", "https://example.com/2", "Untagged Link", nil)
	lDeletedID := seedLink(tenantA, "Olap0003", "https://example.com/del", "Deleted Link", &deletedAt, tagPromoID)
	lOtherID := seedLink(tenantB, "Olap0004", "https://other.example/b", "Other Tenant", nil)

	var brokers []string
	for p := range strings.SplitSeq(brokersRaw, ",") {
		if s := strings.TrimSpace(p); s != "" {
			brokers = append(brokers, s)
		}
	}
	suffix := time.Now().UnixNano()
	topic := fmt.Sprintf("ori.clicks.e2e.%d", suffix)
	group := fmt.Sprintf("ori-olap-e2e-%d", suffix)

	producer, err := clickkafka.NewProducer(ctx, clickkafka.ProducerOptions{
		Brokers: brokers,
		Topic:   topic,
	})
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	t.Cleanup(producer.Close)

	v1 := []byte("0123456789abcdef")
	v2 := []byte("fedcba9876543210")

	batch := []click.Click{
		{TenantID: tenantA, LinkID: l1ID, At: now.Add(5 * time.Minute), Referrer: "google.com", Device: click.DeviceDesktop, OS: click.OSMacOS, Browser: click.BrowserChrome, Country: "US", Trigger: click.TriggerClick, VisitorHash: v1},
		{TenantID: tenantA, LinkID: l1ID, At: now.Add(10 * time.Minute), Referrer: "google.com", Device: click.DeviceMobile, OS: click.OSIOS, Browser: click.BrowserSafari, Country: "CN", Trigger: click.TriggerQR, VisitorHash: v2},
		{TenantID: tenantA, LinkID: l1ID, At: now.Add(15 * time.Minute), IsBot: true, Device: click.DeviceBot},
		{TenantID: tenantA, LinkID: l1ID, At: prevEnd.Add(time.Hour), Referrer: "prev.example", Device: click.DeviceMobile, OS: click.OSAndroid, Browser: click.BrowserChrome, Country: "JP", Trigger: click.TriggerClick, VisitorHash: v1},
		{TenantID: tenantA, LinkID: l2ID, At: now.Add(20 * time.Minute), Referrer: click.ReferrerDirect, Device: click.DeviceDesktop, OS: click.OSLinux, Browser: click.BrowserFirefox, Country: "DE", Trigger: click.TriggerClick, VisitorHash: v1},
		{TenantID: tenantA, LinkID: lDeletedID, At: now.Add(25 * time.Minute), Referrer: "deleted.example", Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserEdge, Country: "US", Trigger: click.TriggerClick, VisitorHash: v1},
		{TenantID: tenantB, LinkID: lOtherID, At: now.Add(30 * time.Minute), Referrer: "evil-other.example", Device: click.DeviceDesktop, OS: click.OSMacOS, Browser: click.BrowserSafari, Country: "GB", Trigger: click.TriggerClick, VisitorHash: v1},
	}
	if err := producer.RecordClicks(ctx, batch); err != nil {
		t.Fatalf("RecordClicks to Kafka: %v", err)
	}

	consumerCtx, stopConsumer := context.WithCancel(ctx)
	consumer, err := NewConsumer(ctx, chConn, ConsumerOptions{
		Brokers:         brokers,
		Topic:           topic,
		Group:           group,
		BatchSize:       100,
		FlushInterval:   200 * time.Millisecond,
		RetryBaseDelay:  50 * time.Millisecond,
		ShutdownTimeout: 5 * time.Second,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewConsumer: %v", err)
	}
	consumerDone := make(chan error, 1)
	go func() {
		consumerDone <- consumer.Run(consumerCtx)
	}()
	t.Cleanup(func() {
		stopConsumer()
		if err := <-consumerDone; err != nil {
			t.Errorf("consumer.Run: %v", err)
		}
	})

	deadline := time.Now().Add(20 * time.Second)
	for {
		var count uint64
		if err := chConn.QueryRow(ctx, `SELECT count() FROM ori_clicks`).Scan(&count); err == nil && count >= uint64(len(batch)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for ClickHouse to ingest %d clicks", len(batch))
		}
		time.Sleep(100 * time.Millisecond)
	}

	reader := NewReader(db, chConn)

	// 1. 单链日粒度统计校验
	stats, err := reader.Stats(ctx, tenantA, "Olap0001", analytics.StatsOptions{
		From:        today.AddDate(0, 0, -7),
		To:          today,
		Granularity: analytics.StatsGranularityDay,
	})
	if err != nil {
		t.Fatalf("Reader.Stats(day): %v", err)
	}
	if stats.TotalClicks != 4 || stats.RangeClicks != 4 || stats.RangeBotClicks != 1 || stats.UniqueVisitors != 3 {
		t.Errorf("day stats = total:%d range:%d bot:%d uv:%d, want 4/4/1/3",
			stats.TotalClicks, stats.RangeClicks, stats.RangeBotClicks, stats.UniqueVisitors)
	}
	if stats.LastClickedAt == nil {
		t.Error("LastClickedAt is nil, want non-nil")
	}

	// 2. 单链小时粒度统计校验
	hourStats, err := reader.Stats(ctx, tenantA, "Olap0001", analytics.StatsOptions{
		From:        now.Add(-2 * time.Hour),
		To:          now.Add(time.Hour),
		Granularity: analytics.StatsGranularityHour,
	})
	if err != nil {
		t.Fatalf("Reader.Stats(hour): %v", err)
	}
	if hourStats.RangeClicks != 3 || hourStats.RangeBotClicks != 1 || len(hourStats.HourlyClicks) != 1 {
		t.Errorf("hour stats = range:%d bot:%d buckets:%d, want 3/1/1",
			hourStats.RangeClicks, hourStats.RangeBotClicks, len(hourStats.HourlyClicks))
	}

	// 3. 租户隔离与已软删短链返回 ErrNotFound
	if _, err := reader.Stats(ctx, tenantA, "Olap0004", analytics.StatsOptions{From: today, To: today}); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("cross-tenant Stats err = %v, want ErrNotFound", err)
	}
	if _, err := reader.Stats(ctx, tenantA, "Olap0003", analytics.StatsOptions{From: today, To: today}); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("deleted link Stats err = %v, want ErrNotFound", err)
	}

	// 4. 组织大盘 OrgOverview 校验（隔离、软删过滤、标签、TopLinks、环比）
	ov, err := reader.OrgOverview(ctx, tenantA, analytics.OrgOverviewOptions{Days: 7, Now: now})
	if err != nil {
		t.Fatalf("Reader.OrgOverview: %v", err)
	}
	// tenantA 当期共 5 次（l1:3 + l2:1 + lDeleted:1），上期 1 次（l1:1）。
	if ov.Summary.Clicks != 5 || ov.Summary.BotClicks != 1 || ov.Summary.PreviousClicks != 1 {
		t.Errorf("overview summary = %+v, want clicks=5 bot=1 prev=1", ov.Summary)
	}
	if ov.Summary.TotalLinks != 2 || ov.Summary.ActiveLinks != 2 || ov.Summary.LinkUsage != 3 || ov.Summary.LinkQuota != 20 {
		t.Errorf("overview link status/quota = %+v", ov.Summary)
	}
	for _, r := range ov.Dimensions.Referrers {
		if r.Value == "evil-other.example" {
			t.Fatalf("tenant isolation breach: leaked %q", r.Value)
		}
	}
	// TopLinks 过滤软删短链，仅返回 l1 和 l2。
	if len(ov.TopLinks) != 2 || ov.TopLinks[0].Code != "Olap0001" || ov.TopLinks[0].Clicks != 3 || ov.TopLinks[0].TotalClicks != 4 || len(ov.TopLinks[0].Tags) != 1 {
		t.Errorf("TopLinks = %+v", ov.TopLinks)
	}
	if len(ov.Tags) != 1 || ov.Tags[0].ID != tagPromoID || ov.Tags[0].Clicks != 3 || ov.Tags[0].LinkCount != 1 {
		t.Errorf("Tags = %+v, want Promo with clicks=3 linkCount=1", ov.Tags)
	}
	if ov.Untagged.LinkCount != 1 || ov.Untagged.Clicks != 1 {
		t.Errorf("Untagged = %+v, want linkCount=1 clicks=1", ov.Untagged)
	}

	// 5. PurgeLink 校验
	if err := PurgeLink(ctx, chConn, tenantA, l1ID); err != nil {
		t.Fatalf("PurgeLink: %v", err)
	}
	var afterCount uint64
	if err := chConn.QueryRow(ctx, `SELECT count() FROM ori_clicks WHERE tenant_id = ? AND link_id = ?`, tenantA, l1ID).Scan(&afterCount); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("count after purge: %v", err)
	}
	if afterCount != 0 {
		t.Errorf("ori_clicks count for purged link = %d, want 0", afterCount)
	}
}
