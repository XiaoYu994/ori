package linkpg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ori/internal/analytics"
	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/link/redirect"
)

func TestRecordClicksWritesAggregates(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	first := createLink(t, store, tenantID, "https://example.com/clicks-1")
	second := createLink(t, store, tenantID, "https://example.com/clicks-2")

	day1 := time.Date(2026, 11, 10, 12, 10, 0, 0, time.UTC)
	day2 := day1.AddDate(0, 0, 1)
	visitorA := []byte("0123456789abcdef")
	visitorB := []byte("fedcba9876543210")

	clicks := []click.Click{
		{
			LinkID: first.ID, At: day1, Referrer: "news.ycombinator.com",
			Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserChrome,
			Country: "US", Trigger: click.TriggerClick, VisitorHash: visitorA,
		},
		// 同一访客同一天重复访问：点击数加两次，访客只算一次。
		{
			LinkID: first.ID, At: day1.Add(time.Hour), Referrer: "news.ycombinator.com",
			Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserChrome,
			Country: "US", Trigger: click.TriggerQR, VisitorHash: visitorA,
		},
		{
			LinkID: first.ID, At: day1, Referrer: "example.com",
			Device: click.DeviceMobile, OS: click.OSIOS, Browser: click.BrowserWeChat,
			Country: "CN", Trigger: click.TriggerClick, VisitorHash: visitorB,
		},
		// Bot 流量：计入总点击、bot_clicks 与 device=bot，绝不计入访客表或人类分析维度。
		{
			LinkID: first.ID, At: day2, IsBot: true, Device: click.DeviceBot,
			Referrer: "spam.example", Country: "RU", OS: click.OSLinux, Browser: click.BrowserOther, Trigger: click.TriggerQR,
			VisitorHash: visitorA,
		},
		{
			LinkID: second.ID, At: day1, Referrer: click.ReferrerOther,
			Device: click.DeviceOther, OS: click.OSOther, Browser: click.BrowserOther,
			Country: click.CountryUnknown, Trigger: click.TriggerClick,
		},
		// 已删除或不存在的链接不产生统计行。
		{
			LinkID: 999_999, At: day1, Referrer: "gone.example",
			Device: click.DeviceDesktop, OS: click.OSLinux, Browser: click.BrowserFirefox,
		},
	}
	if err := store.RecordClicks(ctx, clicks); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	assertLinkClicks(t, store, first.ID, 4)
	assertLinkClicks(t, store, second.ID, 1)
	assertLinkLastClickedAt(t, store, first.ID, day2)
	assertLinkLastClickedAt(t, store, second.ID, day1)

	assertDailyClicks(t, store, first.ID, "2026-11-10", 3, 0)
	assertDailyClicks(t, store, first.ID, "2026-11-11", 1, 1)
	assertDailyClicks(t, store, second.ID, "2026-11-10", 1, 0)

	assertHourlyClicks(t, store, first.ID, day1, 2, 0)
	assertHourlyClicks(t, store, first.ID, day1.Add(time.Hour), 1, 0)
	assertHourlyClicks(t, store, first.ID, day2, 1, 1)

	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionReferrer, "news.ycombinator.com", 2)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionReferrer, "example.com", 1)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionDevice, click.DeviceDesktop, 2)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionDevice, click.DeviceMobile, 1)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionOS, click.OSWindows, 2)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionOS, click.OSIOS, 1)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionBrowser, click.BrowserChrome, 2)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionBrowser, click.BrowserWeChat, 1)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionCountry, "US", 2)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionCountry, "CN", 1)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionTrigger, click.TriggerClick, 2)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionTrigger, click.TriggerQR, 1)
	assertDimensionClicks(t, store, first.ID, "2026-11-11", click.DimensionDevice, click.DeviceBot, 1)

	// day2 只有 Bot 点击：不能写入 referrer 等人类维度，也不能写访客表。
	var botHumanDimRows int
	if err := store.db.QueryRow(`
SELECT count(*) FROM link_dimension_daily
WHERE link_id = $1 AND day = '2026-11-11' AND dimension <> 'device'`, first.ID).Scan(&botHumanDimRows); err != nil {
		t.Fatalf("count bot human dimension rows: %v", err)
	}
	if botHumanDimRows != 0 {
		t.Errorf("bot human dimension rows on 2026-11-11 = %d, want 0", botHumanDimRows)
	}

	assertVisitorRows(t, store, first.ID, "2026-11-10", 2)
	assertVisitorRows(t, store, first.ID, "2026-11-11", 0)
	assertVisitorRows(t, store, second.ID, "2026-11-10", 0)
	assertLinkUV(t, store, first.ID, 2)
	assertLinkUV(t, store, second.ID, 0)
	assertDailyUV(t, store, first.ID, "2026-11-10", 2)
	assertDailyUV(t, store, first.ID, "2026-11-11", 0)

	// 第二批继续累加，不覆盖已有行；同天重复访客不重复累加 UV，跨天同一访客计入新一天 UV。
	if err := store.RecordClicks(ctx, []click.Click{
		{
			LinkID: first.ID, At: day1, Referrer: "news.ycombinator.com",
			Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserChrome,
			Country: "US", Trigger: click.TriggerClick, VisitorHash: visitorA,
		},
		{
			LinkID: first.ID, At: day2, Referrer: "news.ycombinator.com",
			Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserChrome,
			Country: "US", Trigger: click.TriggerClick, VisitorHash: visitorA,
		},
	}); err != nil {
		t.Fatalf("second RecordClicks: %v", err)
	}
	assertLinkClicks(t, store, first.ID, 6)
	assertLinkUV(t, store, first.ID, 3)
	assertDailyClicks(t, store, first.ID, "2026-11-10", 4, 0)
	assertDailyUV(t, store, first.ID, "2026-11-10", 2)
	assertDailyUV(t, store, first.ID, "2026-11-11", 1)
	assertHourlyClicks(t, store, first.ID, day1, 3, 0)
	assertDimensionClicks(t, store, first.ID, "2026-11-10", click.DimensionReferrer, "news.ycombinator.com", 3)
	// 较早时间的新批次不得把 last_clicked_at 往回拨。
	assertLinkLastClickedAt(t, store, first.ID, day2)

	// 删除链接后，新批次由 JOIN links 过滤，不再写统计。
	if _, err := store.Delete(ctx, tenantID, second.Code, nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := store.RecordClicks(ctx, []click.Click{{
		LinkID: second.ID, At: day1, Referrer: "late.example",
		Device: click.DeviceDesktop, OS: click.OSLinux, Browser: click.BrowserFirefox,
	}}); err != nil {
		t.Fatalf("RecordClicks after delete: %v", err)
	}
	var lateRows int
	if err := store.db.QueryRow(`SELECT count(*) FROM link_dimension_daily WHERE link_id = $1 AND value = 'late.example'`, second.ID).Scan(&lateRows); err != nil {
		t.Fatalf("count deleted link late dimensions: %v", err)
	}
	if lateRows != 0 {
		t.Errorf("deleted link late dimension rows = %d, want 0", lateRows)
	}
	var lateTenantRows int
	if err := store.db.QueryRow(`SELECT count(*) FROM tenant_dimension_daily WHERE tenant_id = $1 AND value = 'late.example'`, tenantID).Scan(&lateTenantRows); err != nil {
		t.Fatalf("count deleted link late tenant dimensions: %v", err)
	}
	if lateTenantRows != 0 {
		t.Errorf("deleted link late tenant dimension rows = %d, want 0", lateTenantRows)
	}
	if _, err := analytics.NewStore(store.db).PurgeLinkStatsBatch(ctx, second.ID, 100); err != nil {
		t.Fatalf("PurgeLinkStatsBatch: %v", err)
	}
	for _, tbl := range []string{"link_clicks_daily", "link_clicks_hourly", "link_dimension_daily", "link_visitors_daily"} {
		var rows int
		if err := store.db.QueryRow(`SELECT count(*) FROM `+tbl+` WHERE link_id = $1`, second.ID).Scan(&rows); err != nil {
			t.Fatalf("count deleted link %s: %v", tbl, err)
		}
		if rows != 0 {
			t.Errorf("deleted link %s rows = %d, want 0", tbl, rows)
		}
	}
	// second 被回收后，其专有 country=unknown 行已从 tenant_dimension_daily 归零删除，而 first 的 country=US (3 次) 完好保留。
	var remainUnknown int
	if err := store.db.QueryRow(`SELECT count(*) FROM tenant_dimension_daily WHERE tenant_id = $1 AND dimension = 'country' AND value = 'unknown'`, tenantID).Scan(&remainUnknown); err != nil {
		t.Fatalf("count unknown country in tenant_dimension_daily: %v", err)
	}
	if remainUnknown != 0 {
		t.Errorf("purged second link country=unknown rows in tenant_dimension_daily = %d, want 0", remainUnknown)
	}
	var remainUS int64
	if err := store.db.QueryRow(`SELECT clicks FROM tenant_dimension_daily WHERE tenant_id = $1 AND day = '2026-11-10' AND dimension = 'country' AND value = 'US'`, tenantID).Scan(&remainUS); err != nil {
		t.Fatalf("select US clicks in tenant_dimension_daily: %v", err)
	}
	if remainUS != 3 {
		t.Errorf("first link country=US clicks in tenant_dimension_daily = %d, want 3", remainUS)
	}
}

func TestRecordClicksIgnoresInvalidDimensions(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	l := createLink(t, store, tenantID, "https://example.com/invalid")

	longValue := make([]byte, 256)
	for i := range longValue {
		longValue[i] = 'a'
	}
	if err := store.RecordClicks(ctx, []click.Click{{
		LinkID:      l.ID,
		At:          time.Now().UTC(),
		Referrer:    string(longValue),
		Device:      "",
		Browser:     click.BrowserChrome,
		VisitorHash: []byte("short"),
	}}); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	assertLinkClicks(t, store, l.ID, 1)
	var rows int
	if err := store.db.QueryRow(`SELECT count(*) FROM link_dimension_daily WHERE link_id = $1`, l.ID).Scan(&rows); err != nil {
		t.Fatalf("count dimensions: %v", err)
	}
	if rows != 1 {
		t.Errorf("dimension rows = %d, want 1 (only valid browser)", rows)
	}
	var visitors int
	if err := store.db.QueryRow(`SELECT count(*) FROM link_visitors_daily WHERE link_id = $1`, l.ID).Scan(&visitors); err != nil {
		t.Fatalf("count visitors: %v", err)
	}
	if visitors != 0 {
		t.Errorf("visitor rows = %d, want 0 for invalid hash", visitors)
	}
}

/*
TestRecordClicksAndDeleteDoNotDeadlock 覆盖已经复现的锁序交叉：
点击先锁日表、删除先锁 links 时，PostgreSQL 会回滚其中一方。
两边现在都先锁 links。并发跑多次，任何 deadlock detected 都算失败。
*/
func TestRecordClicksAndDeleteDoNotDeadlock(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	at := time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC)

	for round := 0; round < 30; round++ {
		created := createLink(t, store, tenantID, "https://example.com/deadlock")
		if err := store.RecordClicks(ctx, []click.Click{{
			LinkID: created.ID, At: at, Referrer: "example.com",
			Device: click.DeviceDesktop, OS: click.OSLinux, Browser: click.BrowserChrome,
			Country: "US", Trigger: click.TriggerClick,
		}}); err != nil {
			t.Fatalf("seed clicks: %v", err)
		}

		errCh := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			errCh <- store.RecordClicks(ctx, []click.Click{{
				LinkID: created.ID, At: at, Referrer: "example.com",
				Device: click.DeviceDesktop, OS: click.OSLinux, Browser: click.BrowserChrome,
				Country: "US", Trigger: click.TriggerClick,
			}})
		}()
		go func() {
			defer wg.Done()
			_, err := store.Delete(ctx, tenantID, created.Code, nil)
			if errors.Is(err, link.ErrNotFound) {
				err = nil
			}
			errCh <- err
		}()
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err == nil {
				continue
			}
			if strings.Contains(err.Error(), "deadlock detected") {
				t.Fatalf("round %d: deadlock: %v", round, err)
			}
			t.Fatalf("round %d: %v", round, err)
		}
	}
}

/*
TestConcurrentRecordClicksAccumulate 模拟两个 redirector 同时写同一批链接。
两边的批次互相排队，谁也不能盖掉对方的计数：ON CONFLICT 是累加，不是覆盖。
*/
func TestConcurrentRecordClicksAccumulate(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	at := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
	const (
		writers = 2
		batches = 15
	)

	var clicks []click.Click
	for range 6 {
		created := createLink(t, store, tenantID, "https://example.com/batch")
		clicks = append(clicks, click.Click{
			LinkID: created.ID, At: at, Referrer: "example.com",
			Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserChrome,
			Country: "US", Trigger: click.TriggerClick,
		})
	}

	errCh := make(chan error, writers)
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range batches {
				if err := store.RecordClicks(ctx, clicks); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	const want = writers * batches
	for _, c := range clicks {
		assertLinkClicks(t, store, c.LinkID, want)
		assertDailyClicks(t, store, c.LinkID, "2026-11-16", want, 0)
		assertHourlyClicks(t, store, c.LinkID, at, want, 0)
		assertDimensionClicks(t, store, c.LinkID, "2026-11-16", click.DimensionDevice, click.DeviceDesktop, want)
	}
}

func TestRecordClicksClampsFarFutureTimestamp(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	created := createLink(t, store, tenantID, "https://example.com/future-clamp")

	var dbNow time.Time
	if err := store.db.QueryRowContext(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		t.Fatalf("select now(): %v", err)
	}
	dbNow = dbNow.UTC()
	farFuture := dbNow.AddDate(0, 6, 0)

	clicks := []click.Click{
		{
			LinkID: created.ID, At: dbNow, Referrer: click.ReferrerDirect,
			Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserChrome,
			Country: "US", Trigger: click.TriggerClick,
		},
		{
			LinkID: created.ID, At: farFuture, Referrer: click.ReferrerDirect,
			Device: click.DeviceDesktop, OS: click.OSWindows, Browser: click.BrowserChrome,
			Country: "US", Trigger: click.TriggerClick,
		},
	}
	if err := store.RecordClicks(ctx, clicks); err != nil {
		t.Fatalf("RecordClicks with future timestamp: %v", err)
	}

	assertLinkClicks(t, store, created.ID, 2)
	assertDailyClicks(t, store, created.ID, link.DayKey(dbNow), 2, 0)

	var futureRows int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM link_clicks_daily WHERE link_id = $1 AND day = $2::date`, created.ID, link.DayKey(farFuture)).Scan(&futureRows); err != nil {
		t.Fatalf("check future rows: %v", err)
	}
	if futureRows != 0 {
		t.Fatalf("future daily rows = %d, want 0", futureRows)
	}
}

func assertLinkClicks(t *testing.T, store *Store, id, want int64) {
	t.Helper()
	var got int64
	if err := store.db.QueryRow(`SELECT clicks FROM `+linksTable+` WHERE id = $1`, id).Scan(&got); err != nil {
		t.Fatalf("select clicks: %v", err)
	}
	if got != want {
		t.Errorf("links.clicks[%d] = %d, want %d", id, got, want)
	}
}

func assertLinkUV(t *testing.T, store *Store, id, want int64) {
	t.Helper()
	var got int64
	if err := store.db.QueryRow(`SELECT unique_visitors FROM `+linksTable+` WHERE id = $1`, id).Scan(&got); err != nil {
		t.Fatalf("select unique_visitors: %v", err)
	}
	if got != want {
		t.Errorf("links.unique_visitors[%d] = %d, want %d", id, got, want)
	}
}

func assertDailyUV(t *testing.T, store *Store, linkID int64, day string, want int64) {
	t.Helper()
	var got int64
	if err := store.db.QueryRow(`SELECT unique_visitors FROM link_clicks_daily WHERE link_id = $1 AND day = $2::date`, linkID, day).Scan(&got); err != nil {
		t.Fatalf("select daily unique_visitors: %v", err)
	}
	if got != want {
		t.Errorf("daily unique_visitors[%d %s] = %d, want %d", linkID, day, got, want)
	}
}

func assertLinkLastClickedAt(t *testing.T, store *Store, id int64, want time.Time) {
	t.Helper()
	var got sql.NullTime
	if err := store.db.QueryRow(`SELECT last_clicked_at FROM `+linksTable+` WHERE id = $1`, id).Scan(&got); err != nil {
		t.Fatalf("select last_clicked_at: %v", err)
	}
	if !got.Valid || !got.Time.UTC().Equal(want.UTC()) {
		t.Errorf("links.last_clicked_at[%d] = %v, want %v", id, got, want.UTC())
	}
}

func assertDailyClicks(t *testing.T, store *Store, linkID int64, day string, want, wantBot int64) {
	t.Helper()
	var got, gotBot int64
	err := store.db.QueryRow(`
SELECT clicks, bot_clicks FROM link_clicks_daily WHERE link_id = $1 AND day = $2::date`, linkID, day).Scan(&got, &gotBot)
	if err != nil {
		t.Fatalf("select daily clicks: %v", err)
	}
	if got != want || gotBot != wantBot {
		t.Errorf("daily clicks[%d %s] = (%d, bot=%d), want (%d, bot=%d)", linkID, day, got, gotBot, want, wantBot)
	}
}

func assertHourlyClicks(t *testing.T, store *Store, linkID int64, at time.Time, want, wantBot int64) {
	t.Helper()
	hour := link.HourStart(at)
	var got, gotBot int64
	err := store.db.QueryRow(`
SELECT clicks, bot_clicks FROM link_clicks_hourly WHERE link_id = $1 AND hour = $2`, linkID, hour).Scan(&got, &gotBot)
	if err != nil {
		t.Fatalf("select hourly clicks: %v", err)
	}
	if got != want || gotBot != wantBot {
		t.Errorf("hourly clicks[%d %s] = (%d, bot=%d), want (%d, bot=%d)", linkID, hour.Format(time.RFC3339), got, gotBot, want, wantBot)
	}
}

func assertDimensionClicks(t *testing.T, store *Store, linkID int64, day, dimension, value string, want int64) {
	t.Helper()
	var got int64
	err := store.db.QueryRow(`
SELECT clicks FROM link_dimension_daily
WHERE link_id = $1 AND day = $2::date AND dimension = $3 AND value = $4`,
		linkID, day, dimension, value).Scan(&got)
	if err != nil {
		t.Fatalf("select dimension clicks: %v", err)
	}
	if got != want {
		t.Errorf("dimension[%d %s %s=%s] = %d, want %d", linkID, day, dimension, value, got, want)
	}
}

func assertVisitorRows(t *testing.T, store *Store, linkID int64, day string, want int) {
	t.Helper()
	var got int
	err := store.db.QueryRow(`
SELECT count(*) FROM link_visitors_daily WHERE link_id = $1 AND day = $2::date`, linkID, day).Scan(&got)
	if err != nil {
		t.Fatalf("count visitor rows: %v", err)
	}
	if got != want {
		t.Errorf("visitor rows[%d %s] = %d, want %d", linkID, day, got, want)
	}
}

func benchClicks(ids []int64, batch int) []click.Click {
	at := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	referrers := []string{"news.ycombinator.com", "example.com", click.ReferrerDirect}
	devices := []string{click.DeviceDesktop, click.DeviceMobile}
	oses := []string{click.OSWindows, click.OSIOS}
	browsers := []string{click.BrowserChrome, click.BrowserSafari}
	countries := []string{"US", "CN", "JP"}
	triggers := []string{click.TriggerClick, click.TriggerQR}
	clicks := make([]click.Click, 0, batch)
	for i := range batch {
		clicks = append(clicks, click.Click{
			LinkID:      ids[i%len(ids)],
			At:          at,
			Referrer:    referrers[i%len(referrers)],
			Device:      devices[i%len(devices)],
			OS:          oses[i%len(oses)],
			Browser:     browsers[i%len(browsers)],
			Country:     countries[i%len(countries)],
			Trigger:     triggers[i%len(triggers)],
			VisitorHash: fmt.Appendf(nil, "visitor-%08d", i),
		})
	}
	return clicks
}

/*
BenchmarkRecordClicks 量一批 100 条点击写进真实数据库要多久（50 条链接热分布）。
Recorder 只有一个 goroutine 同步写，所以 100 除以这里的每批耗时，
就是单个写入者每秒能写出的点击数上限。没有 TEST_DATABASE_URL 时跳过。
*/
func BenchmarkRecordClicks(b *testing.B) {
	store, tenantID := newTestStore(b)
	ids := make([]int64, 50)
	for i := range ids {
		ids[i] = createLink(b, store, tenantID, fmt.Sprintf("https://example.com/bench-%d", i)).ID
	}
	clicks := benchClicks(ids, 100)
	ctx := testAuditCtx(context.Background())
	b.ReportAllocs()
	for b.Loop() {
		if err := store.RecordClicks(ctx, clicks); err != nil {
			b.Fatalf("RecordClicks: %v", err)
		}
	}
}

/*
BenchmarkRecordClicksLongTail 量一批 100 条点击均匀分散在 100 条不同链接上的长尾最坏写入耗时。
*/
func BenchmarkRecordClicksLongTail(b *testing.B) {
	store, tenantID := newTestStore(b)
	ids := make([]int64, 100)
	for i := range ids {
		ids[i] = createLink(b, store, tenantID, fmt.Sprintf("https://example.com/bench-lt-%d", i)).ID
	}
	clicks := benchClicks(ids, 100)
	ctx := testAuditCtx(context.Background())
	b.ReportAllocs()
	for b.Loop() {
		if err := store.RecordClicks(ctx, clicks); err != nil {
			b.Fatalf("RecordClicks: %v", err)
		}
	}
}

func benchMixedClicks(hotIDs, tailIDs []int64, batch int) []click.Click {
	hotCount := batch * 4 / 5
	clicks := benchClicks(hotIDs, hotCount)
	tail := benchClicks(tailIDs, batch-hotCount)
	return append(clicks, tail...)
}

/*
BenchmarkRecordClicksBatchSizes 对比不同批大小（100/500/1000/2000）在热链、80/20 混流与纯长尾下的单次落库耗时与吞吐上限。
*/
func BenchmarkRecordClicksBatchSizes(b *testing.B) {
	store, tenantID := newTestStore(b)
	if _, err := store.db.Exec(`UPDATE tenants SET link_quota = 1000 WHERE id = $1`, tenantID); err != nil {
		b.Fatalf("update quota: %v", err)
	}
	allIDs := make([]int64, 500)
	for i := range allIDs {
		allIDs[i] = createLink(b, store, tenantID, fmt.Sprintf("https://example.com/bench-bs-%d", i)).ID
	}
	hotIDs := allIDs[:50]
	tailIDs := allIDs[50:]
	ctx := testAuditCtx(context.Background())

	distributions := []struct {
		name  string
		build func(size int) []click.Click
	}{
		{name: "hot50", build: func(size int) []click.Click { return benchClicks(hotIDs, size) }},
		{name: "mixed_80_20", build: func(size int) []click.Click { return benchMixedClicks(hotIDs, tailIDs, size) }},
		{name: "longtail", build: func(size int) []click.Click { return benchClicks(allIDs, size) }},
	}
	sizes := []int{100, 500, 1000, 2000}

	for _, dist := range distributions {
		for _, size := range sizes {
			clicks := dist.build(size)
			b.Run(fmt.Sprintf("%s/batch_%d", dist.name, size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if err := store.RecordClicks(ctx, clicks); err != nil {
						b.Fatalf("RecordClicks: %v", err)
					}
				}
				if elapsed := b.Elapsed(); elapsed > 0 {
					b.ReportMetric(float64(size)*float64(b.N)/elapsed.Seconds(), "clicks/s")
				}
			})
		}
	}
}

/*
BenchmarkRecordClicksShardsAndAsyncCommit 对比单写入者同步提交与 LinkID 分片并行 + 事务级异步提交在真实 PG 上的吞吐倍数。
*/
func BenchmarkRecordClicksShardsAndAsyncCommit(b *testing.B) {
	store, tenantID := newTestStore(b)
	if _, err := store.db.Exec(`UPDATE tenants SET link_quota = 1000 WHERE id = $1`, tenantID); err != nil {
		b.Fatalf("update quota: %v", err)
	}
	allIDs := make([]int64, 500)
	for i := range allIDs {
		allIDs[i] = createLink(b, store, tenantID, fmt.Sprintf("https://example.com/bench-sh-%d", i)).ID
	}
	hotIDs := allIDs[:50]
	tailIDs := allIDs[50:]
	ctx := context.Background()

	const (
		batchSize   = 1000
		totalStream = 8000
	)
	stream := benchMixedClicks(hotIDs, tailIDs, totalStream)

	modes := []struct {
		name        string
		shards      int
		asyncCommit bool
	}{
		{name: "shards_1_sync", shards: 1, asyncCommit: false},
		{name: "shards_4_sync", shards: 4, asyncCommit: false},
		{name: "shards_4_async", shards: 4, asyncCommit: true},
	}

	for _, m := range modes {
		rs := redirect.NewStore(store.db, redirect.WithAsyncCommit(m.asyncCommit))
		buckets := make([][]click.Click, m.shards)
		for _, c := range stream {
			idx := int(uint64(c.LinkID) % uint64(m.shards))
			buckets[idx] = append(buckets[idx], c)
		}
		b.Run(m.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				errCh := make(chan error, m.shards)
				var wg sync.WaitGroup
				for s := range m.shards {
					wg.Add(1)
					go func(items []click.Click) {
						defer wg.Done()
						for off := 0; off < len(items); off += batchSize {
							end := min(off+batchSize, len(items))
							if err := rs.RecordClicks(ctx, items[off:end]); err != nil {
								errCh <- err
								return
							}
						}
					}(buckets[s])
				}
				wg.Wait()
				close(errCh)
				if err := <-errCh; err != nil {
					b.Fatalf("RecordClicks: %v", err)
				}
			}
			if elapsed := b.Elapsed(); elapsed > 0 {
				b.ReportMetric(float64(totalStream)*float64(b.N)/elapsed.Seconds(), "clicks/s")
			}
		})
	}
}
