package linkpg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"ori/internal/link"
	"ori/internal/tenant"
)

func TestTagsCRUDAndLimits(t *testing.T) {
	store, tenantID := newTestStore(t)
	otherTenant := insertTenant(t, store, "other-tags")
	ctx := testAuditCtx(context.Background())

	// 空列表返回非 nil 空切片。
	empty, err := store.ListTags(ctx, tenantID)
	if err != nil {
		t.Fatalf("ListTags empty: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("ListTags empty = %#v, want non-nil empty slice", empty)
	}

	// 创建：去除首尾空白，缺省颜色回落 slate。
	tBeta, err := store.CreateTag(ctx, tenantID, "  beta-campaign ", "")
	if err != nil {
		t.Fatalf("CreateTag beta: %v", err)
	}
	if tBeta.Name != "beta-campaign" || tBeta.Color != link.DefaultTagColor || tBeta.LinkCount != 0 {
		t.Fatalf("CreateTag beta = %+v", tBeta)
	}
	tAlpha, err := store.CreateTag(ctx, tenantID, "Alpha", link.TagColorMint)
	if err != nil {
		t.Fatalf("CreateTag Alpha: %v", err)
	}

	// 同租户大小写不敏感重名拒绝；其他租户允许同名。
	if _, err := store.CreateTag(ctx, tenantID, "alpha", link.TagColorYellow); !errors.Is(err, link.ErrTagConflict) {
		t.Fatalf("duplicate case-insensitive CreateTag err = %v, want ErrTagConflict", err)
	}
	otherTag, err := store.CreateTag(ctx, otherTenant, "Alpha", link.TagColorSky)
	if err != nil {
		t.Fatalf("CreateTag otherTenant Alpha: %v", err)
	}

	// 列表按 lower(name) ASC 排序。
	list, err := store.ListTags(ctx, tenantID)
	if err != nil {
		t.Fatalf("ListTags: %v", err)
	}
	if len(list) != 2 || list[0].ID != tAlpha.ID || list[1].ID != tBeta.ID {
		t.Fatalf("ListTags order = %+v, want [Alpha, beta-campaign]", list)
	}

	// UpdateTag：重名冲突、跨租户 404 与正常更新。
	dupName := "ALPHA"
	if _, err := store.UpdateTag(ctx, tenantID, tBeta.ID, link.TagUpdate{Name: &dupName}); !errors.Is(err, link.ErrTagConflict) {
		t.Fatalf("UpdateTag duplicate err = %v, want ErrTagConflict", err)
	}
	newColor := link.TagColorPeach
	if _, err := store.UpdateTag(ctx, tenantID, otherTag.ID, link.TagUpdate{Color: &newColor}); !errors.Is(err, link.ErrTagNotFound) {
		t.Fatalf("UpdateTag cross-tenant err = %v, want ErrTagNotFound", err)
	}
	newName := "Gamma"
	updated, err := store.UpdateTag(ctx, tenantID, tBeta.ID, link.TagUpdate{Name: &newName, Color: &newColor})
	if err != nil {
		t.Fatalf("UpdateTag: %v", err)
	}
	if updated.Name != "Gamma" || updated.Color != link.TagColorPeach {
		t.Fatalf("UpdateTag got = %+v, want Gamma/peach", updated)
	}

	// 跨租户 DeleteTag 不可删除。
	if err := store.DeleteTag(ctx, tenantID, otherTag.ID); !errors.Is(err, link.ErrTagNotFound) {
		t.Fatalf("DeleteTag cross-tenant err = %v, want ErrTagNotFound", err)
	}

	// 租户标签数量上限（tenant.DefaultMaxTags = 100）。
	for i := 2; i < tenant.DefaultMaxTags-1; i++ {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO tags (tenant_id, name, color) VALUES ($1, $2, 'slate')`, tenantID, fmt.Sprintf("bulk-%03d", i)); err != nil {
			t.Fatalf("seed tag %d: %v", i, err)
		}
	}
	if _, err := store.CreateTag(ctx, tenantID, "last-allowed", link.TagColorRose); err != nil {
		t.Fatalf("100th CreateTag err = %v", err)
	}
	if _, err := store.CreateTag(ctx, tenantID, "over-limit", link.TagColorRose); !errors.Is(err, link.ErrTagLimitExceeded) {
		t.Fatalf("101st CreateTag err = %v, want ErrTagLimitExceeded", err)
	}
}

func TestLinkTagsLifecycleAndFiltering(t *testing.T) {
	store, tenantID := newTestStore(t)
	otherTenant := insertTenant(t, store, "other-filter")
	ctx := testAuditCtx(context.Background())

	tSale, err := store.CreateTag(ctx, tenantID, "促销", link.TagColorPeach)
	if err != nil {
		t.Fatalf("CreateTag sale: %v", err)
	}
	tBlog, err := store.CreateTag(ctx, tenantID, "Blog", link.TagColorSky)
	if err != nil {
		t.Fatalf("CreateTag blog: %v", err)
	}
	tVip, err := store.CreateTag(ctx, tenantID, "VIP", link.TagColorYellow)
	if err != nil {
		t.Fatalf("CreateTag vip: %v", err)
	}
	otherTag, err := store.CreateTag(ctx, otherTenant, "外租户标签", link.TagColorSlate)
	if err != nil {
		t.Fatalf("CreateTag other: %v", err)
	}

	// 1. Create 时传跨租户/不存在标签必须回滚且不扣配额。
	var usageBefore int
	if err := store.db.QueryRowContext(ctx, `SELECT link_usage FROM tenants WHERE id = $1`, tenantID).Scan(&usageBefore); err != nil {
		t.Fatalf("read usageBefore: %v", err)
	}
	badLink := mustLink(t, "https://example.com/bad-tag", tenantID)
	badLink.TagIDs = []int64{tSale.ID, otherTag.ID}
	if err := store.Create(ctx, badLink); !errors.Is(err, link.ErrInvalidTagIDs) {
		t.Fatalf("Create with cross-tenant tag err = %v, want ErrInvalidTagIDs", err)
	}
	var usageAfter int
	if err := store.db.QueryRowContext(ctx, `SELECT link_usage FROM tenants WHERE id = $1`, tenantID).Scan(&usageAfter); err != nil {
		t.Fatalf("read usageAfter: %v", err)
	}
	if usageAfter != usageBefore {
		t.Fatalf("link_usage = %d after ErrInvalidTagIDs rollback, want %d", usageAfter, usageBefore)
	}

	// 2. 创建 3 条不同标签组合的短链。
	lBoth := mustLink(t, "https://example.com/both", tenantID)
	lBoth.TagIDs = []int64{tVip.ID, tSale.ID}
	if err := store.Create(ctx, lBoth); err != nil {
		t.Fatalf("Create lBoth: %v", err)
	}
	if len(lBoth.Tags) != 2 || lBoth.Tags[0].ID != tVip.ID || lBoth.Tags[1].ID != tSale.ID {
		t.Fatalf("lBoth.Tags = %+v, want [VIP, 促销] ordered by lower(name)", lBoth.Tags)
	}

	lSaleOnly := mustLink(t, "https://example.com/sale", tenantID)
	lSaleOnly.TagIDs = []int64{tSale.ID}
	if err := store.Create(ctx, lSaleOnly); err != nil {
		t.Fatalf("Create lSaleOnly: %v", err)
	}

	lBlogOnly := mustLink(t, "https://example.com/blog", tenantID)
	lBlogOnly.TagIDs = []int64{tBlog.ID}
	if err := store.Create(ctx, lBlogOnly); err != nil {
		t.Fatalf("Create lBlogOnly: %v", err)
	}

	setClicks(t, store, lBoth.ID, 50)
	setClicks(t, store, lSaleOnly.ID, 100)
	setTodayClicks(t, store, tenantID, lBoth.ID, 12)
	setTodayClicks(t, store, tenantID, lSaleOnly.ID, 3)

	// 3. GetForTenant 正确返回 Tags。
	gotDetail, err := store.GetForTenant(ctx, tenantID, lBoth.Code, nil)
	if err != nil {
		t.Fatalf("GetForTenant: %v", err)
	}
	if len(gotDetail.Tags) != 2 {
		t.Fatalf("GetForTenant tags = %+v, want 2", gotDetail.Tags)
	}

	// 4. 多标签交集（TagMatchAll）与并集（TagMatchAny），叠加 SortClicks / SortClicksToday。
	allItems, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID,
		Limit:    10,
		Sort:     link.SortID,
		TagIDs:   []int64{tSale.ID, tVip.ID},
		TagMode:  link.TagMatchAll,
	})
	if err != nil {
		t.Fatalf("List TagMatchAll: %v", err)
	}
	if len(allItems) != 1 || allItems[0].Code != lBoth.Code || len(allItems[0].Tags) != 2 {
		t.Fatalf("List TagMatchAll = %+v, want only %s with 2 tags", allItems, lBoth.Code)
	}

	anyItems, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID,
		Limit:    10,
		Sort:     link.SortClicksToday,
		TagIDs:   []int64{tSale.ID, tBlog.ID},
		TagMode:  link.TagMatchAny,
	})
	if err != nil {
		t.Fatalf("List TagMatchAny SortClicksToday: %v", err)
	}
	if len(anyItems) != 3 || anyItems[0].Code != lBoth.Code || anyItems[1].Code != lSaleOnly.Code || anyItems[2].Code != lBlogOnly.Code {
		t.Fatalf("List TagMatchAny SortClicksToday = %+v, want [lBoth, lSaleOnly, lBlogOnly]", anyItems)
	}

	// 5. Update 未传 TagIDs 时保留已有标签；传新切片更新；传空切片清空。
	newTitle := "KeepTags"
	kept, err := store.Update(ctx, tenantID, lBoth.Code, nil, link.Update{Title: &newTitle})
	if err != nil {
		t.Fatalf("Update title only: %v", err)
	}
	if len(kept.Tags) != 2 {
		t.Fatalf("Update without TagIDs lost tags: %+v", kept.Tags)
	}
	clearTags := []int64{}
	cleared, err := store.Update(ctx, tenantID, lBlogOnly.Code, nil, link.Update{TagIDs: &clearTags})
	if err != nil {
		t.Fatalf("Update clear tags: %v", err)
	}
	if len(cleared.Tags) != 0 {
		t.Fatalf("Update empty TagIDs = %+v, want empty", cleared.Tags)
	}
	replaceTags := []int64{tBlog.ID, tSale.ID}
	if _, err := store.Update(ctx, tenantID, lBlogOnly.Code, nil, link.Update{TagIDs: &replaceTags}); err != nil {
		t.Fatalf("Update replace tags: %v", err)
	}

	// 6. 软删除保留 link_tags（且可按 tag 筛选回收站 + ListTags 剔除回收站计数），恢复后无损保留。
	if _, err := store.Delete(ctx, tenantID, lBoth.Code, nil); err != nil {
		t.Fatalf("soft Delete lBoth: %v", err)
	}
	tagsDuringTrash, err := store.ListTags(ctx, tenantID)
	if err != nil {
		t.Fatalf("ListTags during trash: %v", err)
	}
	for _, tg := range tagsDuringTrash {
		if tg.ID == tVip.ID && tg.LinkCount != 0 {
			t.Fatalf("tVip.LinkCount while only link trashed = %d, want 0", tg.LinkCount)
		}
	}
	trashedList, err := store.List(ctx, link.ListOptions{
		TenantID: tenantID,
		Limit:    10,
		Trashed:  true,
		TagIDs:   []int64{tVip.ID},
	})
	if err != nil || len(trashedList) != 1 || trashedList[0].Code != lBoth.Code || len(trashedList[0].Tags) != 2 {
		t.Fatalf("List trashed with tag = (%+v, %v), want lBoth with 2 tags", trashedList, err)
	}
	restored, err := store.Restore(ctx, tenantID, lBoth.Code, nil)
	if err != nil {
		t.Fatalf("Restore lBoth: %v", err)
	}
	if len(restored.Tags) != 2 {
		t.Fatalf("Restore lost tags: %+v", restored.Tags)
	}

	// 7. 彻底删除与 worker 清理彻底移除 link_tags，不留孤儿行。
	if _, err := store.Delete(ctx, tenantID, lBoth.Code, nil); err != nil {
		t.Fatalf("soft Delete lBoth 2: %v", err)
	}
	if _, err := store.PermanentDelete(ctx, tenantID, lBoth.Code, nil); err != nil {
		t.Fatalf("PermanentDelete lBoth: %v", err)
	}
	var orphanCount int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM link_tags WHERE link_id = $1`, lBoth.ID).Scan(&orphanCount); err != nil {
		t.Fatalf("count link_tags after PermanentDelete: %v", err)
	}
	if orphanCount != 0 {
		t.Fatalf("orphan link_tags after PermanentDelete = %d, want 0", orphanCount)
	}

	// 过期回收站由 CleanupTrashedLinks 清理同样不留孤儿行。
	if _, err := store.Delete(ctx, tenantID, lSaleOnly.Code, nil); err != nil {
		t.Fatalf("soft Delete lSaleOnly: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE links SET deleted_at = now() - interval '31 days' WHERE id = $1`, lSaleOnly.ID); err != nil {
		t.Fatalf("age deleted_at: %v", err)
	}
	cleaned, err := store.CleanupTrashedLinks(ctx, 30*24*time.Hour, 100)
	if err != nil || cleaned != 1 {
		t.Fatalf("CleanupTrashedLinks = (%d, %v), want (1, nil)", cleaned, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM link_tags WHERE link_id = $1`, lSaleOnly.ID).Scan(&orphanCount); err != nil {
		t.Fatalf("count link_tags after CleanupTrashedLinks: %v", err)
	}
	if orphanCount != 0 {
		t.Fatalf("orphan link_tags after CleanupTrashedLinks = %d, want 0", orphanCount)
	}

	// 8. DeleteTag 只清理关联表，不影响 lBlogOnly 本身跳转。
	if err := store.DeleteTag(ctx, tenantID, tBlog.ID); err != nil {
		t.Fatalf("DeleteTag: %v", err)
	}
	if _, err := store.GetByHostCode(ctx, "", lBlogOnly.Code); err != nil {
		t.Fatalf("GetByHostCode after DeleteTag err = %v, want nil", err)
	}
	afterTagDel, err := store.GetForTenant(ctx, tenantID, lBlogOnly.Code, nil)
	if err != nil {
		t.Fatalf("GetForTenant after DeleteTag: %v", err)
	}
	if len(afterTagDel.Tags) != 1 || afterTagDel.Tags[0].ID != tSale.ID {
		t.Fatalf("lBlogOnly tags after DeleteTag = %+v, want only tSale", afterTagDel.Tags)
	}

	// 9. 已软删租户不可再创建标签，必须返回 tenant.ErrNotFound。
	if _, err := store.db.ExecContext(ctx, `UPDATE tenants SET deleted_at = now() WHERE id = $1`, tenantID); err != nil {
		t.Fatalf("soft delete tenant: %v", err)
	}
	if _, err := store.CreateTag(ctx, tenantID, "after-soft-delete", link.TagColorMint); !errors.Is(err, tenant.ErrNotFound) {
		t.Fatalf("CreateTag on soft-deleted tenant = %v, want tenant.ErrNotFound", err)
	}
}

func TestDeleteTagAndBulkPermanentDeleteNoDeadlock(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	const rounds = 15
	for i := range rounds {
		tag, err := store.CreateTag(ctx, tenantID, "dl-"+string(rune('a'+i)), link.TagColorMint)
		if err != nil {
			t.Fatalf("round %d CreateTag: %v", i, err)
		}
		var codes []string
		for j := range 4 {
			l := mustLink(t, "https://example.com/dl/"+string(rune('0'+j)), tenantID)
			l.TagIDs = []int64{tag.ID}
			if err := store.Create(ctx, l); err != nil {
				t.Fatalf("round %d Create link %d: %v", i, j, err)
			}
			if _, err := store.Delete(ctx, tenantID, l.Code, nil); err != nil {
				t.Fatalf("round %d Delete link %d: %v", i, j, err)
			}
			codes = append(codes, l.Code)
		}
		// 故意按降序传 codes，模拟此前与 DeleteTag 逆序扫描二级索引形成的 AB-BA 行锁环。
		slices.Reverse(codes)

		start := make(chan struct{})
		errCh := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			if err := store.DeleteTag(ctx, tenantID, tag.ID); err != nil {
				errCh <- fmt.Errorf("DeleteTag: %w", err)
			}
		})
		wg.Go(func() {
			<-start
			if _, err := store.BulkAction(ctx, tenantID, link.BulkActionRequest{
				Action: link.BulkActionPermanentDelete,
				Codes:  codes,
			}); err != nil {
				errCh <- fmt.Errorf("BulkAction(permanent_delete): %w", err)
			}
		})
		close(start)
		wg.Wait()
		close(errCh)
		for gotErr := range errCh {
			t.Fatalf("round %d concurrent tag/bulk delete error: %v", i, gotErr)
		}
	}
}

func TestTagsExplainPlansPreserveIndexes(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := context.Background()

	// 造 200 个租户 × 50 条短链（共 10000 行）+ 大量标签关联，确保统计信息达到多页规模，真实验证索引命中不退化 Seq Scan。
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO links (code, url, tenant_id)
SELECT 'tg' || lpad(g::text, 6, '0'), 'https://example.com/' || g, ((g - 1) % 200) + $1
FROM generate_series(1, 10000) AS g;
`, tenantID); err != nil {
		t.Fatalf("seed synthetic links: %v", err)
	}

	var t1, t2, otherTag int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tags (tenant_id, name, color) VALUES ($1, 'perf-a', 'mint') RETURNING id`, tenantID).Scan(&t1); err != nil {
		t.Fatalf("seed t1: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tags (tenant_id, name, color) VALUES ($1, 'perf-b', 'sky') RETURNING id`, tenantID).Scan(&t2); err != nil {
		t.Fatalf("seed t2: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tags (tenant_id, name, color) VALUES ($1 + 1, 'other-perf', 'slate') RETURNING id`, tenantID).Scan(&otherTag); err != nil {
		t.Fatalf("seed otherTag: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO link_tags (tenant_id, link_id, tag_id)
SELECT tenant_id, id, CASE WHEN tenant_id = $1 THEN $2 ELSE $3 + (tenant_id - $1) END
FROM links
WHERE id % 2 = 0`, tenantID, t1, otherTag); err != nil {
		t.Fatalf("seed synthetic link_tags 1: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO link_tags (tenant_id, link_id, tag_id)
SELECT tenant_id, id, $2
FROM links
WHERE tenant_id = $1
LIMIT 10`, tenantID, t2); err != nil {
		t.Fatalf("seed synthetic link_tags 2: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `ANALYZE links; ANALYZE tags; ANALYZE link_tags;`); err != nil {
		t.Fatalf("analyze synthetic tag tables: %v", err)
	}

	var sampleIDs []int64
	if err := store.withTenantReadTx(ctx, tenantID, func(tx *sql.Tx) error {
		q := `SELECT id FROM links WHERE tenant_id = $1 AND id % 2 = 0 ORDER BY id DESC LIMIT 5`
		rows, err := tx.QueryContext(ctx, q, tenantID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			sampleIDs = append(sampleIDs, id)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("query sample link ids: %v", err)
	}

	err := store.withTenantReadTx(ctx, tenantID, func(tx *sql.Tx) error {
		for _, tc := range []struct {
			name string
			mode link.TagMatchMode
		}{
			{name: "intersection", mode: link.TagMatchAll},
			{name: "union", mode: link.TagMatchAny},
		} {
			q, args, err := buildListLinksQuery(link.SortID, nil, tenantID, 20, "", nil, "", nil, false, []int64{t1, t2}, tc.mode, true)
			if err != nil {
				return err
			}
			plan := explainTxQuery(t, ctx, tx, q, args...)
			t.Logf("%s plan:\n%s", tc.name, plan)
			if strings.Contains(plan, "Seq Scan on links") {
				t.Errorf("%s degraded to Seq Scan on links:\n%s", tc.name, plan)
			}
			if strings.Contains(plan, "Seq Scan on link_tags") {
				t.Errorf("%s degraded to Seq Scan on link_tags:\n%s", tc.name, plan)
			}
		}

		batchPlan := explainTxQuery(t, ctx, tx, loadLinkTagsBatchSQL, tenantID, sampleIDs)
		t.Logf("batch tag load plan:\n%s", batchPlan)
		if strings.Contains(batchPlan, "Seq Scan on link_tags") {
			t.Errorf("batch load degraded to Seq Scan on link_tags:\n%s", batchPlan)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("withTenantReadTx: %v", err)
	}
}
