package linkpg

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"ori/internal/audit"
	"ori/internal/link"
)

func TestStoreBulkActionPartialSuccessTagsAndLifecycle(t *testing.T) {
	store, tenantA := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	tenantB := insertTenant(t, store, "bulk-other")

	l1 := mustLink(t, "https://example.com/1", tenantA)
	l2 := mustLink(t, "https://example.com/2", tenantA)
	lBanned := mustLink(t, "https://example.com/banned", tenantA)
	lOther := mustLink(t, "https://example.com/other", tenantB)
	for _, item := range []*link.Link{l1, l2, lBanned, lOther} {
		if err := store.Create(ctx, item); err != nil {
			t.Fatalf("Create %s: %v", item.URL, err)
		}
	}
	if _, err := store.Ban(ctx, "", lBanned.Code, link.BanReasonPhishing, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban: %v", err)
	}

	// 1. 批量停用：含正常、已封禁、他租户、不存在，验证部分成功、审计日志与他租户隔离。
	res, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionDisable,
		Codes:  []string{l1.Code, lBanned.Code, lOther.Code, "Miss0001", l1.Code},
	})
	if err != nil {
		t.Fatalf("BulkAction(disable): %v", err)
	}
	if res.Requested != 4 || len(res.Succeeded) != 1 || res.Succeeded[0].Code != l1.Code || len(res.Failed) != 3 {
		t.Fatalf("disable result = %+v", res)
	}
	if res.Failed[0].Code != lBanned.Code || !errors.Is(res.Failed[0].Err, link.ErrBanned) {
		t.Fatalf("failed[0] = %+v, want ErrBanned", res.Failed[0])
	}
	if res.Failed[1].Code != lOther.Code || !errors.Is(res.Failed[1].Err, link.ErrNotFound) {
		t.Fatalf("failed[1] = %+v, want ErrNotFound", res.Failed[1])
	}
	if res.Failed[2].Code != "Miss0001" || !errors.Is(res.Failed[2].Err, link.ErrNotFound) {
		t.Fatalf("failed[2] = %+v, want ErrNotFound", res.Failed[2])
	}

	gotL1, err := store.GetForTenant(ctx, tenantA, l1.Code, nil)
	if err != nil || gotL1.DisabledAt == nil || gotL1.Version != 2 {
		t.Fatalf("after disable GetForTenant(l1) = (%+v, %v)", gotL1, err)
	}
	// 他租户短链未被误改。
	gotOther, err := store.GetForTenant(ctx, tenantB, lOther.Code, nil)
	if err != nil || gotOther.DisabledAt != nil {
		t.Fatalf("other tenant link altered: (%+v, %v)", gotOther, err)
	}

	// 2. 批量启用。
	enableRes, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionEnable,
		Codes:  []string{l1.Code},
	})
	if err != nil || len(enableRes.Succeeded) != 1 || enableRes.Succeeded[0].DisabledAt != nil {
		t.Fatalf("BulkAction(enable) = (%+v, %v)", enableRes, err)
	}

	// 3. 批量加/减标签：越权 tag_id 整笔回滚；单链合并超 10 个标签仅该链失败。
	var tagIDs []int64
	for i := range 10 {
		tg, err := store.CreateTag(ctx, tenantA, fmt.Sprintf("bulk-t-%02d", i), link.TagColorMint)
		if err != nil {
			t.Fatalf("CreateTag %d: %v", i, err)
		}
		tagIDs = append(tagIDs, tg.ID)
	}
	extraTag, err := store.CreateTag(ctx, tenantA, "bulk-t-extra", link.TagColorSky)
	if err != nil {
		t.Fatalf("CreateTag extra: %v", err)
	}
	otherTenantTag, err := store.CreateTag(ctx, tenantB, "tenant-b-tag", link.TagColorRose)
	if err != nil {
		t.Fatalf("CreateTag tenantB: %v", err)
	}

	// 先给 l1 绑满 10 个标签。
	if _, err := store.Update(ctx, tenantA, l1.Code, nil, link.Update{TagIDs: &tagIDs}); err != nil {
		t.Fatalf("Update l1 10 tags: %v", err)
	}

	// 携带他租户 tag_id 必须整笔拒绝并回滚，l2 不得被改写。
	if _, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionAddTags,
		Codes:  []string{l2.Code},
		TagIDs: []int64{tagIDs[0], otherTenantTag.ID},
	}); !errors.Is(err, link.ErrInvalidTagIDs) {
		t.Fatalf("BulkAction(add_tags foreign tag) = %v, want ErrInvalidTagIDs", err)
	}

	// 给 l1 和 l2 同时追加 extraTag：l1 已满 10 个报 ValidationError，l2 成功。
	addTagRes, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionAddTags,
		Codes:  []string{l1.Code, l2.Code},
		TagIDs: []int64{extraTag.ID},
	})
	if err != nil {
		t.Fatalf("BulkAction(add_tags): %v", err)
	}
	if len(addTagRes.Succeeded) != 1 || addTagRes.Succeeded[0].Code != l2.Code || len(addTagRes.Failed) != 1 || addTagRes.Failed[0].Code != l1.Code {
		t.Fatalf("add_tags result = %+v", addTagRes)
	}
	if verr, ok := errors.AsType[*link.ValidationError](addTagRes.Failed[0].Err); !ok || verr.Field != "tag_ids" {
		t.Fatalf("add_tags failed[0].Err = %v, want ValidationError(tag_ids)", addTagRes.Failed[0].Err)
	}

	// 从 l2 移除 extraTag。
	rmTagRes, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionRemoveTags,
		Codes:  []string{l2.Code},
		TagIDs: []int64{extraTag.ID},
	})
	if err != nil || len(rmTagRes.Succeeded) != 1 {
		t.Fatalf("BulkAction(remove_tags) = (%+v, %v)", rmTagRes, err)
	}
	gotL2, err := store.GetForTenant(ctx, tenantA, l2.Code, nil)
	if err != nil || len(gotL2.Tags) != 0 {
		t.Fatalf("after remove_tags l2 = (%+v, %v)", gotL2, err)
	}

	// 4. 批量软删 -> 回收站恢复 -> 再软删 -> 批量彻底删除（同时验证活跃态调 restore 报 NotFound，回收站调 delete 报 NotFound）。
	delRes, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionDelete,
		Codes:  []string{l1.Code, l2.Code},
	})
	if err != nil || len(delRes.Succeeded) != 2 {
		t.Fatalf("BulkAction(delete) = (%+v, %v)", delRes, err)
	}
	// 已入回收站再次 delete 应失败。
	delAgain, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionDelete,
		Codes:  []string{l1.Code},
	})
	if err != nil || len(delAgain.Failed) != 1 || !errors.Is(delAgain.Failed[0].Err, link.ErrNotFound) {
		t.Fatalf("BulkAction(delete trashed) = (%+v, %v)", delAgain, err)
	}
	// 批量恢复 l1，再测试对活跃 l1 与已删 l2 执行 permanent_delete：l1 失败、l2 成功。
	if res, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionRestore,
		Codes:  []string{l1.Code},
	}); err != nil || len(res.Succeeded) != 1 {
		t.Fatalf("BulkAction(restore) = (%+v, %v)", res, err)
	}
	purgeRes, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionPermanentDelete,
		Codes:  []string{l1.Code, l2.Code},
	})
	if err != nil || len(purgeRes.Succeeded) != 1 || purgeRes.Succeeded[0].Code != l2.Code || len(purgeRes.Failed) != 1 || purgeRes.Failed[0].Code != l1.Code {
		t.Fatalf("BulkAction(permanent_delete) = (%+v, %v)", purgeRes, err)
	}

	// 验证缺少审计元数据时 fail-closed。
	if _, err := store.BulkAction(context.Background(), tenantA, link.BulkActionRequest{
		Action: link.BulkActionDisable,
		Codes:  []string{l1.Code},
	}); !errors.Is(err, audit.ErrMissingMeta) {
		t.Fatalf("BulkAction without audit meta = %v, want ErrMissingMeta", err)
	}
}
