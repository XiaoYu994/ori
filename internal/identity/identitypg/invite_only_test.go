package identitypg

import (
	"context"
	"errors"
	"testing"
	"time"

	"ori/internal/identity"
)

func TestInviteOnlyRegistrationAndOTPLoginGuard(t *testing.T) {
	baseStore, tenantID := newTestStore(t)
	store := NewStore(baseStore.db, WithInviteOnlyRegistration(true))
	ctx := testAuditCtx(context.Background())

	countUsersAndSessions := func() (users, sessions int) {
		t.Helper()
		if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&users); err != nil {
			t.Fatalf("count users: %v", err)
		}
		if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions`).Scan(&sessions); err != nil {
			t.Fatalf("count sessions: %v", err)
		}
		return users, sessions
	}

	// 1. 陌生人无邀请时必须拒绝注册，且不得写入任何 users 或 sessions 行。
	_, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://github.com",
		Subject:       "stranger-gh",
		Email:         "stranger@example.com",
		EmailVerified: true,
		Name:          "Stranger",
	}, time.Hour)
	if !errors.Is(err, identity.ErrRegistrationClosed) {
		t.Fatalf("stranger CreateSessionForIdentity err = %v, want ErrRegistrationClosed", err)
	}
	if u, s := countUsersAndSessions(); u != 0 || s != 0 {
		t.Fatalf("after rejected signup users=%d sessions=%d, want 0/0", u, s)
	}

	// 陌生人 OTP 准入核验必须返回 false。
	if ok, err := store.CanSendLoginOTP(ctx, identity.OTPChannelEmail, "stranger@example.com", ""); err != nil || ok {
		t.Fatalf("stranger email CanSendLoginOTP = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := store.CanSendLoginOTP(ctx, identity.OTPChannelPhone, "+8613800138000", ""); err != nil || ok {
		t.Fatalf("stranger phone CanSendLoginOTP = (%v, %v), want (false, nil)", ok, err)
	}

	// 2. 指定邮箱待兑现邀请放行 Email OTP 发码、GitHub 登录与首次注册，并自动兑现成员资格。
	emailInv, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenantID,
		Email:    "invited@example.com",
		Role:     identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation(email): %v", err)
	}
	if ok, err := store.CanSendLoginOTP(ctx, identity.OTPChannelEmail, "invited@example.com", ""); err != nil || !ok {
		t.Fatalf("invited email CanSendLoginOTP = (%v, %v), want (true, nil)", ok, err)
	}
	// 指定邮箱邀请令牌不得放行手机号 OTP 发码。
	if ok, err := store.CanSendLoginOTP(ctx, identity.OTPChannelPhone, "+8613800138000", emailInv.Token); err != nil || ok {
		t.Fatalf("phone OTP with email-bound invite = (%v, %v), want (false, nil)", ok, err)
	}

	issued, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://github.com",
		Subject:       "invited-gh",
		Email:         "invited@example.com",
		EmailVerified: true,
		Name:          "Invited",
	}, time.Hour)
	if err != nil {
		t.Fatalf("invited GitHub signup failed: %v", err)
	}
	info, err := store.GetSessionInfo(ctx, issued.Token)
	if err != nil || len(info.Orgs) != 1 || info.Orgs[0].ID != tenantID {
		t.Fatalf("invited user orgs = (%+v, %v), want membership in tenant %d", info.Orgs, err, tenantID)
	}

	// 已有已验证邮箱用户后续切换 Email OTP 登录必须放行。
	if ok, err := store.CanSendLoginOTP(ctx, identity.OTPChannelEmail, "invited@example.com", ""); err != nil || !ok {
		t.Fatalf("existing verified-email user Email OTP = (%v, %v), want (true, nil)", ok, err)
	}
	if _, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:              identity.EmailIssuer,
		Subject:             "invited@example.com",
		Email:               "invited@example.com",
		EmailVerified:       true,
		LinkByVerifiedEmail: true,
	}, time.Hour); err != nil {
		t.Fatalf("existing user email OTP login failed: %v", err)
	}

	// 3. 无邮箱直兑邀请令牌必须放行手机号 OTP 发码与无邮箱新用户注册。
	directInv, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenantID,
		Role:     identity.RoleViewer,
	})
	if err != nil {
		t.Fatalf("CreateInvitation(direct): %v", err)
	}
	if ok, err := store.CanSendLoginOTP(ctx, identity.OTPChannelPhone, "+8613800138001", directInv.Token); err != nil || !ok {
		t.Fatalf("phone OTP with direct invite token = (%v, %v), want (true, nil)", ok, err)
	}
	directCtx := identity.WithRegistrationInviteToken(ctx, directInv.Token)
	if _, err := store.CreateSessionForIdentity(directCtx, identity.ExternalIdentity{
		Issuer:  identity.PhoneIssuer,
		Subject: "+8613800138001",
		Name:    "+861****8001",
	}, time.Hour); err != nil {
		t.Fatalf("direct-invite phone signup failed: %v", err)
	}

	// 4. 已撤销邀请不得再放行新用户注册。
	revokedInv, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenantID,
		Email:    "revoked@example.com",
		Role:     identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation(revoked): %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE invitations SET revoked_at = now() WHERE id = $1`, revokedInv.Invitation.ID); err != nil {
		t.Fatalf("revoke invitation: %v", err)
	}
	if ok, err := store.CanSendLoginOTP(ctx, identity.OTPChannelEmail, "revoked@example.com", revokedInv.Token); err != nil || ok {
		t.Fatalf("revoked invite CanSendLoginOTP = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := store.CreateSessionForIdentity(identity.WithRegistrationInviteToken(ctx, revokedInv.Token), identity.ExternalIdentity{
		Issuer:        identity.EmailIssuer,
		Subject:       "revoked@example.com",
		Email:         "revoked@example.com",
		EmailVerified: true,
	}, time.Hour); !errors.Is(err, identity.ErrRegistrationClosed) {
		t.Fatalf("revoked invite signup err = %v, want ErrRegistrationClosed", err)
	}
}
