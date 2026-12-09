package identitypg

import (
	"context"
	"errors"
	"sync"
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

	// 3. 无邮箱直兑邀请令牌必须放行首个新用户注册并在同事务内原子消耗（立即入组织），
	// 同用户回访 /invitations/accept 保持幂等；第二位陌生人复用同一令牌必须被拒绝且零副作用。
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
	directIssued, err := store.CreateSessionForIdentity(directCtx, identity.ExternalIdentity{
		Issuer:  identity.PhoneIssuer,
		Subject: "+8613800138001",
		Name:    "+861****8001",
	}, time.Hour)
	if err != nil {
		t.Fatalf("direct-invite phone signup failed: %v", err)
	}
	directInfo, err := store.GetSessionInfo(ctx, directIssued.Token)
	if err != nil || len(directInfo.Orgs) != 1 || directInfo.Orgs[0].ID != tenantID || directInfo.Orgs[0].Role != identity.RoleViewer {
		t.Fatalf("direct-invite user orgs = (%+v, %v), want viewer membership in tenant %d", directInfo.Orgs, err, tenantID)
	}
	// 同用户登录后回跳 /invitations/accept 预览与确认仍保持幂等成功。
	preview, err := store.PreviewInvitation(ctx, directInv.Token, directIssued.User.ID)
	if err != nil || !preview.AlreadyAcceptedByViewer || preview.OrgID != tenantID {
		t.Fatalf("PreviewInvitation after invite_signup = (%+v, %v), want AlreadyAcceptedByViewer=true", preview, err)
	}
	accepted, err := store.AcceptInvitation(ctx, identity.AcceptInvitationParams{
		UserID: directIssued.User.ID,
		Token:  directInv.Token,
	})
	if err != nil || !accepted.AlreadyMember || accepted.OrgID != tenantID {
		t.Fatalf("AcceptInvitation after invite_signup = (%+v, %v), want AlreadyMember=true", accepted, err)
	}
	// 令牌已被消耗：第二位陌生人不得再借同一令牌发 OTP 或注册账号。
	usersBeforeReuse, sessionsBeforeReuse := countUsersAndSessions()
	if ok, err := store.CanSendLoginOTP(ctx, identity.OTPChannelPhone, "+8613800138002", directInv.Token); err != nil || ok {
		t.Fatalf("reused direct invite CanSendLoginOTP = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := store.CreateSessionForIdentity(directCtx, identity.ExternalIdentity{
		Issuer:  identity.PhoneIssuer,
		Subject: "+8613800138002",
		Name:    "+861****8002",
	}, time.Hour); !errors.Is(err, identity.ErrRegistrationClosed) {
		t.Fatalf("reused direct invite signup err = %v, want ErrRegistrationClosed", err)
	}
	if u, s := countUsersAndSessions(); u != usersBeforeReuse || s != sessionsBeforeReuse {
		t.Fatalf("reused direct invite created orphan rows: users %d->%d, sessions %d->%d", usersBeforeReuse, u, sessionsBeforeReuse, s)
	}

	// 3b. 并发争抢同一枚无邮箱邀请令牌时，仅 1 位新用户注册成功，其余回滚且不留孤儿用户。
	raceInv, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenantID,
		Role:     identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation(race): %v", err)
	}
	usersBeforeRace, sessionsBeforeRace := countUsersAndSessions()
	const raceWorkers = 4
	startCh := make(chan struct{})
	errCh := make(chan error, raceWorkers)
	var wg sync.WaitGroup
	for i := range raceWorkers {
		wg.Go(func() {
			<-startCh
			_, rErr := store.CreateSessionForIdentity(
				identity.WithRegistrationInviteToken(ctx, raceInv.Token),
				identity.ExternalIdentity{
					Issuer:  identity.PhoneIssuer,
					Subject: "+861380013810" + string(rune('0'+i)),
				},
				time.Hour,
			)
			errCh <- rErr
		})
	}
	close(startCh)
	wg.Wait()
	close(errCh)
	var raceOK, raceClosed int
	for rErr := range errCh {
		switch {
		case rErr == nil:
			raceOK++
		case errors.Is(rErr, identity.ErrRegistrationClosed):
			raceClosed++
		default:
			t.Fatalf("unexpected concurrent invite signup err: %v", rErr)
		}
	}
	if raceOK != 1 || raceClosed != raceWorkers-1 {
		t.Fatalf("concurrent invite signup ok=%d closed=%d, want 1 and %d", raceOK, raceClosed, raceWorkers-1)
	}
	if u, s := countUsersAndSessions(); u != usersBeforeRace+1 || s != sessionsBeforeRace+1 {
		t.Fatalf("after concurrent race users=%d(+%d) sessions=%d(+%d), want +1/+1", u, u-usersBeforeRace, s, s-sessionsBeforeRace)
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
