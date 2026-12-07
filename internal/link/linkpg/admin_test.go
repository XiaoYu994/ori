package linkpg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"ori/internal/analytics"
	"ori/internal/analytics/click"
	"ori/internal/audit"
	"ori/internal/link"
	"ori/internal/platform/job"
)

func insertTenant(t *testing.T, store *Store, name string) int64 {
	t.Helper()
	var id int64
	if err := store.db.QueryRow(`INSERT INTO tenants (name) VALUES ($1) RETURNING id`, name).Scan(&id); err != nil {
		t.Fatalf("insert tenant %q: %v", name, err)
	}
	return id
}

func createLink(t testing.TB, store *Store, tenantID int64, rawURL string) *link.Link {
	t.Helper()
	l := mustLink(t, rawURL, tenantID)
	if err := store.Create(testAuditCtx(context.Background()), l); err != nil {
		t.Fatalf("Create: %v", err)
	}
	return l
}

func setClicks(t *testing.T, store *Store, id, clicks int64) {
	t.Helper()
	if _, err := store.db.Exec(`UPDATE `+linksTable+` SET clicks = $2 WHERE id = $1`, id, clicks); err != nil {
		t.Fatalf("set clicks: %v", err)
	}
}

func setUniqueVisitors(t *testing.T, store *Store, id, uv int64) {
	t.Helper()
	if _, err := store.db.Exec(`UPDATE `+linksTable+` SET unique_visitors = $2 WHERE id = $1`, id, uv); err != nil {
		t.Fatalf("set unique_visitors: %v", err)
	}
}

func setTodayClicks(t *testing.T, store *Store, tenantID, linkID, clicks int64) {
	t.Helper()
	if _, err := store.db.Exec(`
INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks)
VALUES ($1, $2, (now() AT TIME ZONE 'UTC')::date, $3)`, tenantID, linkID, clicks); err != nil {
		t.Fatalf("set today clicks: %v", err)
	}
}

func TestAdminGetForTenant(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	otherTenant := insertTenant(t, store, "other")

	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	l, err := link.NewLink("https://example.com/tenant", &expires)
	if err != nil {
		t.Fatalf("NewLink: %v", err)
	}
	l.TenantID = tenantID
	if err := store.Create(ctx, l); err != nil {
		t.Fatalf("Create: %v", err)
	}
	setClicks(t, store, l.ID, 9)
	setUniqueVisitors(t, store, l.ID, 5)
	setTodayClicks(t, store, tenantID, l.ID, 2)

	got, err := store.GetForTenant(ctx, tenantID, l.Code, nil)
	if err != nil {
		t.Fatalf("GetForTenant: %v", err)
	}
	if got.ID != l.ID || got.Clicks != 9 || got.UniqueVisitors != 5 || got.ClicksToday != 2 || got.ExpiresAt == nil {
		t.Errorf("GetForTenant = %+v, want link 9 clicks, 5 uv, 2 today, expiry", got)
	}

	if _, err := store.GetForTenant(ctx, otherTenant, l.Code, nil); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("other tenant error = %v, want ErrNotFound", err)
	}

	// 过期链接在管理视角仍然可见，跳转视角查不到。
	if _, err := store.db.Exec(`UPDATE `+linksTable+` SET expires_at = now() - interval '1 minute' WHERE id = $1`, l.ID); err != nil {
		t.Fatalf("expire link: %v", err)
	}
	if _, err := store.GetForTenant(ctx, tenantID, l.Code, nil); err != nil {
		t.Errorf("GetForTenant expired link: %v", err)
	}
	if _, err := store.GetByHostCode(ctx, "", l.Code); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("GetByHostCode expired link error = %v, want ErrNotFound", err)
	}
}

func TestAdminListSortAndCursor(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	otherTenant := insertTenant(t, store, "other")

	first := createLink(t, store, tenantID, "https://example.com/1")
	second := createLink(t, store, tenantID, "https://example.com/2")
	third := createLink(t, store, tenantID, "https://example.com/3")
	createLink(t, store, otherTenant, "https://example.com/other")

	setClicks(t, store, first.ID, 5)
	setClicks(t, store, second.ID, 30)
	setClicks(t, store, third.ID, 10)
	setUniqueVisitors(t, store, first.ID, 20)
	setUniqueVisitors(t, store, second.ID, 4)
	setUniqueVisitors(t, store, third.ID, 12)
	setTodayClicks(t, store, tenantID, first.ID, 1)
	setTodayClicks(t, store, tenantID, second.ID, 7)
	setTodayClicks(t, store, tenantID, third.ID, 3)

	// 默认按 id 降序，游标稳定。
	page1, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 2, Sort: link.SortID})
	if err != nil {
		t.Fatalf("List id page 1: %v", err)
	}
	if len(page1) != 2 || page1[0].ID != third.ID || page1[1].ID != second.ID {
		t.Fatalf("id page 1 = %+v, want IDs %d,%d", page1, third.ID, second.ID)
	}
	page2, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 2, Sort: link.SortID,
		Cursor: &link.ListCursor{ID: page1[1].ID},
	})
	if err != nil {
		t.Fatalf("List id page 2: %v", err)
	}
	if len(page2) != 1 || page2[0].ID != first.ID {
		t.Fatalf("id page 2 = %+v, want ID %d", page2, first.ID)
	}

	// 历史累计排序。
	byClicks, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortClicks})
	if err != nil {
		t.Fatalf("List clicks: %v", err)
	}
	if len(byClicks) != 3 || byClicks[0].ID != second.ID || byClicks[1].ID != third.ID || byClicks[2].ID != first.ID {
		t.Fatalf("clicks order = %+v, want IDs %d,%d,%d", byClicks, second.ID, third.ID, first.ID)
	}
	if byClicks[1].ClicksToday != 3 {
		t.Errorf("ClicksToday = %d, want 3", byClicks[1].ClicksToday)
	}
	// 用真实的 (clicks, id) 游标翻页。
	byClicksPage1, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 1, Sort: link.SortClicks})
	if err != nil {
		t.Fatalf("List clicks page 1: %v", err)
	}
	byClicksPage2, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 2, Sort: link.SortClicks,
		Cursor: &link.ListCursor{ID: byClicksPage1[0].ID, Clicks: byClicksPage1[0].Clicks},
	})
	if err != nil {
		t.Fatalf("List clicks page 2: %v", err)
	}
	if len(byClicksPage2) != 2 || byClicksPage2[0].ID != third.ID || byClicksPage2[1].ID != first.ID {
		t.Fatalf("clicks page 2 = %+v, want IDs %d,%d", byClicksPage2, third.ID, first.ID)
	}

	// 今日排序。
	byToday, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortClicksToday})
	if err != nil {
		t.Fatalf("List clicks_today: %v", err)
	}
	if len(byToday) != 3 || byToday[0].ID != second.ID || byToday[1].ID != third.ID || byToday[2].ID != first.ID {
		t.Fatalf("clicks_today order = %+v, want IDs %d,%d,%d", byToday, second.ID, third.ID, first.ID)
	}
	todayPage2, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 2, Sort: link.SortClicksToday,
		Cursor: &link.ListCursor{ID: byToday[1].ID, ClicksToday: byToday[1].ClicksToday},
	})
	if err != nil {
		t.Fatalf("List clicks_today page 2: %v", err)
	}
	if len(todayPage2) != 1 || todayPage2[0].ID != first.ID {
		t.Fatalf("clicks_today page 2 = %+v, want ID %d", todayPage2, first.ID)
	}

	// 按累计访客数排序与游标翻页。
	byUV, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortUniqueVisitors})
	if err != nil {
		t.Fatalf("List unique_visitors: %v", err)
	}
	if len(byUV) != 3 || byUV[0].ID != first.ID || byUV[1].ID != third.ID || byUV[2].ID != second.ID {
		t.Fatalf("uv order = %+v, want IDs %d,%d,%d", byUV, first.ID, third.ID, second.ID)
	}
	uvPage2, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 2, Sort: link.SortUniqueVisitors,
		Cursor: &link.ListCursor{ID: byUV[0].ID, UniqueVisitors: byUV[0].UniqueVisitors},
	})
	if err != nil {
		t.Fatalf("List unique_visitors page 2: %v", err)
	}
	if len(uvPage2) != 2 || uvPage2[0].ID != third.ID || uvPage2[1].ID != second.ID {
		t.Fatalf("uv page 2 = %+v, want IDs %d,%d", uvPage2, third.ID, second.ID)
	}
}

/*
TestAdminListClicksTodayMixedZeroPagination 验证两段式今日点击排序：
覆盖同点击数按 id 降序消歧、同一页跨「今日有点击 -> 今日 0 点击」边界，以及纯 0 点击段继续翻页。
*/
func TestAdminListClicksTodayMixedZeroPagination(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	l1 := createLink(t, store, tenantID, "https://example.com/z1")
	l2 := createLink(t, store, tenantID, "https://example.com/c2")
	l3 := createLink(t, store, tenantID, "https://example.com/c3")
	l4 := createLink(t, store, tenantID, "https://example.com/z4")
	l5 := createLink(t, store, tenantID, "https://example.com/c5")
	l6 := createLink(t, store, tenantID, "https://example.com/z6")

	setTodayClicks(t, store, tenantID, l2.ID, 7)
	setTodayClicks(t, store, tenantID, l3.ID, 3)
	setTodayClicks(t, store, tenantID, l5.ID, 3)

	// 期望全量顺序：l2(7), l5(3), l3(3), l6(0), l4(0), l1(0)
	wantIDs := []int64{l2.ID, l5.ID, l3.ID, l6.ID, l4.ID, l1.ID}
	wantToday := []int64{7, 3, 3, 0, 0, 0}

	// 按每页 2 条翻完所有页：page1 纯有点击，page2 跨有点击与 0 点击，page3 纯 0 点击。
	var (
		gotIDs   []int64
		gotToday []int64
		cursor   *link.ListCursor
	)
	for range 4 {
		page, err := store.List(ctx, link.ListOptions{
			TenantID: tenantID, Limit: 2, Sort: link.SortClicksToday, Cursor: cursor,
		})
		if err != nil {
			t.Fatalf("List clicks_today cursor=%+v: %v", cursor, err)
		}
		if len(page) == 0 {
			break
		}
		for _, item := range page {
			gotIDs = append(gotIDs, item.ID)
			gotToday = append(gotToday, item.ClicksToday)
		}
		last := page[len(page)-1]
		cursor = &link.ListCursor{ID: last.ID, ClicksToday: last.ClicksToday}
	}

	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("collected %d links (%v), want %d (%v)", len(gotIDs), gotIDs, len(wantIDs), wantIDs)
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] || gotToday[i] != wantToday[i] {
			t.Errorf("pos %d = (id=%d today=%d), want (id=%d today=%d)",
				i, gotIDs[i], gotToday[i], wantIDs[i], wantToday[i])
		}
	}
}

func TestAdminUpdate(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	otherTenant := insertTenant(t, store, "other")

	future := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	l, err := link.NewLink("https://example.com/old", &future)
	if err != nil {
		t.Fatalf("NewLink: %v", err)
	}
	l.TenantID = tenantID
	if err := store.Create(ctx, l); err != nil {
		t.Fatalf("Create: %v", err)
	}

	newURL := "https://example.com/new"
	updated, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{URL: &newURL})
	if err != nil {
		t.Fatalf("Update URL: %v", err)
	}
	if updated.URL != newURL {
		t.Errorf("URL = %q, want %q", updated.URL, newURL)
	}
	if updated.ExpiresAt == nil || !updated.ExpiresAt.Equal(future) {
		t.Errorf("ExpiresAt = %v, want unchanged %v", updated.ExpiresAt, future)
	}

	cleared, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{ClearExpiresAt: true})
	if err != nil {
		t.Fatalf("Update clear expiry: %v", err)
	}
	if cleared.ExpiresAt != nil {
		t.Errorf("ExpiresAt = %v, want nil", cleared.ExpiresAt)
	}

	newFuture := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Microsecond)
	set, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{ExpiresAt: &newFuture})
	if err != nil {
		t.Fatalf("Update set expiry: %v", err)
	}
	if set.ExpiresAt == nil || !set.ExpiresAt.Equal(newFuture) {
		t.Errorf("ExpiresAt = %v, want %v", set.ExpiresAt, newFuture)
	}

	if _, err := store.Update(ctx, otherTenant, l.Code, nil, link.Update{URL: &newURL}); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("other tenant update error = %v, want ErrNotFound", err)
	}
	if _, err := store.Update(ctx, tenantID, "missing1", nil, link.Update{URL: &newURL}); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("missing update error = %v, want ErrNotFound", err)
	}

	// 验证 links.updated_at：元数据修改与状态切换推进时间，点击计数更新与幂等封禁不改动。
	var beforeUpdated time.Time
	if _, err := store.db.ExecContext(ctx, `UPDATE links SET updated_at = now() - interval '1 hour' WHERE id = $1`, l.ID); err != nil {
		t.Fatalf("backdate updated_at: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT updated_at FROM links WHERE id = $1`, l.ID).Scan(&beforeUpdated); err != nil {
		t.Fatalf("read backdated updated_at: %v", err)
	}
	if err := store.RecordClicks(ctx, []click.Click{{LinkID: l.ID, At: time.Now().UTC(), Referrer: "direct", Device: click.DeviceDesktop, Browser: click.BrowserChrome}}); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}
	var afterClicks time.Time
	if err := store.db.QueryRowContext(ctx, `SELECT updated_at FROM links WHERE id = $1`, l.ID).Scan(&afterClicks); err != nil {
		t.Fatalf("read updated_at after clicks: %v", err)
	}
	if !afterClicks.Equal(beforeUpdated) {
		t.Errorf("RecordClicks changed updated_at: %v -> %v", beforeUpdated, afterClicks)
	}
	if _, err := store.Ban(ctx, "", l.Code, link.BanReasonSpam, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban: %v", err)
	}
	var afterBan time.Time
	if err := store.db.QueryRowContext(ctx, `SELECT updated_at FROM links WHERE id = $1`, l.ID).Scan(&afterBan); err != nil {
		t.Fatalf("read updated_at after ban: %v", err)
	}
	if !afterBan.After(beforeUpdated) {
		t.Errorf("Ban did not advance updated_at: before=%v after=%v", beforeUpdated, afterBan)
	}
	if _, err := store.Ban(ctx, "", l.Code, link.BanReasonPhishing, link.BanSourceRisk); err != nil {
		t.Fatalf("idempotent Ban: %v", err)
	}
	var afterIdempotentBan time.Time
	if err := store.db.QueryRowContext(ctx, `SELECT updated_at FROM links WHERE id = $1`, l.ID).Scan(&afterIdempotentBan); err != nil {
		t.Fatalf("read updated_at after idempotent ban: %v", err)
	}
	if !afterIdempotentBan.Equal(afterBan) {
		t.Errorf("idempotent Ban changed updated_at: %v -> %v", afterBan, afterIdempotentBan)
	}
	if _, err := store.Unban(ctx, "", l.Code); err != nil {
		t.Fatalf("Unban: %v", err)
	}
	var afterUnban time.Time
	if err := store.db.QueryRowContext(ctx, `SELECT updated_at FROM links WHERE id = $1`, l.ID).Scan(&afterUnban); err != nil {
		t.Fatalf("read updated_at after unban: %v", err)
	}
	if afterUnban.Before(afterBan) {
		t.Errorf("Unban moved updated_at backwards: ban=%v unban=%v", afterBan, afterUnban)
	}
}

func TestAdminDeleteRemovesStats(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	otherTenant := insertTenant(t, store, "other")

	l := createLink(t, store, tenantID, "https://example.com/delete")
	day := time.Now().UTC()
	if err := store.RecordClicks(ctx, []click.Click{{
		LinkID: l.ID, At: day, Referrer: "example.com", Device: click.DeviceDesktop,
		OS: click.OSWindows, Browser: click.BrowserChrome, Country: "US", Trigger: click.TriggerClick,
		VisitorHash: []byte("0123456789abcdef"),
	}}); err != nil {
		t.Fatalf("RecordClicks: %v", err)
	}

	if _, err := store.Delete(ctx, otherTenant, l.Code, nil); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("other tenant delete error = %v, want ErrNotFound", err)
	}
	if _, err := store.Delete(ctx, tenantID, l.Code, nil); err != nil {
		t.Fatalf("Delete (soft): %v", err)
	}
	if _, err := store.GetForTenant(ctx, tenantID, l.Code, nil); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("GetForTenant after soft delete error = %v, want ErrNotFound", err)
	}
	if _, err := store.GetByHostCode(ctx, "", l.Code); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("GetByHostCode after soft delete error = %v, want ErrNotFound", err)
	}
	// 软删除保留历史统计表且不入队 link.purge_stats。
	if got := countLinkJobKinds(t, ctx, store, l.Code, l.ID); len(got) != 1 || got[0] != job.KindLinkRiskScan {
		t.Fatalf("jobs after soft delete = %v, want only %s", got, job.KindLinkRiskScan)
	}
	trashed, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Trashed: true})
	if err != nil {
		t.Fatalf("List trashed: %v", err)
	}
	if len(trashed) != 1 || trashed[0].Code != l.Code || trashed[0].DeletedAt == nil {
		t.Fatalf("trashed = %+v, want [%s with DeletedAt]", trashed, l.Code)
	}
	if _, err := store.Delete(ctx, tenantID, l.Code, nil); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("second soft delete error = %v, want ErrNotFound", err)
	}
	// 彻底删除后才入队 link.purge_stats 并清理统计表。
	if _, err := store.PermanentDelete(ctx, otherTenant, l.Code, nil); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("other tenant permanent delete error = %v, want ErrNotFound", err)
	}
	if _, err := store.PermanentDelete(ctx, tenantID, l.Code, nil); err != nil {
		t.Fatalf("PermanentDelete: %v", err)
	}
	jobKinds := countLinkJobKinds(t, ctx, store, l.Code, l.ID)
	if len(jobKinds) != 2 || !slices.Contains(jobKinds, job.KindLinkRiskScan) || !slices.Contains(jobKinds, job.KindLinkPurgeStats) {
		t.Fatalf("delete jobs = %v, want link.risk_scan and link.purge_stats only", jobKinds)
	}
	for {
		n, err := analytics.NewStore(store.db).PurgeLinkStatsBatch(ctx, l.ID, 100)
		if err != nil {
			t.Fatalf("PurgeLinkStatsBatch: %v", err)
		}
		if n < 100 {
			break
		}
	}
	for _, table := range []string{"link_clicks_daily", "link_clicks_hourly", "link_dimension_daily", "link_visitors_daily"} {
		var n int
		if err := store.db.QueryRow(`SELECT count(*) FROM `+table+` WHERE link_id = $1`, l.ID).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s rows = %d, want 0", table, n)
		}
	}
	if _, err := store.PermanentDelete(ctx, tenantID, l.Code, nil); !errors.Is(err, link.ErrNotFound) {
		t.Errorf("second permanent delete error = %v, want ErrNotFound", err)
	}
}

func countLinkJobKinds(t *testing.T, ctx context.Context, store *Store, code string, linkID int64) []string {
	t.Helper()
	var jobKinds []string
	rows, err := store.db.QueryContext(ctx, `SELECT kind FROM jobs WHERE payload->>'code' = $1 OR (payload->>'link_id')::bigint = $2`, code, linkID)
	if err != nil {
		t.Fatalf("query delete jobs: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			t.Fatalf("scan job kind: %v", err)
		}
		jobKinds = append(jobKinds, kind)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate delete jobs: %v", err)
	}
	return jobKinds
}

func TestAdminListStatusAndSearchFilters(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	otherTenant := insertTenant(t, store, "other")

	future := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Microsecond)
	disabled := true

	active := createLink(t, store, tenantID, "https://example.com/Alpha-Path")
	expired := createLink(t, store, tenantID, "https://example.com/100%25discount_offer")
	disabledAndExpired := createLink(t, store, tenantID, "https://example.com/disabled-expired")
	bannedAll := createLink(t, store, tenantID, "https://evil.example/C:\\temp\\phish")
	activeSearch2 := createLink(t, store, tenantID, "https://example.com/alpha-second")
	activeSearch3ZeroToday := createLink(t, store, tenantID, "https://example.com/alpha-zero-today")
	otherLink := createLink(t, store, otherTenant, "https://example.com/alpha-other")

	// activeSearch2 有过期时间但在将来，仍然属于 active；activeSearch3ZeroToday 今日 0 点击；otherLink 属于其他租户。
	if _, err := store.Update(ctx, tenantID, activeSearch2.Code, nil, link.Update{ExpiresAt: &future}); err != nil {
		t.Fatalf("set future expiry: %v", err)
	}
	_ = otherLink

	// expired：仅过期。
	if _, err := store.db.ExecContext(ctx, `UPDATE links SET expires_at = now() - interval '10 minutes' WHERE id = $1`, expired.ID); err != nil {
		t.Fatalf("backdate expired: %v", err)
	}

	// disabledAndExpired：同时停用与过期，按优先级只应归为 disabled，不出现在 expired 里。
	if _, err := store.Update(ctx, tenantID, disabledAndExpired.Code, nil, link.Update{Disabled: &disabled}); err != nil {
		t.Fatalf("disable link: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE links SET expires_at = now() - interval '10 minutes' WHERE id = $1`, disabledAndExpired.ID); err != nil {
		t.Fatalf("backdate disabledAndExpired: %v", err)
	}

	// bannedAll：同时封禁、停用与过期，按优先级只应归为 banned。
	if _, err := store.Update(ctx, tenantID, bannedAll.Code, nil, link.Update{Disabled: &disabled}); err != nil {
		t.Fatalf("disable bannedAll: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE links SET expires_at = now() - interval '10 minutes' WHERE id = $1`, bannedAll.ID); err != nil {
		t.Fatalf("backdate bannedAll: %v", err)
	}
	if _, err := store.Ban(ctx, "", bannedAll.Code, link.BanReasonPhishing, link.BanSourceRisk); err != nil {
		t.Fatalf("ban link: %v", err)
	}

	setTodayClicks(t, store, tenantID, active.ID, 5)
	setTodayClicks(t, store, tenantID, activeSearch2.ID, 2)
	setClicks(t, store, active.ID, 20)
	setClicks(t, store, activeSearch2.ID, 10)
	setClicks(t, store, activeSearch3ZeroToday.ID, 30)

	checkIDs := func(name string, got []link.AdminLink, wantIDs ...int64) {
		t.Helper()
		var gotIDs []int64
		for _, item := range got {
			gotIDs = append(gotIDs, item.ID)
		}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Errorf("%s = %v, want %v", name, gotIDs, wantIDs)
		}
	}

	gotActive, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 20, Sort: link.SortID, Status: link.StatusActive})
	if err != nil {
		t.Fatalf("List active: %v", err)
	}
	checkIDs("status=active", gotActive, activeSearch3ZeroToday.ID, activeSearch2.ID, active.ID)

	gotDisabled, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 20, Sort: link.SortID, Status: link.StatusDisabled})
	if err != nil {
		t.Fatalf("List disabled: %v", err)
	}
	checkIDs("status=disabled", gotDisabled, disabledAndExpired.ID)

	gotExpired, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 20, Sort: link.SortID, Status: link.StatusExpired})
	if err != nil {
		t.Fatalf("List expired: %v", err)
	}
	checkIDs("status=expired", gotExpired, expired.ID)

	gotBanned, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 20, Sort: link.SortID, Status: link.StatusBanned})
	if err != nil {
		t.Fatalf("List banned: %v", err)
	}
	checkIDs("status=banned", gotBanned, bannedAll.ID)

	// SortClicks + 筛选 + 游标翻页。
	byClicksPage1, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 2, Sort: link.SortClicks, Status: link.StatusActive, Query: "alpha",
	})
	if err != nil {
		t.Fatalf("List clicks+filter page 1: %v", err)
	}
	checkIDs("sort=clicks+filter page1", byClicksPage1, activeSearch3ZeroToday.ID, active.ID)
	byClicksPage2, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 5, Sort: link.SortClicks, Status: link.StatusActive, Query: "alpha",
		Cursor: &link.ListCursor{ID: byClicksPage1[1].ID, Clicks: byClicksPage1[1].Clicks},
	})
	if err != nil {
		t.Fatalf("List clicks+filter page 2: %v", err)
	}
	checkIDs("sort=clicks+filter page2", byClicksPage2, activeSearch2.ID)

	// 大小写不敏感匹配 URL 与精确短码，且支持 sort=clicks_today 跨「有点击 -> 0 点击」段与游标翻页。
	qAlphaPage1, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 1, Sort: link.SortClicksToday, Status: link.StatusActive, Query: "ALPHA",
	})
	if err != nil {
		t.Fatalf("List q=ALPHA page 1: %v", err)
	}
	checkIDs("q=ALPHA today page1", qAlphaPage1, active.ID)
	qAlphaPage2, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 2, Sort: link.SortClicksToday, Status: link.StatusActive, Query: "ALPHA",
		Cursor: &link.ListCursor{ID: qAlphaPage1[0].ID, ClicksToday: qAlphaPage1[0].ClicksToday},
	})
	if err != nil {
		t.Fatalf("List q=ALPHA page 2: %v", err)
	}
	checkIDs("q=ALPHA today page2", qAlphaPage2, activeSearch2.ID, activeSearch3ZeroToday.ID)
	// 从今日 0 点击段游标继续翻页（ClicksToday == 0），应正确返回空。
	qAlphaPage3, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 2, Sort: link.SortClicksToday, Status: link.StatusActive, Query: "ALPHA",
		Cursor: &link.ListCursor{ID: qAlphaPage2[1].ID, ClicksToday: qAlphaPage2[1].ClicksToday},
	})
	if err != nil {
		t.Fatalf("List q=ALPHA page 3: %v", err)
	}
	checkIDs("q=ALPHA today page3", qAlphaPage3)

	// 按短码片段检索（大小写不敏感）。
	byCode, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: strings.ToLower(disabledAndExpired.Code),
	})
	if err != nil {
		t.Fatalf("List by code: %v", err)
	}
	checkIDs("q=code", byCode, disabledAndExpired.ID)

	// LIKE 通配符 %、_、\ 必须被转义，不能退化成通配匹配全部记录。
	for _, tc := range []struct {
		query  string
		wantID int64
	}{
		{query: "100%25discount_offer", wantID: expired.ID},
		{query: "%25discount_offer", wantID: expired.ID},
		{query: `C:\temp\`, wantID: bannedAll.ID},
	} {
		got, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: tc.query})
		if err != nil {
			t.Fatalf("List query %q: %v", tc.query, err)
		}
		checkIDs("escaped "+tc.query, got, tc.wantID)
	}
	none, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: "___"})
	if err != nil {
		t.Fatalf("List query ___: %v", err)
	}
	if len(none) != 0 {
		t.Errorf("unescaped underscore matched %d rows, want 0", len(none))
	}
}

func TestAdminListFilterExplainPlans(t *testing.T) {
	store, targetTenant := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// 构造 20 个租户 × 100 条链接（含 active/disabled/expired/banned）以确保规划器使用真实索引。
	tenants := make([]int64, 0, 20)
	tenants = append(tenants, targetTenant)
	for i := 1; i < 20; i++ {
		tenants = append(tenants, insertTenant(t, store, fmt.Sprintf("explain-org-%d", i)))
	}

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO links (code, url, expires_at, tenant_id, disabled_at, deleted_at, banned_at, ban_reason, ban_source)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`)
	if err != nil {
		t.Fatalf("prepare seed stmt: %v", err)
	}
	defer func() { _ = stmt.Close() }()

	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	for tIdx, tid := range tenants {
		for i := range 100 {
			code := fmt.Sprintf("Ex%02d%04d", tIdx, i)
			url := fmt.Sprintf("https://example.com/t/%d/item/%d", tIdx, i)
			if i == 0 {
				url = "https://example.com/needle-target"
			}
			var (
				expiresAt  any
				disabledAt any
				deletedAt  any
				bannedAt   any
				banReason  any
				banSource  any
			)
			switch {
			case i < 5:
				bannedAt = past
				banReason = string(link.BanReasonPhishing)
				banSource = string(link.BanSourceRisk)
			case i < 15:
				disabledAt = past
			case i < 30:
				expiresAt = past
			case i < 36:
				deletedAt = now.Add(-time.Duration(i) * time.Minute)
			case i < 80:
				// 大量带未来过期时间的正常活跃短链，验证 idx_links_tenant_expiring 覆盖 expires_at 不退化全表扫描。
				expiresAt = now.Add(30 * 24 * time.Hour)
			}
			if _, err := stmt.ExecContext(ctx, code, url, expiresAt, tid, disabledAt, deletedAt, bannedAt, banReason, banSource); err != nil {
				t.Fatalf("insert synthetic link (%d,%d): %v", tIdx, i, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `ANALYZE links`); err != nil {
		t.Fatalf("analyze links: %v", err)
	}

	cases := []struct {
		name         string
		status       link.Status
		query        string
		trashed      bool
		wantIndexSub string
	}{
		{name: "status=banned", status: link.StatusBanned, wantIndexSub: "idx_links_tenant_banned"},
		{name: "status=disabled", status: link.StatusDisabled, wantIndexSub: "idx_links_tenant_disabled"},
		{name: "status=expired", status: link.StatusExpired, wantIndexSub: "idx_links_tenant_expiring"},
		{name: "status=active", status: link.StatusActive, wantIndexSub: "idx_links_tenant_id"},
		{name: "search q", query: "needle-target", wantIndexSub: "idx_links_"},
		{name: "trashed=true", trashed: true, wantIndexSub: "idx_links_tenant_deleted"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				sqlText string
				args    []any
				err     error
			)
			if tc.trashed {
				sqlText, args, err = buildListTrashedLinksQuery(nil, targetTenant, 21, nil, tc.query, nil, false, nil, "", true)
			} else {
				sqlText, args, err = buildListLinksQuery(link.SortID, nil, targetTenant, 21, tc.status, nil, tc.query, nil, false, nil, "", true)
			}
			if err != nil {
				t.Fatalf("build query: %v", err)
			}
			plan := explainQuery(t, ctx, store, "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\n"+sqlText, args...)
			t.Logf("%s plan:\n%s", tc.name, plan)
			if strings.Contains(plan, "Seq Scan on links") {
				t.Errorf("%s degraded to Seq Scan on links:\n%s", tc.name, plan)
			}
			if !strings.Contains(plan, tc.wantIndexSub) {
				t.Errorf("%s expected index %s in plan:\n%s", tc.name, tc.wantIndexSub, plan)
			}
		})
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

func TestAdminCollaborationTitleCreatorAndVersionCAS(t *testing.T) {
	store, tenantID := newTestStore(t)

	var creatorID int64
	if err := store.db.QueryRow(`INSERT INTO users (email, name) VALUES ('collab@example.com', 'Collab User') RETURNING id`).Scan(&creatorID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	userCtx := audit.WithMeta(context.Background(), audit.UserMeta(creatorID, "req-collab"))
	sysCtx := testAuditCtx(context.Background())

	// 1. Create 支持可选 Title 与 UserMeta 自动回填 CreatedBy；SystemMeta CreatedBy 为空。
	l, err := link.NewLink("https://example.com/collab", nil)
	if err != nil {
		t.Fatalf("NewLink: %v", err)
	}
	l.TenantID = tenantID
	l.Title = "  新品发布活动页  "
	if err := store.Create(userCtx, l); err != nil {
		t.Fatalf("Create with UserMeta: %v", err)
	}
	if l.Title != "新品发布活动页" || l.Version != 1 || l.CreatedBy == nil || *l.CreatedBy != creatorID {
		t.Fatalf("created link = %+v, want trimmed title, version=1, created_by=%d", l, creatorID)
	}

	sysLink := createLink(t, store, tenantID, "https://example.com/system-created")
	if sysLink.CreatedBy != nil || sysLink.Version != 1 {
		t.Fatalf("system link = %+v, want nil created_by, version=1", sysLink)
	}

	got, err := store.GetForTenant(userCtx, tenantID, l.Code, nil)
	if err != nil {
		t.Fatalf("GetForTenant: %v", err)
	}
	if got.Title != "新品发布活动页" || got.Creator == nil || got.Creator.Email != "collab@example.com" || got.Creator.Name != "Collab User" {
		t.Errorf("GetForTenant creator/title = %+v", got)
	}

	searched, err := store.List(userCtx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: "新品发布"})
	if err != nil {
		t.Fatalf("List search title: %v", err)
	}
	if len(searched) != 1 || searched[0].Code != l.Code || searched[0].Creator == nil || searched[0].Creator.ID != creatorID {
		t.Fatalf("List search title = %+v, want [%s with creator]", searched, l.Code)
	}

	// 2. 乐观锁更新：version=1 成功变为 version=2；旧 expected_version=1 冲突返回 ErrVersionConflict。
	newTitle := "  更新后的活动标题  "
	v1 := 1
	updated, err := store.Update(userCtx, tenantID, l.Code, nil, link.Update{Title: &newTitle, ExpectedVersion: &v1})
	if err != nil {
		t.Fatalf("Update with expected_version=1: %v", err)
	}
	if updated.Title != "更新后的活动标题" || updated.Version != 2 || updated.Creator == nil || updated.Creator.ID != creatorID {
		t.Fatalf("updated = %+v, want updated title, version=2, creator preserved", updated)
	}
	newURL := "https://example.com/conflict"
	if _, err := store.Update(sysCtx, tenantID, l.Code, nil, link.Update{URL: &newURL, ExpectedVersion: &v1}); !errors.Is(err, link.ErrVersionConflict) {
		t.Fatalf("stale Update err = %v, want ErrVersionConflict", err)
	}

	// 清空 title 且不传 expected_version（外部 API Key 兼容）照样递增到 version=3。
	emptyTitle := ""
	cleared, err := store.Update(sysCtx, tenantID, l.Code, nil, link.Update{Title: &emptyTitle})
	if err != nil {
		t.Fatalf("Update clear title: %v", err)
	}
	if cleared.Title != "" || cleared.Version != 3 {
		t.Fatalf("cleared = %+v, want empty title and version=3", cleared)
	}

	// 超长 title 与控制字符在进入事务前被拒绝。
	tooLong := strings.Repeat("a", link.MaxTitleBytes+1)
	if _, err := store.Update(userCtx, tenantID, l.Code, nil, link.Update{Title: &tooLong}); err == nil {
		t.Error("oversized title unexpectedly succeeded")
	} else if verr, ok := errors.AsType[*link.ValidationError](err); !ok || verr.Field != "title" {
		t.Errorf("oversized title error = %v, want *link.ValidationError for title", err)
	}
}

func TestAdminTrashLifecycleAndCleanup(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	t1 := createLink(t, store, tenantID, "https://example.com/t1")
	t2 := createLink(t, store, tenantID, "https://example.com/t2")
	t3 := createLink(t, store, tenantID, "https://example.com/t3")
	active := createLink(t, store, tenantID, "https://example.com/keep-active")
	banned := createLink(t, store, tenantID, "https://example.com/keep-banned")
	if _, err := store.Ban(ctx, "", banned.Code, link.BanReasonSpam, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban: %v", err)
	}

	// 未删除链接禁止直接 PermanentDelete。
	if _, err := store.PermanentDelete(ctx, tenantID, active.Code, nil); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("PermanentDelete active err = %v, want ErrNotFound", err)
	}

	for _, item := range []*link.Link{t1, t2, t3} {
		if _, err := store.Delete(ctx, tenantID, item.Code, nil); err != nil {
			t.Fatalf("Delete %s: %v", item.Code, err)
		}
	}
	// 设置明确有序的 deleted_at 时间，验证回收站分页按 deleted_at DESC, id DESC 排序与游标推进。
	baseDeleted := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := store.db.Exec(`UPDATE links SET deleted_at = $2 WHERE id = $1`, t1.ID, baseDeleted.Add(-40*24*time.Hour)); err != nil {
		t.Fatalf("backdate t1: %v", err)
	}
	if _, err := store.db.Exec(`UPDATE links SET deleted_at = $2 WHERE id = $1`, t2.ID, baseDeleted.Add(-35*24*time.Hour)); err != nil {
		t.Fatalf("backdate t2: %v", err)
	}
	if _, err := store.db.Exec(`UPDATE links SET deleted_at = $2 WHERE id = $1`, t3.ID, baseDeleted.Add(-time.Hour)); err != nil {
		t.Fatalf("set t3 deleted_at: %v", err)
	}

	// 回收站不支持 status 过滤与非 id 排序。
	if _, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Status: link.StatusActive, Trashed: true}); err == nil {
		t.Error("expected error when Status is passed with Trashed=true")
	}
	if _, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortClicks, Trashed: true}); err == nil {
		t.Error("expected error when SortClicks is passed with Trashed=true")
	}

	p1, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 2, Sort: link.SortID, Trashed: true})
	if err != nil {
		t.Fatalf("List trashed p1: %v", err)
	}
	if len(p1) != 2 || p1[0].Code != t3.Code || p1[1].Code != t2.Code {
		t.Fatalf("trashed p1 = %+v, want [%s, %s]", p1, t3.Code, t2.Code)
	}
	p2, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 2, Sort: link.SortID, Trashed: true,
		Cursor: &link.ListCursor{ID: p1[1].ID, DeletedAt: p1[1].DeletedAt},
	})
	if err != nil {
		t.Fatalf("List trashed p2: %v", err)
	}
	if len(p2) != 1 || p2[0].Code != t1.Code {
		t.Fatalf("trashed p2 = %+v, want [%s]", p2, t1.Code)
	}

	// Restore 将 t3 恢复并递增 version。
	restored, err := store.Restore(ctx, tenantID, t3.Code, nil)
	if err != nil {
		t.Fatalf("Restore t3: %v", err)
	}
	if restored.DeletedAt != nil || restored.Version != 2 {
		t.Fatalf("restored t3 = %+v, want DeletedAt=nil, Version=2", restored)
	}
	if _, err := store.GetForTenant(ctx, tenantID, t3.Code, nil); err != nil {
		t.Errorf("GetForTenant after Restore: %v", err)
	}

	// CleanupTrashedLinks 仅清理超出 30 天保留期的 t1 和 t2，保留活跃与未满保留期行。
	cleaned, err := store.CleanupTrashedLinks(ctx, 30*24*time.Hour, 10)
	if err != nil {
		t.Fatalf("CleanupTrashedLinks: %v", err)
	}
	if cleaned != 2 {
		t.Fatalf("cleaned = %d, want 2", cleaned)
	}
	for _, purgedCode := range []string{t1.Code, t2.Code} {
		var cnt int
		if err := store.db.QueryRow(`SELECT count(*) FROM links WHERE code = $1`, purgedCode).Scan(&cnt); err != nil || cnt != 0 {
			t.Errorf("code %s after cleanup: cnt=%d err=%v, want 0", purgedCode, cnt, err)
		}
		var trigger string
		if err := store.db.QueryRow(`SELECT metadata->>'trigger' FROM audit_logs WHERE tenant_id = $1 AND action = $2 AND target_type = $3 AND target_id = $4`,
			tenantID, string(audit.ActionLinkPurge), string(audit.TargetLink), purgedCode).Scan(&trigger); err != nil || trigger != "retention" {
			t.Errorf("purge audit for %s = (%q, %v), want trigger=retention", purgedCode, trigger, err)
		}
	}
	if got := countLinkJobKinds(t, ctx, store, t1.Code, t1.ID); !slices.Contains(got, job.KindLinkPurgeStats) {
		t.Errorf("t1 jobs after CleanupTrashedLinks = %v, want link.purge_stats", got)
	}
	if got := countLinkJobKinds(t, ctx, store, t2.Code, t2.ID); !slices.Contains(got, job.KindLinkPurgeStats) {
		t.Errorf("t2 jobs after CleanupTrashedLinks = %v, want link.purge_stats", got)
	}
	if _, err := store.GetForTenant(ctx, tenantID, active.Code, nil); err != nil {
		t.Errorf("active link lost during cleanup: %v", err)
	}
	if _, err := store.GetForTenant(ctx, tenantID, banned.Code, nil); err != nil {
		t.Errorf("banned link lost during cleanup: %v", err)
	}
}

func TestAdminListExactCodeAndTrgmFuzzySearch(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// 1. 统一走 ori_search_link_ids GIN 检索：即使存在同名短码/自定义 slug，也不得静默遮蔽 URL/标题匹配的短链。
	exact := &link.Link{URL: "https://exact.example.com/home", Title: "Exact target", TenantID: tenantID}
	if err := store.Create(ctx, exact); err != nil {
		t.Fatalf("create exact: %v", err)
	}
	docsSlug := &link.Link{Code: "docs", URL: "https://portal.example.com/home", Title: "Portal Home", TenantID: tenantID}
	docsURL := &link.Link{URL: "https://guide.example.com/docs/getting-started", Title: "API Docs Guide", TenantID: tenantID}
	urlShadow := &link.Link{URL: "https://shadow.example.com/" + exact.Code + "/campaign_50%", Title: "Campaign summer", TenantID: tenantID}
	crossBoundary := &link.Link{URL: "https://boundary.example.com/path", Title: "Cross check", TenantID: tenantID}
	chineseAndEsc := &link.Link{URL: "https://cn.example.com/promo_50%", Title: "春季新品发布会", TenantID: tenantID}
	wildcardDistractor := &link.Link{URL: "https://cn.example.com/promoX509", Title: "Wildcard guard", TenantID: tenantID}
	trashedExact := &link.Link{URL: "https://trash.example.com/archived", Title: "Archived item", TenantID: tenantID}

	for _, l := range []*link.Link{docsSlug, docsURL, urlShadow, crossBoundary, chineseAndEsc, wildcardDistractor, trashedExact} {
		if err := store.Create(ctx, l); err != nil {
			t.Fatalf("create link: %v", err)
		}
	}
	if _, err := store.Delete(ctx, tenantID, trashedExact.Code, nil); err != nil {
		t.Fatalf("soft-delete %s: %v", trashedExact.Code, err)
	}

	gotExact, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: exact.Code})
	if err != nil {
		t.Fatalf("List exact 8-char code: %v", err)
	}
	if len(gotExact) != 2 {
		t.Fatalf("8-char search = %+v, want 2 (exact + urlShadow)", gotExact)
	}

	// 自定义 slug "docs" 存在时，检索 "docs" 必须同时返回 slug 链接与 URL/标题包含 docs 的链接。
	gotDocs, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: "docs"})
	if err != nil {
		t.Fatalf("List docs: %v", err)
	}
	if len(gotDocs) != 2 {
		t.Fatalf("docs search = %+v, want 2 (docsSlug + docsURL)", gotDocs)
	}

	// SortClicksToday 在首屏同样统一检索，不遮蔽 URL 匹配。
	gotExactToday, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortClicksToday, Query: exact.Code})
	if err != nil {
		t.Fatalf("List clicks_today exact: %v", err)
	}
	if len(gotExactToday) != 2 {
		t.Fatalf("clicks_today search = %+v, want 2 (exact + urlShadow)", gotExactToday)
	}

	// 2. 回收站精确 8 位探针。
	gotTrashedExact, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Trashed: true, Query: trashedExact.Code})
	if err != nil {
		t.Fatalf("List trashed exact: %v", err)
	}
	if len(gotTrashedExact) != 1 || gotTrashedExact[0].Code != trashedExact.Code {
		t.Fatalf("trashed exact = %+v, want only %s", gotTrashedExact, trashedExact.Code)
	}

	// 3. 8 位合法 Base62 但没有任何短码匹配（如 "campaign"），必须自动回落到 pg_trgm 模糊检索命中 URL/Title。
	gotFallback, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: "campaign"})
	if err != nil {
		t.Fatalf("List 8-char fallback: %v", err)
	}
	if len(gotFallback) != 1 || gotFallback[0].Code != urlShadow.Code {
		t.Fatalf("8-char fallback = %+v, want [%s]", gotFallback, urlShadow.Code)
	}

	// 4. 跨列拼接边界不可误匹配：code 后段 + " https" 在 code || ' ' || url 中存在但单列都不存在，必须被过滤。
	gotCross, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: crossBoundary.Code[4:] + " https"})
	if err != nil {
		t.Fatalf("List cross-column guard: %v", err)
	}
	if len(gotCross) != 0 {
		t.Fatalf("cross-column query returned %+v, want empty", gotCross)
	}

	// 5. 无 ESCAPE 子句依赖 PG 默认反斜杠转义：字面 % 与 _ 仍精确转义不作通配符（排除 promoX509），同时中文标题检索命中。
	gotLiteralEsc, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: "promo_50%"})
	if err != nil {
		t.Fatalf("List literal escape: %v", err)
	}
	if len(gotLiteralEsc) != 1 || gotLiteralEsc[0].Code != chineseAndEsc.Code {
		t.Fatalf("literal escape = %+v, want only %s", gotLiteralEsc, chineseAndEsc.Code)
	}
	gotChinese, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: "新品发布"})
	if err != nil {
		t.Fatalf("List Chinese trgm: %v", err)
	}
	if len(gotChinese) != 1 || gotChinese[0].Code != chineseAndEsc.Code {
		t.Fatalf("Chinese search = %+v, want [%s]", gotChinese, chineseAndEsc.Code)
	}

	// 6. 带 Cursor 的首屏外查询不走精确短码短路；无匹配词在 clicks_today 下快速短路返回空切片。
	gotWithCursor, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 10, Sort: link.SortID, Query: exact.Code,
		Cursor: &link.ListCursor{ID: urlShadow.ID + 100},
	})
	if err != nil {
		t.Fatalf("List with cursor: %v", err)
	}
	if len(gotWithCursor) != 2 {
		t.Fatalf("with-cursor fuzzy match len = %d, want 2 (exact + urlShadow)", len(gotWithCursor))
	}
	gotZeroToday, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID, Limit: 10, Sort: link.SortClicksToday, Query: "definitely-not-exists-xyz",
	})
	if err != nil || len(gotZeroToday) != 0 {
		t.Fatalf("clicks_today zero-match = (%d, %v), want (0, nil)", len(gotZeroToday), err)
	}
}
