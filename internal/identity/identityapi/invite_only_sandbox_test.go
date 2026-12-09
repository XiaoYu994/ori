package identityapi_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/identity/identityapi"
	"ori/internal/platform/mailer"
	"ori/internal/tenant"
)

type spyEmailSender struct {
	calls atomic.Int32
}

func (s *spyEmailSender) Send(context.Context, mailer.Message) error {
	s.calls.Add(1)
	return nil
}

type spyOTPStoreWithGuard struct {
	createCalls atomic.Int32
	allowFn     func(channel identity.OTPChannel, target, inviteToken string) bool
}

func (s *spyOTPStoreWithGuard) CreateOTPChallenge(context.Context, identity.OTPChallengeParams) (int64, error) {
	s.createCalls.Add(1)
	return 1, nil
}
func (s *spyOTPStoreWithGuard) RollbackUnsentOTPChallenge(context.Context, int64, bool) error {
	return nil
}
func (s *spyOTPStoreWithGuard) VerifyOTPChallenge(context.Context, identity.OTPChannel, string, string) error {
	return nil
}
func (s *spyOTPStoreWithGuard) CanSendLoginOTP(_ context.Context, ch identity.OTPChannel, target, inviteToken string) (bool, error) {
	if s.allowFn != nil {
		return s.allowFn(ch, target, inviteToken), nil
	}
	return false, nil
}

type spyPolicySessionStore struct {
	infoByToken map[string]identity.SessionInfo
	prinByToken map[string]identity.Principal
	createErr   error
}

func (s *spyPolicySessionStore) AuthenticateSessionForOrg(_ context.Context, tok string, _ int64) (identity.Principal, error) {
	if p, ok := s.prinByToken[tok]; ok {
		return p, nil
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}
func (s *spyPolicySessionStore) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	if s.createErr != nil {
		return identity.IssuedSession{}, s.createErr
	}
	return identity.IssuedSession{
		User:         identity.User{ID: 1, Email: "ok@example.com"},
		Session:      identity.Session{ID: 1, UserID: 1, ExpiresAt: time.Now().Add(time.Hour)},
		Token:        "oris_1111111111111111111111111111111111111111111111111111111111111111",
		CookieMaxAge: time.Hour,
	}, nil
}
func (s *spyPolicySessionStore) GetSessionInfo(_ context.Context, tok string) (identity.SessionInfo, error) {
	if info, ok := s.infoByToken[tok]; ok {
		return info, nil
	}
	return identity.SessionInfo{}, identity.ErrUnauthenticated
}
func (s *spyPolicySessionStore) RevokeSession(context.Context, string) error { return nil }

type spyPolicyOrgStore struct {
	createCalls atomic.Int32
	updateCalls atomic.Int32
	leaveCalls  atomic.Int32
}

func (s *spyPolicyOrgStore) CreateOrgForUser(context.Context, int64, string, int) (identity.CreatedOrg, error) {
	s.createCalls.Add(1)
	return identity.CreatedOrg{ID: 99, Name: "new", Role: identity.RoleOwner}, nil
}
func (s *spyPolicyOrgStore) UpdateOrgName(context.Context, identity.UpdateOrgParams) (identity.CreatedOrg, error) {
	s.updateCalls.Add(1)
	return identity.CreatedOrg{}, nil
}
func (s *spyPolicyOrgStore) LeaveOrg(context.Context, int64, int64) error {
	s.leaveCalls.Add(1)
	return nil
}
func (s *spyPolicyOrgStore) DeleteOrg(context.Context, identity.DeleteOrgParams) error {
	return nil
}

type spyPolicyMemberStore struct {
	updateCalls atomic.Int32
	removeCalls atomic.Int32
}

func (s *spyPolicyMemberStore) ListMembers(context.Context, int64) ([]identity.Member, error) {
	return nil, nil
}
func (s *spyPolicyMemberStore) UpdateMemberRole(context.Context, identity.UpdateMemberRoleParams) (identity.Member, error) {
	s.updateCalls.Add(1)
	return identity.Member{}, nil
}
func (s *spyPolicyMemberStore) RemoveMember(context.Context, identity.RemoveMemberParams) error {
	s.removeCalls.Add(1)
	return nil
}

type spyPolicyInvStore struct {
	createCalls atomic.Int32
	acceptCalls atomic.Int32
}

func (s *spyPolicyInvStore) ListInvitations(context.Context, int64) ([]identity.Invitation, error) {
	return nil, nil
}
func (s *spyPolicyInvStore) CreateOrgInvitation(context.Context, identity.CreateInvitationParams) (identity.IssuedInvitation, error) {
	s.createCalls.Add(1)
	return identity.IssuedInvitation{}, nil
}
func (s *spyPolicyInvStore) RevokeInvitation(context.Context, identity.RevokeInvitationParams) error {
	return nil
}
func (s *spyPolicyInvStore) PreviewInvitation(context.Context, string, int64) (identity.InvitationPreview, error) {
	return identity.InvitationPreview{}, identity.ErrInvitationInvalid
}
func (s *spyPolicyInvStore) AcceptInvitation(context.Context, identity.AcceptInvitationParams) (identity.AcceptedInvitation, error) {
	s.acceptCalls.Add(1)
	return identity.AcceptedInvitation{}, identity.ErrInvitationInvalid
}

type spyPolicyAccountStore struct {
	profileCalls atomic.Int32
	unlinkCalls  atomic.Int32
}

func (s *spyPolicyAccountStore) UpdateUserProfile(context.Context, int64, string) (identity.User, error) {
	s.profileCalls.Add(1)
	return identity.User{}, nil
}
func (s *spyPolicyAccountStore) ListUserIdentities(context.Context, int64) ([]identity.UserIdentity, error) {
	return nil, nil
}
func (s *spyPolicyAccountStore) UnlinkUserIdentity(context.Context, int64, int64) (identity.UserIdentity, error) {
	s.unlinkCalls.Add(1)
	return identity.UserIdentity{}, nil
}
func (s *spyPolicyAccountStore) ListUserSessions(context.Context, int64) ([]identity.ActiveSession, error) {
	return nil, nil
}
func (s *spyPolicyAccountStore) RevokeUserSession(context.Context, int64, int64) error { return nil }
func (s *spyPolicyAccountStore) RevokeOtherUserSessions(context.Context, int64, int64) (int64, error) {
	return 0, nil
}

func TestInviteOnlyAndDemoSandboxIdentityGuards(t *testing.T) {
	const (
		demoSess = "oris_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		realSess = "oris_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	sandbox := console.NewDemoSandboxPolicy(console.DemoSandboxOptions{
		OrgExternalIDs:     []string{"demo:team"},
		UserEmails:         []string{"demo-owner@ori.local"},
		AllowedTargetHosts: []string{"go.dev"},
	})
	sender := &spyEmailSender{}
	otpStore := &spyOTPStoreWithGuard{
		allowFn: func(_ identity.OTPChannel, target, _ string) bool {
			return target == "existing@example.com"
		},
	}
	sessions := &spyPolicySessionStore{
		infoByToken: map[string]identity.SessionInfo{
			demoSess: {SessionID: 1, User: identity.User{ID: 1, Email: "demo-owner@ori.local", Name: "Demo Owner"}},
			realSess: {SessionID: 2, User: identity.User{ID: 2, Email: "real@example.com", Name: "Real User"}},
		},
		prinByToken: map[string]identity.Principal{
			demoSess: {ActorKind: identity.ActorUser, ActorID: 1, Tenant: tenant.Tenant{ID: 2, ExternalID: "demo:team"}, Role: identity.RoleOwner},
			realSess: {ActorKind: identity.ActorUser, ActorID: 2, Tenant: tenant.Tenant{ID: 1, ExternalID: ""}, Role: identity.RoleOwner},
		},
	}
	orgStore := &spyPolicyOrgStore{}
	memberStore := &spyPolicyMemberStore{}
	invStore := &spyPolicyInvStore{}
	accStore := &spyPolicyAccountStore{}

	emailMethod, err := identityapi.NewEmailOTPAuthMethod("email", identityapi.EmailOTPOptions{
		Store:       otpStore,
		Sender:      sender,
		LoginGuard:  otpStore,
		DemoSandbox: sandbox,
	})
	if err != nil {
		t.Fatalf("NewEmailOTPAuthMethod: %v", err)
	}

	srv := console.New(nil, 2*time.Second, prometheus.NewRegistry(), console.Options{
		Sessions:         sessions,
		Authorizer:       identity.NewMapAuthorizer(),
		AuthMethods:      []console.AuthMethod{emailMethod},
		RegistrationMode: identity.RegistrationModeInviteOnly,
		DemoSandbox:      sandbox,
		Modules: []console.Module{
			identityapi.NewOrgsModule(sessions, orgStore, identityapi.WithOrgSelfCreateDisabled(true), identityapi.WithOrgDemoSandbox(sandbox)),
			identityapi.NewMembersModule(memberStore, identityapi.WithMembersDemoSandbox(sandbox)),
			identityapi.NewInvitationsModule(sessions, invStore, identityapi.WithInvitationDemoSandbox(sandbox)),
			identityapi.NewAccountModule(sessions, accStore, identityapi.WithAccountDemoSandbox(sandbox)),
		},
	})
	handler := srv.Routes()

	// 1. 陌生邮箱在 invite_only 模式下不得创建 OTP 挑战，也不得发信。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"stranger@example.com"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte(console.CodeRegistrationClosed)) {
		t.Fatalf("stranger send-code = %d %s, want 403 %s", rec.Code, rec.Body.String(), console.CodeRegistrationClosed)
	}
	if sender.calls.Load() != 0 || otpStore.createCalls.Load() != 0 {
		t.Fatalf("side effects after blocked send-code: sender=%d store=%d, want 0/0", sender.calls.Load(), otpStore.createCalls.Load())
	}

	// 2. 针对内置 Demo 邮箱的发码请求必须被沙盒拦截且不得发信。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"demo-owner@ori.local"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) {
		t.Fatalf("demo target send-code = %d %s, want 403 %s", rec.Code, rec.Body.String(), console.CodeDemoSandboxRestricted)
	}
	if sender.calls.Load() != 0 {
		t.Fatalf("sender.calls = %d, want 0", sender.calls.Load())
	}

	// 3. 已登录真实用户绑定全新次要邮箱允许发码，已登录 Demo 用户禁止发码。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"new-backup@example.com"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) || sender.calls.Load() != 0 {
		t.Fatalf("demo session send-code = %d %s (sender=%d), want 403 and 0 sends", rec.Code, rec.Body.String(), sender.calls.Load())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"new-backup@example.com"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: realSess})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || sender.calls.Load() != 1 {
		t.Fatalf("real user bind send-code = %d %s (sender=%d), want 200 and 1 send", rec.Code, rec.Body.String(), sender.calls.Load())
	}

	// 4. invite_only 下普通用户与 Demo 用户均禁止 POST /api/v1/orgs 自建组织。
	for _, tc := range []struct {
		name     string
		cookie   string
		wantCode string
	}{
		{name: "demo user", cookie: demoSess, wantCode: console.CodeDemoSandboxRestricted},
		{name: "real user invite_only", cookie: realSess, wantCode: console.CodeRegistrationClosed},
	} {
		orgReq := httptest.NewRequest(http.MethodPost, "/api/v1/orgs", strings.NewReader(`{"name":"Escape Org"}`))
		orgReq.Header.Set("Content-Type", "application/json")
		orgReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: tc.cookie})
		orgRec := httptest.NewRecorder()
		handler.ServeHTTP(orgRec, orgReq)
		if orgRec.Code != http.StatusForbidden || !bytes.Contains(orgRec.Body.Bytes(), []byte(tc.wantCode)) {
			t.Fatalf("%s create org = %d %s, want 403 %s", tc.name, orgRec.Code, orgRec.Body.String(), tc.wantCode)
		}
	}
	if orgStore.createCalls.Load() != 0 {
		t.Fatalf("orgStore.createCalls = %d, want 0", orgStore.createCalls.Load())
	}

	// 4b. Demo 组织禁止重命名，防止公开演示环境中被篡改组织名称。
	renameReq := httptest.NewRequest(http.MethodPatch, "/api/v1/org", strings.NewReader(`{"name":"Spam Org"}`))
	renameReq.Header.Set("Content-Type", "application/json")
	renameReq.Header.Set("X-Org-ID", "2")
	renameReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	renameRec := httptest.NewRecorder()
	handler.ServeHTTP(renameRec, renameReq)
	if renameRec.Code != http.StatusForbidden || !bytes.Contains(renameRec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) || orgStore.updateCalls.Load() != 0 {
		t.Fatalf("demo rename org = %d %s (calls=%d), want 403 and 0 calls", renameRec.Code, renameRec.Body.String(), orgStore.updateCalls.Load())
	}

	// 4c. Demo 组织禁止成员改角色、移出成员与退出组织；Demo 账号禁止接受真实组织邀请。
	roleReq := httptest.NewRequest(http.MethodPatch, "/api/v1/members/2", strings.NewReader(`{"role":"viewer"}`))
	roleReq.Header.Set("Content-Type", "application/json")
	roleReq.Header.Set("X-Org-ID", "2")
	roleReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	roleRec := httptest.NewRecorder()
	handler.ServeHTTP(roleRec, roleReq)
	if roleRec.Code != http.StatusForbidden || !bytes.Contains(roleRec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) || memberStore.updateCalls.Load() != 0 {
		t.Fatalf("demo update member role = %d %s (calls=%d), want 403 and 0 calls", roleRec.Code, roleRec.Body.String(), memberStore.updateCalls.Load())
	}

	rmReq := httptest.NewRequest(http.MethodDelete, "/api/v1/members/2", nil)
	rmReq.Header.Set("X-Org-ID", "2")
	rmReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	rmRec := httptest.NewRecorder()
	handler.ServeHTTP(rmRec, rmReq)
	if rmRec.Code != http.StatusForbidden || !bytes.Contains(rmRec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) || memberStore.removeCalls.Load() != 0 {
		t.Fatalf("demo remove member = %d %s (calls=%d), want 403 and 0 calls", rmRec.Code, rmRec.Body.String(), memberStore.removeCalls.Load())
	}

	leaveReq := httptest.NewRequest(http.MethodPost, "/api/v1/org/leave", nil)
	leaveReq.Header.Set("X-Org-ID", "2")
	leaveReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	leaveRec := httptest.NewRecorder()
	handler.ServeHTTP(leaveRec, leaveReq)
	if leaveRec.Code != http.StatusForbidden || !bytes.Contains(leaveRec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) || orgStore.leaveCalls.Load() != 0 {
		t.Fatalf("demo leave org = %d %s (calls=%d), want 403 and 0 calls", leaveRec.Code, leaveRec.Body.String(), orgStore.leaveCalls.Load())
	}

	acceptReq := httptest.NewRequest(http.MethodPost, "/api/v1/invitations/accept", strings.NewReader(`{"token":"orii_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`))
	acceptReq.Header.Set("Content-Type", "application/json")
	acceptReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	acceptRec := httptest.NewRecorder()
	handler.ServeHTTP(acceptRec, acceptReq)
	if acceptRec.Code != http.StatusForbidden || !bytes.Contains(acceptRec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) || invStore.acceptCalls.Load() != 0 {
		t.Fatalf("demo accept invitation = %d %s (calls=%d), want 403 and 0 calls", acceptRec.Code, acceptRec.Body.String(), invStore.acceptCalls.Load())
	}

	// 5. Demo 组织禁止发起成员邀请。
	invReq := httptest.NewRequest(http.MethodPost, "/api/v1/invitations", strings.NewReader(`{"email":"victim@example.com","role":"member"}`))
	invReq.Header.Set("Content-Type", "application/json")
	invReq.Header.Set("X-Org-ID", "2")
	invReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	invRec := httptest.NewRecorder()
	handler.ServeHTTP(invRec, invReq)
	if invRec.Code != http.StatusForbidden || !bytes.Contains(invRec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) || invStore.createCalls.Load() != 0 {
		t.Fatalf("demo invitation create = %d %s (calls=%d), want 403 and 0 calls", invRec.Code, invRec.Body.String(), invStore.createCalls.Load())
	}

	// 6. Demo 账号禁止修改资料与解绑登录凭据，但允许只读查看身份与设备列表。
	profReq := httptest.NewRequest(http.MethodPatch, "/api/v1/account/profile", strings.NewReader(`{"name":"Hacked"}`))
	profReq.Header.Set("Content-Type", "application/json")
	profReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	profRec := httptest.NewRecorder()
	handler.ServeHTTP(profRec, profReq)
	if profRec.Code != http.StatusForbidden || accStore.profileCalls.Load() != 0 {
		t.Fatalf("demo update profile = %d (calls=%d), want 403 and 0 calls", profRec.Code, accStore.profileCalls.Load())
	}

	unlinkReq := httptest.NewRequest(http.MethodDelete, "/api/v1/account/identities/1", nil)
	unlinkReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	unlinkRec := httptest.NewRecorder()
	handler.ServeHTTP(unlinkRec, unlinkReq)
	if unlinkRec.Code != http.StatusForbidden || accStore.unlinkCalls.Load() != 0 {
		t.Fatalf("demo unlink identity = %d (calls=%d), want 403 and 0 calls", unlinkRec.Code, accStore.unlinkCalls.Load())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/account/identities", nil)
	listReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("demo list identities = %d, want 200", listRec.Code)
	}
}
