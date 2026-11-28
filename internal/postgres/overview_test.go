package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"ori/internal/click"
	"ori/internal/identity"
	"ori/internal/link"
)

func TestOrgOverviewAggregatesWindowComparisonAndTags(t *testing.T) {
	store, tenantA := newTestStore(t)
	tenantB := insertTenant(t, store, "tenant-b")
	ctx := testAuditCtx(context.Background())

	now := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)
	today := link.DayStart(now)        // 2026-11-28
	from := today.AddDate(0, 0, -6)    // 2026-11-22
	prevEnd := today.AddDate(0, 0, -7) // 2026-11-21
	prevDay3 := today.AddDate(0, 0, -10)

	// 配额配置：A 租户限制 20 条。
	if _, err := store.db.ExecContext(ctx, `UPDATE tenants SET link_quota = 20 WHERE id = $1`, tenantA); err != nil {
		t.Fatalf("set tenant quota: %v", err)
	}

	tagPromo, err := store.CreateTag(ctx, tenantA, "Promo", link.TagColorPeach)
	if err != nil {
		t.Fatalf("CreateTag Promo: %v", err)
	}
	tagSocial, err := store.CreateTag(ctx, tenantA, "Social", link.TagColorMint)
	if err != nil {
		t.Fatalf("CreateTag Social: %v", err)
	}
	tagUnused, err := store.CreateTag(ctx, tenantA, "Unused", link.TagColorSlate)
	if err != nil {
		t.Fatalf("CreateTag Unused: %v", err)
	}

	// 5 条 A 租户短链 + 1 条软删短链 + 1 条 B 租户短链（校验隔离）。
	l1 := &link.Link{URL: "https://example.com/p1", Title: "双十一主会场", TenantID: tenantA, TagIDs: []int64{tagPromo.ID, tagSocial.ID}}
	if err := store.Create(ctx, l1); err != nil {
		t.Fatalf("create l1: %v", err)
	}
	l2 := &link.Link{URL: "https://example.com/p2", Title: "官网未打标", TenantID: tenantA}
	if err := store.Create(ctx, l2); err != nil {
		t.Fatalf("create l2: %v", err)
	}
	disabledFlag := true
	lDisabled := &link.Link{URL: "https://example.com/disabled", TenantID: tenantA, TagIDs: []int64{tagPromo.ID}}
	if err := store.Create(ctx, lDisabled); err != nil {
		t.Fatalf("create lDisabled: %v", err)
	}
	if _, err := store.Update(ctx, tenantA, lDisabled.Code, link.Update{Disabled: &disabledFlag}); err != nil {
		t.Fatalf("disable link: %v", err)
	}
	pastExpiry := now.Add(-1 * time.Hour)
	lExpired := &link.Link{URL: "https://example.com/expired", TenantID: tenantA}
	if err := store.Create(ctx, lExpired); err != nil {
		t.Fatalf("create lExpired: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE links SET expires_at = $1 WHERE id = $2`, pastExpiry, lExpired.ID); err != nil {
		t.Fatalf("set expired link: %v", err)
	}
	lBanned := &link.Link{URL: "https://example.com/banned", TenantID: tenantA}
	if err := store.Create(ctx, lBanned); err != nil {
		t.Fatalf("create lBanned: %v", err)
	}
	if _, err := store.Ban(ctx, lBanned.Code, link.BanReasonSpam, link.BanSourceOperator); err != nil {
		t.Fatalf("ban link: %v", err)
	}
	lTrashed := &link.Link{URL: "https://example.com/trashed", TenantID: tenantA, TagIDs: []int64{tagPromo.ID}}
	if err := store.Create(ctx, lTrashed); err != nil {
		t.Fatalf("create lTrashed: %v", err)
	}
	if err := store.Delete(ctx, tenantA, lTrashed.Code); err != nil {
		t.Fatalf("delete lTrashed: %v", err)
	}

	lOther := &link.Link{URL: "https://other.example/b", TenantID: tenantB}
	if err := store.Create(ctx, lOther); err != nil {
		t.Fatalf("create lOther: %v", err)
	}

	v1 := []byte("0123456789abcdef")
	v2 := []byte("fedcba9876543210")

	var clicks []click.Click
	// 当期（today）：l1 12 次真人（包含 11 个不同 referrer 验证 GROUPING SETS 总和 > Top 10）+ 2 次 bot。
	for i := range 11 {
		vh := v1
		if i%2 == 1 {
			vh = v2
		}
		clicks = append(clicks, click.Click{
			LinkID:      l1.ID,
			At:          today.Add(time.Duration(i) * time.Minute),
			Referrer:    fmt.Sprintf("ref-%02d.example", i+1),
			Device:      click.DeviceMobile,
			OS:          click.OSIOS,
			Browser:     click.BrowserWeChat,
			Country:     "CN",
			Trigger:     click.TriggerQR,
			VisitorHash: vh,
		})
	}
	// l1 当期再加 1 次同天同一访客 v1 点击（验证跨短链+同链日去重）。
	clicks = append(clicks, click.Click{
		LinkID:      l1.ID,
		At:          today.Add(30 * time.Minute),
		Referrer:    "ref-01.example",
		Device:      click.DeviceDesktop,
		OS:          click.OSMacOS,
		Browser:     click.BrowserChrome,
		Country:     "US",
		Trigger:     click.TriggerClick,
		VisitorHash: v1,
	})
	// l1 当期 2 次 Bot 点击。
	for range 2 {
		clicks = append(clicks, click.Click{
			LinkID: l1.ID,
			At:     today.Add(40 * time.Minute),
			IsBot:  true,
			Device: click.DeviceBot,
		})
	}
	// l2（无标签）当期（from）3 次真人，且 today 也有 1 次同访客 v1 访问，测试跨短链同日 UV 合并为 2 而不是 3。
	clicks = append(clicks,
		click.Click{
			LinkID:      l2.ID,
			At:          today.Add(50 * time.Minute),
			Referrer:    "direct",
			Device:      click.DeviceDesktop,
			OS:          click.OSWindows,
			Browser:     click.BrowserEdge,
			Country:     "CN",
			Trigger:     click.TriggerClick,
			VisitorHash: v1,
		},
		click.Click{
			LinkID:      l2.ID,
			At:          from.Add(2 * time.Hour),
			Referrer:    "direct",
			Device:      click.DeviceDesktop,
			OS:          click.OSWindows,
			Browser:     click.BrowserEdge,
			Country:     "CN",
			Trigger:     click.TriggerClick,
			VisitorHash: v2,
		},
	)
	// 上期点击：prevEnd（对应 today）l1 4 次真人 + 1 次 bot，prevDay3 l2 2 次真人。
	for range 4 {
		clicks = append(clicks, click.Click{
			LinkID:      l1.ID,
			At:          prevEnd.Add(time.Hour),
			Referrer:    "prev.example",
			Device:      click.DeviceMobile,
			OS:          click.OSAndroid,
			Browser:     click.BrowserChrome,
			Country:     "JP",
			Trigger:     click.TriggerClick,
			VisitorHash: v1,
		})
	}
	clicks = append(clicks,
		click.Click{
			LinkID: l1.ID,
			At:     prevEnd.Add(2 * time.Hour),
			IsBot:  true,
			Device: click.DeviceBot,
		},
		click.Click{
			LinkID:      l2.ID,
			At:          prevDay3.Add(time.Hour),
			Referrer:    "direct",
			Device:      click.DeviceDesktop,
			OS:          click.OSLinux,
			Browser:     click.BrowserFirefox,
			Country:     "DE",
			Trigger:     click.TriggerClick,
			VisitorHash: v2,
		},
		click.Click{
			LinkID:      l2.ID,
			At:          prevDay3.Add(2 * time.Hour),
			Referrer:    "direct",
			Device:      click.DeviceDesktop,
			OS:          click.OSLinux,
			Browser:     click.BrowserFirefox,
			Country:     "DE",
			Trigger:     click.TriggerClick,
			VisitorHash: v1,
		},
	)
	// 租户 B 当期大量点击，绝不可泄露进租户 A。
	for range 50 {
		clicks = append(clicks, click.Click{
			LinkID:      lOther.ID,
			At:          today.Add(time.Hour),
			Referrer:    "evil-other.example",
			Device:      click.DeviceDesktop,
			OS:          click.OSMacOS,
			Browser:     click.BrowserSafari,
			Country:     "GB",
			Trigger:     click.TriggerClick,
			VisitorHash: v1,
		})
	}
	if err := store.RecordClicks(ctx, clicks); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	got, err := store.OrgOverview(ctx, tenantA, link.OrgOverviewOptions{Days: 7, Now: now})
	if err != nil {
		t.Fatalf("OrgOverview: %v", err)
	}

	// 1. 窗口与汇总断言：当期总点击 16（14 l1 + 2 l2），bot 2；上期总点击 7（5 l1 + 2 l2），bot 1。
	if got.Days != 7 || !got.From.Equal(from) || !got.To.Equal(today) {
		t.Fatalf("window = (%d, %v..%v), want (7, %v..%v)", got.Days, got.From, got.To, from, today)
	}
	s := got.Summary
	if s.Clicks != 16 || s.BotClicks != 2 || s.PreviousClicks != 7 || s.PreviousBotClicks != 1 {
		t.Errorf("clicks summary = %+v, want 16/2 vs 7/1", s)
	}
	// 当期 UV：from 有 1 人(v2)，today 有 2 人(v1, v2 跨链合并后仍为 2) => 共 3；上期：prevDay3 2 人 + prevEnd 1 人 => 共 3。
	if s.UniqueVisitors != 3 || s.PreviousUniqueVisitors != 3 {
		t.Errorf("UV summary = %d vs %d, want 3 vs 3", s.UniqueVisitors, s.PreviousUniqueVisitors)
	}
	if s.ClicksChangePct == nil || *s.ClicksChangePct != 128.6 {
		t.Errorf("ClicksChangePct = %v, want 128.6", s.ClicksChangePct)
	}
	if s.HumanClicksChangePct == nil || *s.HumanClicksChangePct != 133.3 {
		t.Errorf("HumanClicksChangePct = %v, want 133.3 (14 vs 6)", s.HumanClicksChangePct)
	}
	if s.UniqueVisitorsChangePct == nil || *s.UniqueVisitorsChangePct != 0.0 {
		t.Errorf("UniqueVisitorsChangePct = %v, want 0.0", s.UniqueVisitorsChangePct)
	}
	// 5 条未进回收站链接（1 active + 1 active l2 = 2 active, 1 disabled, 1 expired, 1 banned）；配额已用 6（软删不返还）。
	if s.TotalLinks != 5 || s.ActiveLinks != 2 || s.DisabledLinks != 1 || s.ExpiredLinks != 1 || s.BannedLinks != 1 {
		t.Errorf("link status counts = %+v, want total=5 active=2 disabled=1 expired=1 banned=1", s)
	}
	if s.LinkUsage != 6 || s.LinkQuota != 20 {
		t.Errorf("quota = %d/%d, want 6/20", s.LinkUsage, s.LinkQuota)
	}

	// 2. 日趋势断言：7 天连续补零 + LAG 对齐 + 7 日移动平均含前序窗口。
	if len(got.Daily) != 7 {
		t.Fatalf("len(Daily) = %d, want 7", len(got.Daily))
	}
	day0 := got.Daily[0] // from (2026-11-22), 上期对应 2026-11-15 (0), 前 7 天 [11-16..11-22] 含 11-18 的 2 点击 + 11-21 的 5 点击 + 11-22 的 1 点击 = 8 => MA7 = 8/7 = 1.14, 人类 = 7/7 = 1.0
	if !day0.Day.Equal(from) || day0.Clicks != 1 || day0.Visitors != 1 || day0.MA7Clicks != 1.14 || day0.MA7HumanClicks != 1.0 {
		t.Errorf("day0 = %+v, want clicks=1 visitors=1 ma7=1.14 ma7_human=1.0", day0)
	}
	day6 := got.Daily[6] // today (2026-11-28), 上期对应 prevEnd (2026-11-21: 5 clicks, 1 bot, 1 visitor)
	if !day6.Day.Equal(today) || day6.Clicks != 15 || day6.BotClicks != 2 || day6.Visitors != 2 ||
		!day6.PreviousDay.Equal(prevEnd) || day6.PreviousClicks != 5 || day6.PreviousBotClicks != 1 || day6.PreviousVisitors != 1 {
		t.Errorf("day6 = %+v, want clicks=15/2/2 vs prev 5/1/1", day6)
	}
	// 当期 7 天总点击 16，最近 7 天均线 = 16/7 = 2.29，人类净点击 = 14/7 = 2.0
	if day6.MA7Clicks != 2.29 || day6.MA7HumanClicks != 2.0 {
		t.Errorf("day6 MA7 = (%v, %v), want (2.29, 2.0)", day6.MA7Clicks, day6.MA7HumanClicks)
	}

	// 3. GROUPING SETS 维度真实总计（当期真人来源共 14 次，大于 Top 10 之和 12）与隔离性检查。
	if got.Dimensions.ReferrersTotal != 14 {
		t.Errorf("ReferrersTotal = %d, want 14", got.Dimensions.ReferrersTotal)
	}
	if len(got.Dimensions.Referrers) != link.OverviewTopDimensionsLimit {
		t.Errorf("len(Referrers) = %d, want %d", len(got.Dimensions.Referrers), link.OverviewTopDimensionsLimit)
	}
	for _, r := range got.Dimensions.Referrers {
		if r.Value == "evil-other.example" {
			t.Fatalf("tenant isolation breach: leaked %q", r.Value)
		}
	}
	if got.Dimensions.DevicesTotal != 16 {
		t.Errorf("DevicesTotal = %d, want 16 (including 2 bots)", got.Dimensions.DevicesTotal)
	}

	// 4. Top Links 断言（含标签批量回填）。
	if len(got.TopLinks) != 2 {
		t.Fatalf("len(TopLinks) = %d, want 2", len(got.TopLinks))
	}
	if got.TopLinks[0].Code != l1.Code || got.TopLinks[0].Clicks != 14 || got.TopLinks[0].PreviousClicks != 5 || len(got.TopLinks[0].Tags) != 2 {
		t.Errorf("TopLinks[0] = %+v", got.TopLinks[0])
	}
	if got.TopLinks[1].Code != l2.Code || got.TopLinks[1].Clicks != 2 || got.TopLinks[1].PreviousClicks != 2 {
		t.Errorf("TopLinks[1] = %+v", got.TopLinks[1])
	}

	// 5. 按标签维度聚合与未打标统计（软删 lTrashed 不计入 tagPromo 关联数）。
	if len(got.Tags) != 3 {
		t.Fatalf("len(Tags) = %d, want 3", len(got.Tags))
	}
	if got.Tags[0].ID != tagPromo.ID || got.Tags[0].LinkCount != 2 || got.Tags[0].ActiveLinkCount != 1 || got.Tags[0].Clicks != 14 || got.Tags[0].PreviousClicks != 5 {
		t.Errorf("Tags[0] (Promo) = %+v", got.Tags[0])
	}
	if got.Tags[1].ID != tagSocial.ID || got.Tags[1].LinkCount != 1 || got.Tags[1].Clicks != 14 {
		t.Errorf("Tags[1] (Social) = %+v", got.Tags[1])
	}
	if got.Tags[2].ID != tagUnused.ID || got.Tags[2].LinkCount != 0 || got.Tags[2].Clicks != 0 {
		t.Errorf("Tags[2] (Unused) = %+v", got.Tags[2])
	}
	// 未打标短链：l2 (active) + lExpired (expired) + lBanned (banned) => LinkCount=3, ActiveLinkCount=1, Clicks=2, PreviousClicks=2。
	if got.Untagged.LinkCount != 3 || got.Untagged.ActiveLinkCount != 1 || got.Untagged.Clicks != 2 || got.Untagged.PreviousClicks != 2 {
		t.Errorf("Untagged = %+v, want count=3 active=1 clicks=2 prev=2", got.Untagged)
	}
}

func TestOrgOverviewEmptyTenant(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	got, err := store.OrgOverview(ctx, tenantID, link.OrgOverviewOptions{Days: 30, Now: now})
	if err != nil {
		t.Fatalf("OrgOverview empty: %v", err)
	}
	if got.Days != 30 || len(got.Daily) != 30 {
		t.Fatalf("days/daily = %d/%d, want 30/30", got.Days, len(got.Daily))
	}
	if got.Summary.Clicks != 0 || got.Summary.TotalLinks != 0 || got.Summary.ClicksChangePct != nil {
		t.Errorf("summary = %+v, want zeroed summary with nil change pct", got.Summary)
	}
	if len(got.TopLinks) != 0 || len(got.Tags) != 0 || got.Untagged.LinkCount != 0 {
		t.Errorf("expected empty top links/tags/untagged, got %d/%d/%+v", len(got.TopLinks), len(got.Tags), got.Untagged)
	}
}

func TestOrgOverviewAnalyticsDisabled(t *testing.T) {
	store, tenantID := newTestStoreWithOptions(t, WithAnalytics(false))
	ctx := testAuditCtx(context.Background())

	if _, err := store.OrgOverview(ctx, tenantID, link.OrgOverviewOptions{Days: 7}); !errors.Is(err, link.ErrAnalyticsDisabled) {
		t.Fatalf("OrgOverview with analytics disabled err = %v, want ErrAnalyticsDisabled", err)
	}
}

func TestOrgOverviewInvalidArgsAndMissingTenant(t *testing.T) {
	enabledStore, enabledTenant := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	if _, err := enabledStore.OrgOverview(ctx, enabledTenant, link.OrgOverviewOptions{Days: 14}); err == nil {
		t.Fatal("expected ValidationError for days=14")
	} else {
		var verr *link.ValidationError
		if !errors.As(err, &verr) || verr.Field != "days" {
			t.Fatalf("err = %v, want *link.ValidationError{Field: days}", err)
		}
	}
	if _, err := enabledStore.OrgOverview(ctx, 999999, link.OrgOverviewOptions{Days: 7}); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Fatalf("missing tenant err = %v, want ErrOrgNotFound", err)
	}
}

func TestOrgOverviewExplainPlansOnSyntheticData(t *testing.T) {
	store, tenantA := newTestStore(t)
	tenantB := insertTenant(t, store, "noise-tenant")
	ctx := testAuditCtx(context.Background())
	// LIFO：在 newTestStore 注册的 release/db.Close 之前清空合成大数据集，避免残留测试库。
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `TRUNCATE links, tags, link_tags, tenants, link_clicks_daily, link_dimension_daily, link_visitors_daily RESTART IDENTITY`)
	})

	// 确保当月与上月日统计分区就绪。
	now := time.Now().UTC()
	if _, err := store.EnsureStatsPartitions(ctx, now.AddDate(0, -1, 0), 3); err != nil {
		t.Fatalf("EnsureStatsPartitions: %v", err)
	}

	// 构造多租户合成数据集（tenantA 50 条 vs tenantB 1500 条，约 3.2% 选择性），贴近真实多租户索引选择条件。
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO tags (tenant_id, name, color)
SELECT $1, 'tag-' || i, 'mint' FROM generate_series(1, 8) AS i`, tenantA); err != nil {
		t.Fatalf("seed tagsA: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO tags (tenant_id, name, color)
SELECT $1, 'other-tag-' || i, 'slate' FROM generate_series(1, 200) AS i`, tenantB); err != nil {
		t.Fatalf("seed tagsB: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO links (code, url, title, tenant_id, clicks)
SELECT 'cA' || lpad(i::text, 6, '0'), 'https://example.com/' || i, 'Link ' || i, $1, (i * 10)::bigint
FROM generate_series(1, 50) AS i`, tenantA); err != nil {
		t.Fatalf("seed tenantA links: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO links (code, url, title, tenant_id, clicks)
SELECT 'cB' || lpad(i::text, 6, '0'), 'https://other.example/' || i, 'Other ' || i, $1, (i * 5)::bigint
FROM generate_series(1, 1500) AS i`, tenantB); err != nil {
		t.Fatalf("seed tenantB links: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO link_tags (tenant_id, link_id, tag_id)
SELECT $1, l.id, t.id
FROM links l
JOIN tags t ON t.tenant_id = $1 AND ((l.id % 8) + 1) = (right(t.name, 1))::int
WHERE l.tenant_id = $1 AND l.id % 5 <> 0`, tenantA); err != nil {
		t.Fatalf("seed link_tags: %v", err)
	}

	today := link.DayStart(now)
	from30 := today.AddDate(0, 0, -29)
	prevFrom30 := today.AddDate(0, 0, -59)
	startKey := link.DayKey(prevFrom30)
	fromKey := link.DayKey(from30)
	toKey := link.DayKey(today)

	if _, err := store.db.ExecContext(ctx, `
INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks, bot_clicks)
SELECT l.tenant_id, l.id, d::date, 25, 3
FROM links l
CROSS JOIN generate_series($1::date, $2::date, interval '2 day') AS d`, startKey, toKey); err != nil {
		t.Fatalf("seed link_clicks_daily: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO link_dimension_daily (link_id, day, dimension, value, clicks)
SELECT l.id, d::date, dim.dimension, dim.value, 10
FROM links l
CROSS JOIN generate_series($1::date, $2::date, interval '6 day') AS d
CROSS JOIN (VALUES
    ('referrer', 'news.ycombinator.com'),
    ('device', 'desktop'),
    ('browser', 'chrome'),
    ('os', 'macos'),
    ('country', 'US'),
    ('trigger', 'click')
) AS dim(dimension, value)`, startKey, toKey); err != nil {
		t.Fatalf("seed link_dimension_daily: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO link_visitors_daily (link_id, day, visitor_hash)
SELECT l.id, d::date, decode(md5(l.id::text || '-' || d::text), 'hex')
FROM links l
CROSS JOIN generate_series($1::date, $2::date, interval '4 day') AS d`, startKey, toKey); err != nil {
		t.Fatalf("seed link_visitors_daily: %v", err)
	}

	if _, err := store.db.ExecContext(ctx, `ANALYZE tenants, links, tags, link_tags, link_clicks_daily, link_dimension_daily, link_visitors_daily`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}

	err := store.withTenantTx(ctx, tenantA, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	}, func(tx *sql.Tx) error {
		cases := []struct {
			name    string
			sqlText string
			args    []any
			wantIdx string
		}{
			{
				name:    "overviewSummaryAndQuota",
				sqlText: overviewSummaryAndQuotaSQL,
				args:    []any{tenantA, now},
				wantIdx: "idx_links_tenant_",
			},
			{
				name:    "overviewDailyTrend",
				sqlText: overviewDailyTrendSQL,
				args:    []any{startKey, toKey, tenantA, int32(30), fromKey},
				wantIdx: "_tenant_id_day_clicks_link_id_idx",
			},
			{
				name:    "overviewDimensions",
				sqlText: overviewDimensionsSQL,
				args:    []any{tenantA, startKey, toKey, fromKey, int32(link.OverviewTopDimensionsLimit)},
				wantIdx: "_tenant_id_day_clicks_link_id_idx",
			},
			{
				name:    "overviewTopLinks",
				sqlText: overviewTopLinksSQL,
				args:    []any{fromKey, tenantA, startKey, toKey, int32(link.OverviewTopLinksLimit)},
				wantIdx: "_tenant_id_day_clicks_link_id_idx",
			},
			{
				name:    "overviewTagBreakdown",
				sqlText: overviewTagBreakdownSQL,
				args:    []any{fromKey, tenantA, startKey, toKey, now, int32(link.OverviewTopTagsLimit)},
				wantIdx: "idx_link_tags_tenant_link_tag",
			},
		}

		for _, tc := range cases {
			plan := explainTxQuery(t, ctx, tx, tc.sqlText, tc.args...)
			t.Logf("EXPLAIN (%s):\n%s", tc.name, plan)
			if !strings.Contains(plan, tc.wantIdx) {
				t.Errorf("%s plan did not reference expected index %q", tc.name, tc.wantIdx)
			}
			if strings.Contains(plan, "_default") && strings.Contains(plan, "Seq Scan on link_clicks_daily_default") {
				t.Errorf("%s unexpectedly seq-scanned link_clicks_daily_default", tc.name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("explain tx: %v", err)
	}
}
