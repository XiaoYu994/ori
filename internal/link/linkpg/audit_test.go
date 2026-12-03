package linkpg

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"ori/internal/audit"
	"ori/internal/audit/auditpg"
	"ori/internal/identity"
	"ori/internal/identity/identitypg"
	"ori/internal/link"
)

func TestAuditLogsLifecycleAndIsolation(t *testing.T) {
	store, tenant1 := newTestStore(t)
	auditStore := auditpg.NewStore(store.db)
	ctx := context.Background()

	// 1. CLI 新建租户并签发 API Key：同时写 org.create 与 apikey.issue，且绝不泄露明文或哈希。
	opCtx := audit.WithMeta(ctx, audit.OperatorMeta(""))
	issuedNewOrg, err := identitypg.NewStore(store.db).IssueAPIKey(opCtx, identitypg.IssueAPIKeyParams{
		Name:       "Audit New Org",
		ExternalID: "ext-audit-org",
		Scopes:     identity.AllAPIKeyScopes(),
	})
	if err != nil {
		t.Fatalf("IssueAPIKey new org: %v", err)
	}
	tenant2 := issuedNewOrg.Tenant.ID

	// 通过管理员接口在 tenant1 中初始化 owner 与待邀请用户。
	ownerIssued, err := identitypg.NewStore(store.db).CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "audit-owner",
		Email:         "owner-audit@example.com",
		Name:          "Audit Owner",
		EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity owner: %v", err)
	}
	ownerID := ownerIssued.User.ID

	issuedOwnerInv, err := identitypg.NewStore(store.db).CreateInvitation(opCtx, identitypg.CreateInvitationParams{
		TenantID: tenant1,
		Email:    "owner-audit@example.com",
		Role:     identity.RoleOwner,
	})
	if err != nil {
		t.Fatalf("CreateInvitation owner: %v", err)
	}
	invOwner := issuedOwnerInv.Invitation
	// owner 再次登录兑现邀请：写 invitation.redeem。
	redeemCtx := audit.WithMeta(ctx, audit.SystemMeta("req-redeem-1"))
	if _, err := identitypg.NewStore(store.db).CreateSessionForIdentity(redeemCtx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "audit-owner",
		Email:         "owner-audit@example.com",
		Name:          "Audit Owner",
		EmailVerified: true,
	}, time.Hour); err != nil {
		t.Fatalf("CreateSessionForIdentity redeem owner: %v", err)
	}

	// 2. owner 自助新建第三个组织：org.create (actor=user)。
	userCtx := audit.WithMeta(ctx, audit.UserMeta(ownerID, "req-user-1"))
	createdOrg, err := identitypg.NewStore(store.db).CreateOrgForUser(userCtx, ownerID, "Self Audit Org", 10)
	if err != nil {
		t.Fatalf("CreateOrgForUser: %v", err)
	}

	// 3. 租户配额修改：tenant.limits_update。
	newQuota := int64(2500)
	newRate := 50
	if _, err := identitypg.NewStore(store.db).SetTenantLimits(opCtx, tenant1, identitypg.SetTenantLimitsParams{
		LinkQuota: &newQuota,
		RateLimit: &newRate,
	}); err != nil {
		t.Fatalf("SetTenantLimits: %v", err)
	}

	// 4. 邀请创建、撤销与兑现（member）。
	issuedPendingInv, err := identitypg.NewStore(store.db).CreateOrgInvitation(userCtx, identity.CreateInvitationParams{
		TenantID:  tenant1,
		Email:     "pending-revoke@example.com",
		Role:      identity.RoleMember,
		InvitedBy: ownerID,
	})
	if err != nil {
		t.Fatalf("CreateOrgInvitation pending: %v", err)
	}
	invPending := issuedPendingInv.Invitation
	if err := identitypg.NewStore(store.db).RevokeInvitation(userCtx, identity.RevokeInvitationParams{
		TenantID:     tenant1,
		InvitationID: invPending.ID,
		ActorUserID:  ownerID,
	}); err != nil {
		t.Fatalf("RevokeInvitation: %v", err)
	}

	if _, err := identitypg.NewStore(store.db).CreateOrgInvitation(userCtx, identity.CreateInvitationParams{
		TenantID:  tenant1,
		Email:     "member-audit@example.com",
		Role:      identity.RoleMember,
		InvitedBy: ownerID,
	}); err != nil {
		t.Fatalf("CreateOrgInvitation member: %v", err)
	}
	memberIssued, err := identitypg.NewStore(store.db).CreateSessionForIdentity(audit.WithMeta(ctx, audit.SystemMeta("req-redeem-2")), identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "audit-member",
		Email:         "member-audit@example.com",
		Name:          "Audit Member",
		EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity member: %v", err)
	}
	memberID := memberIssued.User.ID

	// 5. 成员改角色与移出组织：member.role_update、member.remove。
	if _, err := identitypg.NewStore(store.db).UpdateMemberRole(userCtx, identity.UpdateMemberRoleParams{
		TenantID:     tenant1,
		ActorUserID:  ownerID,
		TargetUserID: memberID,
		NewRole:      identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("UpdateMemberRole: %v", err)
	}
	if err := identitypg.NewStore(store.db).RemoveMember(userCtx, identity.RemoveMemberParams{
		TenantID:     tenant1,
		ActorUserID:  ownerID,
		TargetUserID: memberID,
	}); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}

	// 6. API Key 签发与吊销：apikey.issue、apikey.revoke。
	issuedOrgKey, err := identitypg.NewStore(store.db).IssueOrgAPIKey(userCtx, identity.IssueOrgAPIKeyParams{
		TenantID:  tenant1,
		CreatedBy: ownerID,
		Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermLinksWrite},
	})
	if err != nil {
		t.Fatalf("IssueOrgAPIKey: %v", err)
	}
	if err := identitypg.NewStore(store.db).RevokeOrgAPIKey(userCtx, tenant1, ownerID, issuedOrgKey.Key.ID); err != nil {
		t.Fatalf("RevokeOrgAPIKey: %v", err)
	}

	// 7. 短链全生命周期：create / update / ban (+ 幂等) / unban (+ 幂等) / delete。
	apiKeyCtx := audit.WithMeta(ctx, audit.APIKeyMeta(issuedOrgKey.Key.ID, "req-apikey-1"))
	l := mustLink(t, "https://example.com/audit-target", tenant1)
	if err := store.Create(apiKeyCtx, l); err != nil {
		t.Fatalf("Create link: %v", err)
	}
	newURL := "https://example.com/audit-updated"
	disabled := true
	if _, err := store.Update(userCtx, tenant1, l.Code, nil, link.Update{
		URL:      &newURL,
		Disabled: &disabled,
	}); err != nil {
		t.Fatalf("Update link: %v", err)
	}

	riskCtx := audit.WithMeta(ctx, audit.SystemMeta("job:99"))
	if _, err := store.BanIfURL(riskCtx, l.ID, newURL, link.BanReasonPhishing, link.BanSourceRisk); err != nil {
		t.Fatalf("BanIfURL: %v", err)
	}
	// 幂等重复 Ban 不得产生第二条 link.ban 审计事件。
	if _, err := store.Ban(opCtx, "", l.Code, link.BanReasonSpam, link.BanSourceOperator); err != nil {
		t.Fatalf("repeat Ban: %v", err)
	}

	if _, err := store.Unban(opCtx, "", l.Code); err != nil {
		t.Fatalf("Unban: %v", err)
	}
	// 幂等重复 Unban 不得产生第二条 link.unban 审计事件。
	if _, err := store.Unban(opCtx, "", l.Code); err != nil {
		t.Fatalf("repeat Unban: %v", err)
	}

	if _, err := store.Delete(userCtx, tenant1, l.Code, nil); err != nil {
		t.Fatalf("Delete link: %v", err)
	}

	// 校验 tenant1 审计事件完整覆盖剩余 13 类动作（org.create 落在 tenant2 与 createdOrg.ID 上）。
	events1, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{TenantID: tenant1, Limit: 50})
	if err != nil {
		t.Fatalf("ListAuditLogs tenant1: %v", err)
	}
	wantTenant1Actions := []audit.Action{
		audit.ActionInvitationCreate,   // owner invite (operator)
		audit.ActionInvitationRedeem,   // owner redeem (user, req-redeem-1)
		audit.ActionTenantLimitsUpdate, // limits (operator)
		audit.ActionInvitationCreate,   // pending invite (user)
		audit.ActionInvitationRevoke,   // pending revoke (user)
		audit.ActionInvitationCreate,   // member invite (user)
		audit.ActionInvitationRedeem,   // member redeem (user, req-redeem-2)
		audit.ActionMemberRoleUpdate,   // member role update (user)
		audit.ActionMemberRemove,       // member remove (user)
		audit.ActionAPIKeyIssue,        // org api key issue (user)
		audit.ActionAPIKeyRevoke,       // org api key revoke (user)
		audit.ActionLinkCreate,         // link create (api_key)
		audit.ActionLinkUpdate,         // link update (user)
		audit.ActionLinkBan,            // link ban (system, job:99)
		audit.ActionLinkUnban,          // link unban (operator)
		audit.ActionLinkDelete,         // link delete (user)
	}
	// 返回按 id DESC 倒序。
	slices.Reverse(wantTenant1Actions)
	gotActions := make([]audit.Action, 0, len(events1))
	for _, ev := range events1 {
		gotActions = append(gotActions, ev.Action)
		if ev.TenantID != tenant1 {
			t.Fatalf("cross-tenant leak: got tenant_id=%d, want %d", ev.TenantID, tenant1)
		}
		if strings.Contains(string(ev.Metadata), issuedOrgKey.Plaintext) {
			t.Fatalf("audit metadata leaked API key plaintext: %s", ev.Metadata)
		}
		if strings.Contains(string(ev.Metadata), issuedNewOrg.Plaintext) {
			t.Fatalf("audit metadata leaked CLI API key plaintext: %s", ev.Metadata)
		}
		if strings.Contains(string(ev.Metadata), issuedOwnerInv.Token) || strings.Contains(string(ev.Metadata), issuedPendingInv.Token) {
			t.Fatalf("audit metadata leaked invitation token plaintext: %s", ev.Metadata)
		}
	}
	if !slices.Equal(gotActions, wantTenant1Actions) {
		t.Fatalf("tenant1 actions = %v, want %v", gotActions, wantTenant1Actions)
	}

	// 检查各角色与关联 user 字段、metadata 细节。
	byAction := make(map[audit.Action][]audit.Event)
	for _, ev := range events1 {
		byAction[ev.Action] = append(byAction[ev.Action], ev)
	}
	if banEv := byAction[audit.ActionLinkBan][0]; banEv.ActorKind != audit.ActorSystem || banEv.ActorID != nil || banEv.RequestID != "job:99" {
		t.Fatalf("link.ban event = %+v, want system job:99", banEv)
	}
	if createEv := byAction[audit.ActionLinkCreate][0]; createEv.ActorKind != audit.ActorAPIKey || createEv.ActorID == nil || *createEv.ActorID != issuedOrgKey.Key.ID || createEv.RequestID != "req-apikey-1" {
		t.Fatalf("link.create event = %+v, want api_key=%d", createEv, issuedOrgKey.Key.ID)
	}
	if keyIssueEv := byAction[audit.ActionAPIKeyIssue][0]; keyIssueEv.ActorEmail != "owner-audit@example.com" || keyIssueEv.ActorName != "Audit Owner" || keyIssueEv.RequestID != "req-user-1" {
		t.Fatalf("apikey.issue actor enrichment = %+v", keyIssueEv)
	}
	if limitsEv := byAction[audit.ActionTenantLimitsUpdate][0]; limitsEv.ActorKind != audit.ActorOperator || limitsEv.TargetID != strconv.FormatInt(tenant1, 10) {
		t.Fatalf("tenant.limits_update event = %+v", limitsEv)
	} else {
		var meta map[string]any
		if err := json.Unmarshal(limitsEv.Metadata, &meta); err != nil {
			t.Fatalf("unmarshal limits metadata: %v", err)
		}
		if meta["link_quota"] != float64(2500) || meta["rate_limit_per_second"] != float64(50) {
			t.Fatalf("limits metadata = %v", meta)
		}
	}
	if redeemOwner := byAction[audit.ActionInvitationRedeem][1]; redeemOwner.TargetID != strconv.FormatInt(invOwner.ID, 10) || redeemOwner.RequestID != "req-redeem-1" {
		t.Fatalf("owner invitation.redeem = %+v", redeemOwner)
	}

	// 检查 tenant2 与 createdOrg 的 org.create 审计事件。
	events2, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{TenantID: tenant2, Limit: 10})
	if err != nil {
		t.Fatalf("ListAuditLogs tenant2: %v", err)
	}
	if len(events2) != 2 || events2[0].Action != audit.ActionAPIKeyIssue || events2[1].Action != audit.ActionOrgCreate {
		t.Fatalf("tenant2 events = %+v, want [apikey.issue, org.create]", events2)
	}

	events3, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{TenantID: createdOrg.ID, Limit: 10})
	if err != nil {
		t.Fatalf("ListAuditLogs createdOrg: %v", err)
	}
	if len(events3) != 1 || events3[0].Action != audit.ActionOrgCreate || events3[0].ActorKind != audit.ActorUser || events3[0].ActorEmail != "owner-audit@example.com" {
		t.Fatalf("createdOrg events = %+v", events3)
	}

	// 8. action 筛选与游标分页。
	filtered, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID: tenant1,
		Action:   audit.ActionInvitationCreate,
		Limit:    2,
	})
	if err != nil || len(filtered) != 2 {
		t.Fatalf("filtered first page = %d items, err=%v", len(filtered), err)
	}
	filteredPage2, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID: tenant1,
		Action:   audit.ActionInvitationCreate,
		Limit:    2,
		Cursor:   &audit.ListCursor{CreatedAt: filtered[1].CreatedAt, ID: filtered[1].ID},
	})
	if err != nil || len(filteredPage2) != 1 || filteredPage2[0].TargetID != strconv.FormatInt(invOwner.ID, 10) {
		t.Fatalf("filtered page 2 = %+v, err=%v", filteredPage2, err)
	}
	if _, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID: tenant1,
		Limit:    10,
		Cursor:   &audit.ListCursor{CreatedAt: time.Now().UTC(), ID: 0},
	}); err == nil {
		t.Fatal("ListAuditLogs with non-positive cursor id = nil error, want error")
	}
	if _, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID: tenant1,
		Limit:    10,
		Cursor:   &audit.ListCursor{ID: 1},
	}); err == nil {
		t.Fatal("ListAuditLogs with zero cursor created_at = nil error, want error")
	}

	// 9. 失败的变更操作与幂等空操作绝不产生审计日志。
	beforeCount := len(events1)
	if _, err := identitypg.NewStore(store.db).UpdateMemberRole(userCtx, identity.UpdateMemberRoleParams{
		TenantID:     tenant1,
		ActorUserID:  ownerID,
		TargetUserID: ownerID,
		NewRole:      identity.RoleOwner,
	}); err != nil {
		t.Fatalf("noop UpdateMemberRole err = %v, want nil", err)
	}
	if err := identitypg.NewStore(store.db).RevokeOrgAPIKey(userCtx, tenant1, ownerID, issuedOrgKey.Key.ID); !errors.Is(err, identity.ErrAPIKeyRevoked) {
		t.Fatalf("repeat revoke api key err = %v, want identitypg.ErrAPIKeyRevoked", err)
	}
	if err := identitypg.NewStore(store.db).RemoveMember(userCtx, identity.RemoveMemberParams{
		TenantID:     tenant1,
		ActorUserID:  ownerID,
		TargetUserID: ownerID,
	}); !errors.Is(err, identity.ErrLastOwner) {
		t.Fatalf("remove last owner err = %v, want ErrLastOwner", err)
	}
	zeroQuota := int64(0)
	if _, err := identitypg.NewStore(store.db).SetTenantLimits(opCtx, tenant1, identitypg.SetTenantLimitsParams{LinkQuota: &zeroQuota}); err != nil {
		t.Fatalf("set zero quota: %v", err)
	}
	if err := store.Create(apiKeyCtx, mustLink(t, "https://example.com/over-quota", tenant1)); !errors.Is(err, link.ErrQuotaExceeded) {
		t.Fatalf("over-quota create err = %v, want ErrQuotaExceeded", err)
	}
	afterEvents, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{TenantID: tenant1, Limit: 50})
	if err != nil {
		t.Fatalf("ListAuditLogs after failures: %v", err)
	}
	// 只增加了那次成功的 SetTenantLimits（+1），失败的三次都没有写入。
	if len(afterEvents) != beforeCount+1 {
		t.Fatalf("audit count after failed mutations = %d, want %d", len(afterEvents), beforeCount+1)
	}
}

/*
TestAuditFailClosedMissingOrInvalidMeta 验证存储写方法不再静默降级为 system/operator：
  - 缺少 audit.Meta 的上下文直接返回 audit.ErrMissingMeta，不落库；
  - 携带非法 Meta（如 ActorUser 缺少正数 ActorID，或 ActorSystem 携带 ActorID）同样失败，
    即使方法签名显式传入了 userID 也不绕过校验。
*/
func TestAuditFailClosedMissingOrInvalidMeta(t *testing.T) {
	store, tenantID := newTestStore(t)
	bareCtx := context.Background()
	opCtx := audit.WithMeta(bareCtx, audit.OperatorMeta("seed-op"))

	seeded := mustLink(t, "https://example.com/audit-fail-closed", tenantID)
	if err := store.Create(opCtx, seeded); err != nil {
		t.Fatalf("seed link: %v", err)
	}
	issuedKey, err := identitypg.NewStore(store.db).IssueAPIKey(opCtx, identitypg.IssueAPIKeyParams{
		TenantID: tenantID,
		Name:     "",
		Scopes:   identity.AllAPIKeyScopes(),
	})
	if err != nil {
		t.Fatalf("seed api key: %v", err)
	}
	issuedFailClosedInv, err := identitypg.NewStore(store.db).CreateInvitation(opCtx, identitypg.CreateInvitationParams{
		TenantID: tenantID,
		Email:    "pending-failclosed@example.com",
		Role:     identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("seed invitation: %v", err)
	}
	inv := issuedFailClosedInv.Invitation

	newURL := "https://example.com/should-fail"
	quota := int64(99)
	checks := []struct {
		name string
		fn   func(ctx context.Context) error
	}{
		{"Create", func(ctx context.Context) error {
			return store.Create(ctx, mustLink(t, "https://example.com/no-meta", tenantID))
		}},
		{"Update", func(ctx context.Context) error {
			_, err := store.Update(ctx, tenantID, seeded.Code, nil, link.Update{URL: &newURL})
			return err
		}},
		{"Delete", func(ctx context.Context) error {
			_, err := store.Delete(ctx, tenantID, seeded.Code, nil)
			return err
		}},
		{"Ban", func(ctx context.Context) error {
			_, err := store.Ban(ctx, "", seeded.Code, link.BanReasonSpam, link.BanSourceOperator)
			return err
		}},
		{"BanIfURL", func(ctx context.Context) error {
			_, err := store.BanIfURL(ctx, seeded.ID, seeded.URL, link.BanReasonSpam, link.BanSourceRisk)
			return err
		}},
		{"Unban", func(ctx context.Context) error {
			_, err := store.Unban(ctx, "", seeded.Code)
			return err
		}},
		{"SetTenantLimits", func(ctx context.Context) error {
			_, err := identitypg.NewStore(store.db).SetTenantLimits(ctx, tenantID, identitypg.SetTenantLimitsParams{LinkQuota: &quota})
			return err
		}},
		{"IssueAPIKey", func(ctx context.Context) error {
			_, err := identitypg.NewStore(store.db).IssueAPIKey(ctx, identitypg.IssueAPIKeyParams{Name: "Should Not Create", Scopes: identity.AllAPIKeyScopes()})
			return err
		}},
		{"RevokeAPIKey", func(ctx context.Context) error {
			return identitypg.NewStore(store.db).RevokeAPIKey(ctx, issuedKey.Key.ID)
		}},
		{"RevokeAPIKeyForTenant", func(ctx context.Context) error {
			return identitypg.NewStore(store.db).RevokeAPIKeyForTenant(ctx, tenantID, issuedKey.Key.ID)
		}},
		{"CreateInvitation", func(ctx context.Context) error {
			_, err := identitypg.NewStore(store.db).CreateInvitation(ctx, identitypg.CreateInvitationParams{
				TenantID: tenantID,
				Email:    "blocked-invite@example.com",
				Role:     identity.RoleMember,
			})
			return err
		}},
		{"RevokeInvitation", func(ctx context.Context) error {
			return identitypg.NewStore(store.db).RevokeInvitation(ctx, identity.RevokeInvitationParams{
				TenantID:     tenantID,
				InvitationID: inv.ID,
				ActorUserID:  1,
			})
		}},
	}
	for _, tc := range checks {
		t.Run("missing/"+tc.name, func(t *testing.T) {
			err := tc.fn(bareCtx)
			if !errors.Is(err, audit.ErrMissingMeta) {
				t.Fatalf("%s(bareCtx) err = %v, want audit.ErrMissingMeta", tc.name, err)
			}
		})
	}

	// 非法 Meta（哪怕带有显式 userID 的路径）也必须 fail-closed 拒绝。
	ownerSess, err := identitypg.NewStore(store.db).CreateSessionForIdentity(bareCtx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "failclosed-owner",
		Email:         "failclosed-owner@example.com",
		EmailVerified: true,
		Name:          "FailClosed Owner",
	}, time.Hour)
	if err != nil {
		t.Fatalf("seed owner session: %v", err)
	}
	badActorID := int64(42)
	invalidMetas := []audit.Meta{
		{ActorKind: audit.ActorUser, ActorID: nil},
		{ActorKind: audit.ActorSystem, ActorID: &badActorID},
	}
	for i, badMeta := range invalidMetas {
		badCtx := audit.WithMeta(bareCtx, badMeta)
		if _, err := identitypg.NewStore(store.db).CreateOrgForUser(badCtx, ownerSess.User.ID, "Bad Org", 5); !errors.Is(err, audit.ErrMissingMeta) {
			t.Fatalf("case %d CreateOrgForUser(badMeta) err = %v, want audit.ErrMissingMeta", i, err)
		}
	}
}

func TestAuditLogsFilteringCompositeCursorAndPreviousURL(t *testing.T) {
	store, tenantID := newTestStore(t)
	auditStore := auditpg.NewStore(store.db)
	ctx := context.Background()
	opCtx := audit.WithMeta(ctx, audit.OperatorMeta("op-b2"))

	// 1. 验证 Update 修改 URL 时记录 previous_url，未修改 URL 或仅改 title 时不冗余写入。
	l := mustLink(t, "https://v1.example.com/landing", tenantID)
	if err := store.Create(opCtx, l); err != nil {
		t.Fatalf("create link: %v", err)
	}
	newURL := "https://v2.example.com/promo"
	if _, err := store.Update(opCtx, tenantID, l.Code, nil, link.Update{URL: &newURL}); err != nil {
		t.Fatalf("update link url: %v", err)
	}
	sameTitle := "只改标题"
	if _, err := store.Update(opCtx, tenantID, l.Code, nil, link.Update{Title: &sameTitle}); err != nil {
		t.Fatalf("update link title only: %v", err)
	}
	if _, err := store.Update(opCtx, tenantID, l.Code, nil, link.Update{URL: &newURL}); err != nil {
		t.Fatalf("update link same url: %v", err)
	}

	linkHistory, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:   tenantID,
		TargetType: audit.TargetLink,
		TargetID:   l.Code,
		Limit:      20,
	})
	if err != nil {
		t.Fatalf("ListAuditLogs target link: %v", err)
	}
	if len(linkHistory) != 4 {
		t.Fatalf("linkHistory len = %d, want 4", len(linkHistory))
	}

	prevURLMatches, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantID,
		MetaKey:   audit.MetaKeyPreviousURL,
		MetaValue: "https://v1.example.com/landing",
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("ListAuditLogs meta previous_url: %v", err)
	}
	if len(prevURLMatches) != 1 {
		t.Fatalf("prevURLMatches = %d, want 1 (only when url actually changed)", len(prevURLMatches))
	}
	var updMeta map[string]any
	if err := json.Unmarshal(prevURLMatches[0].Metadata, &updMeta); err != nil {
		t.Fatalf("unmarshal update metadata: %v", err)
	}
	if updMeta["previous_url"] != "https://v1.example.com/landing" || updMeta["url"] != newURL {
		t.Fatalf("update metadata = %+v, want previous_url + url", updMeta)
	}

	// 验证不存在的元数据键快速短路返回空切片。
	emptyMeta, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantID,
		MetaKey:   audit.MetaKeyReason,
		MetaValue: "non-existent-reason",
		Limit:     10,
	})
	if err != nil || len(emptyMeta) != 0 {
		t.Fatalf("emptyMeta = (%d, %v), want (0, nil)", len(emptyMeta), err)
	}

	// 2. 验证同时间戳下 (created_at, id) 复合游标翻页不漏行不重复、以及时间窗与 request_id 精确筛选。
	sameTS := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Hour)
	oldTS := sameTS.Add(-40 * 24 * time.Hour)
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO audit_logs (tenant_id, actor_kind, actor_id, action, target_type, target_id, request_id, metadata, created_at)
VALUES
    ($1, 'system', NULL, 'link.ban', 'link', 'TieCode1', 'req-tie-1', '{"reason":"phishing"}'::jsonb, $2),
    ($1, 'system', NULL, 'link.ban', 'link', 'TieCode2', 'req-tie-2', '{"reason":"phishing"}'::jsonb, $2),
    ($1, 'system', NULL, 'link.ban', 'link', 'TieCode3', 'req-tie-3', '{"reason":"phishing"}'::jsonb, $2),
    ($1, 'system', NULL, 'link.ban', 'link', 'OldCode0', 'req-old-0', '{"reason":"phishing"}'::jsonb, $3)`,
		tenantID, sameTS, oldTS); err != nil {
		t.Fatalf("seed tie-breaker audit rows: %v", err)
	}

	reqFiltered, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantID,
		RequestID: "req-tie-2",
		Limit:     10,
	})
	if err != nil || len(reqFiltered) != 1 || reqFiltered[0].TargetID != "TieCode2" {
		t.Fatalf("reqFiltered = %+v, err=%v", reqFiltered, err)
	}

	winFrom := sameTS.Add(-time.Minute)
	winTo := sameTS.Add(time.Minute)
	p1, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantID,
		From:      &winFrom,
		To:        &winTo,
		MetaKey:   audit.MetaKeyReason,
		MetaValue: "phishing",
		Limit:     2,
	})
	if err != nil || len(p1) != 2 || p1[0].TargetID != "TieCode3" || p1[1].TargetID != "TieCode2" {
		t.Fatalf("composite page 1 = %+v, err=%v", p1, err)
	}
	p2, err := auditStore.ListAuditLogs(ctx, audit.ListOptions{
		TenantID:  tenantID,
		From:      &winFrom,
		To:        &winTo,
		MetaKey:   audit.MetaKeyReason,
		MetaValue: "phishing",
		Limit:     2,
		Cursor:    &audit.ListCursor{CreatedAt: p1[1].CreatedAt, ID: p1[1].ID},
	})
	if err != nil || len(p2) != 1 || p2[0].TargetID != "TieCode1" {
		t.Fatalf("composite page 2 = %+v, err=%v (must exclude OldCode0)", p2, err)
	}

	// 3. 参数组合护栏校验。
	badFrom := winTo.Add(time.Second)
	for _, tc := range []struct {
		name string
		opts audit.ListOptions
	}{
		{"target_id without target_type", audit.ListOptions{TenantID: tenantID, TargetID: l.Code, Limit: 10}},
		{"invalid target_type", audit.ListOptions{TenantID: tenantID, TargetType: audit.TargetType("bad"), Limit: 10}},
		{"meta_key without value", audit.ListOptions{TenantID: tenantID, MetaKey: audit.MetaKeyURL, Limit: 10}},
		{"meta_value without key", audit.ListOptions{TenantID: tenantID, MetaValue: "x", Limit: 10}},
		{"invalid meta_key", audit.ListOptions{TenantID: tenantID, MetaKey: audit.MetaFilterKey("ip"), MetaValue: "1.1.1.1", Limit: 10}},
		{"from after to", audit.ListOptions{TenantID: tenantID, From: &badFrom, To: &winTo, Limit: 10}},
	} {
		if _, err := auditStore.ListAuditLogs(ctx, tc.opts); err == nil {
			t.Errorf("%s: got nil error, want validation error", tc.name)
		}
	}
}
