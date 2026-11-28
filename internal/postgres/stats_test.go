package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"shortlink/internal/click"
	"shortlink/internal/link"
)

func TestStatsAggregates(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	otherTenant := insertTenant(t, store, "other")

	l := createLink(t, store, tenantID, "https://example.com/stats")
	day1 := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	visitorA := []byte("0123456789abcdef")
	visitorB := []byte("fedcba9876543210")

	clicks := []click.Click{
		{
			LinkID: l.ID, At: day1, Referrer: "a.example", Device: click.DeviceMobile,
			OS: click.OSIOS, Browser: click.BrowserWeChat, Country: "CN", Trigger: click.TriggerQR,
			VisitorHash: visitorA,
		},
		{
			LinkID: l.ID, At: day1, Referrer: "a.example", Device: click.DeviceMobile,
			OS: click.OSAndroid, Browser: click.BrowserChrome, Country: "US", Trigger: click.TriggerClick,
			VisitorHash: visitorB,
		},
		{
			LinkID: l.ID, At: day1, Referrer: "b.example", Device: click.DeviceDesktop,
			OS: click.OSMacOS, Browser: click.BrowserSafari, Country: "US", Trigger: click.TriggerClick,
			VisitorHash: visitorA,
		},
		{
			LinkID: l.ID, At: day2, IsBot: true, Device: click.DeviceBot,
			Referrer: "b.example", VisitorHash: visitorA,
		},
		{
			LinkID: l.ID, At: day2, IsBot: true, Device: click.DeviceBot,
			Referrer: "b.example", VisitorHash: visitorA,
		},
	}
	if err := store.RecordClicks(ctx, clicks); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	from := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	stats, err := store.Stats(ctx, tenantID, l.Code, link.StatsOptions{
		From:        from,
		To:          to,
		Granularity: link.StatsGranularityDay,
	})
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Granularity != link.StatsGranularityDay || stats.TotalClicks != 5 || stats.RangeClicks != 5 || stats.RangeBotClicks != 2 {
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

	// 其他租户和不存在的短码都返回 ErrNotFound。
	if _, err := store.Stats(ctx, otherTenant, l.Code, link.StatsOptions{From: from, To: to}); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("other tenant error = %v, want ErrNotFound", err)
	}
	if _, err := store.Stats(ctx, tenantID, "missing1", link.StatsOptions{From: from, To: to}); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("missing link error = %v, want ErrNotFound", err)
	}

	// 时间范围外没有行，统计仍返回链接的终身累计与最后点击时间。
	empty, err := store.Stats(ctx, tenantID, l.Code, link.StatsOptions{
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
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	l := createLink(t, store, tenantID, "https://example.com/hourly")
	h1 := time.Date(2026, 11, 8, 22, 15, 0, 0, time.UTC)
	h2 := time.Date(2026, 11, 9, 1, 40, 0, 0, time.UTC)
	outOfWindow := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	visitor := []byte("0123456789abcdef")

	if err := store.RecordClicks(ctx, []click.Click{
		{
			LinkID: l.ID, At: outOfWindow, Referrer: "early.example", Device: click.DeviceDesktop,
			OS: click.OSLinux, Browser: click.BrowserFirefox, Country: "DE", Trigger: click.TriggerClick,
		},
		{
			LinkID: l.ID, At: h1, Referrer: "news.ycombinator.com", Device: click.DeviceMobile,
			OS: click.OSIOS, Browser: click.BrowserWeChat, Country: "CN", Trigger: click.TriggerQR,
			VisitorHash: visitor,
		},
		{
			LinkID: l.ID, At: h2, IsBot: true, Device: click.DeviceBot,
		},
	}); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	from := time.Date(2026, 11, 8, 20, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 9, 3, 0, 0, 0, time.UTC)
	stats, err := store.Stats(ctx, tenantID, l.Code, link.StatsOptions{
		From:        from,
		To:          to,
		Granularity: link.StatsGranularityHour,
	})
	if err != nil {
		t.Fatalf("Stats hour: %v", err)
	}
	if stats.Granularity != link.StatsGranularityHour || stats.TotalClicks != 3 || stats.RangeClicks != 2 || stats.RangeBotClicks != 1 {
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
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	l := createLink(t, store, tenantID, "https://example.com/top")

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
				LinkID: l.ID, At: day, Referrer: referrer,
				Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserChrome,
			})
		}
	}
	if err := store.RecordClicks(ctx, clicks); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	stats, err := store.Stats(ctx, tenantID, l.Code, link.StatsOptions{From: day, To: day})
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
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	l := createLink(t, store, tenantID, "https://example.com/expired-stats")

	day := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	if err := store.RecordClicks(ctx, []click.Click{{
		LinkID: l.ID, At: day, Referrer: "example.com",
		Device: click.DeviceDesktop, OS: click.OSMacOS, Browser: click.BrowserSafari,
	}}); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}
	if _, err := store.db.Exec(`UPDATE `+linksTable+` SET expires_at = now() - interval '1 minute' WHERE id = $1`, l.ID); err != nil {
		t.Fatalf("expire link: %v", err)
	}

	stats, err := store.Stats(ctx, tenantID, l.Code, link.StatsOptions{From: day, To: day})
	if err != nil {
		t.Fatalf("Stats expired link: %v", err)
	}
	if stats.TotalClicks != 1 || stats.RangeClicks != 1 {
		t.Errorf("total/range = %d/%d, want 1/1", stats.TotalClicks, stats.RangeClicks)
	}
}
