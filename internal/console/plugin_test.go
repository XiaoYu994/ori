package console

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/identity"
	"ori/internal/platform/httpx"
)

/*
stubPhoneOTPMethod 模拟未来的非跳转直连登录插件（如手机号短信验证码），
用来验证两层抽象允许零侵入扩展 POST 型登录方式并复用统一的 SessionIssuer 与 CSRF 底座。
*/
type stubPhoneOTPMethod struct {
	verifiedCalls int
}

func (m *stubPhoneOTPMethod) Descriptor() AuthMethodDescriptor {
	return AuthMethodDescriptor{
		ID:   "phone",
		Kind: AuthFlowPhoneOTP,
	}
}

func (m *stubPhoneOTPMethod) SecureCookies() bool { return false }

func (m *stubPhoneOTPMethod) RegisterRoutes(tk AuthToolkit) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Phone string `json:"phone"`
			Code  string `json:"code"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Phone == "" || body.Code != "123456" {
			httpx.WriteError(tk.Logger, r.Context(), w, http.StatusUnauthorized, "OTP_INVALID", "invalid verification code")
			return
		}
		m.verifiedCalls++
		tk.Issuer.IssueSession(w, r, identity.ExternalIdentity{
			Issuer:        "urn:ori:phone",
			Subject:       body.Phone,
			Email:         body.Phone + "@phone.local",
			EmailVerified: true,
			Name:          "Phone User",
		}, IssueSessionOptions{})
	})
	wrapped := tk.CSRF.Handler(handler)
	if tk.IPRateLimit != nil {
		wrapped = tk.IPRateLimit(wrapped)
	}
	tk.Mux.Handle("POST /api/v1/auth/phone/verify", wrapped)
}

func TestCustomDirectAuthMethodIssuesSession(t *testing.T) {
	var issuedToken string
	sessions := &stubSessionStore{
		infoFn: func(_ context.Context, token string) (identity.SessionInfo, error) {
			if token != issuedToken {
				return identity.SessionInfo{}, identity.ErrUnauthenticated
			}
			return identity.SessionInfo{
				User:      identity.User{ID: 100, Email: "+8613800138000@phone.local", Name: "Phone User"},
				ExpiresAt: time.Now().UTC().Add(time.Hour),
			}, nil
		},
	}
	phone := &stubPhoneOTPMethod{}
	srv := New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), Options{
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    sessions,
		AuthMethods: []AuthMethod{phone},
	})
	h := srv.Routes()

	// 1. /api/v1/capabilities 自动暴露 direct 类型插件，且不输出 login_url。
	capRec := httptest.NewRecorder()
	h.ServeHTTP(capRec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if capRec.Code != http.StatusOK {
		t.Fatalf("GET /capabilities = %d, want 200", capRec.Code)
	}
	var caps capabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if len(caps.AuthMethods) != 1 || caps.AuthMethods[0].ID != "phone" || caps.AuthMethods[0].Kind != AuthFlowPhoneOTP || caps.AuthMethods[0].LoginURL != "" {
		t.Fatalf("auth_methods = %+v, want single phone_otp method without login_url", caps.AuthMethods)
	}

	// 2. 跨站 POST 验证码登录被 CSRF 拦截，绝不调用业务校验也不签发会话。
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/phone/verify", strings.NewReader(`{"phone":"+8613800138000","code":"123456"}`))
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfRec := httptest.NewRecorder()
	h.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("cross-site verify = %d, want 403", csrfRec.Code)
	}
	if phone.verifiedCalls != 0 || sessions.calls != 0 {
		t.Fatalf("side effects on CSRF failure: verifiedCalls=%d sessions.calls=%d, want 0/0", phone.verifiedCalls, sessions.calls)
	}

	// 3. 合法 POST 签发会话 Cookie，并可直接访问 /api/v1/me。
	okReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/phone/verify", strings.NewReader(`{"phone":"+8613800138000","code":"123456"}`))
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("verify = %d, want 200 (body=%s)", okRec.Code, okRec.Body.String())
	}
	sessCookie := findCookie(okRec.Result().Cookies(), SessionCookieName)
	if sessCookie == nil || !identity.SessionToken.Valid(sessCookie.Value) {
		t.Fatalf("session cookie = %+v, want valid ori_session", sessCookie)
	}
	issuedToken = sessCookie.Value

	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	meReq.AddCookie(sessCookie)
	meRec := httptest.NewRecorder()
	h.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK || !strings.Contains(meRec.Body.String(), "Phone User") {
		t.Fatalf("GET /me = %d %s, want 200 Phone User", meRec.Code, meRec.Body.String())
	}

	// 4. 旧路径已彻底删除（不留伪兼容壳）。
	for _, legacy := range []string{"/api/v1/auth/providers", "/api/v1/auth/login", "/api/v1/auth/callback"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, legacy, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", legacy, rec.Code)
		}
	}
}

type stubRedirectAuthMethod struct {
	id     string
	kind   AuthFlowKind
	secure bool
}

func (m stubRedirectAuthMethod) Descriptor() AuthMethodDescriptor {
	kind := m.kind
	if kind == "" {
		kind = AuthFlowRedirect
	}
	return AuthMethodDescriptor{
		ID:       m.id,
		Kind:     kind,
		LoginURL: APIV1Prefix + "/auth/" + m.id + "/login",
	}
}

func (m stubRedirectAuthMethod) SecureCookies() bool        { return m.secure }
func (m stubRedirectAuthMethod) RegisterRoutes(AuthToolkit) {}

func TestAuthMethodAndModuleDuplicatePanics(t *testing.T) {
	if ValidAuthMethodID("OIDC") {
		t.Error("ValidAuthMethodID accepted uppercase id, want false")
	}
	if ValidAuthMethodID("a/b") {
		t.Error("ValidAuthMethodID accepted slash id, want false")
	}
	m1 := stubRedirectAuthMethod{id: "oidc"}
	m2 := stubRedirectAuthMethod{id: "oidc"}

	t.Run("duplicate auth method panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on duplicate auth method")
			}
		}()
		New(selfServiceLogger(), time.Second, prometheus.NewRegistry(), Options{
			AuthMethods: []AuthMethod{m1, m2},
		})
	})

	t.Run("duplicate module panics", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on duplicate module")
			}
		}()
		New(selfServiceLogger(), time.Second, prometheus.NewRegistry(), Options{
			Modules: []Module{stubNamedModule{name: ModuleAnalytics}, stubNamedModule{name: ModuleAnalytics}},
		})
	})
}

type stubNamedModule struct {
	name string
}

func (m stubNamedModule) Name() string                  { return m.name }
func (m stubNamedModule) RegisterRoutes(RouteRegistrar) {}

func TestCapabilitiesDerivesFromRegisteredModules(t *testing.T) {
	srv := New(selfServiceLogger(), time.Second, prometheus.NewRegistry(), Options{
		Authorizer: identity.NewMapAuthorizer(),
		AuthMethods: []AuthMethod{
			stubRedirectAuthMethod{id: "oidc"},
			&stubPhoneOTPMethod{},
		},
		Modules: []Module{
			stubNamedModule{name: ModuleAnalytics},
			stubNamedModule{name: ModuleWebhooks},
			stubNamedModule{name: ModuleDomains},
			stubNamedModule{name: ModuleMCP},
		},
		RiskScanEnabled: true,
		EmailEnabled:    true,
		PublicBaseURL:   "https://s.example.com",
	})
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /capabilities = %d, want 200", rec.Code)
	}
	var caps capabilitiesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(caps.AuthMethods) != 2 || caps.AuthMethods[0].ID != "oidc" || caps.AuthMethods[1].ID != "phone" {
		t.Fatalf("auth_methods = %+v", caps.AuthMethods)
	}
	wantFeat := featureCapabilities{Analytics: true, Webhooks: true, RiskScan: true, Email: true, Domains: true, MCP: true}
	if caps.Features != wantFeat {
		t.Fatalf("features = %+v, want %+v", caps.Features, wantFeat)
	}

	// 空装配时 auth_methods 必须序列化为 [] 而非 null，且所有特性为 false。
	emptySrv := New(selfServiceLogger(), time.Second, prometheus.NewRegistry(), Options{
		Authorizer: identity.NewMapAuthorizer(),
	})
	emptyRec := httptest.NewRecorder()
	emptySrv.Routes().ServeHTTP(emptyRec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty GET /capabilities = %d, want 200", emptyRec.Code)
	}
	if !strings.Contains(emptyRec.Body.String(), `"auth_methods":[]`) {
		t.Errorf("empty body = %s, want auth_methods:[]", emptyRec.Body.String())
	}
}

type stubReturnToAuthMethod struct{}

func (m *stubReturnToAuthMethod) Descriptor() AuthMethodDescriptor {
	return AuthMethodDescriptor{ID: "return-to-probe", Kind: AuthFlowPhoneOTP}
}

func (m *stubReturnToAuthMethod) SecureCookies() bool { return false }

func (m *stubReturnToAuthMethod) RegisterRoutes(tk AuthToolkit) {
	tk.Mux.Handle("POST /api/v1/auth/return-to-probe/verify", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tk.Issuer.IssueSession(w, r, identity.ExternalIdentity{
			Issuer:        "urn:ori:probe",
			Subject:       "u1",
			EmailVerified: false,
		}, IssueSessionOptions{
			ReturnTo: r.URL.Query().Get("return_to"),
		})
	}))
}

func TestValidateReturnTo(t *testing.T) {
	validCases := []string{
		"",
		"/",
		"/links",
		"/orgs/1/links?page=2&q=hello",
		"/invitations/accept?token=orii_abc",
		"/search/%E4%B8%AD%E6%96%87",
	}
	for _, raw := range validCases {
		got, ok := ValidateReturnTo(raw)
		if !ok || got != raw {
			t.Errorf("ValidateReturnTo(%q) = (%q, %v), want (%q, true)", raw, got, ok, raw)
		}
	}

	invalidCases := []string{
		"//evil.com",
		"https://evil.com",
		"javascript:alert(1)",
		`/\evil.com`,
		"/links#section",
		"/links?page=1#top",
		"/x#a/../r/evil",
		"/x#a/../api/v1/me",
		"/x%23a/../r/evil",
		"/x/../r/evil",
		"/x/../api/v1/me",
		"/r",
		"/r/AbC123xy",
		"/R/AbC123xy",
		"/r?x=1",
		"/api",
		"/api/v1/me",
		"/API/v1/me",
		"/%72/AbC123xy",
		"/%52/AbC123xy",
		"/%61pi/v1/me",
		"/a/%2e%2e/r/AbC123xy",
		"/%2f/evil.com",
		"/%5cevil.com",
		"/%23top",
		"/%ZZ",
		"/links\nSet-Cookie: a=1",
		"/" + strings.Repeat("a", maxReturnToBytes),
	}
	for _, raw := range invalidCases {
		if got, ok := ValidateReturnTo(raw); ok || got != "" {
			t.Errorf("ValidateReturnTo(%q) = (%q, %v), want (\"\", false)", raw, got, ok)
		}
	}
}

func TestIssueSessionRejectsInvalidReturnTo(t *testing.T) {
	sessions := &stubSessionStore{}
	srv := New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), Options{
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    sessions,
		AuthMethods: []AuthMethod{&stubReturnToAuthMethod{}},
	})
	h := srv.Routes()

	for _, bad := range []string{
		"//evil.com",
		"https://evil.com",
		"/api/v1/me",
		"/r/AbC123xy",
		"/x#a/../r/evil",
		"/x#a/../api/v1/me",
		"/links#section",
		"/links?q=1#a/../r/evil",
		"/x%23a/../r/evil",
		"/%72/AbC123xy",
		"/%52/AbC123xy",
		"/%61pi/v1/me",
		"/a/%2e%2e/r/AbC123xy",
		"/%2f/evil.com",
		"/%5cevil.com",
		"/%ZZ",
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/return-to-probe/verify?return_to="+url.QueryEscape(bad), nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("return_to=%q status = %d, want 400 (body=%s)", bad, rec.Code, rec.Body.String())
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("return_to=%q set Location=%q on 400", bad, loc)
		}
		if findCookie(rec.Result().Cookies(), SessionCookieName) != nil {
			t.Errorf("return_to=%q issued ori_session cookie on 400", bad)
		}
	}
	if sessions.calls != 0 {
		t.Fatalf("sessions.calls = %d, want 0 when return_to is invalid", sessions.calls)
	}

	// 合法站内路径应正常经 http.Redirect 302 跳转并签发会话 Cookie。
	okReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/return-to-probe/verify?return_to="+url.QueryEscape("/orgs/1/links?page=2"), nil)
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusFound || okRec.Header().Get("Location") != "/orgs/1/links?page=2" {
		t.Fatalf("valid return_to = %d Location=%q, want 302 /orgs/1/links?page=2", okRec.Code, okRec.Header().Get("Location"))
	}
	if findCookie(okRec.Result().Cookies(), SessionCookieName) == nil || sessions.calls != 1 {
		t.Fatalf("valid return_to did not issue session: calls=%d", sessions.calls)
	}
}

type stubMappedAuthMethod struct {
	mapper *ErrorMapper
}

func (m *stubMappedAuthMethod) Descriptor() AuthMethodDescriptor {
	return AuthMethodDescriptor{ID: "mapped-probe", Kind: AuthFlowEmailOTP}
}

func (m *stubMappedAuthMethod) SecureCookies() bool       { return false }
func (m *stubMappedAuthMethod) ErrorMapper() *ErrorMapper { return m.mapper }

func (m *stubMappedAuthMethod) RegisterRoutes(tk AuthToolkit) {
	tk.Mux.Handle("POST /api/v1/auth/mapped-probe/verify", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tk.Issuer.IssueSession(w, r, identity.ExternalIdentity{
			Issuer:  identity.EmailIssuer,
			Subject: "alice@example.com",
		}, IssueSessionOptions{})
	}))
}

func TestIssueSessionMapsDomainErrorsViaWriteMappedError(t *testing.T) {
	mapper := NewErrorMapper(func(err error) (*httpx.APIError, bool) {
		if errors.Is(err, identity.ErrInvalidExternalIdentity) {
			return httpx.NewAPIError(http.StatusBadRequest, "INVALID_EXTERNAL_IDENTITY", identity.ErrInvalidExternalIdentity.Error()), true
		}
		return nil, false
	})

	tests := []struct {
		name       string
		storeErr   error
		wantStatus int
		wantCode   string
	}{
		{
			name:       "module mapped ErrInvalidExternalIdentity returns 400",
			storeErr:   identity.ErrInvalidExternalIdentity,
			wantStatus: http.StatusBadRequest,
			wantCode:   "INVALID_EXTERNAL_IDENTITY",
		},
		{
			name:       "core mapped ErrInvalidSessionTTL returns 400",
			storeErr:   identity.ErrInvalidSessionTTL,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sessions := &stubSessionStore{err: tt.storeErr}
			srv := New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), Options{
				Authorizer:  identity.NewMapAuthorizer(),
				Sessions:    sessions,
				AuthMethods: []AuthMethod{&stubMappedAuthMethod{mapper: mapper}},
			})
			rec := httptest.NewRecorder()
			srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/mapped-probe/verify", nil))
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"code":"`+tt.wantCode+`"`) {
				t.Errorf("body = %s, want code %s", rec.Body.String(), tt.wantCode)
			}
			if findCookie(rec.Result().Cookies(), SessionCookieName) != nil {
				t.Errorf("unexpected ori_session cookie on %d", tt.wantStatus)
			}
		})
	}
}

func TestAcceptsHTMLAndRegistrationClosedNegotiation(t *testing.T) {
	tests := []struct {
		accepts []string
		want    bool
	}{
		{[]string{"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"}, true},
		{[]string{"TEXT/HTML; q=0.5"}, true},
		{[]string{"application/json"}, false},
		{nil, false},
		{[]string{"text/html;q=0"}, false},
		{[]string{"application/json, text/html;q=0"}, false},
		{[]string{"application/json, text/html; q=0.0"}, false},
		{[]string{"text/html;q=0, text/html;q=0.8"}, true},
		{[]string{"application/json", "text/html;q=0.9"}, true},
		{[]string{"application/json", "text/html;q=0"}, false},
		{[]string{"text/html;q=0", "text/html;q=0.5"}, true},
	}
	for _, tc := range tests {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback", nil)
		for _, v := range tc.accepts {
			req.Header.Add("Accept", v)
		}
		if got := AcceptsHTML(req); got != tc.want {
			t.Errorf("AcceptsHTML(%q) = %v, want %v", tc.accepts, got, tc.want)
		}
	}

	// IssueSession 在注册关闭且 Accept 含 text/html;q=0 时必须返回 403 JSON 而非 302 重定向。
	sessions := &stubSessionStore{err: identity.ErrRegistrationClosed}
	srv := New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), Options{
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sessions,
		AuthMethods: []AuthMethod{&stubRedirectIssueMethod{
			providerID: "oidc",
		}},
	})
	h := srv.Routes()

	qZeroReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/redirect-probe/callback", nil)
	qZeroReq.Header.Set("Accept", "application/json, text/html;q=0")
	qZeroRec := httptest.NewRecorder()
	h.ServeHTTP(qZeroRec, qZeroReq)
	if qZeroRec.Code != http.StatusForbidden || !strings.Contains(qZeroRec.Body.String(), `"code":"`+CodeRegistrationClosed+`"`) {
		t.Fatalf("q=0 registration closed = %d body=%s, want 403 REGISTRATION_CLOSED", qZeroRec.Code, qZeroRec.Body.String())
	}

	htmlReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/redirect-probe/callback", nil)
	htmlReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	htmlRec := httptest.NewRecorder()
	h.ServeHTTP(htmlRec, htmlReq)
	if htmlRec.Code != http.StatusFound || !strings.Contains(htmlRec.Header().Get("Location"), "auth_error=registration_closed") {
		t.Fatalf("text/html registration closed = %d loc=%q, want 302 registration_closed", htmlRec.Code, htmlRec.Header().Get("Location"))
	}
}

type stubRedirectIssueMethod struct {
	providerID string
}

func (m *stubRedirectIssueMethod) Descriptor() AuthMethodDescriptor {
	return AuthMethodDescriptor{ID: "redirect-probe", Kind: AuthFlowRedirect}
}
func (m *stubRedirectIssueMethod) SecureCookies() bool { return false }
func (m *stubRedirectIssueMethod) RegisterRoutes(tk AuthToolkit) {
	tk.Mux.Handle("GET /api/v1/auth/redirect-probe/callback", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tk.Issuer.IssueSession(w, r, identity.ExternalIdentity{
			Issuer:  "https://issuer.example",
			Subject: "sub-1",
		}, IssueSessionOptions{ProviderID: m.providerID})
	}))
}
