package identityapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/audit"
	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/tenant"
)

func selfServiceLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type fakeOrgStore struct {
	createFn func(ctx context.Context, userID int64, name string, maxOwned int) (identity.CreatedOrg, error)
}

func (f *fakeOrgStore) CreateOrgForUser(ctx context.Context, userID int64, name string, maxOwned int) (identity.CreatedOrg, error) {
	return f.createFn(ctx, userID, name, maxOwned)
}

type fakeInvitationStore struct {
	listFn       func(ctx context.Context, tenantID int64) ([]identity.Invitation, error)
	createFn     func(ctx context.Context, p identity.CreateInvitationParams) (identity.IssuedInvitation, error)
	revokeFn     func(ctx context.Context, p identity.RevokeInvitationParams) error
	previewFn    func(ctx context.Context, token string, viewerUserID int64) (identity.InvitationPreview, error)
	acceptFn     func(ctx context.Context, p identity.AcceptInvitationParams) (identity.AcceptedInvitation, error)
	previewCalls int
	acceptCalls  int
}

func (f *fakeInvitationStore) ListInvitations(ctx context.Context, tenantID int64) ([]identity.Invitation, error) {
	return f.listFn(ctx, tenantID)
}

func (f *fakeInvitationStore) CreateOrgInvitation(ctx context.Context, p identity.CreateInvitationParams) (identity.IssuedInvitation, error) {
	return f.createFn(ctx, p)
}

func (f *fakeInvitationStore) RevokeInvitation(ctx context.Context, p identity.RevokeInvitationParams) error {
	return f.revokeFn(ctx, p)
}

func (f *fakeInvitationStore) PreviewInvitation(ctx context.Context, token string, viewerUserID int64) (identity.InvitationPreview, error) {
	f.previewCalls++
	if f.previewFn != nil {
		return f.previewFn(ctx, token, viewerUserID)
	}
	return identity.InvitationPreview{}, identity.ErrInvitationInvalid
}

func (f *fakeInvitationStore) AcceptInvitation(ctx context.Context, p identity.AcceptInvitationParams) (identity.AcceptedInvitation, error) {
	f.acceptCalls++
	if f.acceptFn != nil {
		return f.acceptFn(ctx, p)
	}
	return identity.AcceptedInvitation{}, identity.ErrInvitationInvalid
}

type fakeAPIKeyStore struct {
	listFn   func(ctx context.Context, tenantID int64) ([]identity.APIKeyInfo, error)
	issueFn  func(ctx context.Context, p identity.IssueOrgAPIKeyParams) (identity.IssuedOrgAPIKey, error)
	revokeFn func(ctx context.Context, tenantID, actorUserID, keyID int64) error
}

func (f *fakeAPIKeyStore) ListOrgAPIKeys(ctx context.Context, tenantID int64) ([]identity.APIKeyInfo, error) {
	return f.listFn(ctx, tenantID)
}

func (f *fakeAPIKeyStore) IssueOrgAPIKey(ctx context.Context, p identity.IssueOrgAPIKeyParams) (identity.IssuedOrgAPIKey, error) {
	return f.issueFn(ctx, p)
}

func (f *fakeAPIKeyStore) RevokeOrgAPIKey(ctx context.Context, tenantID, actorUserID, keyID int64) error {
	return f.revokeFn(ctx, tenantID, actorUserID, keyID)
}

type selfServiceSessionStore struct {
	userID    int64
	role      identity.Role
	orgID     int64
	infoCalls int
	infoErr   error
}

func (s *selfServiceSessionStore) AuthenticateSessionForOrg(_ context.Context, token string, orgID int64) (identity.Principal, error) {
	if !identity.SessionToken.Valid(token) {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	if orgID != s.orgID {
		return identity.Principal{}, identity.ErrOrgNotFound
	}
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: orgID},
		ActorKind: identity.ActorUser,
		ActorID:   s.userID,
		Role:      s.role,
	}, nil
}

func (s *selfServiceSessionStore) CreateSessionForIdentity(_ context.Context, id identity.ExternalIdentity, ttl time.Duration) (identity.IssuedSession, error) {
	tok, _, _ := identity.SessionToken.Generate()
	now := time.Now().UTC()
	return identity.IssuedSession{
		User:         identity.User{ID: s.userID, Email: id.Email, Name: id.Name},
		Session:      identity.Session{ID: 1, UserID: s.userID, CreatedAt: now, ExpiresAt: now.Add(ttl)},
		Token:        tok,
		CookieMaxAge: ttl,
	}, nil
}

func (s *selfServiceSessionStore) GetSessionInfo(_ context.Context, token string) (identity.SessionInfo, error) {
	s.infoCalls++
	if !identity.SessionToken.Valid(token) {
		return identity.SessionInfo{}, identity.ErrUnauthenticated
	}
	if s.infoErr != nil {
		return identity.SessionInfo{}, s.infoErr
	}
	return identity.SessionInfo{
		User:      identity.User{ID: s.userID, Email: "alice@example.com", Name: "Alice"},
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}, nil
}

func (s *selfServiceSessionStore) RevokeSession(context.Context, string) error { return nil }

type selfServiceOIDC struct{}

func (selfServiceOIDC) AuthCodeURL(state, _, _ string) string {
	return "https://idp.example/auth?state=" + state
}
func (selfServiceOIDC) Exchange(context.Context, string, string, string) (identity.ExternalIdentity, error) {
	return identity.ExternalIdentity{Issuer: "https://idp.example", Subject: "sub-1", Email: "alice@example.com", EmailVerified: true}, nil
}
func (selfServiceOIDC) RequiresNonce() bool   { return true }
func (selfServiceOIDC) SecureCookies() bool   { return false }
func (selfServiceOIDC) FlowCookieKey() []byte { return []byte("0123456789abcdef0123456789abcdef") }

type selfServiceAPIKeyAuth struct {
	scopes []identity.Perm
}

func (a selfServiceAPIKeyAuth) Authenticate(context.Context, string) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   99,
		Scopes:    a.scopes,
	}, nil
}

func TestCapabilitiesAndReturnTo(t *testing.T) {
	sess := &selfServiceSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1}
	srv := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer:      identity.NewMapAuthorizer(),
		AuthMethods:     []console.AuthMethod{mustOAuthMethod(t, "oidc", selfServiceOIDC{})},
		Sessions:        sess,
		RiskScanEnabled: true,
		EmailEnabled:    false,
		PublicBaseURL:   "https://s.example.com",
	})
	h := srv.Routes()

	// 1. /api/v1/capabilities 反映启用的登录方式、特性状态与公开短链基地址。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /capabilities = %d, want 200", rec.Code)
	}
	var caps capabilitiesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if len(caps.AuthMethods) != 1 ||
		caps.AuthMethods[0].ID != "oidc" ||
		caps.AuthMethods[0].Kind != console.AuthFlowRedirect ||
		caps.AuthMethods[0].LoginURL != "/api/v1/auth/oidc/login" ||
		caps.Features.Analytics || caps.Features.Webhooks || !caps.Features.RiskScan || caps.Features.Email ||
		caps.PublicBaseURL != "https://s.example.com" {
		t.Fatalf("capabilities = %+v", caps)
	}

	// 2. 非法 return_to（含路径穿越与百分号编码绕过）返回 400。
	for _, bad := range []string{
		"https://evil.com",
		"//evil.com",
		`/\evil`,
		"/api/v1/me",
		"/r/abc12345",
		"/x/../api/v1/me",
		"/./r/abc",
		"/%72/abc12345",
		"/%61pi/v1/me",
		"/a/%2e%2e/r/abc12345",
		"/%2f/evil.com",
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?return_to="+bad, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("return_to=%q status = %d, want 400", bad, rec.Code)
		}
	}

	// 3. 合法 return_to=/links 经由签名 flow cookie 传递，回调返回 302 Location: /links。
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?return_to=/links", nil))
	if loginRec.Code != http.StatusFound {
		t.Fatalf("login status = %d, want 302", loginRec.Code)
	}
	loc := loginRec.Header().Get("Location")
	_, state, _ := strings.Cut(loc, "state=")
	var flowCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == OIDCFlowCookieName {
			flowCookie = c
		}
	}
	if flowCookie == nil {
		t.Fatal("missing flow cookie")
	}

	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?state="+state+"&code=ok", nil)
	cbReq.AddCookie(flowCookie)
	cbRec := httptest.NewRecorder()
	h.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound {
		t.Fatalf("callback with return_to status = %d, want 302 (body=%s)", cbRec.Code, cbRec.Body.String())
	}
	if got := cbRec.Header().Get("Location"); got != "/links" {
		t.Errorf("callback Location = %q, want /links", got)
	}
}

func TestCreateOrgHandler(t *testing.T) {
	sess := &selfServiceSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1}
	orgs := &fakeOrgStore{
		createFn: func(_ context.Context, userID int64, name string, _ int) (identity.CreatedOrg, error) {
			if userID != 7 {
				t.Errorf("userID = %d, want 7", userID)
			}
			if name == "limit" {
				return identity.CreatedOrg{}, identity.ErrOrgLimitExceeded
			}
			return identity.CreatedOrg{ID: 42, Name: name, Role: identity.RoleOwner, CreatedAt: time.Now().UTC()}, nil
		},
	}
	srv := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:       selfServiceAPIKeyAuth{scopes: identity.AllAPIKeyScopes()},
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sess,
		Modules:    []console.Module{NewOrgsModule(sess, orgs)},
	})
	h := srv.Routes()
	sessionTok, _, _ := identity.SessionToken.Generate()
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()

	// 1. API Key 不允许创建组织。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs", strings.NewReader(`{"name":"Acme"}`))
	req.Header.Set("Authorization", "Bearer "+apiKeyTok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("API Key POST /orgs = %d, want 401", rec.Code)
	}

	// 2. 跨站会话写请求被 CSRF 拦截。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/orgs", strings.NewReader(`{"name":"Acme"}`))
	req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site POST /orgs = %d, want 403", rec.Code)
	}

	// 3. 合法会话不带 X-Org-ID 创建成功。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/orgs", strings.NewReader(`{"name":"Acme"}`))
	req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /orgs = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}

	// 4. 超上限返回 409。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/orgs", strings.NewReader(`{"name":"limit"}`))
	req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("over limit POST /orgs = %d, want 409", rec.Code)
	}
}

func TestInvitationsAndAPIKeysPermissions(t *testing.T) {
	sessionTok, _, _ := identity.SessionToken.Generate()
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()

	invStore := &fakeInvitationStore{
		listFn: func(context.Context, int64) ([]identity.Invitation, error) {
			return []identity.Invitation{{ID: 1, TenantID: 1, Email: "bob@example.com", Role: identity.RoleMember, CreatedAt: time.Now().UTC()}}, nil
		},
		createFn: func(_ context.Context, p identity.CreateInvitationParams) (identity.IssuedInvitation, error) {
			return identity.IssuedInvitation{
				Invitation: identity.Invitation{ID: 2, TenantID: p.TenantID, Email: p.Email, Role: p.Role, InvitedBy: &p.InvitedBy, CreatedAt: time.Now().UTC()},
				Token:      "orii_" + strings.Repeat("ab", 32),
			}, nil
		},
		revokeFn: func(context.Context, identity.RevokeInvitationParams) error { return nil },
	}
	keyStore := &fakeAPIKeyStore{
		listFn: func(context.Context, int64) ([]identity.APIKeyInfo, error) {
			lastUsed := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
			return []identity.APIKeyInfo{{
				ID:         5,
				TenantID:   1,
				Name:       "ci-bot",
				Scopes:     identity.AllAPIKeyScopes(),
				CreatedAt:  time.Now().UTC(),
				LastUsedAt: &lastUsed,
			}}, nil
		},
		issueFn: func(_ context.Context, p identity.IssueOrgAPIKeyParams) (identity.IssuedOrgAPIKey, error) {
			return identity.IssuedOrgAPIKey{
				Key: identity.APIKeyInfo{
					ID:        6,
					TenantID:  p.TenantID,
					Name:      p.Name,
					Scopes:    p.Scopes,
					CreatedBy: &p.CreatedBy,
					CreatedAt: time.Now().UTC(),
				},
				Plaintext: apiKeyTok,
			}, nil
		},
		revokeFn: func(_ context.Context, _, _, id int64) error {
			if id == 404 {
				return identity.ErrAPIKeyNotFound
			}
			return nil
		},
	}

	makeHandler := func(role identity.Role) http.Handler {
		sess := &selfServiceSessionStore{userID: 7, role: role, orgID: 1}
		return console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
			Keys:       selfServiceAPIKeyAuth{scopes: identity.AllAPIKeyScopes()},
			Authorizer: identity.NewMapAuthorizer(),
			Sessions:   sess,
			Modules: []console.Module{
				NewInvitationsModule(sess, invStore),
				NewAPIKeysModule(keyStore),
			},
		}).Routes()
	}

	// admin 不能邀请 owner（403），可以邀请 member（201）和签发/吊销 API Key（201/204）。
	hAdmin := makeHandler(identity.RoleAdmin)
	doUser := func(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := doUser(hAdmin, http.MethodPost, "/api/v1/invitations", `{"email":"boss@example.com","role":"owner"}`); rec.Code != http.StatusForbidden {
		t.Errorf("admin invite owner = %d, want 403", rec.Code)
	}
	if rec := doUser(hAdmin, http.MethodPost, "/api/v1/invitations", `{"email":"dev@example.com","role":"member"}`); rec.Code != http.StatusCreated ||
		!strings.Contains(rec.Body.String(), `"invite_token":"orii_`) {
		t.Errorf("admin invite member = %d, want 201 with invite_token (%s)", rec.Code, rec.Body.String())
	}
	if rec := doUser(hAdmin, http.MethodPost, "/api/v1/invitations", `{"role":"viewer"}`); rec.Code != http.StatusCreated ||
		!strings.Contains(rec.Body.String(), `"email":""`) || !strings.Contains(rec.Body.String(), `"invite_token":"orii_`) {
		t.Errorf("admin invite link-only = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	if rec := doUser(hAdmin, http.MethodGet, "/api/v1/invitations", ""); rec.Code != http.StatusOK ||
		strings.Contains(rec.Body.String(), "invite_token") {
		t.Errorf("list invitations = %d body=%s (must not leak invite_token)", rec.Code, rec.Body.String())
	}
	if rec := doUser(hAdmin, http.MethodDelete, "/api/v1/invitations/2", ""); rec.Code != http.StatusNoContent {
		t.Errorf("admin revoke invitation = %d, want 204", rec.Code)
	}

	issueRec := doUser(hAdmin, http.MethodPost, "/api/v1/api-keys", `{"name":"  deploy-ci  ","scopes":["links:read"]}`)
	if issueRec.Code != http.StatusCreated ||
		!strings.Contains(issueRec.Body.String(), `"api_key":"`+apiKeyTok+`"`) ||
		!strings.Contains(issueRec.Body.String(), `"name":"deploy-ci"`) {
		t.Errorf("admin issue api key = %d body=%s", issueRec.Code, issueRec.Body.String())
	}
	if issueRec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("issue api key Cache-Control = %q, want no-store", issueRec.Header().Get("Cache-Control"))
	}
	if rec := doUser(hAdmin, http.MethodPost, "/api/v1/api-keys", `{"name":"bad\nname","scopes":["links:read"]}`); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid api key name = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if listRec := doUser(hAdmin, http.MethodGet, "/api/v1/api-keys", ""); listRec.Code != http.StatusOK ||
		!strings.Contains(listRec.Body.String(), `"name":"ci-bot"`) ||
		!strings.Contains(listRec.Body.String(), `"last_used_at":"2026-11-24T10:00:00Z"`) {
		t.Errorf("list api keys = %d body=%s", listRec.Code, listRec.Body.String())
	}
	if rec := doUser(hAdmin, http.MethodDelete, "/api/v1/api-keys/6", ""); rec.Code != http.StatusNoContent {
		t.Errorf("admin revoke api key = %d, want 204", rec.Code)
	}
	if rec := doUser(hAdmin, http.MethodDelete, "/api/v1/api-keys/404", ""); rec.Code != http.StatusNotFound {
		t.Errorf("revoke missing api key = %d, want 404", rec.Code)
	}

	// member 不能查看或签发 API Key（403），也不能发邀请（403），但可以看邀请列表（200）。
	hMember := makeHandler(identity.RoleMember)
	if rec := doUser(hMember, http.MethodGet, "/api/v1/invitations", ""); rec.Code != http.StatusOK {
		t.Errorf("member list invitations = %d, want 200", rec.Code)
	}
	if rec := doUser(hMember, http.MethodPost, "/api/v1/invitations", `{"email":"x@example.com","role":"viewer"}`); rec.Code != http.StatusForbidden {
		t.Errorf("member create invitation = %d, want 403", rec.Code)
	}
	if rec := doUser(hMember, http.MethodGet, "/api/v1/api-keys", ""); rec.Code != http.StatusForbidden {
		t.Errorf("member list api keys = %d, want 403", rec.Code)
	}

	// API Key 不能操作 /api/v1/api-keys（403）。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/api-keys", strings.NewReader(`{"scopes":["links:read"]}`))
	req.Header.Set("Authorization", "Bearer "+apiKeyTok)
	rec := httptest.NewRecorder()
	hAdmin.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("API Key issue api key = %d, want 403", rec.Code)
	}
}

func TestWebSPAHandlerIsolation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html><html><body>console-app</body></html>"), 0o600); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o750); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("console.log('ok')"), 0o600); err != nil {
		t.Fatalf("write app.js: %v", err)
	}

	srv := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer: identity.NewMapAuthorizer(),
		WebDistDir: dir,
	})
	h := srv.Routes()

	assertWebSecurityHeaders := func(target string, rec *httptest.ResponseRecorder) {
		t.Helper()
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "img-src 'self' data:") {
			t.Errorf("%s Content-Security-Policy = %q, missing expected directives", target, csp)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("%s X-Frame-Options = %q, want DENY", target, got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s X-Content-Type-Options = %q, want nosniff", target, got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
			t.Errorf("%s Referrer-Policy = %q, want strict-origin-when-cross-origin", target, got)
		}
	}

	// 首页与前端路由回退到 index.html。
	for _, p := range []string{"/", "/links", "/members"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "console-app") {
			t.Errorf("GET %s = %d %q, want 200 index.html", p, rec.Code, rec.Body.String())
		}
		assertWebSecurityHeaders("GET "+p, rec)
	}

	// 静态资源直接返回并带长缓存与安全响应头。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "console.log") {
		t.Errorf("GET /assets/app.js = %d %q", rec.Code, rec.Body.String())
	}
	assertWebSecurityHeaders("GET /assets/app.js", rec)

	// /r/* 与不存在的 /api/* 绝不回退到 index.html，保持 404 路由隔离。
	for _, reserved := range []string{"/r/AbC12345", "/api/v1/does-not-exist", "/api/unknown"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, reserved, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 (must not fallback to SPA)", reserved, rec.Code)
		}
	}
}

func TestInvitationPreviewAndAcceptHandlers(t *testing.T) {
	validToken := "orii_" + strings.Repeat("cd", 32)
	sessionTok, _, _ := identity.SessionToken.Generate()
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()

	sess := &selfServiceSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1}
	var lastAcceptUserID int64
	invStore := &fakeInvitationStore{
		previewFn: func(_ context.Context, token string, viewerUserID int64) (identity.InvitationPreview, error) {
			if token != validToken {
				return identity.InvitationPreview{}, identity.ErrInvitationInvalid
			}
			if viewerUserID == 7 {
				return identity.InvitationPreview{
					OrgID:                   42,
					OrgName:                 "Acme",
					Role:                    identity.RoleMember,
					RequiresEmail:           true,
					MaskedEmail:             "a***e@example.com",
					AlreadyAcceptedByViewer: true,
				}, nil
			}
			return identity.InvitationPreview{
				OrgName:       "Acme",
				Role:          identity.RoleMember,
				RequiresEmail: true,
				MaskedEmail:   "a***e@example.com",
			}, nil
		},
		acceptFn: func(ctx context.Context, p identity.AcceptInvitationParams) (identity.AcceptedInvitation, error) {
			lastAcceptUserID = p.UserID
			m, ok := audit.MetaFrom(ctx)
			if !ok || m.ActorKind != audit.ActorUser || m.ActorID == nil || *m.ActorID != p.UserID {
				t.Errorf("accept audit meta = (%+v, %v), want user=%d", m, ok, p.UserID)
			}
			switch p.Token {
			case "orii_" + strings.Repeat("01", 32):
				return identity.AcceptedInvitation{}, identity.ErrInvitationExpired
			case "orii_" + strings.Repeat("02", 32):
				return identity.AcceptedInvitation{}, identity.ErrInvitationEmailMismatch
			case "orii_" + strings.Repeat("03", 32):
				return identity.AcceptedInvitation{}, identity.ErrOrgLimitExceeded
			case "orii_" + strings.Repeat("04", 32):
				return identity.AcceptedInvitation{}, identity.ErrInvitationInvalid
			default:
				return identity.AcceptedInvitation{
					OrgID:         42,
					OrgName:       "Acme",
					Role:          identity.RoleMember,
					AlreadyMember: false,
				}, nil
			}
		},
	}

	h := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:       selfServiceAPIKeyAuth{scopes: identity.AllAPIKeyScopes()},
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sess,
		Modules:    []console.Module{NewInvitationsModule(sess, invStore)},
	}).Routes()

	doReq := func(method, path, body string, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. preview 边界：跨站 403、未知字段 400、非法 token 404 且零查库/零查会话。
	if rec := doReq(http.MethodPost, "/api/v1/invitations/preview", `{"token":"`+validToken+`"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site preview = %d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/v1/invitations/preview", `{"token":"`+validToken+`","extra":1}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field preview = %d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/v1/invitations/preview", `{"token":"not-sli"}`, nil, &http.Cookie{Name: console.SessionCookieName, Value: sessionTok}); rec.Code != http.StatusNotFound {
		t.Fatalf("bad format preview = %d, want 404", rec.Code)
	}
	if invStore.previewCalls != 0 || sess.infoCalls != 0 {
		t.Fatalf("bad format preview side effects: previewCalls=%d infoCalls=%d, want 0/0", invStore.previewCalls, sess.infoCalls)
	}

	// 2. preview 匿名与失效 Cookie 均返回 200（绝不返回 401）且不暴露 organization_id。
	anonRec := doReq(http.MethodPost, "/api/v1/invitations/preview", `{"token":"`+validToken+`"}`, nil)
	if anonRec.Code != http.StatusOK || anonRec.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(anonRec.Body.String(), `"organization_name":"Acme"`) ||
		strings.Contains(anonRec.Body.String(), `"organization_id"`) {
		t.Fatalf("anon preview = %d headers=%v body=%s", anonRec.Code, anonRec.Header(), anonRec.Body.String())
	}
	sess.infoErr = identity.ErrUnauthenticated
	staleRec := doReq(http.MethodPost, "/api/v1/invitations/preview", `{"token":"`+validToken+`"}`, nil, &http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
	if staleRec.Code != http.StatusOK || strings.Contains(staleRec.Body.String(), `"already_accepted_by_me"`) {
		t.Fatalf("stale cookie preview = %d body=%s", staleRec.Code, staleRec.Body.String())
	}
	sess.infoErr = nil

	// 3. preview 携带有效会话且已本人兑现时返回 already_accepted_by_me 和 organization_id。
	selfRec := doReq(http.MethodPost, "/api/v1/invitations/preview", `{"token":"`+validToken+`"}`, nil, &http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
	if selfRec.Code != http.StatusOK || !strings.Contains(selfRec.Body.String(), `"already_accepted_by_me":true`) || !strings.Contains(selfRec.Body.String(), `"organization_id":42`) {
		t.Fatalf("self accepted preview = %d body=%s", selfRec.Code, selfRec.Body.String())
	}

	// 4. accept 边界：API Key / 无 Cookie / 多 Cookie -> 401，跨站 -> 403，非法邀请令牌 -> 404 且零落库。
	if rec := doReq(http.MethodPost, "/api/v1/invitations/accept", `{"token":"`+validToken+`"}`, map[string]string{"Authorization": "Bearer " + apiKeyTok}); rec.Code != http.StatusUnauthorized {
		t.Errorf("API Key accept = %d, want 401", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/v1/invitations/accept", `{"token":"`+validToken+`"}`, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("unauth accept = %d, want 401", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/v1/invitations/accept", `{"token":"`+validToken+`"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}, &http.Cookie{Name: console.SessionCookieName, Value: sessionTok}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site accept = %d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/v1/invitations/accept", `{"token":"`+validToken+`"}`, nil,
		&http.Cookie{Name: console.SessionCookieName, Value: sessionTok}, &http.Cookie{Name: console.SessionCookieName, Value: sessionTok}); rec.Code != http.StatusUnauthorized {
		t.Errorf("duplicate session cookie accept = %d, want 401", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/v1/invitations/accept", `{"token":"bad"}`, nil, &http.Cookie{Name: console.SessionCookieName, Value: sessionTok}); rec.Code != http.StatusNotFound {
		t.Errorf("bad token accept = %d, want 404", rec.Code)
	}
	if invStore.acceptCalls != 0 {
		t.Fatalf("acceptCalls on rejected requests = %d, want 0", invStore.acceptCalls)
	}

	// 5. accept 错误码映射与成功响应。
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"orii_" + strings.Repeat("01", 32), http.StatusGone},
		{"orii_" + strings.Repeat("02", 32), http.StatusForbidden},
		{"orii_" + strings.Repeat("03", 32), http.StatusConflict},
		{"orii_" + strings.Repeat("04", 32), http.StatusNotFound},
	} {
		rec := doReq(http.MethodPost, "/api/v1/invitations/accept", `{"token":"`+tc.token+`"}`, nil, &http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		if rec.Code != tc.want {
			t.Errorf("accept(%s) = %d, want %d (%s)", tc.token, rec.Code, tc.want, rec.Body.String())
		}
	}

	okRec := doReq(http.MethodPost, "/api/v1/invitations/accept", `{"token":"`+validToken+`"}`, nil, &http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
	if okRec.Code != http.StatusOK || okRec.Header().Get("Cache-Control") != "no-store" || lastAcceptUserID != 7 ||
		!strings.Contains(okRec.Body.String(), `"organization_id":42`) || !strings.Contains(okRec.Body.String(), `"already_member":false`) {
		t.Fatalf("accept ok = %d body=%s userID=%d", okRec.Code, okRec.Body.String(), lastAcceptUserID)
	}
}
