package identitypg

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ori/internal/audit"
	"ori/internal/audit/auditpg"
	"ori/internal/identity"
	"ori/internal/platform/job"
)

func TestCreateInvitation(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	future := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Microsecond)
	issued, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID:  tenant1,
		Email:     "  Alice@Example.COM ",
		Role:      identity.RoleOwner,
		ExpiresAt: &future,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	inv := issued.Invitation
	if !identity.InvitationToken.Valid(issued.Token) {
		t.Fatalf("issued token %q invalid", issued.Token)
	}
	if inv.ID <= 0 || inv.TenantID != tenant1 || inv.Email != "alice@example.com" || inv.Role != identity.RoleOwner {
		t.Fatalf("inv = %+v", inv)
	}
	if inv.InvitedBy != nil || inv.CreatedAt.IsZero() || inv.ExpiresAt == nil || !inv.ExpiresAt.Equal(future) {
		t.Fatalf("inv metadata = %+v", inv)
	}

	var storedHash []byte
	if err := store.db.QueryRowContext(ctx, `SELECT token_hash FROM invitations WHERE id = $1`, inv.ID).Scan(&storedHash); err != nil {
		t.Fatalf("select token_hash: %v", err)
	}
	if !bytes.Equal(storedHash, identity.HashToken(issued.Token)) {
		t.Fatalf("stored token_hash mismatch")
	}

	// 同租户同邮箱还有待兑现邀请时再次创建返回 ErrInvitationPending。
	if _, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Email:    "alice@example.com",
		Role:     identity.RoleMember,
	}); !errors.Is(err, ErrInvitationPending) {
		t.Fatalf("duplicate pending err = %v, want ErrInvitationPending", err)
	}

	// 撤销后可以再次邀请。
	if _, err := store.db.ExecContext(ctx, `UPDATE invitations SET revoked_at = now() WHERE id = $1`, inv.ID); err != nil {
		t.Fatalf("revoke invitation: %v", err)
	}
	secondIssued, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Email:    "alice@example.com",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("re-invite after revoke: %v", err)
	}
	second := secondIssued.Invitation
	if second.ID == inv.ID || second.Role != identity.RoleAdmin {
		t.Fatalf("second = %+v", second)
	}

	// 模拟已过期但尚未关闭的历史待兑现邀请，再次邀请应将其标记为 superseded_at，保留 expired 语义而不覆盖 revoked_at。
	if _, err := store.db.ExecContext(ctx,
		`UPDATE invitations SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 minute' WHERE id = $1`,
		second.ID,
	); err != nil {
		t.Fatalf("expire second invitation: %v", err)
	}
	inviter := int64(99)
	thirdIssued, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID:  tenant1,
		Email:     "alice@example.com",
		Role:      identity.RoleViewer,
		InvitedBy: &inviter,
	})
	if err != nil {
		t.Fatalf("re-invite after expiry: %v", err)
	}
	third := thirdIssued.Invitation
	if third.InvitedBy == nil || *third.InvitedBy != 99 || third.Role != identity.RoleViewer {
		t.Fatalf("third = %+v", third)
	}

	var staleRevoked, staleSuperseded sql.NullTime
	if err := store.db.QueryRowContext(ctx,
		`SELECT revoked_at, superseded_at FROM invitations WHERE id = $1`, second.ID,
	).Scan(&staleRevoked, &staleSuperseded); err != nil {
		t.Fatalf("check stale superseded_at: %v", err)
	}
	if !staleSuperseded.Valid {
		t.Error("expected expired invitation to be marked superseded_at on re-invite")
	}
	if staleRevoked.Valid {
		t.Error("expired invitation should keep revoked_at NULL so history remains expired rather than revoked")
	}

	listed, err := store.ListInvitations(ctx, tenant1)
	if err != nil {
		t.Fatalf("ListInvitations: %v", err)
	}
	for _, item := range listed {
		if item.ID == second.ID && item.Status(time.Now().UTC()) != "expired" {
			t.Errorf("superseded expired invitation status = %q, want expired", item.Status(time.Now().UTC()))
		}
	}
	ownerID := seedOrgMemberForTest(t, store, ctx, tenant1, "inv-owner1@example.com", identity.RoleOwner)
	if err := store.RevokeInvitation(ctx, identity.RevokeInvitationParams{
		TenantID: tenant1, InvitationID: second.ID, ActorUserID: ownerID,
	}); !errors.Is(err, identity.ErrInvitationNotPending) {
		t.Errorf("revoke superseded invitation err = %v, want ErrInvitationNotPending", err)
	}
}

func TestCreateInvitationValidation(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	past := time.Now().UTC().Add(-time.Minute)
	badInviter := int64(0)

	tests := []struct {
		name    string
		params  CreateInvitationParams
		wantErr error
	}{
		{
			name:    "nonexistent tenant",
			params:  CreateInvitationParams{TenantID: 999999, Email: "a@example.com", Role: identity.RoleMember},
			wantErr: ErrTenantNotFound,
		},
		{
			name:    "zero tenant",
			params:  CreateInvitationParams{TenantID: 0, Email: "a@example.com", Role: identity.RoleMember},
			wantErr: ErrTenantNotFound,
		},
		{
			name:    "invalid email",
			params:  CreateInvitationParams{TenantID: tenant1, Email: "bad-email", Role: identity.RoleMember},
			wantErr: identity.ErrInvalidEmail,
		},
		{
			name:    "invalid role",
			params:  CreateInvitationParams{TenantID: tenant1, Email: "a@example.com", Role: identity.Role("guest")},
			wantErr: identity.ErrInvalidRole,
		},
		{
			name:    "past expires_at",
			params:  CreateInvitationParams{TenantID: tenant1, Email: "a@example.com", Role: identity.RoleMember, ExpiresAt: &past},
			wantErr: ErrInvitationExpiresNotFuture,
		},
		{
			name:   "non-positive invited_by",
			params: CreateInvitationParams{TenantID: tenant1, Email: "a@example.com", Role: identity.RoleMember, InvitedBy: &badInviter},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := store.CreateInvitation(ctx, tt.params)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestCreateSessionForIdentityRedeemsInvitations(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	var tenant2, tenant3, tenant4 int64
	for _, pair := range []struct {
		name string
		dst  *int64
	}{
		{name: "org-two", dst: &tenant2},
		{name: "org-expired", dst: &tenant3},
		{name: "org-revoked", dst: &tenant4},
	} {
		if err := store.db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ($1) RETURNING id`, pair.name).Scan(pair.dst); err != nil {
			t.Fatalf("insert %s: %v", pair.name, err)
		}
	}

	inv1, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Email:    "Alice@Example.com",
		Role:     identity.RoleOwner,
	})
	if err != nil {
		t.Fatalf("CreateInvitation tenant1: %v", err)
	}
	inv2, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant2,
		Email:    "alice@example.com",
		Role:     identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation tenant2: %v", err)
	}
	// 无邮箱直兑链接绝不能被登录按邮箱被动兑现。
	linkOnlyInv, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant3,
		Role:     identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation email-less: %v", err)
	}
	// 已过期与已撤销邀请不能被兑现。
	invExp, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant3,
		Email:    "alice@example.com",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateInvitation tenant3: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE invitations SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE id = $1`,
		invExp.Invitation.ID,
	); err != nil {
		t.Fatalf("expire invExp: %v", err)
	}
	invRev, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant4,
		Email:    "alice@example.com",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateInvitation tenant4: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE invitations SET revoked_at = now() WHERE id = $1`, invRev.Invitation.ID); err != nil {
		t.Fatalf("revoke invRev: %v", err)
	}

	// 1. email_verified=false 时绝不兑现邀请（即使以后账号还留在 users 里）。
	unverified, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-alice",
		Email:         "alice@example.com",
		EmailVerified: false,
		Name:          "Alice",
	}, time.Hour)
	if err != nil {
		t.Fatalf("unverified login: %v", err)
	}
	info, err := store.GetSessionInfo(ctx, unverified.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo unverified: %v", err)
	}
	if len(info.Orgs) != 0 {
		t.Fatalf("orgs after unverified login = %+v, want empty", info.Orgs)
	}

	// 2. 同一用户之后用 email_verified=true 再次登录：兑现全部有效待兑现邀请，忽略已过期、已撤销和无邮箱链接。
	verified, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-alice",
		Email:         "ALICE@EXAMPLE.COM",
		EmailVerified: true,
		Name:          "Alice",
	}, time.Hour)
	if err != nil {
		t.Fatalf("verified login: %v", err)
	}
	if verified.User.ID != unverified.User.ID {
		t.Fatalf("user id changed from %d to %d", unverified.User.ID, verified.User.ID)
	}
	info, err = store.GetSessionInfo(ctx, verified.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo verified: %v", err)
	}
	wantOrgs := []identity.UserOrg{
		{ID: tenant1, Name: "test", Role: identity.RoleOwner, LinkUsage: 0, LinkQuota: 1000},
		{ID: tenant2, Name: "org-two", Role: identity.RoleMember, LinkUsage: 0, LinkQuota: 1000},
	}
	if !slices.Equal(info.Orgs, wantOrgs) {
		t.Fatalf("orgs = %+v, want %+v", info.Orgs, wantOrgs)
	}

	// 检查 invitations 行的 accepted_at / accepted_by 状态。
	for _, id := range []int64{inv1.Invitation.ID, inv2.Invitation.ID} {
		var acceptedAt sql.NullTime
		var acceptedBy sql.NullInt64
		if err := store.db.QueryRowContext(ctx, `SELECT accepted_at, accepted_by FROM invitations WHERE id = $1`, id).Scan(&acceptedAt, &acceptedBy); err != nil {
			t.Fatalf("select inv %d: %v", id, err)
		}
		if !acceptedAt.Valid || !acceptedBy.Valid || acceptedBy.Int64 != verified.User.ID {
			t.Errorf("inv %d accepted = (%v, %v), want valid user %d", id, acceptedAt, acceptedBy, verified.User.ID)
		}
	}
	for _, id := range []int64{invExp.Invitation.ID, invRev.Invitation.ID, linkOnlyInv.Invitation.ID} {
		var acceptedAt sql.NullTime
		if err := store.db.QueryRowContext(ctx, `SELECT accepted_at FROM invitations WHERE id = $1`, id).Scan(&acceptedAt); err != nil {
			t.Fatalf("select unredeemed inv %d: %v", id, err)
		}
		if acceptedAt.Valid {
			t.Errorf("inv %d unexpectedly redeemed", id)
		}
	}

	// 3. 另一个不同 (issuer, subject) 用相同已验证邮箱登录：已兑现邀请不能被重复领取。
	other, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://other-idp.example.com",
		Subject:       "sub-alice-other",
		Email:         "alice@example.com",
		EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("other provider login: %v", err)
	}
	otherInfo, err := store.GetSessionInfo(ctx, other.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo other: %v", err)
	}
	if len(otherInfo.Orgs) != 0 {
		t.Fatalf("other provider orgs = %+v, want empty", otherInfo.Orgs)
	}

	// 4. 已经是 tenant1 owner 时再发同邮箱 viewer 邀请并登录：保留原 owner 角色，并把新邀请标成已兑现。
	invDup, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Email:    "alice@example.com",
		Role:     identity.RoleViewer,
	})
	if err != nil {
		t.Fatalf("CreateInvitation duplicate org membership: %v", err)
	}
	again, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-alice",
		Email:         "alice@example.com",
		EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("again login: %v", err)
	}
	againInfo, err := store.GetSessionInfo(ctx, again.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo again: %v", err)
	}
	if !slices.Equal(againInfo.Orgs, wantOrgs) {
		t.Fatalf("orgs after duplicate invitation = %+v, want unchanged %+v", againInfo.Orgs, wantOrgs)
	}
	var dupAccepted sql.NullTime
	if err := store.db.QueryRowContext(ctx, `SELECT accepted_at FROM invitations WHERE id = $1`, invDup.Invitation.ID).Scan(&dupAccepted); err != nil {
		t.Fatalf("select invDup: %v", err)
	}
	if !dupAccepted.Valid {
		t.Error("expected invDup to be marked accepted even when membership already existed")
	}
}

func TestCreateSessionForIdentityRedeemConcurrent(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	inv, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Email:    "race-invite@example.com",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}

	const workers = 4
	start := make(chan struct{})
	results := make([]identity.IssuedSession, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
				Issuer:        "http://127.0.0.1:5556/dex",
				Subject:       "sub-race-invite",
				Email:         "race-invite@example.com",
				EmailVerified: true,
			}, time.Hour)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d err = %v", i, err)
		}
	}
	info, err := store.GetSessionInfo(ctx, results[0].Token)
	if err != nil {
		t.Fatalf("GetSessionInfo: %v", err)
	}
	if len(info.Orgs) != 1 || info.Orgs[0].ID != tenant1 || info.Orgs[0].Role != identity.RoleAdmin {
		t.Fatalf("orgs = %+v, want single admin membership in %d", info.Orgs, tenant1)
	}
	var acceptedBy int64
	if err := store.db.QueryRowContext(ctx, `SELECT accepted_by FROM invitations WHERE id = $1`, inv.Invitation.ID).Scan(&acceptedBy); err != nil {
		t.Fatalf("select accepted_by: %v", err)
	}
	if acceptedBy != results[0].User.ID {
		t.Errorf("accepted_by = %d, want %d", acceptedBy, results[0].User.ID)
	}
}

func TestCreateInvitationEmailLessAndDirectRedeem(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// 同租户可以同时创建多条无邮箱直兑链接，且不入队 invitation.email 任务。
	issued1, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Email:    "   ",
		Role:     identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation link 1: %v", err)
	}
	issued2, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Role:     identity.RoleViewer,
	})
	if err != nil {
		t.Fatalf("CreateInvitation link 2: %v", err)
	}
	if issued1.Invitation.Email != "" || issued2.Invitation.Email != "" {
		t.Fatalf("expected empty email for link invitations: %+v / %+v", issued1.Invitation, issued2.Invitation)
	}
	if got := countJobsByKind(t, store, job.KindInvitationEmail); got != 0 {
		t.Fatalf("email jobs for link-only invitations = %d, want 0", got)
	}

	listed, err := store.ListInvitations(ctx, tenant1)
	if err != nil {
		t.Fatalf("ListInvitations: %v", err)
	}
	if len(listed) != 2 || listed[0].Email != "" || listed[1].Email != "" {
		t.Fatalf("listed email-less invitations = %+v", listed)
	}

	// 匿名预览不泄露 OrgID 和邮箱。
	preview, err := store.PreviewInvitation(ctx, issued1.Token, 0)
	if err != nil {
		t.Fatalf("PreviewInvitation: %v", err)
	}
	if preview.OrgID != 0 || preview.OrgName != "test" || preview.Role != identity.RoleMember ||
		preview.RequiresEmail || preview.MaskedEmail != "" || preview.Expired || preview.AlreadyAcceptedByViewer {
		t.Fatalf("preview = %+v", preview)
	}

	// Phone OTP 用户（无邮箱）直兑加入组织成功。
	phoneSess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        identity.PhoneIssuer,
		Subject:       "+8613800138000",
		Email:         "",
		EmailVerified: false,
		Name:          "+86****8000",
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity phone: %v", err)
	}
	accepted, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{
		UserID: phoneSess.User.ID,
		Token:  issued1.Token,
	})
	if err != nil {
		t.Fatalf("AcceptInvitation phone: %v", err)
	}
	if accepted.OrgID != tenant1 || accepted.OrgName != "test" || accepted.Role != identity.RoleMember || accepted.AlreadyMember {
		t.Fatalf("accepted = %+v", accepted)
	}

	// 验证审计日志记录 method=link 且不泄露明文 token；管理员也可撤销无邮箱待兑现邀请。
	events, err := auditpg.NewStore(store.db).ListAuditLogs(ctx, audit.ListOptions{TenantID: tenant1, Limit: 20})
	if err != nil {
		t.Fatalf("ListAuditLogs: %v", err)
	}
	var sawCreate, sawRedeem bool
	for _, ev := range events {
		if strings.Contains(string(ev.Metadata), issued1.Token) || strings.Contains(string(ev.Metadata), issued2.Token) {
			t.Fatalf("audit metadata leaked token: %s", ev.Metadata)
		}
		var meta map[string]any
		if err := json.Unmarshal(ev.Metadata, &meta); err != nil {
			t.Fatalf("unmarshal audit metadata %s: %v", ev.Metadata, err)
		}
		if ev.Action == audit.ActionInvitationCreate && ev.TargetID == strconv.FormatInt(issued1.Invitation.ID, 10) {
			sawCreate = meta["mode"] == "link"
		}
		if ev.Action == audit.ActionInvitationRedeem && ev.TargetID == strconv.FormatInt(issued1.Invitation.ID, 10) {
			sawRedeem = meta["method"] == "link"
		}
	}
	if !sawCreate || !sawRedeem {
		t.Fatalf("missing link audit metadata: create=%v redeem=%v events=%+v", sawCreate, sawRedeem, events)
	}

	ownerID := seedOrgMemberForTest(t, store, ctx, tenant1, "inv-owner2@example.com", identity.RoleOwner)
	if err := store.RevokeInvitation(ctx, identity.RevokeInvitationParams{
		TenantID:     tenant1,
		InvitationID: issued2.Invitation.ID,
		ActorUserID:  ownerID,
	}); err != nil {
		t.Fatalf("RevokeInvitation email-less: %v", err)
	}
}

func TestDirectInvitationEmailVerificationAndErrors(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	issued, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Email:    "target@example.com",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}

	// 1. 预览脱敏邮箱，未兑现不泄露 OrgID。
	preview, err := store.PreviewInvitation(ctx, issued.Token, 0)
	if err != nil {
		t.Fatalf("PreviewInvitation: %v", err)
	}
	if !preview.RequiresEmail || preview.MaskedEmail != "t***t@example.com" || preview.OrgID != 0 {
		t.Fatalf("preview = %+v", preview)
	}

	// 2. Phone OTP 用户接受指定邮箱邀请被拒（403）。
	phoneSess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:  identity.PhoneIssuer,
		Subject: "+8613800138011",
		Name:    "+86****8011",
	}, time.Hour)
	if err != nil {
		t.Fatalf("phone session: %v", err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{
		UserID: phoneSess.User.ID,
		Token:  issued.Token,
	}); !errors.Is(err, identity.ErrInvitationEmailMismatch) {
		t.Fatalf("phone accept email invite err = %v, want ErrInvitationEmailMismatch", err)
	}

	// 3. 未验证邮箱身份即使 users.email 碰巧同步成 target@example.com 也必须被拒。
	unverifiedSess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "sub-unverified",
		Email:         "target@example.com",
		EmailVerified: false,
	}, time.Hour)
	if err != nil {
		t.Fatalf("unverified session: %v", err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{
		UserID: unverifiedSess.User.ID,
		Token:  issued.Token,
	}); !errors.Is(err, identity.ErrInvitationEmailMismatch) {
		t.Fatalf("unverified email accept err = %v, want ErrInvitationEmailMismatch", err)
	}

	// 4. 其他已验证邮箱用户被拒。
	otherSess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "sub-other",
		Email:         "other@example.com",
		EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("other session: %v", err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{
		UserID: otherSess.User.ID,
		Token:  issued.Token,
	}); !errors.Is(err, identity.ErrInvitationEmailMismatch) {
		t.Fatalf("other email accept err = %v, want ErrInvitationEmailMismatch", err)
	}

	// 5. user_identities 拥有匹配的已验证邮箱时直兑成功（哪怕 users.email 写着另一条身份的邮箱）。
	matchSess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "sub-match",
		Email:         "target@example.com",
		EmailVerified: false,
	}, time.Hour)
	if err != nil {
		t.Fatalf("seed match user: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO user_identities (user_id, issuer, subject, email, email_verified) VALUES ($1, 'https://github.com', 'gh-match', 'target@example.com', TRUE)`,
		matchSess.User.ID,
	); err != nil {
		t.Fatalf("attach second verified identity: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET email = 'primary@example.com' WHERE id = $1`, matchSess.User.ID); err != nil {
		t.Fatalf("overwrite users.email: %v", err)
	}

	accepted, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{
		UserID: matchSess.User.ID,
		Token:  issued.Token,
	})
	if err != nil {
		t.Fatalf("AcceptInvitation matching verified identity: %v", err)
	}
	if accepted.OrgID != tenant1 || accepted.Role != identity.RoleAdmin || accepted.AlreadyMember {
		t.Fatalf("accepted = %+v", accepted)
	}
}

func TestInvitationPreviewAndAcceptStates(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	user1, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: identity.PhoneIssuer, Subject: "+8613800138021",
	}, time.Hour)
	if err != nil {
		t.Fatalf("user1: %v", err)
	}
	user2, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: identity.PhoneIssuer, Subject: "+8613800138022",
	}, time.Hour)
	if err != nil {
		t.Fatalf("user2: %v", err)
	}

	// 非法令牌与不存在令牌均返回 ErrInvitationInvalid。
	if _, err := store.PreviewInvitation(ctx, "not-a-token", 0); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("invalid token preview err = %v, want ErrInvitationInvalid", err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: user1.User.ID, Token: "bad"}); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("invalid token accept err = %v, want ErrInvitationInvalid", err)
	}
	missingTok, _, _ := identity.InvitationToken.Generate()
	if _, err := store.PreviewInvitation(ctx, missingTok, user1.User.ID); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("missing token preview err = %v, want ErrInvitationInvalid", err)
	}

	// 已撤销、被取代、所属租户不存在 -> ErrInvitationInvalid。
	ownerID := seedOrgMemberForTest(t, store, ctx, tenant1, "inv-owner3@example.com", identity.RoleOwner)
	invRev, _ := store.CreateInvitation(ctx, CreateInvitationParams{TenantID: tenant1, Role: identity.RoleMember})
	if err := store.RevokeInvitation(ctx, identity.RevokeInvitationParams{TenantID: tenant1, InvitationID: invRev.Invitation.ID, ActorUserID: ownerID}); err != nil {
		t.Fatalf("revoke invRev: %v", err)
	}
	if _, err := store.PreviewInvitation(ctx, invRev.Token, user1.User.ID); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("revoked preview err = %v, want ErrInvitationInvalid", err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: user1.User.ID, Token: invRev.Token}); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("revoked accept err = %v, want ErrInvitationInvalid", err)
	}

	invSup, _ := store.CreateInvitation(ctx, CreateInvitationParams{TenantID: tenant1, Email: "sup@example.com", Role: identity.RoleMember})
	_, _ = store.db.ExecContext(ctx, `UPDATE invitations SET superseded_at = now() WHERE id = $1`, invSup.Invitation.ID)
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: user1.User.ID, Token: invSup.Token}); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("superseded accept err = %v, want ErrInvitationInvalid", err)
	}

	// 已过期：预览返回 Expired=true，接受返回 ErrInvitationExpired。
	invExp, _ := store.CreateInvitation(ctx, CreateInvitationParams{TenantID: tenant1, Role: identity.RoleViewer})
	_, _ = store.db.ExecContext(ctx, `UPDATE invitations SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 minute' WHERE id = $1`, invExp.Invitation.ID)
	expPreview, err := store.PreviewInvitation(ctx, invExp.Token, 0)
	if err != nil || !expPreview.Expired || expPreview.OrgID != 0 {
		t.Fatalf("expired preview = (%+v, %v), want Expired=true OrgID=0", expPreview, err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: user1.User.ID, Token: invExp.Token}); !errors.Is(err, identity.ErrInvitationExpired) {
		t.Fatalf("expired accept err = %v, want ErrInvitationExpired", err)
	}

	// 已兑现状态：接受者本人预览得 AlreadyAcceptedByViewer=true、重复接受幂等；匿名或他人返回 ErrInvitationInvalid。
	invOK, _ := store.CreateInvitation(ctx, CreateInvitationParams{TenantID: tenant1, Role: identity.RoleMember})
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: user1.User.ID, Token: invOK.Token}); err != nil {
		t.Fatalf("accept invOK: %v", err)
	}
	selfPreview, err := store.PreviewInvitation(ctx, invOK.Token, user1.User.ID)
	if err != nil || !selfPreview.AlreadyAcceptedByViewer || selfPreview.OrgID != tenant1 || selfPreview.Role != identity.RoleMember {
		t.Fatalf("self preview = (%+v, %v), want AlreadyAcceptedByViewer=true", selfPreview, err)
	}
	idempotent, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: user1.User.ID, Token: invOK.Token})
	if err != nil || !idempotent.AlreadyMember || idempotent.OrgID != tenant1 || idempotent.Role != identity.RoleMember {
		t.Fatalf("idempotent accept = (%+v, %v)", idempotent, err)
	}
	if _, err := store.PreviewInvitation(ctx, invOK.Token, 0); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("anon preview after accepted = %v, want ErrInvitationInvalid", err)
	}
	if _, err := store.PreviewInvitation(ctx, invOK.Token, user2.User.ID); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("other user preview after accepted = %v, want ErrInvitationInvalid", err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: user2.User.ID, Token: invOK.Token}); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("other user accept after accepted = %v, want ErrInvitationInvalid", err)
	}

	// 被移出组织后，原接受者也不能借旧链接再次自拉进组织。
	_, _ = store.db.ExecContext(ctx, `DELETE FROM memberships WHERE user_id = $1 AND tenant_id = $2`, user1.User.ID, tenant1)
	if _, err := store.PreviewInvitation(ctx, invOK.Token, user1.User.ID); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("removed user preview = %v, want ErrInvitationInvalid", err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: user1.User.ID, Token: invOK.Token}); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("removed user accept = %v, want ErrInvitationInvalid", err)
	}

	// 所属组织被物理清理后，令牌返回 ErrInvitationInvalid。
	invDeadOrg, _ := store.CreateInvitation(ctx, CreateInvitationParams{TenantID: tenant1, Role: identity.RoleMember})
	_, _ = store.db.ExecContext(ctx, `DELETE FROM tenants WHERE id = $1`, tenant1)
	if _, err := store.PreviewInvitation(ctx, invDeadOrg.Token, 0); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("deleted tenant preview = %v, want ErrInvitationInvalid", err)
	}
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: user2.User.ID, Token: invDeadOrg.Token}); !errors.Is(err, identity.ErrInvitationInvalid) {
		t.Fatalf("deleted tenant accept = %v, want ErrInvitationInvalid", err)
	}
}

func TestAcceptInvitationAlreadyMemberAndOwnerLimit(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// 1. 先让 Alice 成为 tenant1 的 owner。
	aliceSess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: "https://dex.example", Subject: "sub-alice-mem", Email: "alice@example.com", EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("alice session: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'owner')`, aliceSess.User.ID, tenant1); err != nil {
		t.Fatalf("seed owner membership: %v", err)
	}

	// 1a. 已是成员接受「无邮箱」链接：返回 AlreadyMember=true、保持 owner 不降级，且不消耗该链接。
	linkInv, _ := store.CreateInvitation(ctx, CreateInvitationParams{TenantID: tenant1, Role: identity.RoleViewer})
	aliceLinkRes, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: aliceSess.User.ID, Token: linkInv.Token})
	if err != nil || !aliceLinkRes.AlreadyMember || aliceLinkRes.Role != identity.RoleOwner {
		t.Fatalf("alice accept email-less = (%+v, %v), want AlreadyMember=true Role=owner", aliceLinkRes, err)
	}
	bobSess, _ := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: identity.PhoneIssuer, Subject: "+8613800138055",
	}, time.Hour)
	bobLinkRes, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: bobSess.User.ID, Token: linkInv.Token})
	if err != nil || bobLinkRes.AlreadyMember || bobLinkRes.Role != identity.RoleViewer {
		t.Fatalf("bob accept unconsumed link = (%+v, %v), want Role=viewer AlreadyMember=false", bobLinkRes, err)
	}

	// 1b. 已是成员接受「指定邮箱」链接：保持原 owner 角色不降级，同时消费掉该专属邀请防止挂起。
	emailInv, _ := store.CreateInvitation(ctx, CreateInvitationParams{TenantID: tenant1, Email: "alice@example.com", Role: identity.RoleViewer})
	aliceEmailRes, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{UserID: aliceSess.User.ID, Token: emailInv.Token})
	if err != nil || !aliceEmailRes.AlreadyMember || aliceEmailRes.Role != identity.RoleOwner {
		t.Fatalf("alice accept email invite = (%+v, %v), want AlreadyMember=true Role=owner", aliceEmailRes, err)
	}
	var acceptedAt sql.NullTime
	_ = store.db.QueryRowContext(ctx, `SELECT accepted_at FROM invitations WHERE id = $1`, emailInv.Invitation.ID).Scan(&acceptedAt)
	if !acceptedAt.Valid {
		t.Fatal("expected email-specific already_member invitation to be marked accepted")
	}

	// 2. 接受 owner 邀请需校验 MaxOwnedOrgs 上限。
	var tenant2 int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('org-limit-check') RETURNING id`).Scan(&tenant2); err != nil {
		t.Fatalf("insert tenant2: %v", err)
	}
	ownerInv, _ := store.CreateInvitation(ctx, CreateInvitationParams{TenantID: tenant2, Role: identity.RoleOwner})
	if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{
		UserID:       aliceSess.User.ID,
		Token:        ownerInv.Token,
		MaxOwnedOrgs: 1,
	}); !errors.Is(err, identity.ErrOrgLimitExceeded) {
		t.Fatalf("owner limit accept err = %v, want ErrOrgLimitExceeded", err)
	}
}

func TestAcceptInvitationConcurrencyAndZeroDeadlock(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// 1. 多名不同用户并发抢兑同一个无邮箱直兑链接：严格只有 1 人成功，其余全部返回 ErrInvitationInvalid。
	linkInv, err := store.CreateInvitation(ctx, CreateInvitationParams{TenantID: tenant1, Role: identity.RoleMember})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	const contenders = 6
	users := make([]int64, contenders)
	for i := range contenders {
		sess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
			Issuer:  identity.PhoneIssuer,
			Subject: fmt.Sprintf("+86138001381%02d", i),
		}, time.Hour)
		if err != nil {
			t.Fatalf("seed contender %d: %v", i, err)
		}
		users[i] = sess.User.ID
	}

	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		invalid   atomic.Int32
	)
	for i := range contenders {
		wg.Go(func() {
			<-start
			_, aerr := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{
				UserID: users[i],
				Token:  linkInv.Token,
			})
			switch {
			case aerr == nil:
				succeeded.Add(1)
			case errors.Is(aerr, identity.ErrInvitationInvalid):
				invalid.Add(1)
			default:
				t.Errorf("unexpected AcceptInvitation err: %v", aerr)
			}
		})
	}
	close(start)
	wg.Wait()
	if succeeded.Load() != 1 || invalid.Load() != contenders-1 {
		t.Fatalf("concurrent race: succeeded=%d invalid=%d, want 1 and %d", succeeded.Load(), invalid.Load(), contenders-1)
	}

	// 2. 同一用户并发触发 OIDC 邮箱自动兑现与直兑链接接受（验证锁序一致无死锁）。
	emailInv, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Email:    "lockorder@example.com",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateInvitation lockorder: %v", err)
	}
	seedSess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: "https://dex.example", Subject: "sub-lockorder", Email: "lockorder@example.com", EmailVerified: false,
	}, time.Hour)
	if err != nil {
		t.Fatalf("seed lockorder user: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE user_identities SET email_verified = TRUE WHERE user_id = $1`, seedSess.User.ID); err != nil {
		t.Fatalf("mark verified: %v", err)
	}

	start2 := make(chan struct{})
	var wg2 sync.WaitGroup
	wg2.Go(func() {
		<-start2
		if _, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
			Issuer: "https://dex.example", Subject: "sub-lockorder", Email: "lockorder@example.com", EmailVerified: true,
		}, time.Hour); err != nil {
			t.Errorf("concurrent OIDC login err = %v", err)
		}
	})
	wg2.Go(func() {
		<-start2
		if _, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{
			UserID: seedSess.User.ID,
			Token:  emailInv.Token,
		}); err != nil {
			t.Errorf("concurrent AcceptInvitation err = %v", err)
		}
	})
	close(start2)
	wg2.Wait()

	var memberCount int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM memberships WHERE user_id = $1 AND tenant_id = $2`, seedSess.User.ID, tenant1).Scan(&memberCount); err != nil {
		t.Fatalf("count membership: %v", err)
	}
	if memberCount != 1 {
		t.Fatalf("membership count = %d, want 1", memberCount)
	}
}

func TestInvitationExplainPlans(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `TRUNCATE invitations RESTART IDENTITY`)
	})

	if _, err := store.db.ExecContext(ctx, `
INSERT INTO invitations (tenant_id, email, role, token_hash)
SELECT $1,
       CASE WHEN g % 2 = 0 THEN 'user' || g || '@example.com' ELSE NULL END,
       'member',
       sha256(('tok-' || g)::bytea)
FROM generate_series(1, 5000) AS g`, tenant1); err != nil {
		t.Fatalf("seed synthetic invitations: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `ANALYZE invitations`); err != nil {
		t.Fatalf("analyze invitations: %v", err)
	}

	var targetTokenHash []byte
	if err := store.db.QueryRowContext(ctx, `SELECT sha256('tok-4200'::bytea)`).Scan(&targetTokenHash); err != nil {
		t.Fatalf("compute hash: %v", err)
	}

	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	previewPlan := explainTxQuery(t, ctx, tx, previewInvitationSQL, targetTokenHash, int64(0))
	if !strings.Contains(previewPlan, "uq_invitations_token_hash") || strings.Contains(previewPlan, "Seq Scan on invitations") {
		t.Errorf("previewInvitationSQL missed uq_invitations_token_hash:\n%s", previewPlan)
	}

	redeemSelect := strings.TrimSuffix(lockRedeemableInvitationsSQL, "\nFOR UPDATE OF i")
	redeemPlan := explainTxQuery(t, ctx, tx, redeemSelect, "user4200@example.com")
	if !strings.Contains(redeemPlan, "idx_invitations_pending_email") || strings.Contains(redeemPlan, "Seq Scan on invitations") {
		t.Errorf("lockRedeemableInvitationsSQL missed idx_invitations_pending_email:\n%s", redeemPlan)
	}
}
