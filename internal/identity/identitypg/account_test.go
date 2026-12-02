package identitypg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ori/internal/identity"
)

func TestSessionMetadataCreateAndThrottledTouch(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	loginCtx := identity.WithSessionMeta(ctx, identity.SessionMeta{
		UserAgent: "Mozilla/5.0 Chrome/120.0",
		ClientIP:  "::ffff:203.0.113.10",
	})
	issued, err := store.CreateSessionForIdentity(loginCtx, identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-touch",
		Email:         "touch@example.com",
		EmailVerified: true,
		Name:          "Touch User",
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'member')`,
		issued.User.ID, tenantID,
	); err != nil {
		t.Fatalf("insert membership: %v", err)
	}

	var initUA, initIP string
	var initSeen time.Time
	if err := store.db.QueryRowContext(ctx,
		`SELECT user_agent, last_ip, last_seen_at FROM sessions WHERE id = $1`, issued.Session.ID,
	).Scan(&initUA, &initIP, &initSeen); err != nil {
		t.Fatalf("query initial session meta: %v", err)
	}
	if initUA != "Mozilla/5.0 Chrome/120.0" || initIP != "203.0.113.10" {
		t.Fatalf("initial meta = (%q, %q), want Chrome + 203.0.113.10", initUA, initIP)
	}

	// 5 分钟窗口内即使换了 UA / IP 调用鉴权也不触发 UPDATE（保留 HOT Update 节流）。
	withinWindowCtx := identity.WithSessionMeta(ctx, identity.SessionMeta{
		UserAgent: "Mozilla/5.0 Firefox/124.0",
		ClientIP:  "198.51.100.22",
	})
	info, err := store.GetSessionInfo(withinWindowCtx, issued.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo: %v", err)
	}
	if info.SessionID != issued.Session.ID {
		t.Fatalf("GetSessionInfo SessionID = %d, want %d", info.SessionID, issued.Session.ID)
	}
	var uaNow, ipNow string
	var seenNow time.Time
	if err := store.db.QueryRowContext(ctx,
		`SELECT user_agent, last_ip, last_seen_at FROM sessions WHERE id = $1`, issued.Session.ID,
	).Scan(&uaNow, &ipNow, &seenNow); err != nil {
		t.Fatalf("query meta within window: %v", err)
	}
	if uaNow != initUA || ipNow != initIP || !seenNow.Equal(initSeen) {
		t.Fatalf("session meta updated inside 5m throttle window: (%q, %q, %v) vs init (%q, %q, %v)",
			uaNow, ipNow, seenNow, initUA, initIP, initSeen)
	}

	// 将 last_seen_at 回拨超过 5 分钟，GetSessionInfo 应触发节流刷新。
	staleAt := time.Now().UTC().Add(-6 * time.Minute)
	if _, err := store.db.ExecContext(ctx,
		`UPDATE sessions SET last_seen_at = $2 WHERE id = $1`, issued.Session.ID, staleAt,
	); err != nil {
		t.Fatalf("rewind last_seen_at: %v", err)
	}
	if _, err := store.GetSessionInfo(withinWindowCtx, issued.Token); err != nil {
		t.Fatalf("GetSessionInfo after stale window: %v", err)
	}
	if err := store.db.QueryRowContext(ctx,
		`SELECT user_agent, last_ip, last_seen_at FROM sessions WHERE id = $1`, issued.Session.ID,
	).Scan(&uaNow, &ipNow, &seenNow); err != nil {
		t.Fatalf("query meta after GetSessionInfo refresh: %v", err)
	}
	if uaNow != "Mozilla/5.0 Firefox/124.0" || ipNow != "198.51.100.22" || !seenNow.After(staleAt) {
		t.Fatalf("GetSessionInfo did not refresh stale meta: (%q, %q, %v)", uaNow, ipNow, seenNow)
	}

	// 再次回拨超过 5 分钟，AuthenticateSessionForOrg 也应触发节流刷新。
	if _, err := store.db.ExecContext(ctx,
		`UPDATE sessions SET last_seen_at = $2 WHERE id = $1`, issued.Session.ID, staleAt,
	); err != nil {
		t.Fatalf("rewind last_seen_at again: %v", err)
	}
	orgCtx := identity.WithSessionMeta(ctx, identity.SessionMeta{
		UserAgent: "Mozilla/5.0 Safari/17.0",
		ClientIP:  "198.51.100.99",
	})
	if _, err := store.AuthenticateSessionForOrg(orgCtx, issued.Token, tenantID); err != nil {
		t.Fatalf("AuthenticateSessionForOrg: %v", err)
	}
	if err := store.db.QueryRowContext(ctx,
		`SELECT user_agent, last_ip, last_seen_at FROM sessions WHERE id = $1`, issued.Session.ID,
	).Scan(&uaNow, &ipNow, &seenNow); err != nil {
		t.Fatalf("query meta after AuthenticateSessionForOrg refresh: %v", err)
	}
	if uaNow != "Mozilla/5.0 Safari/17.0" || ipNow != "198.51.100.99" || !seenNow.After(staleAt) {
		t.Fatalf("AuthenticateSessionForOrg did not refresh stale meta: (%q, %q, %v)", uaNow, ipNow, seenNow)
	}
}

func TestAccountProfileBindUnlinkAndConcurrency(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// 用户 1：仅手机号起号（users.email 为空）
	phoneUser, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        identity.PhoneIssuer,
		Subject:       "+8613800138000",
		EmailVerified: false,
		Name:          "+86****8000",
	}, time.Hour)
	if err != nil {
		t.Fatalf("create phone user: %v", err)
	}

	// 修改昵称
	updatedUser, err := store.UpdateUserProfile(ctx, phoneUser.User.ID, "  张三  ")
	if err != nil {
		t.Fatalf("UpdateUserProfile: %v", err)
	}
	if updatedUser.Name != "张三" {
		t.Fatalf("updated Name = %q, want 张三", updatedUser.Name)
	}
	if _, err := store.UpdateUserProfile(ctx, phoneUser.User.ID, "   "); !errors.Is(err, identity.ErrInvalidUserName) {
		t.Fatalf("empty name err = %v, want ErrInvalidUserName", err)
	}

	// 预先存在一条发给 alice-bind@example.com 的邀请，验证绑定不会静默兑现邀请。
	inviterID := phoneUser.User.ID
	if _, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID:  tenantID,
		Email:     "alice-bind@example.com",
		Role:      identity.RoleMember,
		InvitedBy: &inviterID,
	}); err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}

	// 绑定邮箱 OTP（users.email 原为空，应回填为 alice-bind@example.com，但不能静默入组）。
	bind1, err := store.BindIdentityToUser(ctx, phoneUser.User.ID, identity.ExternalIdentity{
		Issuer:        identity.EmailIssuer,
		Subject:       "alice-bind@example.com",
		Email:         "Alice-Bind@example.com",
		EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("BindIdentityToUser email: %v", err)
	}
	if bind1.AlreadyBound || bind1.Identity.UserID != phoneUser.User.ID || bind1.Identity.Email != "alice-bind@example.com" {
		t.Fatalf("bind1 = %+v", bind1)
	}

	infoAfterEmail, err := store.GetSessionInfo(ctx, phoneUser.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo after email bind: %v", err)
	}
	if infoAfterEmail.User.Email != "alice-bind@example.com" {
		t.Errorf("backfilled user email = %q, want alice-bind@example.com", infoAfterEmail.User.Email)
	}
	if len(infoAfterEmail.Orgs) != 0 {
		t.Errorf("orgs = %+v, want 0 (bind must not silently redeem pending invitations)", infoAfterEmail.Orgs)
	}

	// 重复绑定同一凭据到自己账号 -> 幂等 AlreadyBound=true
	bindDupSelf, err := store.BindIdentityToUser(ctx, phoneUser.User.ID, identity.ExternalIdentity{
		Issuer:        identity.EmailIssuer,
		Subject:       "alice-bind@example.com",
		Email:         "alice-bind@example.com",
		EmailVerified: true,
	})
	if err != nil || !bindDupSelf.AlreadyBound || bindDupSelf.Identity.ID != bind1.Identity.ID {
		t.Fatalf("idempotent self bind = (%+v, %v), want AlreadyBound=true", bindDupSelf, err)
	}

	// 再绑定 OIDC（携带另一个已验证邮箱）：已有 users.email 非空，绝不覆盖。
	bindOIDC, err := store.BindIdentityToUser(ctx, phoneUser.User.ID, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "dex-sub-1",
		Email:         "sso-other@example.com",
		EmailVerified: true,
	})
	if err != nil || bindOIDC.AlreadyBound {
		t.Fatalf("bind OIDC = (%+v, %v)", bindOIDC, err)
	}
	var currentEmail string
	if err := store.db.QueryRowContext(ctx, `SELECT email FROM users WHERE id = $1`, phoneUser.User.ID).Scan(&currentEmail); err != nil {
		t.Fatalf("select users.email: %v", err)
	}
	if currentEmail != "alice-bind@example.com" {
		t.Errorf("users.email = %q, want preserved alice-bind@example.com", currentEmail)
	}

	// 已通过账号设置修改昵称且存在主档邮箱后，再次用手机号（带脱敏号作 Name）或 OIDC（带旧昵称与新邮箱）登录，
	// 均绝不能覆写用户自己设置的 users.name 与主档 users.email。
	reloginPhone, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        identity.PhoneIssuer,
		Subject:       "+8613800138000",
		EmailVerified: false,
		Name:          "+86****8000",
	}, time.Hour)
	if err != nil {
		t.Fatalf("reloginPhone CreateSessionForIdentity: %v", err)
	}
	if reloginPhone.User.ID != phoneUser.User.ID || reloginPhone.User.Name != "张三" || reloginPhone.User.Email != "alice-bind@example.com" {
		t.Errorf("reloginPhone user = %+v, want preserved (张三, alice-bind@example.com)", reloginPhone.User)
	}
	reloginOIDC, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "dex-sub-1",
		Email:         "sso-updated@example.com",
		EmailVerified: true,
		Name:          "DEX Override",
	}, time.Hour)
	if err != nil {
		t.Fatalf("reloginOIDC CreateSessionForIdentity: %v", err)
	}
	if reloginOIDC.User.ID != phoneUser.User.ID || reloginOIDC.User.Name != "张三" || reloginOIDC.User.Email != "alice-bind@example.com" {
		t.Errorf("reloginOIDC user = %+v, want preserved (张三, alice-bind@example.com)", reloginOIDC.User)
	}

	// 用户 2 试图绑定已被用户 1 占用的身份 -> ErrIdentityAlreadyBound
	otherUser, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:  identity.GitHubIssuer,
		Subject: "gh-other",
		Name:    "Bob",
	}, time.Hour)
	if err != nil {
		t.Fatalf("create other user: %v", err)
	}
	if _, err := store.BindIdentityToUser(ctx, otherUser.User.ID, identity.ExternalIdentity{
		Issuer:        identity.EmailIssuer,
		Subject:       "alice-bind@example.com",
		Email:         "alice-bind@example.com",
		EmailVerified: true,
	}); !errors.Is(err, identity.ErrIdentityAlreadyBound) {
		t.Fatalf("cross-user conflict err = %v, want ErrIdentityAlreadyBound", err)
	}

	// 解绑跨用户 ID -> ErrIdentityNotFound
	if _, err := store.UnlinkUserIdentity(ctx, otherUser.User.ID, bindOIDC.Identity.ID); !errors.Is(err, identity.ErrIdentityNotFound) {
		t.Fatalf("cross-user unlink err = %v, want ErrIdentityNotFound", err)
	}

	// 先解绑第 1 个（OIDC）成功，此时还剩 phone + email 2 个身份。
	unlinkedOIDC, err := store.UnlinkUserIdentity(ctx, phoneUser.User.ID, bindOIDC.Identity.ID)
	if err != nil || unlinkedOIDC.ID != bindOIDC.Identity.ID {
		t.Fatalf("unlink OIDC = (%+v, %v)", unlinkedOIDC, err)
	}

	identities, err := store.ListUserIdentities(ctx, phoneUser.User.ID)
	if err != nil || len(identities) != 2 {
		t.Fatalf("ListUserIdentities = (%+v, %v), want 2 items", identities, err)
	}

	// 双 goroutine 并发解绑最后 2 个身份：FOR UPDATE 锁 users 行保证恰好 1 成功、1 ErrLastIdentity。
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int, idToRemove int64) {
			defer wg.Done()
			<-start
			_, errs[idx] = store.UnlinkUserIdentity(ctx, phoneUser.User.ID, idToRemove)
		}(i, identities[i].ID)
	}
	close(start)
	wg.Wait()

	var okCount, lastErrCount int
	for _, e := range errs {
		switch {
		case e == nil:
			okCount++
		case errors.Is(e, identity.ErrLastIdentity):
			lastErrCount++
		default:
			t.Fatalf("unexpected concurrent unlink error: %v", e)
		}
	}
	if okCount != 1 || lastErrCount != 1 {
		t.Fatalf("concurrent unlink outcomes ok=%d lastErr=%d (errs=%v), want 1/1", okCount, lastErrCount, errs)
	}

	remaining, err := store.ListUserIdentities(ctx, phoneUser.User.ID)
	if err != nil || len(remaining) != 1 {
		t.Fatalf("remaining identities = (%+v, %v), want exactly 1", remaining, err)
	}
	if _, err := store.UnlinkUserIdentity(ctx, phoneUser.User.ID, remaining[0].ID); !errors.Is(err, identity.ErrLastIdentity) {
		t.Fatalf("unlink final remaining err = %v, want ErrLastIdentity", err)
	}
}

func TestAccountSessionsListAndRevoke(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	id1 := identity.ExternalIdentity{Issuer: identity.EmailIssuer, Subject: "multi-dev@example.com", Email: "multi-dev@example.com", EmailVerified: true}
	s1, err := store.CreateSessionForIdentity(identity.WithSessionMeta(ctx, identity.SessionMeta{UserAgent: "Chrome", ClientIP: "198.51.100.1"}), id1, time.Hour)
	if err != nil {
		t.Fatalf("s1: %v", err)
	}
	s2, err := store.CreateSessionForIdentity(identity.WithSessionMeta(ctx, identity.SessionMeta{UserAgent: "Firefox", ClientIP: "198.51.100.2"}), id1, time.Hour)
	if err != nil {
		t.Fatalf("s2: %v", err)
	}
	s3, err := store.CreateSessionForIdentity(identity.WithSessionMeta(ctx, identity.SessionMeta{UserAgent: "Safari", ClientIP: "198.51.100.3"}), id1, time.Hour)
	if err != nil {
		t.Fatalf("s3: %v", err)
	}

	other, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{Issuer: identity.PhoneIssuer, Subject: "+8613800138999"}, time.Hour)
	if err != nil {
		t.Fatalf("other: %v", err)
	}

	list, err := store.ListUserSessions(ctx, s1.User.ID)
	if err != nil || len(list) != 3 {
		t.Fatalf("ListUserSessions = (%d, %v), want 3", len(list), err)
	}

	// 跨用户踢出必须失败且不误伤原会话
	if err := store.RevokeUserSession(ctx, other.User.ID, s2.Session.ID); !errors.Is(err, identity.ErrSessionNotFound) {
		t.Fatalf("cross-user revoke err = %v, want ErrSessionNotFound", err)
	}

	// 单踢 s2 后立即 401
	if err := store.RevokeUserSession(ctx, s1.User.ID, s2.Session.ID); err != nil {
		t.Fatalf("RevokeUserSession s2: %v", err)
	}
	if _, err := store.GetSessionInfo(ctx, s2.Token); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("revoked s2 GetSessionInfo err = %v, want ErrUnauthenticated", err)
	}
	if err := store.RevokeUserSession(ctx, s1.User.ID, s2.Session.ID); !errors.Is(err, identity.ErrSessionNotFound) {
		t.Fatalf("double revoke s2 err = %v, want ErrSessionNotFound", err)
	}

	// 一键下线除 s1 以外的所有设备（此时剩 s3），s1 保持有效，s3 立刻 401
	revokedCount, err := store.RevokeOtherUserSessions(ctx, s1.User.ID, s1.Session.ID)
	if err != nil || revokedCount != 1 {
		t.Fatalf("RevokeOtherUserSessions = (%d, %v), want (1, nil)", revokedCount, err)
	}
	if _, err := store.GetSessionInfo(ctx, s3.Token); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("revoked s3 GetSessionInfo err = %v, want ErrUnauthenticated", err)
	}
	if _, err := store.GetSessionInfo(ctx, s1.Token); err != nil {
		t.Fatalf("current s1 GetSessionInfo err = %v, want nil", err)
	}
}

func TestAccountQueriesExplainAnalyzeUseIndexes(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	var targetUserID int64
	for i := range 250 {
		var uid int64
		if err := store.db.QueryRowContext(ctx,
			`INSERT INTO users (email, name) VALUES ($1, $2) RETURNING id`,
			fmt.Sprintf("exp-%d@example.com", i), fmt.Sprintf("User %d", i),
		).Scan(&uid); err != nil {
			t.Fatalf("insert user %d: %v", i, err)
		}
		if i == 125 {
			targetUserID = uid
		}
		for j := range 4 {
			if _, err := store.db.ExecContext(ctx,
				`INSERT INTO user_identities (user_id, issuer, subject) VALUES ($1, $2, $3)`,
				uid, "https://dex.example", fmt.Sprintf("sub-%d-%d", i, j),
			); err != nil {
				t.Fatalf("insert identity (%d,%d): %v", i, j, err)
			}
			hash := make([]byte, 32)
			hash[0] = byte(i)
			hash[1] = byte(j)
			if _, err := store.db.ExecContext(ctx,
				`INSERT INTO sessions (user_id, token_hash, expires_at) VALUES ($1, $2, now() + interval '1 day')`,
				uid, hash,
			); err != nil {
				t.Fatalf("insert session (%d,%d): %v", i, j, err)
			}
		}
	}
	if _, err := store.db.ExecContext(ctx, `ANALYZE user_identities; ANALYZE sessions;`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	identPlan := explainQuery(t, ctx, store, "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\n"+listUserIdentitiesSQL, targetUserID)
	t.Logf("listUserIdentities plan:\n%s", identPlan)
	if strings.Contains(identPlan, "Seq Scan on user_identities") || !strings.Contains(identPlan, "idx_user_identities_user_id") {
		t.Errorf("listUserIdentities did not use idx_user_identities_user_id:\n%s", identPlan)
	}

	sessPlan := explainQuery(t, ctx, store, "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\n"+listUserSessionsSQL, targetUserID)
	t.Logf("listUserSessions plan:\n%s", sessPlan)
	if strings.Contains(sessPlan, "Seq Scan on sessions") || !strings.Contains(sessPlan, "idx_sessions_user_id") {
		t.Errorf("listUserSessions did not use idx_sessions_user_id:\n%s", sessPlan)
	}
}

func TestSyncUserEmailAfterUnlink(t *testing.T) {
	tests := []struct {
		name      string
		current   string
		removed   identity.UserIdentity
		remaining []identity.UserIdentity
		wantEmail string
		wantSync  bool
	}{
		{
			name:    "switches to next verified email when primary removed",
			current: "primary@example.com",
			removed: identity.UserIdentity{ID: 1, Email: "primary@example.com", EmailVerified: true},
			remaining: []identity.UserIdentity{
				{ID: 2, Email: "backup@example.com", EmailVerified: true},
			},
			wantEmail: "backup@example.com",
			wantSync:  true,
		},
		{
			name:    "keeps current email when another remaining identity verifies it",
			current: "shared@example.com",
			removed: identity.UserIdentity{ID: 1, Email: "shared@example.com", EmailVerified: true},
			remaining: []identity.UserIdentity{
				{ID: 2, Email: "shared@example.com", EmailVerified: true},
				{ID: 3, Email: "other@example.com", EmailVerified: true},
			},
			wantEmail: "",
			wantSync:  false,
		},
		{
			name:    "clears email when no remaining verified email exists",
			current: "only@example.com",
			removed: identity.UserIdentity{ID: 1, Email: "only@example.com", EmailVerified: true},
			remaining: []identity.UserIdentity{
				{ID: 2, Issuer: identity.PhoneIssuer, Subject: "+8613800138000", Email: ""},
			},
			wantEmail: "",
			wantSync:  true,
		},
		{
			name:    "preserves unverified remaining email when unlinking unrelated phone",
			current: "gh@example.com",
			removed: identity.UserIdentity{ID: 2, Issuer: identity.PhoneIssuer, Subject: "+8613800138000", Email: ""},
			remaining: []identity.UserIdentity{
				{ID: 1, Issuer: identity.GitHubIssuer, Subject: "gh-1", Email: "gh@example.com", EmailVerified: false},
			},
			wantEmail: "",
			wantSync:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotEmail, gotSync := syncUserEmailAfterUnlink(tc.current, tc.removed, tc.remaining)
			if gotSync != tc.wantSync || gotEmail != tc.wantEmail {
				t.Fatalf("syncUserEmailAfterUnlink() = (%q, %v), want (%q, %v)", gotEmail, gotSync, tc.wantEmail, tc.wantSync)
			}
		})
	}
}

func TestUnlinkUserIdentitySyncsUserEmail(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	s, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "sub-email-sync",
		Email:         "primary@example.com",
		EmailVerified: true,
		Name:          "Email Sync",
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity: %v", err)
	}
	if _, err := store.BindIdentityToUser(ctx, s.User.ID, identity.ExternalIdentity{
		Issuer:        identity.EmailIssuer,
		Subject:       "secondary@example.com",
		Email:         "secondary@example.com",
		EmailVerified: true,
	}); err != nil {
		t.Fatalf("BindIdentityToUser secondary: %v", err)
	}
	if _, err := store.BindIdentityToUser(ctx, s.User.ID, identity.ExternalIdentity{
		Issuer:        identity.PhoneIssuer,
		Subject:       "+8613800138111",
		EmailVerified: false,
	}); err != nil {
		t.Fatalf("BindIdentityToUser phone: %v", err)
	}

	identities, err := store.ListUserIdentities(ctx, s.User.ID)
	if err != nil || len(identities) != 3 {
		t.Fatalf("ListUserIdentities = (%d, %v), want 3", len(identities), err)
	}

	// 解绑 OIDC（primary@example.com）后，users.email 应同步为 secondary@example.com。
	if _, err := store.UnlinkUserIdentity(ctx, s.User.ID, identities[0].ID); err != nil {
		t.Fatalf("Unlink primary: %v", err)
	}
	info, err := store.GetSessionInfo(ctx, s.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo after primary unlink: %v", err)
	}
	if info.User.Email != "secondary@example.com" {
		t.Fatalf("User.Email after primary unlink = %q, want secondary@example.com", info.User.Email)
	}

	// 再解绑 secondary@example.com（仅剩手机号），users.email 应清空为 ""。
	if _, err := store.UnlinkUserIdentity(ctx, s.User.ID, identities[1].ID); err != nil {
		t.Fatalf("Unlink secondary: %v", err)
	}
	info, err = store.GetSessionInfo(ctx, s.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo after secondary unlink: %v", err)
	}
	if info.User.Email != "" {
		t.Fatalf("User.Email after secondary unlink = %q, want empty", info.User.Email)
	}
}
