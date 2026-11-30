package identitypg

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"ori/internal/identity"
	"ori/internal/tenant"
)

func TestCreateSessionForIdentityFirstAndRepeatLogin(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	first, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-alice",
		Email:         " Alice@Example.COM ",
		EmailVerified: true,
		Name:          " Alice ",
	}, 24*time.Hour)
	if err != nil {
		t.Fatalf("first CreateSessionForIdentity: %v", err)
	}
	if !identity.SessionToken.Valid(first.Token) {
		t.Fatalf("first token %q is not a valid session token", first.Token)
	}
	if first.User.ID <= 0 || first.User.Email != "alice@example.com" || first.User.Name != "Alice" {
		t.Fatalf("first user = %+v, want normalized alice", first.User)
	}
	if first.Session.ID <= 0 || first.Session.UserID != first.User.ID || !first.Session.ExpiresAt.After(first.Session.CreatedAt) {
		t.Fatalf("first session = %+v", first.Session)
	}
	if first.CookieMaxAge < 24*time.Hour-time.Second || first.CookieMaxAge > 24*time.Hour+time.Second {
		t.Fatalf("CookieMaxAge = %v, want about 24h", first.CookieMaxAge)
	}

	var storedHash []byte
	if err := store.db.QueryRowContext(ctx,
		`SELECT token_hash FROM sessions WHERE id = $1`, first.Session.ID,
	).Scan(&storedHash); err != nil {
		t.Fatalf("select session hash: %v", err)
	}
	if !bytes.Equal(storedHash, identity.HashToken(first.Token)) {
		t.Fatal("stored token_hash does not match SHA-256 of plaintext token")
	}

	// 第二次登录同一个 (issuer, subject)：复用同一用户，仅当主档列为空时补全，绝不覆写已存在的主档邮箱与昵称；
	// 但 user_identities 自身仍随当前 IdP 声明刷新 email/email_verified，并签发全新会话令牌。
	second, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-alice",
		Email:         "alice-new@example.com",
		EmailVerified: false,
		Name:          "Alice Updated",
	}, 24*time.Hour)
	if err != nil {
		t.Fatalf("second CreateSessionForIdentity: %v", err)
	}
	if second.User.ID != first.User.ID {
		t.Fatalf("second user id = %d, want %d", second.User.ID, first.User.ID)
	}
	if second.User.Email != "alice@example.com" || second.User.Name != "Alice" {
		t.Errorf("second user = %+v, want preserved non-empty profile (alice@example.com, Alice)", second.User)
	}
	if second.Session.ID == first.Session.ID || second.Token == first.Token {
		t.Fatalf("repeat login reused session or token: first=%+v second=%+v", first.Session, second.Session)
	}

	var identityEmail string
	var identityVerified bool
	if err := store.db.QueryRowContext(ctx,
		`SELECT email, email_verified FROM user_identities WHERE user_id = $1`, first.User.ID,
	).Scan(&identityEmail, &identityVerified); err != nil {
		t.Fatalf("select user_identities: %v", err)
	}
	if identityEmail != "alice-new@example.com" || identityVerified {
		t.Errorf("identity = (%q, %v), want (%q, false)", identityEmail, identityVerified, "alice-new@example.com")
	}

	// 当主档 name 为空时（如先以空昵称邮箱验证码建档），后续登录携带非空 name 应正常补全，再之后不再覆写。
	blankFirst, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://blank-idp.example.com",
		Subject:       "sub-blank",
		Email:         "blank-name@example.com",
		EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("blankFirst CreateSessionForIdentity: %v", err)
	}
	if blankFirst.User.Name != "" {
		t.Fatalf("blankFirst Name = %q, want empty", blankFirst.User.Name)
	}
	blankSecond, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://blank-idp.example.com",
		Subject:       "sub-blank",
		Email:         "blank-name@example.com",
		EmailVerified: true,
		Name:          "Backfilled Name",
	}, time.Hour)
	if err != nil {
		t.Fatalf("blankSecond CreateSessionForIdentity: %v", err)
	}
	if blankSecond.User.ID != blankFirst.User.ID || blankSecond.User.Name != "Backfilled Name" {
		t.Fatalf("blankSecond user = %+v, want backfilled Name", blankSecond.User)
	}
	blankThird, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://blank-idp.example.com",
		Subject:       "sub-blank",
		Email:         "blank-name@example.com",
		EmailVerified: true,
		Name:          "Ignored Later",
	}, time.Hour)
	if err != nil {
		t.Fatalf("blankThird CreateSessionForIdentity: %v", err)
	}
	if blankThird.User.Name != "Backfilled Name" {
		t.Fatalf("blankThird Name = %q, want preserved Backfilled Name", blankThird.User.Name)
	}

	// 不同提供方即使邮箱相同，也不能按邮箱自动合并成同一个用户。
	otherProvider, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://other-idp.example.com",
		Subject:       "sub-alice",
		Email:         "alice-new@example.com",
		EmailVerified: true,
		Name:          "Alice Other",
	}, 24*time.Hour)
	if err != nil {
		t.Fatalf("otherProvider CreateSessionForIdentity: %v", err)
	}
	if otherProvider.User.ID == first.User.ID {
		t.Fatalf("different issuer with same email was merged into user %d", first.User.ID)
	}
}

func TestCreateSessionForIdentityConcurrentFirstLogin(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	id := identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-race",
		Email:         "race@example.com",
		EmailVerified: true,
		Name:          "Race User",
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
			results[idx], errs[idx] = store.CreateSessionForIdentity(ctx, id, time.Hour)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d err = %v", i, err)
		}
	}
	wantUserID := results[0].User.ID
	tokens := make(map[string]bool, workers)
	for i, res := range results {
		if res.User.ID != wantUserID {
			t.Errorf("worker %d user id = %d, want %d", i, res.User.ID, wantUserID)
		}
		tokens[res.Token] = true
	}
	if len(tokens) != workers {
		t.Errorf("distinct tokens = %d, want %d", len(tokens), workers)
	}

	var usersCount, identitiesCount, sessionsCount int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&usersCount); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM user_identities`).Scan(&identitiesCount); err != nil {
		t.Fatalf("count user_identities: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions`).Scan(&sessionsCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if usersCount != 1 || identitiesCount != 1 || sessionsCount != workers {
		t.Fatalf("counts (users=%d, identities=%d, sessions=%d), want (1, 1, %d)",
			usersCount, identitiesCount, sessionsCount, workers)
	}
}

func TestCreateSessionForIdentityValidation(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	if _, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:  "http://127.0.0.1:5556/dex",
		Subject: "",
	}, time.Hour); !errors.Is(err, identity.ErrInvalidExternalIdentity) {
		t.Fatalf("empty subject err = %v, want ErrInvalidExternalIdentity", err)
	}

	if _, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:  "http://127.0.0.1:5556/dex",
		Subject: "sub-1",
	}, 0); !errors.Is(err, identity.ErrInvalidSessionTTL) {
		t.Fatalf("zero ttl err = %v, want ErrInvalidSessionTTL", err)
	}
}

func TestCreateSessionForIdentityKeepsProfileWhenClaimsAreAbsent(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())
	id := identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-keep",
		Email:         "keep@example.com",
		EmailVerified: true,
		Name:          "Keep",
	}
	first, err := store.CreateSessionForIdentity(ctx, id, time.Hour)
	if err != nil {
		t.Fatalf("first: %v", err)
	}

	omitted, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:  id.Issuer,
		Subject: id.Subject,
	}, time.Hour)
	if err != nil {
		t.Fatalf("omitted claims: %v", err)
	}
	if omitted.User.ID != first.User.ID || omitted.User.Email != "keep@example.com" || omitted.User.Name != "Keep" {
		t.Fatalf("omitted claims user = %+v, want profile kept", omitted.User)
	}
	var email string
	var verified bool
	if err := store.db.QueryRowContext(ctx, `SELECT email, email_verified FROM user_identities WHERE user_id = $1`, first.User.ID).Scan(&email, &verified); err != nil {
		t.Fatalf("select identity: %v", err)
	}
	if email != "keep@example.com" || !verified {
		t.Fatalf("identity after omitted claims = (%q, %v), want verified keep@example.com", email, verified)
	}

	sameEmail, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        id.Issuer,
		Subject:       id.Subject,
		Email:         "keep@example.com",
		EmailVerified: false,
	}, time.Hour)
	if err != nil {
		t.Fatalf("same email: %v", err)
	}
	if sameEmail.User.Email != "keep@example.com" || sameEmail.User.Name != "Keep" {
		t.Fatalf("same email user = %+v, want name kept", sameEmail.User)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT email, email_verified FROM user_identities WHERE user_id = $1`, first.User.ID).Scan(&email, &verified); err != nil {
		t.Fatalf("select identity after same email: %v", err)
	}
	if email != "keep@example.com" || !verified {
		t.Fatalf("identity after unverified repeat = (%q, %v), want still verified", email, verified)
	}
}

func TestAuthenticateSessionForOrg(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	if _, err := store.db.ExecContext(ctx,
		`UPDATE tenants SET external_id = 'acme-ext', rate_limit_per_second = 25 WHERE id = $1`,
		tenantID,
	); err != nil {
		t.Fatalf("update tenant: %v", err)
	}
	var otherTenantID int64
	if err := store.db.QueryRowContext(ctx,
		`INSERT INTO tenants (name) VALUES ('other-org') RETURNING id`,
	).Scan(&otherTenantID); err != nil {
		t.Fatalf("insert other tenant: %v", err)
	}

	issued, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-auth",
		Email:         "auth@example.com",
		EmailVerified: true,
		Name:          "Auth User",
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity: %v", err)
	}

	// 尚未加入任何组织，访问任意组织都应返回 ErrOrgNotFound。
	if _, err := store.AuthenticateSessionForOrg(ctx, issued.Token, tenantID); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Fatalf("non-member err = %v, want ErrOrgNotFound", err)
	}

	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'viewer')`,
		issued.User.ID, tenantID,
	); err != nil {
		t.Fatalf("insert membership: %v", err)
	}

	p, err := store.AuthenticateSessionForOrg(ctx, issued.Token, tenantID)
	if err != nil {
		t.Fatalf("AuthenticateSessionForOrg: %v", err)
	}
	want := identity.Principal{
		Tenant:    tenant.Tenant{ID: tenantID, ExternalID: "acme-ext", RateLimit: 25},
		ActorKind: identity.ActorUser,
		ActorID:   issued.User.ID,
		Role:      identity.RoleViewer,
	}
	if p.Tenant != want.Tenant || p.ActorKind != want.ActorKind || p.ActorID != want.ActorID || p.Role != want.Role || len(p.Scopes) != 0 {
		t.Fatalf("principal = %+v, want %+v", p, want)
	}

	// 非成员组织与不存在的组织统一返回 ErrOrgNotFound。
	if _, err := store.AuthenticateSessionForOrg(ctx, issued.Token, otherTenantID); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Errorf("other org err = %v, want ErrOrgNotFound", err)
	}
	if _, err := store.AuthenticateSessionForOrg(ctx, issued.Token, 999999); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Errorf("nonexistent org err = %v, want ErrOrgNotFound", err)
	}

	// 改角色与改限流在下一次查询立刻生效。
	if _, err := store.db.ExecContext(ctx,
		`UPDATE memberships SET role = 'admin' WHERE user_id = $1 AND tenant_id = $2`,
		issued.User.ID, tenantID,
	); err != nil {
		t.Fatalf("update role: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE tenants SET rate_limit_per_second = 77 WHERE id = $1`, tenantID,
	); err != nil {
		t.Fatalf("update rate limit: %v", err)
	}
	p, err = store.AuthenticateSessionForOrg(ctx, issued.Token, tenantID)
	if err != nil {
		t.Fatalf("AuthenticateSessionForOrg after role update: %v", err)
	}
	if p.Role != identity.RoleAdmin || p.Tenant.RateLimit != 77 {
		t.Errorf("updated principal = %+v, want role=admin rateLimit=77", p)
	}

	// 移出组织后立刻返回 ErrOrgNotFound。
	if _, err := store.db.ExecContext(ctx,
		`DELETE FROM memberships WHERE user_id = $1 AND tenant_id = $2`,
		issued.User.ID, tenantID,
	); err != nil {
		t.Fatalf("delete membership: %v", err)
	}
	if _, err := store.AuthenticateSessionForOrg(ctx, issued.Token, tenantID); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Errorf("after removal err = %v, want ErrOrgNotFound", err)
	}

	// 恢复成员后测试非法、未知、过期和吊销令牌，全部返回 ErrUnauthenticated。
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'member')`,
		issued.User.ID, tenantID,
	); err != nil {
		t.Fatalf("re-insert membership: %v", err)
	}
	unknownToken, _, err := identity.SessionToken.Generate()
	if err != nil {
		t.Fatalf("SessionToken.Generate: %v", err)
	}
	for _, badToken := range []string{"", "not-a-token", unknownToken} {
		if _, err := store.AuthenticateSessionForOrg(ctx, badToken, tenantID); !errors.Is(err, identity.ErrUnauthenticated) {
			t.Errorf("token %q err = %v, want ErrUnauthenticated", badToken, err)
		}
	}

	expired, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:  "http://127.0.0.1:5556/dex",
		Subject: "sub-auth",
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity expired: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE sessions SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE id = $1`,
		expired.Session.ID,
	); err != nil {
		t.Fatalf("expire session: %v", err)
	}
	if _, err := store.AuthenticateSessionForOrg(ctx, expired.Token, tenantID); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Errorf("expired session err = %v, want ErrUnauthenticated", err)
	}

	if err := store.RevokeSession(ctx, issued.Token); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if _, err := store.AuthenticateSessionForOrg(ctx, issued.Token, tenantID); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Errorf("revoked session err = %v, want ErrUnauthenticated", err)
	}
}

func TestGetSessionInfoAndRevokeSession(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	var tenant2 int64
	if err := store.db.QueryRowContext(ctx,
		`INSERT INTO tenants (name) VALUES ('acme-two') RETURNING id`,
	).Scan(&tenant2); err != nil {
		t.Fatalf("insert second tenant: %v", err)
	}

	sess1, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "http://127.0.0.1:5556/dex",
		Subject:       "sub-info",
		Email:         "info@example.com",
		EmailVerified: true,
		Name:          "Info User",
	}, time.Hour)
	if err != nil {
		t.Fatalf("first CreateSessionForIdentity: %v", err)
	}
	// 同一用户的第二个会话，用于确认吊销其中一个不影响另一个。
	sess2, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:  "http://127.0.0.1:5556/dex",
		Subject: "sub-info",
	}, time.Hour)
	if err != nil {
		t.Fatalf("second CreateSessionForIdentity: %v", err)
	}

	// 无组织时 Orgs 为空。
	info, err := store.GetSessionInfo(ctx, sess1.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo without orgs: %v", err)
	}
	if info.User.ID != sess1.User.ID || info.User.Email != "info@example.com" || info.User.Name != "Info User" || !info.ExpiresAt.Equal(sess1.Session.ExpiresAt) {
		t.Errorf("info = %+v, want user/expires matching %+v", info, sess1)
	}
	if len(info.Orgs) != 0 {
		t.Errorf("orgs = %+v, want empty", info.Orgs)
	}

	// 按逆序插入成员关系，确认 GetSessionInfo 按组织 ID 升序返回。
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'viewer'), ($1, $3, 'owner')`,
		sess1.User.ID, tenant2, tenant1,
	); err != nil {
		t.Fatalf("insert memberships: %v", err)
	}
	info, err = store.GetSessionInfo(ctx, sess1.Token)
	if err != nil {
		t.Fatalf("GetSessionInfo with orgs: %v", err)
	}
	wantOrgs := []identity.UserOrg{
		{ID: tenant1, Name: "test", Role: identity.RoleOwner, LinkUsage: 0, LinkQuota: 1000},
		{ID: tenant2, Name: "acme-two", Role: identity.RoleViewer, LinkUsage: 0, LinkQuota: 1000},
	}
	if !slices.Equal(info.Orgs, wantOrgs) {
		t.Errorf("orgs = %+v, want %+v", info.Orgs, wantOrgs)
	}

	// 吊销 sess1：重复吊销、非法令牌均幂等；sess1 立刻 401，sess2 仍然有效。
	if err := store.RevokeSession(ctx, sess1.Token); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if err := store.RevokeSession(ctx, sess1.Token); err != nil {
		t.Fatalf("RevokeSession repeat: %v", err)
	}
	if err := store.RevokeSession(ctx, "bad-token"); err != nil {
		t.Fatalf("RevokeSession invalid token: %v", err)
	}
	if _, err := store.GetSessionInfo(ctx, sess1.Token); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Errorf("revoked sess1 GetSessionInfo err = %v, want ErrUnauthenticated", err)
	}
	if _, err := store.GetSessionInfo(ctx, sess2.Token); err != nil {
		t.Errorf("sess2 GetSessionInfo after revoking sess1 err = %v, want nil", err)
	}

	// 过期会话返回 ErrUnauthenticated。
	if _, err := store.db.ExecContext(ctx,
		`UPDATE sessions SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE id = $1`,
		sess2.Session.ID,
	); err != nil {
		t.Fatalf("expire sess2: %v", err)
	}
	if _, err := store.GetSessionInfo(ctx, sess2.Token); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Errorf("expired sess2 err = %v, want ErrUnauthenticated", err)
	}
}

func TestCreateSessionForIdentityVerifiedEmailLinking(t *testing.T) {
	store, tenant1 := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// 1. 已有已验证 OIDC 账号 + 组织成员身份，Email OTP 登录直接合并到同一 user_id 并保留原昵称。
	oidcSess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "sub-alice",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice OIDC",
	}, time.Hour)
	if err != nil {
		t.Fatalf("oidc login: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'admin')`,
		oidcSess.User.ID, tenant1,
	); err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	emailID := identity.ExternalIdentity{
		Issuer:              identity.EmailIssuer,
		Subject:             "alice@example.com",
		Email:               "alice@example.com",
		EmailVerified:       true,
		LinkByVerifiedEmail: true,
	}
	emailSess1, err := store.CreateSessionForIdentity(ctx, emailID, time.Hour)
	if err != nil {
		t.Fatalf("first email otp login: %v", err)
	}
	if emailSess1.User.ID != oidcSess.User.ID || emailSess1.User.Name != "Alice OIDC" {
		t.Fatalf("linked user = %+v, want user_id=%d name=%q", emailSess1.User, oidcSess.User.ID, "Alice OIDC")
	}
	emailInfo, err := store.GetSessionInfo(ctx, emailSess1.Token)
	if err != nil || len(emailInfo.Orgs) != 1 || emailInfo.Orgs[0].ID != tenant1 || emailInfo.Orgs[0].Role != identity.RoleAdmin {
		t.Fatalf("linked session orgs = %+v, err=%v", emailInfo.Orgs, err)
	}
	// 再次登录直接走 updateUserIdentitySQL 命中同一用户。
	emailSess2, err := store.CreateSessionForIdentity(ctx, emailID, time.Hour)
	if err != nil || emailSess2.User.ID != oidcSess.User.ID {
		t.Fatalf("second email otp login = (%d, %v), want user %d", emailSess2.User.ID, err, oidcSess.User.ID)
	}

	// 2. 仅有未验证邮箱身份时，绝不能合并到未核实账号，必须新建独立用户。
	unverifiedOIDC, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "sub-unverified",
		Email:         "unverified@example.com",
		EmailVerified: false,
		Name:          "Squatter",
	}, time.Hour)
	if err != nil {
		t.Fatalf("unverified oidc login: %v", err)
	}
	emailUnverified, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:              identity.EmailIssuer,
		Subject:             "unverified@example.com",
		Email:               "unverified@example.com",
		EmailVerified:       true,
		LinkByVerifiedEmail: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("email otp on unverified email: %v", err)
	}
	if emailUnverified.User.ID == unverifiedOIDC.User.ID {
		t.Fatalf("email otp linked into unverified user %d", unverifiedOIDC.User.ID)
	}

	// 3. 同一邮箱已存在两个不同 IdP 的已验证账号时，确定性合并到最早的 user_id（ASC LIMIT 1）。
	older, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "sub-dup-1",
		Email:         "dup@example.com",
		EmailVerified: true,
		Name:          "Older User",
	}, time.Hour)
	if err != nil {
		t.Fatalf("older login: %v", err)
	}
	newer, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        "https://github.com",
		Subject:       "gh-dup-2",
		Email:         "dup@example.com",
		EmailVerified: true,
		Name:          "Newer User",
	}, time.Hour)
	if err != nil {
		t.Fatalf("newer login: %v", err)
	}
	if newer.User.ID <= older.User.ID {
		t.Fatalf("expected OIDC/GitHub non-merge: older=%d newer=%d", older.User.ID, newer.User.ID)
	}

	// 并发首次 Email OTP 登录同一既有已验证邮箱：不产生孤儿 users 行，且确定归入 older.User.ID。
	var usersBefore int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&usersBefore); err != nil {
		t.Fatalf("count users before: %v", err)
	}
	const workers = 4
	start := make(chan struct{})
	raceSessions := make([]identity.IssuedSession, workers)
	raceErrs := make([]error, workers)
	var wg sync.WaitGroup
	dupEmailID := identity.ExternalIdentity{
		Issuer:              identity.EmailIssuer,
		Subject:             "dup@example.com",
		Email:               "dup@example.com",
		EmailVerified:       true,
		LinkByVerifiedEmail: true,
	}
	for i := range workers {
		wg.Go(func() {
			<-start
			raceSessions[i], raceErrs[i] = store.CreateSessionForIdentity(ctx, dupEmailID, time.Hour)
		})
	}
	close(start)
	wg.Wait()
	for i, raceErr := range raceErrs {
		if raceErr != nil || raceSessions[i].User.ID != older.User.ID {
			t.Fatalf("worker %d = (%+v, %v), want user_id=%d", i, raceSessions[i].User, raceErr, older.User.ID)
		}
	}
	var usersAfter int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&usersAfter); err != nil {
		t.Fatalf("count users after: %v", err)
	}
	if usersAfter != usersBefore {
		t.Fatalf("concurrent link leaked orphan users: before=%d after=%d", usersBefore, usersAfter)
	}

	// 4. 纯 Email OTP 新用户受邀指定邮箱后登录，自动被动兑现组织邀请。
	if _, err := store.CreateInvitation(ctx, CreateInvitationParams{
		TenantID: tenant1,
		Email:    "invitee-email-otp@example.com",
		Role:     identity.RoleMember,
	}); err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	invitedSess, err := store.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:              identity.EmailIssuer,
		Subject:             "invitee-email-otp@example.com",
		Email:               "invitee-email-otp@example.com",
		EmailVerified:       true,
		LinkByVerifiedEmail: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("invited email otp login: %v", err)
	}
	invitedInfo, err := store.GetSessionInfo(ctx, invitedSess.Token)
	if err != nil || len(invitedInfo.Orgs) != 1 || invitedInfo.Orgs[0].ID != tenant1 || invitedInfo.Orgs[0].Role != identity.RoleMember {
		t.Fatalf("invited email otp orgs = %+v, err=%v", invitedInfo.Orgs, err)
	}
}

func TestSessionExplainVerifiedEmailIndex(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `TRUNCATE users, user_identities RESTART IDENTITY`)
	})

	if _, err := store.db.ExecContext(ctx, `
INSERT INTO users (email, name)
SELECT 'v' || g || '@example.com', 'User ' || g
FROM generate_series(1, 5000) AS g`); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO user_identities (user_id, issuer, subject, email, email_verified)
SELECT g, 'https://dex.example', 'sub-' || g, 'v' || g || '@example.com', (g % 2 = 0)
FROM generate_series(1, 5000) AS g`); err != nil {
		t.Fatalf("seed user_identities: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `ANALYZE users`); err != nil {
		t.Fatalf("analyze users: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `ANALYZE user_identities`); err != nil {
		t.Fatalf("analyze user_identities: %v", err)
	}

	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	plan := explainTxQuery(t, ctx, tx, findVerifiedUserByEmailSQL, "v4200@example.com")
	if !strings.Contains(plan, "idx_user_identities_verified_email") || strings.Contains(plan, "Seq Scan on user_identities") {
		t.Errorf("findVerifiedUserByEmailSQL missed idx_user_identities_verified_email:\n%s", plan)
	}
}

func TestCreateSessionForIdentityConcurrentWithAccountMutationsNoDeadlock(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	primary := identity.ExternalIdentity{
		Issuer:        "https://dex.example",
		Subject:       "lock-order-primary",
		Email:         "lockorder@example.com",
		Name:          "Lock Order",
		EmailVerified: true,
	}
	sess, err := store.CreateSessionForIdentity(ctx, primary, time.Hour)
	if err != nil {
		t.Fatalf("seed primary identity: %v", err)
	}

	const rounds = 20
	for i := range rounds {
		extra := identity.ExternalIdentity{
			Issuer:        "https://github.com",
			Subject:       fmt.Sprintf("gh-extra-%d", i),
			Email:         "lockorder@example.com",
			EmailVerified: true,
		}
		bound, err := store.BindIdentityToUser(ctx, sess.User.ID, extra)
		if err != nil {
			t.Fatalf("round %d bind: %v", i, err)
		}

		start := make(chan struct{})
		errCh := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			_, loginErr := store.CreateSessionForIdentity(ctx, extra, time.Hour)
			if loginErr != nil && !errors.Is(loginErr, identity.ErrIdentityNotFound) {
				errCh <- loginErr
			}
		})
		wg.Go(func() {
			<-start
			if _, unlinkErr := store.UnlinkUserIdentity(ctx, sess.User.ID, bound.Identity.ID); unlinkErr != nil {
				errCh <- unlinkErr
			}
		})
		close(start)
		wg.Wait()
		close(errCh)
		for gotErr := range errCh {
			t.Fatalf("round %d concurrent login/unlink error = %v", i, gotErr)
		}
	}
}
