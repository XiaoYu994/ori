package identityapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/logx"
	"ori/internal/platform/mailer"
	"ori/internal/platform/sms"
)

type stubAccountStore struct {
	updateCalls      int
	listIdentCalls   int
	unlinkCalls      int
	listSessCalls    int
	revokeSessCalls  int
	revokeOtherCalls int

	updateFn      func(ctx context.Context, userID int64, name string) (identity.User, error)
	listIdentFn   func(ctx context.Context, userID int64) ([]identity.UserIdentity, error)
	unlinkFn      func(ctx context.Context, userID, identityID int64) (identity.UserIdentity, error)
	listSessFn    func(ctx context.Context, userID int64) ([]identity.ActiveSession, error)
	revokeSessFn  func(ctx context.Context, userID, sessionID int64) error
	revokeOtherFn func(ctx context.Context, userID, currentSessionID int64) (int64, error)
}

func (s *stubAccountStore) UpdateUserProfile(ctx context.Context, userID int64, name string) (identity.User, error) {
	s.updateCalls++
	if s.updateFn != nil {
		return s.updateFn(ctx, userID, name)
	}
	return identity.User{}, nil
}

func (s *stubAccountStore) ListUserIdentities(ctx context.Context, userID int64) ([]identity.UserIdentity, error) {
	s.listIdentCalls++
	if s.listIdentFn != nil {
		return s.listIdentFn(ctx, userID)
	}
	return nil, nil
}

func (s *stubAccountStore) UnlinkUserIdentity(ctx context.Context, userID, identityID int64) (identity.UserIdentity, error) {
	s.unlinkCalls++
	if s.unlinkFn != nil {
		return s.unlinkFn(ctx, userID, identityID)
	}
	return identity.UserIdentity{}, nil
}

func (s *stubAccountStore) ListUserSessions(ctx context.Context, userID int64) ([]identity.ActiveSession, error) {
	s.listSessCalls++
	if s.listSessFn != nil {
		return s.listSessFn(ctx, userID)
	}
	return nil, nil
}

func (s *stubAccountStore) RevokeUserSession(ctx context.Context, userID, sessionID int64) error {
	s.revokeSessCalls++
	if s.revokeSessFn != nil {
		return s.revokeSessFn(ctx, userID, sessionID)
	}
	return nil
}

func (s *stubAccountStore) RevokeOtherUserSessions(ctx context.Context, userID, currentSessionID int64) (int64, error) {
	s.revokeOtherCalls++
	if s.revokeOtherFn != nil {
		return s.revokeOtherFn(ctx, userID, currentSessionID)
	}
	return 0, nil
}

type stubIdentityBinder struct {
	calls int
	fn    func(ctx context.Context, userID int64, id identity.ExternalIdentity) (identity.BindIdentityResult, error)
}

func (b *stubIdentityBinder) BindIdentityToUser(ctx context.Context, userID int64, id identity.ExternalIdentity) (identity.BindIdentityResult, error) {
	b.calls++
	if b.fn != nil {
		return b.fn(ctx, userID, id)
	}
	return identity.BindIdentityResult{
		Identity: identity.UserIdentity{
			ID:            11,
			UserID:        userID,
			Issuer:        id.Issuer,
			Subject:       id.Subject,
			Email:         id.Email,
			EmailVerified: id.EmailVerified,
			CreatedAt:     time.Now().UTC(),
		},
	}, nil
}

type spyOAuthClient struct {
	authURL       string
	exchangeCalls int
	exchangeID    identity.ExternalIdentity
	exchangeErr   error
}

func (c *spyOAuthClient) AuthCodeURL(state, _, _ string) string {
	u := c.authURL
	if u == "" {
		u = "https://idp.example/authorize"
	}
	return u + "?state=" + url.QueryEscape(state)
}

func (c *spyOAuthClient) Exchange(context.Context, string, string, string) (identity.ExternalIdentity, error) {
	c.exchangeCalls++
	if c.exchangeErr != nil {
		return identity.ExternalIdentity{}, c.exchangeErr
	}
	return c.exchangeID, nil
}

func (c *spyOAuthClient) RequiresNonce() bool   { return false }
func (c *spyOAuthClient) SecureCookies() bool   { return false }
func (c *spyOAuthClient) FlowCookieKey() []byte { return []byte("0123456789abcdef0123456789abcdef") }

func TestAccountModuleEndpointsAndGuards(t *testing.T) {
	const currentSessionID = int64(202)
	const currentUserID = int64(77)

	sessToken, _, _ := identity.SessionToken.Generate()
	otherSessToken, _, _ := identity.SessionToken.Generate()

	now := time.Now().UTC().Truncate(time.Second)
	accStore := &stubAccountStore{
		updateFn: func(_ context.Context, userID int64, name string) (identity.User, error) {
			norm, err := identity.NormalizeUserName(name)
			if err != nil {
				return identity.User{}, err
			}
			return identity.User{ID: userID, Email: "alice@example.com", Name: norm, CreatedAt: now}, nil
		},
		listIdentFn: func(_ context.Context, userID int64) ([]identity.UserIdentity, error) {
			return []identity.UserIdentity{
				{ID: 1, UserID: userID, Issuer: identity.PhoneIssuer, Subject: "+8613800138000", CreatedAt: now},
				{ID: 2, UserID: userID, Issuer: identity.EmailIssuer, Subject: "alice@example.com", Email: "alice@example.com", EmailVerified: true, CreatedAt: now},
				{ID: 3, UserID: userID, Issuer: identity.GitHubIssuer, Subject: "123456", CreatedAt: now},
			}, nil
		},
		unlinkFn: func(_ context.Context, userID, identityID int64) (identity.UserIdentity, error) {
			if identityID == 1 {
				return identity.UserIdentity{}, identity.ErrLastIdentity
			}
			if identityID == 999 {
				return identity.UserIdentity{}, identity.ErrIdentityNotFound
			}
			return identity.UserIdentity{ID: identityID, UserID: userID, Issuer: identity.EmailIssuer, Subject: "alice@example.com"}, nil
		},
		listSessFn: func(_ context.Context, userID int64) ([]identity.ActiveSession, error) {
			return []identity.ActiveSession{
				{ID: 101, UserAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 MicroMessenger/8.0.47", LastIP: "198.51.100.1", CreatedAt: now.Add(-2 * time.Hour), LastSeenAt: now.Add(-1 * time.Hour), ExpiresAt: now.Add(24 * time.Hour)},
				{ID: currentSessionID, UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", LastIP: "198.51.100.2", CreatedAt: now.Add(-3 * time.Hour), LastSeenAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(24 * time.Hour)},
				{ID: 303, UserAgent: "curl/8.7.1", LastIP: "198.51.100.3", CreatedAt: now.Add(-time.Hour), LastSeenAt: now.Add(-5 * time.Minute), ExpiresAt: now.Add(24 * time.Hour)},
			}, nil
		},
		revokeSessFn: func(_ context.Context, _ int64, sessionID int64) error {
			if sessionID == 999 {
				return identity.ErrSessionNotFound
			}
			return nil
		},
		revokeOtherFn: func(context.Context, int64, int64) (int64, error) {
			return 2, nil
		},
	}

	sessions := &stubSessionStore{
		infoFn: func(_ context.Context, token string) (identity.SessionInfo, error) {
			switch token {
			case sessToken:
				return identity.SessionInfo{
					SessionID: currentSessionID,
					User:      identity.User{ID: currentUserID, Email: "alice@example.com", Name: "Alice"},
					ExpiresAt: now.Add(time.Hour),
				}, nil
			case otherSessToken:
				return identity.SessionInfo{
					SessionID: 888,
					User:      identity.User{ID: currentUserID + 1, Email: "bob@example.com", Name: "Bob"},
					ExpiresAt: now.Add(time.Hour),
				}, nil
			default:
				return identity.SessionInfo{}, identity.ErrUnauthenticated
			}
		},
	}

	h := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:       middlewareAPIKeyAuth{},
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sessions,
		Modules:    []console.Module{NewAccountModule(sessions, accStore)},
	}).Routes()

	doReq := func(method, path, body string, headers ...[2]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
		for _, kv := range headers {
			req.Header.Set(kv[0], kv[1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. 改昵称成功与非法校验 + CSRF + Authorization 拒绝。
	profRec := doReq(http.MethodPatch, "/api/v1/account/profile", `{"name":"  Alice Lin  "}`)
	if profRec.Code != http.StatusOK || !strings.Contains(profRec.Body.String(), `"name":"Alice Lin"`) {
		t.Fatalf("PATCH profile = %d %s, want 200 Alice Lin", profRec.Code, profRec.Body.String())
	}
	if profRec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", profRec.Header().Get("Cache-Control"))
	}

	badProf := doReq(http.MethodPatch, "/api/v1/account/profile", `{"name":"  "}`)
	if badProf.Code != http.StatusBadRequest {
		t.Fatalf("empty name PATCH = %d, want 400", badProf.Code)
	}

	csrfProf := doReq(http.MethodPatch, "/api/v1/account/profile", `{"name":"X"}`, [2]string{"Sec-Fetch-Site", "cross-site"})
	if csrfProf.Code != http.StatusForbidden {
		t.Fatalf("cross-site PATCH profile = %d, want 403", csrfProf.Code)
	}

	apiKeyTok, _, _ := identity.APIKeyToken.Generate()
	apiKeyRec := doReq(http.MethodPatch, "/api/v1/account/profile", `{"name":"X"}`, [2]string{"Authorization", "Bearer " + apiKeyTok})
	if apiKeyRec.Code != http.StatusUnauthorized {
		t.Fatalf("api key PATCH profile = %d, want 401", apiKeyRec.Code)
	}

	// 2. 身份列表（手机号脱敏、provider 分类）与解绑边界（409 last / 404 / 204）。
	identRec := doReq(http.MethodGet, "/api/v1/account/identities", "")
	if identRec.Code != http.StatusOK {
		t.Fatalf("GET identities = %d %s", identRec.Code, identRec.Body.String())
	}
	var identBody listAccountIdentitiesResponse
	if err := json.Unmarshal(identRec.Body.Bytes(), &identBody); err != nil {
		t.Fatalf("decode identities: %v", err)
	}
	if len(identBody.Items) != 3 ||
		identBody.Items[0].Provider != "phone" || identBody.Items[0].Label != "+86****8000" ||
		identBody.Items[1].Provider != "email" || identBody.Items[1].Label != "alice@example.com" ||
		identBody.Items[2].Provider != "github" || identBody.Items[2].Label != "#123456" {
		t.Fatalf("identities = %+v", identBody.Items)
	}

	if rec := doReq(http.MethodDelete, "/api/v1/account/identities/1", ""); rec.Code != http.StatusConflict {
		t.Fatalf("unlink last = %d, want 409", rec.Code)
	}
	if rec := doReq(http.MethodDelete, "/api/v1/account/identities/999", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unlink missing = %d, want 404", rec.Code)
	}
	if rec := doReq(http.MethodDelete, "/api/v1/account/identities/abc", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("unlink bad id = %d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodDelete, "/api/v1/account/identities/2", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink ok = %d, want 204", rec.Code)
	}

	// 3. 活跃设备列表排序（current 置顶，其余按 last_seen_at DESC）与踢出边界。
	sessRec := doReq(http.MethodGet, "/api/v1/account/sessions", "")
	if sessRec.Code != http.StatusOK {
		t.Fatalf("GET sessions = %d %s", sessRec.Code, sessRec.Body.String())
	}
	var sessBody listAccountSessionsResponse
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sessBody); err != nil {
		t.Fatalf("decode sessions: %v", err)
	}
	if len(sessBody.Items) != 3 ||
		sessBody.Items[0].ID != currentSessionID || !sessBody.Items[0].Current || sessBody.Items[0].Browser != "chrome" ||
		sessBody.Items[1].ID != 303 || sessBody.Items[1].Browser != "cli" ||
		sessBody.Items[2].ID != 101 || sessBody.Items[2].Browser != "wechat" {
		t.Fatalf("sessions order/summary = %+v", sessBody.Items)
	}

	// 踢当前设备必须拒绝且不落库（revokeSessCalls == 0）。
	selfRevoke := doReq(http.MethodDelete, "/api/v1/account/sessions/202", "")
	if selfRevoke.Code != http.StatusBadRequest || !strings.Contains(selfRevoke.Body.String(), "cannot revoke current session") {
		t.Fatalf("revoke current session = %d %s, want 400", selfRevoke.Code, selfRevoke.Body.String())
	}
	if accStore.revokeSessCalls != 0 {
		t.Fatalf("revokeSessCalls = %d, want 0 when rejecting self revoke", accStore.revokeSessCalls)
	}

	if rec := doReq(http.MethodDelete, "/api/v1/account/sessions/999", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("revoke missing session = %d, want 404", rec.Code)
	}
	if rec := doReq(http.MethodDelete, "/api/v1/account/sessions/101", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke other session = %d, want 204", rec.Code)
	}

	revokeAll := doReq(http.MethodDelete, "/api/v1/account/sessions", "")
	if revokeAll.Code != http.StatusOK || !strings.Contains(revokeAll.Body.String(), `"revoked_count":2`) {
		t.Fatalf("revoke other sessions = %d %s, want 200 revoked_count=2", revokeAll.Code, revokeAll.Body.String())
	}

	// 4. 取消 ctx 零存储调用。
	prevList := accStore.listIdentCalls
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cReq := httptest.NewRequest(http.MethodGet, "/api/v1/account/identities", nil).WithContext(canceledCtx)
	cReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
	h.ServeHTTP(httptest.NewRecorder(), cReq)
	if accStore.listIdentCalls != prevList {
		t.Fatalf("canceled ctx caused listIdentCalls %d -> %d", prevList, accStore.listIdentCalls)
	}
}

func TestOAuthLinkAndOTPBindMethods(t *testing.T) {
	aliceToken, _, _ := identity.SessionToken.Generate()
	bobToken, _, _ := identity.SessionToken.Generate()

	sessions := &stubSessionStore{
		infoFn: func(_ context.Context, token string) (identity.SessionInfo, error) {
			switch token {
			case aliceToken:
				return identity.SessionInfo{SessionID: 1, User: identity.User{ID: 10, Name: "Alice"}, ExpiresAt: time.Now().Add(time.Hour)}, nil
			case bobToken:
				return identity.SessionInfo{SessionID: 2, User: identity.User{ID: 20, Name: "Bob"}, ExpiresAt: time.Now().Add(time.Hour)}, nil
			default:
				return identity.SessionInfo{}, identity.ErrUnauthenticated
			}
		},
	}

	oauthClient := &spyOAuthClient{
		exchangeID: identity.ExternalIdentity{
			Issuer:        identity.GitHubIssuer,
			Subject:       "gh-100",
			Email:         "alice@example.com",
			EmailVerified: true,
			Name:          "Alice GH",
		},
	}
	oauthMethod := mustOAuthMethod(t, "github", oauthClient)

	otpStore := &stubOTPStore{}
	mailSender := &stubEmailOTPMailer{}
	smsSender := &stubSMSSender{}
	emailMethod, err := NewEmailOTPAuthMethod("email", EmailOTPOptions{Store: otpStore, Sender: mailSender})
	if err != nil {
		t.Fatalf("NewEmailOTPAuthMethod: %v", err)
	}
	phoneMethod, err := NewPhoneOTPAuthMethod("phone", PhoneOTPOptions{Store: otpStore, Sender: smsSender})
	if err != nil {
		t.Fatalf("NewPhoneOTPAuthMethod: %v", err)
	}

	// 1. 未传入 IdentityBinder 时，/api/v1/capabilities 不暴露 link_url/bind_url，且 /link、/bind 返回 404。
	noBindSrv := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    sessions,
		AuthMethods: []console.AuthMethod{oauthMethod, emailMethod, phoneMethod},
	}).Routes()
	capRec := httptest.NewRecorder()
	noBindSrv.ServeHTTP(capRec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if strings.Contains(capRec.Body.String(), `"link_url"`) || strings.Contains(capRec.Body.String(), `"bind_url"`) {
		t.Fatalf("capabilities leaked bind URLs without IdentityBinder: %s", capRec.Body.String())
	}
	for _, path := range []string{"/api/v1/auth/github/link", "/api/v1/auth/email/bind", "/api/v1/auth/phone/bind"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: aliceToken})
		rec := httptest.NewRecorder()
		noBindSrv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s without binder = %d, want 404", path, rec.Code)
		}
	}

	// 2. 启用 IdentityBinder 后暴露 link_url / bind_url。
	binder := &stubIdentityBinder{}
	h := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer:     identity.NewMapAuthorizer(),
		Sessions:       sessions,
		IdentityBinder: binder,
		AuthMethods:    []console.AuthMethod{oauthMethod, emailMethod, phoneMethod},
	}).Routes()

	capRec2 := httptest.NewRecorder()
	h.ServeHTTP(capRec2, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	var caps struct {
		AuthMethods []console.AuthMethodDescriptor `json:"auth_methods"`
	}
	if err := json.Unmarshal(capRec2.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if caps.AuthMethods[0].LinkURL != "/api/v1/auth/github/link" ||
		caps.AuthMethods[1].BindURL != "/api/v1/auth/email/bind" ||
		caps.AuthMethods[2].BindURL != "/api/v1/auth/phone/bind" {
		t.Fatalf("capabilities missing link/bind urls: %+v", caps.AuthMethods)
	}

	// 3. OAuth Link：正常流、Link CSRF 拦截（换号回调必须在 Exchange 前中止）、409 冲突跳转。
	startLink := func(token string) (*http.Cookie, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/github/link", nil)
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: token})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /auth/github/link = %d %s", rec.Code, rec.Body.String())
		}
		var out startOAuthLinkResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode link resp: %v", err)
		}
		u, err := url.Parse(out.AuthorizeURL)
		if err != nil {
			t.Fatalf("parse authorize_url: %v", err)
		}
		flowCookie := findCookie(rec.Result().Cookies(), githubFlowCookieName)
		if flowCookie == nil {
			t.Fatal("missing github flow cookie")
		}
		return flowCookie, u.Query().Get("state")
	}

	// Link CSRF 防护：Alice 发起，但回调带 Bob Cookie 或不带 Cookie -> 绝不调用 Exchange 和 Binder！
	flowCookie, state := startLink(aliceToken)
	for _, attackerCookie := range []*http.Cookie{nil, {Name: console.SessionCookieName, Value: bobToken}} {
		cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/github/callback?code=c1&state="+url.QueryEscape(state), nil)
		cbReq.AddCookie(flowCookie)
		if attackerCookie != nil {
			cbReq.AddCookie(attackerCookie)
		}
		cbRec := httptest.NewRecorder()
		h.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusFound || !strings.Contains(cbRec.Header().Get("Location"), "bind_error=session_mismatch") {
			t.Fatalf("link mismatch callback = %d loc=%q, want 302 session_mismatch", cbRec.Code, cbRec.Header().Get("Location"))
		}
		// 消费完旧 cookie 再重发起，保证第二次循环也有有效 flow cookie
		flowCookie, state = startLink(aliceToken)
	}
	if oauthClient.exchangeCalls != 0 || binder.calls != 0 {
		t.Fatalf("side effects on link session mismatch: exchange=%d binder=%d, want 0/0", oauthClient.exchangeCalls, binder.calls)
	}

	// 正常 OAuth 绑定成功。
	okCbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/github/callback?code=c2&state="+url.QueryEscape(state), nil)
	okCbReq.AddCookie(flowCookie)
	okCbReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: aliceToken})
	okCbRec := httptest.NewRecorder()
	h.ServeHTTP(okCbRec, okCbReq)
	if okCbRec.Code != http.StatusFound || okCbRec.Header().Get("Location") != "/settings/account?bind_status=success&provider=github" {
		t.Fatalf("ok link callback = %d loc=%q", okCbRec.Code, okCbRec.Header().Get("Location"))
	}

	// 冲突跳转到 bind_error=conflict。
	binder.fn = func(context.Context, int64, identity.ExternalIdentity) (identity.BindIdentityResult, error) {
		return identity.BindIdentityResult{}, identity.ErrIdentityAlreadyBound
	}
	flowCookie2, state2 := startLink(aliceToken)
	conflictReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/github/callback?code=c3&state="+url.QueryEscape(state2), nil)
	conflictReq.AddCookie(flowCookie2)
	conflictReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: aliceToken})
	conflictRec := httptest.NewRecorder()
	h.ServeHTTP(conflictRec, conflictReq)
	if conflictRec.Code != http.StatusFound || !strings.Contains(conflictRec.Header().Get("Location"), "bind_error=conflict") {
		t.Fatalf("conflict link callback = %d loc=%q", conflictRec.Code, conflictRec.Header().Get("Location"))
	}
	binder.fn = nil

	// 4. Email OTP 与 Phone OTP Bind。
	sendEmailReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"new@example.com"}`))
	sendEmailRec := httptest.NewRecorder()
	h.ServeHTTP(sendEmailRec, sendEmailReq)
	if sendEmailRec.Code != http.StatusOK {
		t.Fatalf("send email code = %d", sendEmailRec.Code)
	}
	emailCode := extractOTPCodeFromBody(t, mailSender.sent[len(mailSender.sent)-1].Body)

	// 未登录不能调 bind，且绝不能消费 OTP！
	unauthBind := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/bind", strings.NewReader(`{"email":"new@example.com","code":"`+emailCode+`"}`))
	unauthBindRec := httptest.NewRecorder()
	h.ServeHTTP(unauthBindRec, unauthBind)
	if unauthBindRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth email bind = %d, want 401", unauthBindRec.Code)
	}

	bindEmailReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/bind", strings.NewReader(`{"email":"new@example.com","code":"`+emailCode+`"}`))
	bindEmailReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: aliceToken})
	bindEmailRec := httptest.NewRecorder()
	h.ServeHTTP(bindEmailRec, bindEmailReq)
	if bindEmailRec.Code != http.StatusOK || !strings.Contains(bindEmailRec.Body.String(), `"provider":"email"`) {
		t.Fatalf("email bind = %d %s, want 200", bindEmailRec.Code, bindEmailRec.Body.String())
	}

	// Phone OTP Bind 冲突返回 409。
	sendPhoneRec := httptest.NewRecorder()
	h.ServeHTTP(sendPhoneRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/phone/send-code", strings.NewReader(`{"phone":"+8613800138001"}`)))
	if sendPhoneRec.Code != http.StatusOK {
		t.Fatalf("send phone code = %d", sendPhoneRec.Code)
	}
	phoneCode := smsSender.sent[len(smsSender.sent)-1].Code
	binder.fn = func(context.Context, int64, identity.ExternalIdentity) (identity.BindIdentityResult, error) {
		return identity.BindIdentityResult{}, identity.ErrIdentityAlreadyBound
	}
	bindPhoneReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/phone/bind", strings.NewReader(`{"phone":"+8613800138001","code":"`+phoneCode+`"}`))
	bindPhoneReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: aliceToken})
	bindPhoneRec := httptest.NewRecorder()
	h.ServeHTTP(bindPhoneRec, bindPhoneReq)
	if bindPhoneRec.Code != http.StatusConflict {
		t.Fatalf("conflict phone bind = %d %s, want 409", bindPhoneRec.Code, bindPhoneRec.Body.String())
	}
}

func TestAccountSecurityLogSingleRequestID(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(logx.WrapContext(slog.NewJSONHandler(&buf, nil)))

	sessToken, _, err := identity.SessionToken.Generate()
	if err != nil {
		t.Fatalf("generate session token: %v", err)
	}
	now := time.Now().UTC()
	accStore := &stubAccountStore{
		updateFn: func(_ context.Context, userID int64, name string) (identity.User, error) {
			return identity.User{ID: userID, Email: "alice@example.com", Name: strings.TrimSpace(name)}, nil
		},
	}
	sessions := &stubSessionStore{
		infoFn: func(_ context.Context, token string) (identity.SessionInfo, error) {
			if token == sessToken {
				return identity.SessionInfo{
					SessionID: 99,
					User:      identity.User{ID: 7, Email: "alice@example.com", Name: "Alice"},
					ExpiresAt: now.Add(time.Hour),
				}, nil
			}
			return identity.SessionInfo{}, identity.ErrUnauthenticated
		},
	}

	h := console.New(logger, 2*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:       middlewareAPIKeyAuth{},
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sessions,
		Modules:    []console.Module{NewAccountModule(sessions, accStore)},
	}).Routes()

	req := httptest.NewRequest(http.MethodPatch, "/api/v1/account/profile", strings.NewReader(`{"name":"Alice Log"}`))
	req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH profile = %d %s, want 200", rec.Code, rec.Body.String())
	}

	reqID := rec.Header().Get("X-Request-ID")
	if reqID == "" {
		t.Fatal("response missing X-Request-ID header")
	}

	var matchedLine string
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if !strings.Contains(line, `"event":"account.profile_updated"`) {
			continue
		}
		matchedLine = line
		if count := strings.Count(line, `"request_id":`); count != 1 {
			t.Fatalf(`"request_id": appeared %d times in security log: %s`, count, line)
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode security log JSON: %v (%s)", err, line)
		}
		if entry["request_id"] != reqID {
			t.Errorf("security log request_id = %v, want %q", entry["request_id"], reqID)
		}
		if entry["user_id"] != float64(7) || entry["session_id"] != float64(99) {
			t.Errorf("security log user_id/session_id = (%v, %v), want (7, 99)", entry["user_id"], entry["session_id"])
		}
		if entry["actor"] != "user:7" {
			t.Errorf("security log actor = %v, want %q", entry["actor"], "user:7")
		}
		if _, ok := entry["ip"]; !ok {
			t.Errorf("security log missing unified ip field: %s", line)
		}
		if _, hasLegacy := entry["client_ip"]; hasLegacy {
			t.Errorf("security log should not emit legacy client_ip field: %s", line)
		}
	}
	if matchedLine == "" {
		t.Fatalf("missing account.profile_updated log line in %s", buf.String())
	}
}

func TestOAuthLinkCallbackClientGoneAndActorLog(t *testing.T) {
	aliceToken, _, _ := identity.SessionToken.Generate()

	var buf bytes.Buffer
	logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo, Service: "console"})

	var cancelDuringSession context.CancelFunc
	var cancelDuringBind context.CancelFunc

	sessions := &stubSessionStore{
		infoFn: func(_ context.Context, token string) (identity.SessionInfo, error) {
			if cancelDuringSession != nil {
				cancelDuringSession()
				return identity.SessionInfo{}, context.Canceled
			}
			if token == aliceToken {
				return identity.SessionInfo{SessionID: 11, User: identity.User{ID: 10, Name: "Alice"}, ExpiresAt: time.Now().Add(time.Hour)}, nil
			}
			return identity.SessionInfo{}, identity.ErrUnauthenticated
		},
	}
	oauthClient := &spyOAuthClient{
		exchangeID: identity.ExternalIdentity{
			Issuer:        identity.GitHubIssuer,
			Subject:       "gh-actor",
			Email:         "alice@example.com",
			EmailVerified: true,
		},
	}
	oauthMethod := mustOAuthMethod(t, "github", oauthClient)
	binder := &stubIdentityBinder{}
	h := console.New(logger, 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer:     identity.NewMapAuthorizer(),
		Sessions:       sessions,
		IdentityBinder: binder,
		AuthMethods:    []console.AuthMethod{oauthMethod},
	}).Routes()

	startLink := func() (*http.Cookie, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/github/link", nil)
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: aliceToken})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /auth/github/link = %d %s", rec.Code, rec.Body.String())
		}
		var out startOAuthLinkResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode link resp: %v", err)
		}
		u, err := url.Parse(out.AuthorizeURL)
		if err != nil {
			t.Fatalf("parse authorize_url: %v", err)
		}
		flowCookie := findCookie(rec.Result().Cookies(), githubFlowCookieName)
		if flowCookie == nil {
			t.Fatal("missing github flow cookie")
		}
		return flowCookie, u.Query().Get("state")
	}

	// 1. 成功绑定后外层 "request" 访问日志应包含 actor="user:10"。
	flow1, state1 := startLink()
	buf.Reset()
	okReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/github/callback?code=c1&state="+url.QueryEscape(state1), nil)
	okReq.AddCookie(flow1)
	okReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: aliceToken})
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusFound || !strings.Contains(okRec.Header().Get("Location"), "bind_status=success") {
		t.Fatalf("ok callback = %d loc=%q", okRec.Code, okRec.Header().Get("Location"))
	}
	var foundAccessActor bool
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode log: %v (%s)", err, line)
		}
		if entry["msg"] == "request" && entry["action"] == "auth.oauth_link_callback" {
			if entry["actor"] != "user:10" {
				t.Fatalf("link callback access log actor = %v, want user:10 (%+v)", entry["actor"], entry)
			}
			foundAccessActor = true
		}
	}
	if !foundAccessActor {
		t.Fatalf("missing auth.oauth_link_callback access log in:\n%s", buf.String())
	}

	// 2. GetSessionInfo 期间客户端断开不得打 ERROR 也不得写 302 重定向。
	flow2, state2 := startLink()
	buf.Reset()
	ctxSess, cancelSess := context.WithCancel(context.Background())
	cancelDuringSession = cancelSess
	sessCancelReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/github/callback?code=c2&state="+url.QueryEscape(state2), nil).WithContext(ctxSess)
	sessCancelReq.AddCookie(flow2)
	sessCancelReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: aliceToken})
	sessCancelRec := httptest.NewRecorder()
	h.ServeHTTP(sessCancelRec, sessCancelReq)
	cancelDuringSession = nil
	if sessCancelRec.Header().Get("Location") != "" {
		t.Fatalf("canceled GetSessionInfo unexpectedly redirected to %q", sessCancelRec.Header().Get("Location"))
	}
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Fatalf("canceled GetSessionInfo emitted ERROR log:\n%s", buf.String())
	}

	// 3. BindIdentityToUser 期间客户端断开不得打 ERROR 也不得写 302 重定向。
	flow3, state3 := startLink()
	buf.Reset()
	ctxBind, cancelBind := context.WithCancel(context.Background())
	cancelDuringBind = cancelBind
	binder.fn = func(context.Context, int64, identity.ExternalIdentity) (identity.BindIdentityResult, error) {
		cancelDuringBind()
		return identity.BindIdentityResult{}, context.Canceled
	}
	bindCancelReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/github/callback?code=c3&state="+url.QueryEscape(state3), nil).WithContext(ctxBind)
	bindCancelReq.AddCookie(flow3)
	bindCancelReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: aliceToken})
	bindCancelRec := httptest.NewRecorder()
	h.ServeHTTP(bindCancelRec, bindCancelReq)
	binder.fn = nil
	if bindCancelRec.Header().Get("Location") != "" {
		t.Fatalf("canceled BindIdentityToUser unexpectedly redirected to %q", bindCancelRec.Header().Get("Location"))
	}
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Fatalf("canceled BindIdentityToUser emitted ERROR log:\n%s", buf.String())
	}
}

var _ = sms.ErrProviderUnavailable
var _ = mailer.Message{}
