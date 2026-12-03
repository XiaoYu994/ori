package identitypg

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/platform/job"
)

func TestUpdateOrgNameAndPermissions(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	owner, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        identity.EmailIssuer,
		Subject:       "org-owner@example.com",
		Email:         "org-owner@example.com",
		EmailVerified: true,
		Name:          "Owner",
	}, time.Hour)
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	admin, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        identity.EmailIssuer,
		Subject:       "org-admin@example.com",
		Email:         "org-admin@example.com",
		EmailVerified: true,
		Name:          "Admin",
	}, time.Hour)
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}

	org, err := store.CreateOrgForUser(ctx, owner.User.ID, "Alpha Org", 10)
	if err != nil {
		t.Fatalf("CreateOrgForUser: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'admin')`,
		admin.User.ID, org.ID,
	); err != nil {
		t.Fatalf("insert admin membership: %v", err)
	}

	// 非 owner 拒绝修改。
	if _, err := store.UpdateOrgName(ctx, identity.UpdateOrgParams{
		TenantID: org.ID, ActorUserID: admin.User.ID, Name: "Hacked",
	}); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("admin UpdateOrgName err = %v, want ErrForbidden", err)
	}

	// owner 修改组织名称成功并写入 org.update 审计日志。
	updated, err := store.UpdateOrgName(ctx, identity.UpdateOrgParams{
		TenantID: org.ID, ActorUserID: owner.User.ID, Name: "  Beta Org  ",
	})
	if err != nil {
		t.Fatalf("owner UpdateOrgName: %v", err)
	}
	if updated.Name != "Beta Org" || updated.Role != identity.RoleOwner {
		t.Fatalf("updated = %+v", updated)
	}

	// 同名幂等不重复写审计日志。
	if _, err := store.UpdateOrgName(ctx, identity.UpdateOrgParams{
		TenantID: org.ID, ActorUserID: owner.User.ID, Name: "Beta Org",
	}); err != nil {
		t.Fatalf("idempotent UpdateOrgName: %v", err)
	}

	var updateAuditCount int
	if err := store.db.QueryRowContext(ctx,
		`SELECT count(*) FROM audit_logs WHERE tenant_id = $1 AND action = $2`,
		org.ID, string(audit.ActionOrgUpdate),
	).Scan(&updateAuditCount); err != nil {
		t.Fatalf("count org.update audit logs: %v", err)
	}
	if updateAuditCount != 1 {
		t.Fatalf("org.update audit count = %d, want 1", updateAuditCount)
	}
}

func TestLeaveOrgLastOwnerAndConcurrency(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	owner1, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: identity.EmailIssuer, Subject: "leave-o1@example.com", Email: "leave-o1@example.com", EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("create owner1: %v", err)
	}
	owner2, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: identity.EmailIssuer, Subject: "leave-o2@example.com", Email: "leave-o2@example.com", EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("create owner2: %v", err)
	}
	member, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: identity.EmailIssuer, Subject: "leave-m@example.com", Email: "leave-m@example.com", EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("create member: %v", err)
	}

	org, err := store.CreateOrgForUser(ctx, owner1.User.ID, "Leave Test Org", 10)
	if err != nil {
		t.Fatalf("CreateOrgForUser: %v", err)
	}

	// 唯一 owner 不能退出。
	if err := store.LeaveOrg(ctx, org.ID, owner1.User.ID); !errors.Is(err, identity.ErrLastOwner) {
		t.Fatalf("sole owner LeaveOrg err = %v, want ErrLastOwner", err)
	}

	// 加入 member 与第二名 owner。
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $3, 'member'), ($2, $3, 'owner')`,
		member.User.ID, owner2.User.ID, org.ID,
	); err != nil {
		t.Fatalf("insert memberships: %v", err)
	}

	// 普通成员可以退出并记录 member.leave 审计日志。
	if err := store.LeaveOrg(ctx, org.ID, member.User.ID); err != nil {
		t.Fatalf("member LeaveOrg: %v", err)
	}
	if _, err := store.AuthenticateSessionForOrg(ctx, member.Token, org.ID); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Fatalf("member after leave AuthenticateSessionForOrg err = %v, want ErrOrgNotFound", err)
	}

	// 两名 owner 并发退出同一组织：只能有 1 名成功，另一名必须触发 ErrLastOwner。
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, uid := range []int64{owner1.User.ID, owner2.User.ID} {
		wg.Add(1)
		go func(idx int, userID int64) {
			defer wg.Done()
			<-start
			errs[idx] = store.LeaveOrg(ctx, org.ID, userID)
		}(i, uid)
	}
	close(start)
	wg.Wait()

	var okCount, lastOwnerCount int
	for _, e := range errs {
		switch {
		case e == nil:
			okCount++
		case errors.Is(e, identity.ErrLastOwner):
			lastOwnerCount++
		default:
			t.Fatalf("unexpected concurrent leave err: %v", e)
		}
	}
	if okCount != 1 || lastOwnerCount != 1 {
		t.Fatalf("concurrent owner leave = ok:%d lastOwner:%d (errs=%v), want 1/1", okCount, lastOwnerCount, errs)
	}
}

func TestDeleteOrgSoftDeleteFilteringAndPurge(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	owner, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: identity.EmailIssuer, Subject: "del-owner@example.com", Email: "del-owner@example.com", EmailVerified: true, Name: "Owner",
	}, time.Hour)
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	other, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: identity.EmailIssuer, Subject: "del-other@example.com", Email: "del-other@example.com", EmailVerified: true, Name: "Other",
	}, time.Hour)
	if err != nil {
		t.Fatalf("create other: %v", err)
	}

	org1, err := store.CreateOrgForUser(ctx, owner.User.ID, "Doomed Org", 2)
	if err != nil {
		t.Fatalf("create org1: %v", err)
	}
	org2, err := store.CreateOrgForUser(ctx, owner.User.ID, "Active Org", 2)
	if err != nil {
		t.Fatalf("create org2: %v", err)
	}
	// 验证上限已满（maxOwned=2）。
	if _, err := store.CreateOrgForUser(ctx, owner.User.ID, "Third Org", 2); !errors.Is(err, identity.ErrOrgLimitExceeded) {
		t.Fatalf("3rd org before delete err = %v, want ErrOrgLimitExceeded", err)
	}

	// 准备 org1 下的短链（含默认域、自定义域名与已封禁短链）、API Key、Webhook、待兑现/已失效邀请。
	var customDomainID int64
	if err := store.db.QueryRowContext(ctx, `
INSERT INTO domains (tenant_id, host, status, verification_token, verified_at)
VALUES ($1, 'go.acme-dissolve.test', 'verified', 'ori-verify=0123456789abcdef', now())
RETURNING id
`, org1.ID).Scan(&customDomainID); err != nil {
		t.Fatalf("seed org1 domain: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO links (code, url, tenant_id, domain_id) VALUES
    ('actv1111', 'https://example.com/1', $1, NULL),
    ('actv2222', 'https://example.com/2', $1, NULL),
    ('brand1', 'https://example.com/brand', $1, $2)
`, org1.ID, customDomainID); err != nil {
		t.Fatalf("seed org1 links: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO links (code, url, tenant_id, banned_at, ban_reason, ban_source)
VALUES ('band3333', 'https://evil.example', $1, now(), 'phishing', 'operator')
`, org1.ID); err != nil {
		t.Fatalf("seed org1 banned link: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO webhooks (tenant_id, url, events, secret_ciphertext, secret_prefix, enabled)
VALUES ($1, 'https://hooks.example.com/cb', ARRAY['link.created'], decode(repeat('ab', 40), 'hex'), 'whsec_test11', TRUE)
`, org1.ID); err != nil {
		t.Fatalf("seed org1 webhook: %v", err)
	}

	issuedKey, err := store.IssueAPIKey(ctx, IssueAPIKeyParams{
		TenantID: org1.ID,
		KeyName:  "ci-key",
		Scopes:   identity.AllAPIKeyScopes(),
	})
	if err != nil {
		t.Fatalf("IssueAPIKey: %v", err)
	}
	pendingInv, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID:  org1.ID,
		Email:     "del-other@example.com",
		Role:      identity.RoleMember,
		InvitedBy: &owner.User.ID,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}

	// 确认名不匹配必须拒绝且零副作用。
	if _, err := store.DeleteOrg(ctx, identity.DeleteOrgParams{
		TenantID: org1.ID, ActorUserID: owner.User.ID, ConfirmName: "Wrong Name",
	}); !errors.Is(err, identity.ErrOrgDeleteConfirmMismatch) {
		t.Fatalf("mismatch DeleteOrg err = %v, want ErrOrgDeleteConfirmMismatch", err)
	}

	// 受保护内置组织（external_id 命中 ProtectedExternalIDs）必须拒绝解散，且保留完整状态。
	if _, err := store.db.ExecContext(ctx, `UPDATE tenants SET external_id = 'demo:team' WHERE id = $1`, org2.ID); err != nil {
		t.Fatalf("mark org2 protected: %v", err)
	}
	if _, err := store.DeleteOrg(ctx, identity.DeleteOrgParams{
		TenantID:             org2.ID,
		ActorUserID:          owner.User.ID,
		ConfirmName:          org2.Name,
		ProtectedExternalIDs: []string{"demo:team"},
	}); !errors.Is(err, identity.ErrOrgProtected) {
		t.Fatalf("protected DeleteOrg err = %v, want ErrOrgProtected", err)
	}
	var org2DeletedAt any
	if err := store.db.QueryRowContext(ctx, `SELECT deleted_at FROM tenants WHERE id = $1`, org2.ID).Scan(&org2DeletedAt); err != nil || org2DeletedAt != nil {
		t.Fatalf("protected org2 deleted_at = %v, err=%v; want nil", org2DeletedAt, err)
	}

	// 正确确认名解散 org1。
	res, err := store.DeleteOrg(ctx, identity.DeleteOrgParams{
		TenantID: org1.ID, ActorUserID: owner.User.ID, ConfirmName: "Doomed Org",
	})
	if err != nil {
		t.Fatalf("DeleteOrg: %v", err)
	}
	if len(res.AffectedDomainHosts) != 1 || res.AffectedDomainHosts[0] != "go.acme-dissolve.test" {
		t.Fatalf("AffectedDomainHosts = %v, want [go.acme-dissolve.test]", res.AffectedDomainHosts)
	}
	if len(res.AffectedLinks) != 3 {
		t.Fatalf("AffectedLinks = %+v, want 3 non-banned links", res.AffectedLinks)
	}
	gotAffected := make(map[identity.AffectedLink]bool, len(res.AffectedLinks))
	for _, al := range res.AffectedLinks {
		gotAffected[al] = true
	}
	for _, wantAL := range []identity.AffectedLink{
		{Host: "", Code: "actv1111"},
		{Host: "", Code: "actv2222"},
		{Host: "go.acme-dissolve.test", Code: "brand1"},
	} {
		if !gotAffected[wantAL] {
			t.Fatalf("AffectedLinks = %+v, missing %+v", res.AffectedLinks, wantAL)
		}
	}

	// 验证级联状态与各类软删过滤。
	info, err := store.GetSessionInfo(ctx, owner.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo: %v", err)
	}
	if len(info.Orgs) != 1 || info.Orgs[0].ID != org2.ID {
		t.Fatalf("GetSessionInfo orgs = %+v, want only org2 (%d)", info.Orgs, org2.ID)
	}
	if _, err := store.AuthenticateSessionForOrg(ctx, owner.Token, org1.ID); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Fatalf("AuthenticateSessionForOrg(org1) = %v, want ErrOrgNotFound", err)
	}
	if _, err := store.Authenticate(ctx, issuedKey.Plaintext); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("API Key Authenticate(org1) = %v, want ErrUnauthenticated", err)
	}
	if _, err := store.PreviewInvitation(ctx, pendingInv.Token, 0); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("PreviewInvitation(org1) = %v, want ErrInvitationInvalid", err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: other.User.ID, Token: pendingInv.Token}); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("AcceptInvitation(org1) = %v, want ErrInvitationInvalid", err)
	}
	if _, err := store.GetInvitationEmailTarget(ctx, pendingInv.Invitation.ID); !errors.Is(err, identity.ErrInvitationNotFound) {
		t.Fatalf("GetInvitationEmailTarget(org1) = %v, want ErrInvitationNotFound", err)
	}
	if _, err := store.GetTenantLimits(ctx, org1.ID); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("GetTenantLimits(org1) = %v, want ErrTenantNotFound", err)
	}
	if _, err := store.SetTenantLimits(ctx, org1.ID, SetTenantLimitsParams{LinkQuota: new(int64(500))}); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("SetTenantLimits(org1) = %v, want ErrTenantNotFound", err)
	}

	// 已解散组织不占 DefaultMaxOwnedOrgs 名额，现在可再建第 3 个组织。
	org3, err := store.CreateOrgForUser(ctx, owner.User.ID, "Reborn Org", 2)
	if err != nil {
		t.Fatalf("CreateOrgForUser after dissolve: %v", err)
	}

	// 已封禁链接必须保持 deleted_at IS NULL（满足互斥约束），非封禁链接与域名已软删。
	var bannedDeletedCount, activeNonDeletedCount, activeDomainCount, enabledWebhookCount, activeKeyCount, pendingInvCount int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM links WHERE tenant_id = $1 AND banned_at IS NOT NULL AND deleted_at IS NOT NULL`, org1.ID).Scan(&bannedDeletedCount); err != nil {
		t.Fatalf("check banned links: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM links WHERE tenant_id = $1 AND deleted_at IS NULL AND banned_at IS NULL`, org1.ID).Scan(&activeNonDeletedCount); err != nil {
		t.Fatalf("check active links: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM domains WHERE tenant_id = $1 AND deleted_at IS NULL`, org1.ID).Scan(&activeDomainCount); err != nil {
		t.Fatalf("check domains: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM webhooks WHERE tenant_id = $1 AND enabled = TRUE`, org1.ID).Scan(&enabledWebhookCount); err != nil {
		t.Fatalf("check webhooks: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM api_keys WHERE tenant_id = $1 AND revoked_at IS NULL`, org1.ID).Scan(&activeKeyCount); err != nil {
		t.Fatalf("check api_keys: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM invitations WHERE tenant_id = $1 AND revoked_at IS NULL`, org1.ID).Scan(&pendingInvCount); err != nil {
		t.Fatalf("check invitations: %v", err)
	}
	if bannedDeletedCount != 0 || activeNonDeletedCount != 0 || activeDomainCount != 0 || enabledWebhookCount != 0 || activeKeyCount != 0 || pendingInvCount != 0 {
		t.Fatalf("cascade check failed: bannedDeleted=%d activeNonDeleted=%d activeDomains=%d enabledHooks=%d activeKeys=%d pendingInv=%d",
			bannedDeletedCount, activeNonDeletedCount, activeDomainCount, enabledWebhookCount, activeKeyCount, pendingInvCount)
	}

	// 验证 org.delete 审计与 tenant.purge 任务已入队。
	if got := countJobsByKind(t, store, job.KindTenantPurge); got != 1 {
		t.Fatalf("tenant.purge jobs = %d, want 1", got)
	}

	// 活跃组织调用 PurgeSoftDeletedTenantBatch 必须返回 ErrTenantNotSoftDeleted。
	if _, err := store.PurgeSoftDeletedTenantBatch(ctx, org3.ID, 100); !errors.Is(err, ErrTenantNotSoftDeleted) {
		t.Fatalf("PurgeSoftDeletedTenantBatch(active org3) = %v, want ErrTenantNotSoftDeleted", err)
	}

	// 已解散组织调用 PurgeSoftDeletedTenantBatch 清理附属记录但保留审计日志。
	purged, err := store.PurgeSoftDeletedTenantBatch(ctx, org1.ID, 100)
	if err != nil {
		t.Fatalf("PurgeSoftDeletedTenantBatch(org1): %v", err)
	}
	if purged == 0 {
		t.Fatalf("purged rows = 0, want > 0")
	}
	var auditCount int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_logs WHERE tenant_id = $1 AND action = $2`, org1.ID, string(audit.ActionOrgDelete)).Scan(&auditCount); err != nil {
		t.Fatalf("count org.delete audit: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("org.delete audit count = %d, want 1", auditCount)
	}
	var remainingDomains int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM domains WHERE tenant_id = $1`, org1.ID).Scan(&remainingDomains); err != nil {
		t.Fatalf("count remaining domains: %v", err)
	}
	if remainingDomains != 0 {
		t.Fatalf("remaining domains = %d, want 0 after purge", remainingDomains)
	}
}
