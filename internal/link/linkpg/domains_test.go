package linkpg

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"ori/internal/audit"
	"ori/internal/audit/auditpg"
	"ori/internal/link"
	"ori/internal/pgtx"
)

func TestStoreDomainsLifecycleAndForceDelete(t *testing.T) {
	var verifyEvents []link.DomainVerifyRequestedEvent
	hook := pgtx.TxHook(func(_ context.Context, _ *sql.Tx, ev pgtx.TxEvent) error {
		if dv, ok := ev.(link.DomainVerifyRequestedEvent); ok {
			verifyEvents = append(verifyEvents, dv)
		}
		return nil
	})
	store, tenantA := newTestStoreWithOptions(t, WithTxHooks(hook))
	tenantB := insertTenant(t, store, "domain-other-tenant")
	ctx := testAuditCtx(context.Background())

	// 1. 创建域名（大写与尾点规范化、审计与 TxHook 事件）。
	dom, err := store.CreateDomain(ctx, tenantA, "GO.ACME.COM.", nil, 2)
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if dom.Host != "go.acme.com" || dom.Status != link.DomainStatusPending || !strings.HasPrefix(dom.VerificationToken, link.VerifyTokenPrefix) {
		t.Fatalf("created domain = %+v", dom)
	}
	if len(verifyEvents) != 1 || verifyEvents[0].DomainID != dom.ID || verifyEvents[0].Host != "go.acme.com" {
		t.Fatalf("verifyEvents after CreateDomain = %+v", verifyEvents)
	}

	// 同租户重复登记同域名返回 ErrDomainConflict；他租户允许并发创建 pending 记录防止未验证域名抢注与跨租户探测。
	if _, err := store.CreateDomain(ctx, tenantA, "go.acme.com", nil, 5); !errors.Is(err, link.ErrDomainConflict) {
		t.Fatalf("same-tenant CreateDomain conflict error = %v, want ErrDomainConflict", err)
	}
	tenantBPending, err := store.CreateDomain(ctx, tenantB, "go.acme.com", nil, 5)
	if err != nil || tenantBPending.Status != link.DomainStatusPending {
		t.Fatalf("cross-tenant CreateDomain while tenantA pending = (%+v, %v), want pending domain", tenantBPending, err)
	}

	// 上限控制：maxDomains=2。
	if _, err := store.CreateDomain(ctx, tenantA, "go2.acme.com", nil, 2); err != nil {
		t.Fatalf("CreateDomain 2nd: %v", err)
	}
	if _, err := store.CreateDomain(ctx, tenantA, "go3.acme.com", nil, 2); !errors.Is(err, link.ErrDomainLimitExceeded) {
		t.Fatalf("CreateDomain 3rd error = %v, want ErrDomainLimitExceeded", err)
	}

	// 跨租户不可见；GetDomainForVerify 可按 ID 读取供后台 DNS worker 使用。
	if _, err := store.GetDomain(ctx, tenantB, dom.ID); !errors.Is(err, link.ErrDomainNotFound) {
		t.Fatalf("GetDomain other tenant = %v, want ErrDomainNotFound", err)
	}
	if workerDom, err := store.GetDomainForVerify(context.Background(), dom.ID); err != nil || workerDom.Host != "go.acme.com" {
		t.Fatalf("GetDomainForVerify = (%+v, %v), want go.acme.com", workerDom, err)
	}

	// 2. 验证状态流转：failed（含超长错误 UTF-8 安全截断）-> RequestDomainVerify 重置 pending -> verified。
	longErr := strings.Repeat("错", 200) // 600 字节 > 512 字节数据库 CHECK 上限
	failedRes, err := store.UpdateDomainVerification(context.Background(), link.DomainVerificationParams{
		DomainID:  dom.ID,
		Verified:  false,
		LastError: longErr,
	})
	if err != nil {
		t.Fatalf("UpdateDomainVerification(failed): %v", err)
	}
	failedDom := failedRes.Domain
	if failedDom.Status != link.DomainStatusFailed || len(failedDom.LastError) > 512 || failedDom.LastCheckedAt == nil || failedRes.WasVerified || !failedRes.Applied || len(failedRes.ActiveCodes) != 0 {
		t.Fatalf("failedRes = %+v", failedRes)
	}

	requeued, err := store.RequestDomainVerify(ctx, tenantA, dom.ID)
	if err != nil {
		t.Fatalf("RequestDomainVerify: %v", err)
	}
	if requeued.Status != link.DomainStatusPending || requeued.LastError != "" {
		t.Fatalf("requeued = %+v, want pending and cleared LastError", requeued)
	}
	if len(verifyEvents) != 4 { // Create(A:go) + Create(B:go) + Create(A:go2) + RequestDomainVerify(A:go)
		t.Fatalf("verifyEvents count = %d, want 4", len(verifyEvents))
	}

	verifiedRes, err := store.UpdateDomainVerification(context.Background(), link.DomainVerificationParams{
		DomainID: dom.ID,
		Verified: true,
	})
	if err != nil {
		t.Fatalf("UpdateDomainVerification(verified): %v", err)
	}
	verifiedDom := verifiedRes.Domain
	if verifiedDom.Status != link.DomainStatusVerified || verifiedDom.VerifiedAt == nil || verifiedDom.LastError != "" || !verifiedRes.Applied {
		t.Fatalf("verifiedRes = %+v", verifiedRes)
	}
	if ok, err := store.IsVerifiedDomain(ctx, "go.acme.com"); err != nil || !ok {
		t.Fatalf("IsVerifiedDomain = (%v, %v), want (true, nil)", ok, err)
	}
	// tenantA 已通过 DNS 验证占定 go.acme.com 后，tenantB 的并发 pending 记录尝试转 verified 必须干净转 failed 而非破坏唯一约束。
	conflictedRes, err := store.UpdateDomainVerification(context.Background(), link.DomainVerificationParams{
		DomainID: tenantBPending.ID,
		Verified: true,
	})
	if err != nil {
		t.Fatalf("UpdateDomainVerification(tenantB conflict): %v", err)
	}
	conflictedB := conflictedRes.Domain
	if conflictedB.Status != link.DomainStatusFailed || !strings.Contains(conflictedB.LastError, "another organization") || conflictedRes.WasVerified || len(conflictedRes.ActiveCodes) != 0 {
		t.Fatalf("conflictedRes = %+v, want failed with another organization error and WasVerified=false", conflictedRes)
	}

	// 3. 域名绑定短链后测试 DeleteDomain(force=false/true)，含封禁链互斥保护与主域名名额释放。
	lActive := &link.Link{DomainID: &dom.ID, Code: "spring-sale", URL: "https://acme.example/spring", TenantID: tenantA}
	lBanned := &link.Link{DomainID: &dom.ID, Code: "bad-slug", URL: "https://evil.example/bad", TenantID: tenantA}
	for _, item := range []*link.Link{lActive, lBanned} {
		if err := store.Create(ctx, item); err != nil {
			t.Fatalf("Create %s: %v", item.Code, err)
		}
	}
	if _, err := store.Ban(ctx, dom.Host, lBanned.Code, link.BanReasonPhishing, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban custom link: %v", err)
	}

	listed, err := store.ListDomains(ctx, tenantA)
	if err != nil || len(listed) != 2 || listed[1].ID != dom.ID || listed[1].ActiveLinkCount != 2 {
		t.Fatalf("ListDomains = (%+v, %v), want dom with ActiveLinkCount=2", listed, err)
	}

	if _, err := store.DeleteDomain(ctx, tenantA, dom.ID, false); !errors.Is(err, link.ErrDomainInUse) {
		t.Fatalf("DeleteDomain(force=false) = %v, want ErrDomainInUse", err)
	}

	deletedRes, err := store.DeleteDomain(ctx, tenantA, dom.ID, true)
	if err != nil {
		t.Fatalf("DeleteDomain(force=true): %v", err)
	}
	if deletedRes.Host != "go.acme.com" || !deletedRes.WasVerified || !slices.Equal(deletedRes.AffectedCodes, []string{"spring-sale"}) {
		t.Fatalf("DeleteDomain(force=true) = %+v, want (go.acme.com, WasVerified=true, [spring-sale])", deletedRes)
	}
	if ok, err := store.IsVerifiedDomain(ctx, "go.acme.com"); err != nil || ok {
		t.Fatalf("IsVerifiedDomain after delete = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := store.GetDomainForVerify(context.Background(), dom.ID); !errors.Is(err, link.ErrDomainNotFound) {
		t.Fatalf("GetDomainForVerify after delete = %v, want ErrDomainNotFound", err)
	}

	// 封禁链接不能同时 deleted_at IS NOT NULL，且域名下短链对跳转失效。
	if _, err := store.GetByHostCode(ctx, "go.acme.com", "spring-sale"); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("GetByHostCode after DeleteDomain = %v, want ErrNotFound", err)
	}

	// 软删释放已验证主机名占坑：他租户已有 pending 记录此时可通过 DNS 验证接管 go.acme.com。
	reboundRes, err := store.UpdateDomainVerification(context.Background(), link.DomainVerificationParams{
		DomainID: tenantBPending.ID,
		Verified: true,
	})
	if err != nil || reboundRes.Domain.TenantID != tenantB || reboundRes.Domain.Status != link.DomainStatusVerified {
		t.Fatalf("rebind go.acme.com on tenantB = (%+v, %v), want verified", reboundRes, err)
	}

	// 审计日志检查。
	audits, err := auditpg.NewStore(store.db).ListAuditLogs(ctx, audit.ListOptions{
		TenantID:   tenantA,
		TargetType: audit.TargetDomain,
		TargetID:   strconv.FormatInt(dom.ID, 10),
		Limit:      20,
	})
	if err != nil {
		t.Fatalf("ListAuditLogs domain: %v", err)
	}
	if len(audits) < 5 { // create + verify(fail) + verify(manual) + verify(ok) + delete
		t.Fatalf("domain audit entries = %d, want >= 5", len(audits))
	}
}

func TestStoreMultiDomainSlugsIsolationAndAmbiguity(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	pendingDom, err := store.CreateDomain(ctx, tenantID, "pending.acme.com", nil, 10)
	if err != nil {
		t.Fatalf("CreateDomain pending: %v", err)
	}
	verifiedDom, err := store.CreateDomain(ctx, tenantID, "go.acme.com", nil, 10)
	if err != nil {
		t.Fatalf("CreateDomain verified: %v", err)
	}
	if _, err := store.UpdateDomainVerification(ctx, link.DomainVerificationParams{
		DomainID: verifiedDom.ID,
		Verified: true,
	}); err != nil {
		t.Fatalf("verify domain: %v", err)
	}

	// 未验证域名禁止创建短链。
	if err := store.Create(ctx, &link.Link{DomainID: &pendingDom.ID, Code: "launch", URL: "https://example.com/1", TenantID: tenantID}); !errors.Is(err, link.ErrDomainNotVerified) {
		t.Fatalf("Create on unverified domain = %v, want ErrDomainNotVerified", err)
	}

	// 同租户在默认域和自定义域名均可创建同名自定义 slug。
	defLink := &link.Link{Code: "spring-sale", URL: "https://default.example/spring", TenantID: tenantID}
	cusLink := &link.Link{DomainID: &verifiedDom.ID, Code: "spring-sale", URL: "https://acme.example/spring", TenantID: tenantID}
	if err := store.Create(ctx, defLink); err != nil {
		t.Fatalf("Create default slug: %v", err)
	}
	if err := store.Create(ctx, cusLink); err != nil {
		t.Fatalf("Create custom slug: %v", err)
	}
	if cusLink.DomainHost != "go.acme.com" || cusLink.ShortPath() != "/spring-sale" || defLink.ShortPath() != "/r/spring-sale" {
		t.Fatalf("unexpected domain host / short path: def=%+v cus=%+v", defLink, cusLink)
	}

	// 同域名作用域下自定义短码冲突返回 ErrCodeConflict，不消耗多次随机重试。
	if err := store.Create(ctx, &link.Link{DomainID: &verifiedDom.ID, Code: "spring-sale", URL: "https://acme.example/dup", TenantID: tenantID}); !errors.Is(err, link.ErrCodeConflict) {
		t.Fatalf("duplicate custom slug = %v, want ErrCodeConflict", err)
	}

	// GetByHostCode 严格按域名隔离。
	gotDef, err := store.GetByHostCode(ctx, "", "spring-sale")
	if err != nil || gotDef.URL != defLink.URL {
		t.Fatalf("GetByHostCode default = (%+v, %v)", gotDef, err)
	}
	gotCus, err := store.GetByHostCode(ctx, "go.acme.com", "spring-sale")
	if err != nil || gotCus.URL != cusLink.URL || gotCus.DomainHost != "go.acme.com" {
		t.Fatalf("GetByHostCode custom = (%+v, %v)", gotCus, err)
	}

	// 未传 domain_id（nil）对跨域名重名短码执行单链操作返回 ErrAmbiguousCode；显式 0 或 verifiedDom.ID 可精确操作。
	if _, err := store.GetForTenant(ctx, tenantID, "spring-sale", nil); !errors.Is(err, link.ErrAmbiguousCode) {
		t.Fatalf("GetForTenant(nil) = %v, want ErrAmbiguousCode", err)
	}
	if _, err := store.Delete(ctx, tenantID, "spring-sale", nil); !errors.Is(err, link.ErrAmbiguousCode) {
		t.Fatalf("Delete(nil) = %v, want ErrAmbiguousCode", err)
	}
	defaultDomainScope := int64(0)
	if _, err := store.GetForTenant(ctx, tenantID, "spring-sale", &defaultDomainScope); err != nil {
		t.Fatalf("GetForTenant(0) default = %v", err)
	}
	if got, err := store.GetForTenant(ctx, tenantID, "spring-sale", &verifiedDom.ID); err != nil || got.DomainHost != "go.acme.com" {
		t.Fatalf("GetForTenant(dom.ID) = (%+v, %v)", got, err)
	}

	// List 按 DomainID 精确过滤（0 vs &verifiedDom.ID）。
	defOnly, err := store.List(ctx, link.ListOptions{TenantID: tenantID, DomainID: &defaultDomainScope, Limit: 10, Sort: link.SortID})
	if err != nil || len(defOnly) != 1 || defOnly[0].ID != defLink.ID {
		t.Fatalf("List(domain=0) = (%+v, %v)", defOnly, err)
	}
	cusOnly, err := store.List(ctx, link.ListOptions{TenantID: tenantID, DomainID: &verifiedDom.ID, Limit: 10, Sort: link.SortID, Query: "spring-sale"})
	if err != nil || len(cusOnly) != 1 || cusOnly[0].ID != cusLink.ID || cusOnly[0].DomainHost != "go.acme.com" {
		t.Fatalf("List(domain=custom) = (%+v, %v)", cusOnly, err)
	}

	// BulkAction 未传 domain_id 时把重名 code 记入 Failed(ErrAmbiguousCode)，指定 domain_id 可批量操作。
	bulkAmbig, err := store.BulkAction(ctx, tenantID, link.BulkActionRequest{Action: link.BulkActionDisable, Codes: []string{"spring-sale"}})
	if err != nil || len(bulkAmbig.Failed) != 1 || !errors.Is(bulkAmbig.Failed[0].Err, link.ErrAmbiguousCode) {
		t.Fatalf("BulkAction ambiguous = (%+v, %v)", bulkAmbig, err)
	}
	bulkCus, err := store.BulkAction(ctx, tenantID, link.BulkActionRequest{Action: link.BulkActionDisable, DomainID: &verifiedDom.ID, Codes: []string{"spring-sale"}})
	if err != nil || len(bulkCus.Succeeded) != 1 || bulkCus.Succeeded[0].DomainHost != "go.acme.com" {
		t.Fatalf("BulkAction scoped = (%+v, %v)", bulkCus, err)
	}

	// Ban/Unban 按域名作用域隔离；BanIfURL 按主键跨域名精准定位。
	if _, err := store.Ban(ctx, "go.acme.com", "spring-sale", link.BanReasonSpam, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban custom host: %v", err)
	}
	if _, err := store.GetByHostCode(ctx, "", "spring-sale"); err != nil {
		t.Fatalf("default spring-sale affected by custom domain ban: %v", err)
	}
	if _, err := store.Unban(ctx, "go.acme.com", "spring-sale"); err != nil {
		t.Fatalf("Unban custom host: %v", err)
	}
	if _, err := store.BanIfURL(ctx, cusLink.ID, cusLink.URL, link.BanReasonPhishing, link.BanSourceRisk); err != nil {
		t.Fatalf("BanIfURL custom link by ID: %v", err)
	}
	if _, err := store.GetByHostCode(ctx, "", "spring-sale"); err != nil {
		t.Fatalf("default spring-sale affected by custom link ID ban: %v", err)
	}
}

func TestStoreDomainCacheSecurityAndReverifyFailure(t *testing.T) {
	store, tenantA := newTestStore(t)
	tenantB := insertTenant(t, store, "domain-rebind-tenant-b")
	ctx := testAuditCtx(context.Background())

	domA, err := store.CreateDomain(ctx, tenantA, "brand.example.com", nil, 10)
	if err != nil {
		t.Fatalf("CreateDomain A: %v", err)
	}
	if _, err := store.UpdateDomainVerification(ctx, link.DomainVerificationParams{
		DomainID: domA.ID,
		Verified: true,
	}); err != nil {
		t.Fatalf("verify domA: %v", err)
	}

	l1 := &link.Link{DomainID: &domA.ID, Code: "promo", URL: "https://a.example/promo", TenantID: tenantA}
	l2 := &link.Link{DomainID: &domA.ID, Code: "sale", URL: "https://a.example/sale", TenantID: tenantA}
	for _, l := range []*link.Link{l1, l2} {
		if err := store.Create(ctx, l); err != nil {
			t.Fatalf("Create %s: %v", l.Code, err)
		}
	}
	if _, err := store.Ban(ctx, "brand.example.com", "sale", link.BanReasonSpam, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban sale: %v", err)
	}

	// 1. 已验证域名复检失败转为 failed：必须返回活跃短码列表并阻断 Update / BulkAction(enable) / Unban。
	failedRes, err := store.UpdateDomainVerification(ctx, link.DomainVerificationParams{
		DomainID:  domA.ID,
		Verified:  false,
		LastError: "DNS TXT record not found",
	})
	if err != nil || failedRes.Domain.Status != link.DomainStatusFailed || !failedRes.WasVerified || !failedRes.Applied {
		t.Fatalf("UpdateDomainVerification(failed) = (%+v, %v)", failedRes, err)
	}
	if len(failedRes.ActiveCodes) != 2 || !slices.Contains(failedRes.ActiveCodes, "promo") || !slices.Contains(failedRes.ActiveCodes, "sale") {
		t.Fatalf("activeCodes on verified->failed = %v, want [promo sale]", failedRes.ActiveCodes)
	}

	newURL := "https://a.example/updated"
	if _, err := store.Update(ctx, tenantA, "promo", &domA.ID, link.Update{URL: &newURL}); !errors.Is(err, link.ErrDomainNotVerified) {
		t.Fatalf("Update on failed domain = %v, want ErrDomainNotVerified", err)
	}
	enableRes, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionEnable, DomainID: &domA.ID, Codes: []string{"promo"},
	})
	if err != nil || len(enableRes.Succeeded) != 0 || len(enableRes.Failed) != 1 || !errors.Is(enableRes.Failed[0].Err, link.ErrDomainNotVerified) {
		t.Fatalf("BulkAction(enable) on failed domain = (%+v, %v), want ErrDomainNotVerified", enableRes, err)
	}
	if _, err := store.Unban(ctx, "brand.example.com", "sale"); !errors.Is(err, link.ErrDomainNotVerified) {
		t.Fatalf("Unban on failed domain = %v, want ErrDomainNotVerified", err)
	}

	// 2. Tenant A 强制删除已降级为 failed 的域名（promo 入回收站，但因删除前非 verified 返回 WasVerified=false/AffectedCodes=nil），
	// Tenant B 重新绑定并验证 brand.example.com。
	delARes, err := store.DeleteDomain(ctx, tenantA, domA.ID, true)
	if err != nil {
		t.Fatalf("DeleteDomain A force: %v", err)
	}
	if delARes.Host != "brand.example.com" || delARes.WasVerified || len(delARes.AffectedCodes) != 0 {
		t.Fatalf("DeleteDomain A (failed) = %+v, want Host=brand.example.com WasVerified=false AffectedCodes=nil", delARes)
	}
	domB, err := store.CreateDomain(ctx, tenantB, "brand.example.com", nil, 10)
	if err != nil {
		t.Fatalf("CreateDomain B: %v", err)
	}
	if _, err := store.UpdateDomainVerification(ctx, link.DomainVerificationParams{
		DomainID: domB.ID,
		Verified: true,
	}); err != nil {
		t.Fatalf("verify domB: %v", err)
	}
	lB := &link.Link{DomainID: &domB.ID, Code: "promo", URL: "https://b.example/promo", TenantID: tenantB}
	if err := store.Create(ctx, lB); err != nil {
		t.Fatalf("Create B promo: %v", err)
	}

	// Tenant A 绝不能恢复已删域名下的短链。
	if _, err := store.Restore(ctx, tenantA, "promo", nil); !errors.Is(err, link.ErrDomainNotFound) {
		t.Fatalf("Restore on deleted domain = %v, want ErrDomainNotFound", err)
	}
	bulkRestore, err := store.BulkAction(ctx, tenantA, link.BulkActionRequest{
		Action: link.BulkActionRestore, Codes: []string{"promo"},
	})
	if err != nil || len(bulkRestore.Succeeded) != 0 || len(bulkRestore.Failed) != 1 || !errors.Is(bulkRestore.Failed[0].Err, link.ErrDomainNotFound) {
		t.Fatalf("BulkAction(restore) on deleted domain = (%+v, %v), want ErrDomainNotFound", bulkRestore, err)
	}

	// 异步风控 BanIfURL 命中 Tenant A 已删域名短链时，不得返回 brand.example.com 污染 Tenant B 缓存。
	bannedA, err := store.BanIfURL(ctx, l1.ID, l1.URL, link.BanReasonPhishing, link.BanSourceRisk)
	if err != nil {
		t.Fatalf("BanIfURL on deleted domain link: %v", err)
	}
	if bannedA.DomainID == nil || *bannedA.DomainID != domA.ID || bannedA.DomainHost != "" {
		t.Fatalf("BanIfURL on deleted domain returned DomainID=%v DomainHost=%q, want (%d, \"\")", bannedA.DomainID, bannedA.DomainHost, domA.ID)
	}

	// Tenant B 彻底删除已删域名下的回收站短链时，必须允许删库但返回 Cacheable=false 且 Target.Host=""。
	l3 := &link.Link{DomainID: &domB.ID, Code: "purge-me", URL: "https://b.example/purge", TenantID: tenantB}
	if err := store.Create(ctx, l3); err != nil {
		t.Fatalf("Create B purge-me: %v", err)
	}
	delBRes, err := store.DeleteDomain(ctx, tenantB, domB.ID, true)
	if err != nil {
		t.Fatalf("DeleteDomain B force: %v", err)
	}
	if delBRes.Host != "brand.example.com" || !delBRes.WasVerified || !slices.Contains(delBRes.AffectedCodes, "purge-me") {
		t.Fatalf("DeleteDomain B (verified) = %+v, want WasVerified=true containing purge-me", delBRes)
	}
	permRes, err := store.PermanentDelete(ctx, tenantB, "purge-me", nil)
	if err != nil {
		t.Fatalf("PermanentDelete on deleted domain: %v", err)
	}
	if permRes.Cacheable || permRes.Target.Host != "" {
		t.Fatalf("PermanentDelete on deleted domain = %+v, want (Target.Host:\"\", Cacheable:false)", permRes)
	}
}

func TestStoreCrossDomainActiveVsTrashedDisambiguationAndUnbanDeletedTenant(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	dom, err := store.CreateDomain(ctx, tenantID, "go.disambig.example", nil, 10)
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if _, err := store.UpdateDomainVerification(ctx, link.DomainVerificationParams{
		DomainID: dom.ID,
		Verified: true,
	}); err != nil {
		t.Fatalf("verify domain: %v", err)
	}

	// 同租户在默认域与自定义域建同名短码；将默认域软删入回收站后，未传 domain_id 对活跃/回收站操作不应互报 ErrAmbiguousCode。
	defLink := &link.Link{Code: "shared-slug", URL: "https://default.example/1", TenantID: tenantID}
	cusLink := &link.Link{DomainID: &dom.ID, Code: "shared-slug", URL: "https://custom.example/1", TenantID: tenantID}
	if err := store.Create(ctx, defLink); err != nil {
		t.Fatalf("Create default: %v", err)
	}
	if err := store.Create(ctx, cusLink); err != nil {
		t.Fatalf("Create custom: %v", err)
	}
	defScope := int64(0)
	if _, err := store.Delete(ctx, tenantID, "shared-slug", &defScope); err != nil {
		t.Fatalf("Delete default: %v", err)
	}

	// 仅剩自定义域活跃：BulkAction(disable) 与 Delete(nil) 不应被默认域回收站记录干扰。
	bulkDisable, err := store.BulkAction(ctx, tenantID, link.BulkActionRequest{
		Action: link.BulkActionDisable,
		Codes:  []string{"shared-slug"},
	})
	if err != nil || len(bulkDisable.Succeeded) != 1 || bulkDisable.Succeeded[0].ID != cusLink.ID {
		t.Fatalf("BulkAction(disable) with trashed sibling = (%+v, %v), want custom link succeeded", bulkDisable, err)
	}
	// 仅剩默认域在回收站：Restore(nil) 不应被自定义域活跃记录干扰。
	restored, err := store.Restore(ctx, tenantID, "shared-slug", nil)
	if err != nil || restored.ID != defLink.ID {
		t.Fatalf("Restore(nil) with active sibling = (%+v, %v), want default link restored", restored, err)
	}
	// 再次软删自定义域，然后用 Delete(nil) 软删默认域与 PermanentDelete(nil) 永久清理仅存的一条回收站记录。
	if _, err := store.Delete(ctx, tenantID, "shared-slug", &dom.ID); err != nil {
		t.Fatalf("Delete custom: %v", err)
	}
	if _, err := store.PermanentDelete(ctx, tenantID, "shared-slug", nil); err != nil {
		t.Fatalf("PermanentDelete(nil) with active sibling: %v", err)
	}
	if _, err := store.Delete(ctx, tenantID, "shared-slug", nil); err != nil {
		t.Fatalf("Delete(nil) remaining active link: %v", err)
	}

	// 验证 RequestDomainVerify 推进 updated_at 并使旧的并发失败校验无法覆写新状态。
	pendingDom, err := store.CreateDomain(ctx, tenantID, "race.disambig.example", nil, 10)
	if err != nil {
		t.Fatalf("CreateDomain race: %v", err)
	}
	staleUpdatedAt := pendingDom.UpdatedAt
	requeued, err := store.RequestDomainVerify(ctx, tenantID, pendingDom.ID)
	if err != nil {
		t.Fatalf("RequestDomainVerify: %v", err)
	}
	if !requeued.UpdatedAt.After(staleUpdatedAt) {
		// 若在同一微秒内执行，至少验证手动触发后再次更新不会被旧时间戳覆盖。
		if _, err := store.db.ExecContext(ctx, `UPDATE domains SET updated_at = updated_at + interval '1 second' WHERE id = $1`, pendingDom.ID); err != nil {
			t.Fatalf("bump updated_at: %v", err)
		}
	}
	staleRes, err := store.UpdateDomainVerification(ctx, link.DomainVerificationParams{
		DomainID:          pendingDom.ID,
		ExpectedUpdatedAt: staleUpdatedAt,
		Verified:          false,
		LastError:         "stale dns timeout",
	})
	if err != nil || staleRes.Applied || staleRes.Domain.Status != link.DomainStatusPending {
		t.Fatalf("UpdateDomainVerification stale = (res=%+v err=%v), want Applied=false status=pending", staleRes, err)
	}

	// 验证已软删（解散）租户下的封禁短链禁止 Unban，防止重新回填正缓存恢复跳转。
	dissolvedTenant := insertTenant(t, store, "dissolved-org")
	dissolvedLink := &link.Link{Code: "dissolved-1", URL: "https://dissolved.example/1", TenantID: dissolvedTenant}
	if err := store.Create(ctx, dissolvedLink); err != nil {
		t.Fatalf("Create dissolved link: %v", err)
	}
	if _, err := store.Ban(ctx, "", dissolvedLink.Code, link.BanReasonPhishing, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban dissolved link: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE tenants SET deleted_at = now() WHERE id = $1`, dissolvedTenant); err != nil {
		t.Fatalf("soft delete tenant: %v", err)
	}
	if _, err := store.Unban(ctx, "", dissolvedLink.Code); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("Unban on soft-deleted tenant = %v, want ErrNotFound", err)
	}
}
