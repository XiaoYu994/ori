package identitypg

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ori/internal/identity"
)

func TestCreateOrgForUserAndLimitConcurrency(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	sess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "org-creator",
		Email:         "creator@example.com",
		EmailVerified: true,
		Name:          "Creator",
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity: %v", err)
	}

	created, err := store.CreateOrgForUser(ctx, sess.User.ID, "  Acme Labs  ", 3)
	if err != nil {
		t.Fatalf("CreateOrgForUser: %v", err)
	}
	if created.ID <= 0 || created.Name != "Acme Labs" || created.Role != identity.RoleOwner {
		t.Fatalf("created = %+v", created)
	}

	// GET /me 立即包含新创建的组织。
	info, err := store.GetSessionInfo(ctx, sess.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo: %v", err)
	}
	if len(info.Orgs) != 1 || info.Orgs[0].ID != created.ID || info.Orgs[0].Role != identity.RoleOwner {
		t.Fatalf("orgs = %+v, want [%d owner]", info.Orgs, created.ID)
	}

	// 并发创建 6 个组织，maxOwned=3 时再成功 2 个、其余全部被 ErrOrgLimitExceeded 拦下。
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		limited   atomic.Int32
	)
	for i := range 6 {
		wg.Go(func() {
			_, cerr := store.CreateOrgForUser(ctx, sess.User.ID, "Org-"+string(rune('A'+i)), 3)
			switch {
			case cerr == nil:
				succeeded.Add(1)
			case errors.Is(cerr, identity.ErrOrgLimitExceeded):
				limited.Add(1)
			default:
				t.Errorf("unexpected CreateOrgForUser error: %v", cerr)
			}
		})
	}
	wg.Wait()
	if succeeded.Load() != 2 || limited.Load() != 4 {
		t.Fatalf("concurrent create: succeeded=%d limited=%d, want 2 and 4", succeeded.Load(), limited.Load())
	}

	if _, err := store.CreateOrgForUser(ctx, sess.User.ID, "   ", 10); !errors.Is(err, identity.ErrInvalidOrgName) {
		t.Errorf("blank name error = %v, want ErrInvalidOrgName", err)
	}
}

func seedOrgMemberForTest(t *testing.T, store *Store, ctx context.Context, tenantID int64, email string, role identity.Role) int64 {
	t.Helper()
	var userID int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO users (email, name) VALUES ($1, $2) RETURNING id`, email, string(role)).Scan(&userID); err != nil {
		t.Fatalf("seed user %s: %v", email, err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, $3)`, userID, tenantID, string(role)); err != nil {
		t.Fatalf("seed membership (%d, %d, %s): %v", userID, tenantID, role, err)
	}
	return userID
}

func TestOrgInvitationsListAndRevoke(t *testing.T) {
	store, tenantA := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	ownerA := seedOrgMemberForTest(t, store, ctx, tenantA, "owner-a@example.com", identity.RoleOwner)
	adminA := seedOrgMemberForTest(t, store, ctx, tenantA, "admin-a@example.com", identity.RoleAdmin)
	memberA := seedOrgMemberForTest(t, store, ctx, tenantA, "member-a@example.com", identity.RoleMember)

	issuedB, err := store.IssueAPIKey(ctx, IssueAPIKeyParams{Name: "other-org", Scopes: identity.AllAPIKeyScopes()})
	if err != nil {
		t.Fatalf("IssueAPIKey tenantB: %v", err)
	}
	tenantB := issuedB.Tenant.ID
	ownerB := seedOrgMemberForTest(t, store, ctx, tenantB, "owner-b@example.com", identity.RoleOwner)

	// 降权后非管理员不能发起邀请。
	if _, err := store.CreateOrgInvitation(ctx, identity.CreateInvitationParams{
		TenantID: tenantA, Email: "nope@example.com", Role: identity.RoleMember, InvitedBy: memberA,
	}); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("member CreateOrgInvitation err = %v, want ErrForbidden", err)
	}

	issuedOwner, err := store.CreateOrgInvitation(ctx, identity.CreateInvitationParams{
		TenantID:  tenantA,
		Email:     "boss@example.com",
		Role:      identity.RoleOwner,
		InvitedBy: ownerA,
	})
	if err != nil {
		t.Fatalf("CreateOrgInvitation owner: %v", err)
	}
	invOwner := issuedOwner.Invitation
	issuedMember, err := store.CreateOrgInvitation(ctx, identity.CreateInvitationParams{
		TenantID:  tenantA,
		Email:     "dev@example.com",
		Role:      identity.RoleMember,
		InvitedBy: adminA,
	})
	if err != nil {
		t.Fatalf("CreateOrgInvitation member: %v", err)
	}
	invMember := issuedMember.Invitation

	list, err := store.ListInvitations(ctx, tenantA)
	if err != nil {
		t.Fatalf("ListInvitations: %v", err)
	}
	if len(list) != 2 || list[0].ID != invMember.ID || list[1].ID != invOwner.ID {
		t.Fatalf("list = %+v, want [%d, %d]", list, invMember.ID, invOwner.ID)
	}

	// 跨组织撤销必须返回 ErrInvitationNotFound（执行者自身为 tenantB 的 owner）。
	if err := store.RevokeInvitation(ctx, identity.RevokeInvitationParams{
		TenantID: tenantB, InvitationID: invMember.ID, ActorUserID: ownerB,
	}); !errors.Is(err, identity.ErrInvitationNotFound) {
		t.Errorf("cross-tenant revoke error = %v, want ErrInvitationNotFound", err)
	}

	// 非组织成员 / 已降权成员撤销必须被实时拦截。
	if err := store.RevokeInvitation(ctx, identity.RevokeInvitationParams{
		TenantID: tenantA, InvitationID: invMember.ID, ActorUserID: ownerB,
	}); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Errorf("outsider revoke error = %v, want ErrOrgNotFound", err)
	}
	if err := store.RevokeInvitation(ctx, identity.RevokeInvitationParams{
		TenantID: tenantA, InvitationID: invMember.ID, ActorUserID: memberA,
	}); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("member revoke error = %v, want ErrForbidden", err)
	}

	// admin 不可撤销 owner 邀请。
	if err := store.RevokeInvitation(ctx, identity.RevokeInvitationParams{
		TenantID: tenantA, InvitationID: invOwner.ID, ActorUserID: adminA,
	}); !errors.Is(err, identity.ErrMemberForbidden) {
		t.Errorf("admin revoke owner invitation error = %v, want ErrMemberForbidden", err)
	}

	// admin 可撤销 member 邀请；重复撤销返回 ErrInvitationNotPending。
	if err := store.RevokeInvitation(ctx, identity.RevokeInvitationParams{
		TenantID: tenantA, InvitationID: invMember.ID, ActorUserID: adminA,
	}); err != nil {
		t.Fatalf("admin revoke member invitation: %v", err)
	}
	if err := store.RevokeInvitation(ctx, identity.RevokeInvitationParams{
		TenantID: tenantA, InvitationID: invMember.ID, ActorUserID: ownerA,
	}); !errors.Is(err, identity.ErrInvitationNotPending) {
		t.Errorf("second revoke error = %v, want ErrInvitationNotPending", err)
	}
}

func TestOrgAPIKeysCreatedByAndTenantIsolation(t *testing.T) {
	store, tenantA := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	ownerA := seedOrgMemberForTest(t, store, ctx, tenantA, "key-owner-a@example.com", identity.RoleOwner)
	memberA := seedOrgMemberForTest(t, store, ctx, tenantA, "key-member-a@example.com", identity.RoleMember)

	issuedB, err := store.IssueAPIKey(ctx, IssueAPIKeyParams{Name: "other-org", Scopes: identity.AllAPIKeyScopes()})
	if err != nil {
		t.Fatalf("IssueAPIKey tenantB: %v", err)
	}
	tenantB := issuedB.Tenant.ID
	ownerB := seedOrgMemberForTest(t, store, ctx, tenantB, "key-owner-b@example.com", identity.RoleOwner)

	// 降权成员 / 非成员不能签发 API Key。
	if _, err := store.IssueOrgAPIKey(ctx, identity.IssueOrgAPIKeyParams{
		TenantID: tenantA, CreatedBy: memberA, Name: "bad", Scopes: []identity.Perm{identity.PermLinksRead},
	}); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("member IssueOrgAPIKey err = %v, want ErrForbidden", err)
	}

	issued, err := store.IssueOrgAPIKey(ctx, identity.IssueOrgAPIKeyParams{
		TenantID:  tenantA,
		CreatedBy: ownerA,
		Name:      "  org-ci  ",
		Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermLinksWrite},
	})
	if err != nil {
		t.Fatalf("IssueOrgAPIKey: %v", err)
	}
	if issued.Key.CreatedBy == nil || *issued.Key.CreatedBy != ownerA || issued.Key.Name != "org-ci" {
		t.Fatalf("Issued.Key = %+v, want CreatedBy=%d Name=org-ci", issued.Key, ownerA)
	}

	list, err := store.ListOrgAPIKeys(ctx, tenantA)
	if err != nil {
		t.Fatalf("ListOrgAPIKeys: %v", err)
	}
	if len(list) != 1 || list[0].ID != issued.Key.ID || list[0].Name != "org-ci" || list[0].CreatedBy == nil || *list[0].CreatedBy != ownerA {
		t.Fatalf("list = %+v", list)
	}

	// 跨租户吊销返回 ErrAPIKeyNotFound，不暴露密钥存在。
	if err := store.RevokeOrgAPIKey(ctx, tenantB, ownerB, issued.Key.ID); !errors.Is(err, identity.ErrAPIKeyNotFound) {
		t.Fatalf("cross-tenant revoke error = %v, want ErrAPIKeyNotFound", err)
	}
	// 非管理员 / 已移除成员吊销被拦截。
	if err := store.RevokeOrgAPIKey(ctx, tenantA, memberA, issued.Key.ID); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("member revoke error = %v, want ErrForbidden", err)
	}
	if err := store.RevokeOrgAPIKey(ctx, tenantA, ownerB, issued.Key.ID); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Fatalf("outsider revoke error = %v, want ErrOrgNotFound", err)
	}

	if err := store.RevokeOrgAPIKey(ctx, tenantA, ownerA, issued.Key.ID); err != nil {
		t.Fatalf("RevokeOrgAPIKey: %v", err)
	}
	if err := store.RevokeOrgAPIKey(ctx, tenantA, ownerA, issued.Key.ID); !errors.Is(err, identity.ErrAPIKeyRevoked) {
		t.Fatalf("second revoke error = %v, want ErrAPIKeyRevoked", err)
	}
}
