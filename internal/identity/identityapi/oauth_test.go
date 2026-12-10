package identityapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"ori/internal/identity/fakeoidc"
	"ori/internal/identity/oauth"
	"ori/internal/platform/logx"
)

func TestOIDCRoutesDisabledWhenUnconfigured(t *testing.T) {
	srv := newTestServer()
	handler := srv.Routes()

	routes := []struct {
		method string
		path   string
	}{
		{method: http.MethodGet, path: oidcLoginPath},
		{method: http.MethodGet, path: oidcCallbackPath},
		{method: http.MethodGet, path: githubLoginPath},
		{method: http.MethodGet, path: githubCallbackPath},
		{method: http.MethodPost, path: authLogoutPath},
		{method: http.MethodGet, path: mePath},
	}
	for _, rt := range routes {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s without OIDC = %d, want 404", rt.method, rt.path, rec.Code)
		}
	}
}

func TestOIDCLoginRedirectAndFlowCookie(t *testing.T) {
	tests := []struct {
		name        string
		redirectURL string
		wantSecure  bool
	}{
		{name: "http local", redirectURL: "http://127.0.0.1:8081/api/v1/auth/oidc/callback", wantSecure: false},
		{name: "https prod", redirectURL: "https://console.example.com/api/v1/auth/oidc/callback", wantSecure: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, fake := newOIDCTestServer(t, tt.redirectURL, &stubSessionStore{})
			handler := srv.Routes()

			rec1 := httptest.NewRecorder()
			handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
			if rec1.Code != http.StatusFound {
				t.Fatalf("login status = %d, want 302, body = %s", rec1.Code, rec1.Body.String())
			}
			if got := rec1.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}

			loc1, err := url.Parse(rec1.Header().Get("Location"))
			if err != nil {
				t.Fatalf("parse Location: %v", err)
			}
			if !strings.HasPrefix(loc1.String(), fake.URL()+"/authorize?") {
				t.Fatalf("Location = %q, want prefix %q", loc1.String(), fake.URL()+"/authorize?")
			}
			q1 := loc1.Query()
			if q1.Get("response_type") != "code" ||
				q1.Get("client_id") != "ori-console" ||
				q1.Get("redirect_uri") != tt.redirectURL ||
				!strings.Contains(q1.Get("scope"), "openid") ||
				q1.Get("state") == "" ||
				q1.Get("nonce") == "" ||
				q1.Get("code_challenge") == "" ||
				q1.Get("code_challenge_method") != "S256" {
				t.Fatalf("authorize query = %v, missing required OIDC/PKCE params", q1)
			}

			flowCookie := findCookie(rec1.Result().Cookies(), oidcFlowCookieName)
			if flowCookie == nil {
				t.Fatal("missing flow cookie")
			}
			if !flowCookie.HttpOnly || flowCookie.SameSite != http.SameSiteLaxMode || flowCookie.Path != oidcCallbackPath || flowCookie.MaxAge != int(flowCookieTTL/time.Second) || flowCookie.Secure != tt.wantSecure {
				t.Errorf("flow cookie = %+v, want HttpOnly/Lax/Path=%s/MaxAge=%d/Secure=%v",
					flowCookie, oidcCallbackPath, int(flowCookieTTL/time.Second), tt.wantSecure)
			}

			// 连续两次登录必须生成不同的 state、nonce 和 code_challenge。
			rec2 := httptest.NewRecorder()
			handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
			loc2, err := url.Parse(rec2.Header().Get("Location"))
			if err != nil {
				t.Fatalf("parse second Location: %v", err)
			}
			q2 := loc2.Query()
			if q2.Get("state") == q1.Get("state") || q2.Get("nonce") == q1.Get("nonce") || q2.Get("code_challenge") == q1.Get("code_challenge") {
				t.Fatal("second login reused state, nonce, or code_challenge")
			}
		})
	}
}

func TestOIDCCallbackSuccessCreatesSessionAndClearsFlowCookie(t *testing.T) {
	sessions := &stubSessionStore{}
	const redirectURL = "https://console.example.com/api/v1/auth/oidc/callback"
	reg := newTestRegistry()
	srv, fake := newOIDCTestServerWithRegistry(t, redirectURL, sessions, reg)
	handler := srv.Routes()

	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
	if loginRec.Code != http.StatusFound {
		t.Fatalf("login status = %d, want 302", loginRec.Code)
	}
	flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
	if flowCookie == nil {
		t.Fatal("missing flow cookie")
	}

	callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))
	cbReq := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
	cbReq.AddCookie(flowCookie)
	cbRec := httptest.NewRecorder()
	handler.ServeHTTP(cbRec, cbReq)

	if cbRec.Code != http.StatusOK {
		t.Fatalf("callback status = %d, want 200, body = %s", cbRec.Code, cbRec.Body.String())
	}
	if got := cbRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if sessions.calls != 1 {
		t.Fatalf("CreateSessionForIdentity calls = %d, want 1", sessions.calls)
	}
	wantID := identity.ExternalIdentity{
		Issuer:        fake.URL(),
		Subject:       "08a8684b-db88-4b73-90a9-3cd1661f5466",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice",
	}
	if sessions.lastID != wantID {
		t.Errorf("created session identity = %+v, want %+v", sessions.lastID, wantID)
	}
	if sessions.lastTTL != 24*time.Hour {
		t.Errorf("session ttl = %v, want 24h", sessions.lastTTL)
	}

	cookies := cbRec.Result().Cookies()
	sessCookie := findCookie(cookies, console.SessionCookieName)
	if sessCookie == nil {
		t.Fatal("missing session cookie")
	}
	if !identity.SessionToken.Valid(sessCookie.Value) {
		t.Errorf("session cookie value %q is not a valid session token", sessCookie.Value)
	}
	wantMaxAge := int((24 * time.Hour) / time.Second)
	if !sessCookie.HttpOnly || !sessCookie.Secure || sessCookie.SameSite != http.SameSiteLaxMode || sessCookie.Path != "/api/" || sessCookie.MaxAge != wantMaxAge {
		t.Errorf("session cookie = %+v, want HttpOnly/Secure/Lax/Path=/api//MaxAge=%d", sessCookie, wantMaxAge)
	}

	clearedFlow := findCookie(cookies, oidcFlowCookieName)
	if clearedFlow == nil || clearedFlow.MaxAge >= 0 || clearedFlow.Value != "" || clearedFlow.Path != oidcCallbackPath {
		t.Errorf("flow cookie after callback = %+v, want deleted cookie", clearedFlow)
	}

	var resp loginResponse
	if err := json.Unmarshal(cbRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode callback response: %v", err)
	}
	if resp.User.ID != 100 || resp.User.Email != "alice@example.com" || resp.User.Name != "Alice" || resp.ExpiresAt.IsZero() {
		t.Errorf("callback response = %+v", resp)
	}
	// 会话明文只能进 HttpOnly Cookie，绝不能出现在响应体里。
	if strings.Contains(cbRec.Body.String(), sessCookie.Value) {
		t.Error("callback response body leaked plaintext session token")
	}

	// 验证 HTTP 指标记录了正确的路由模式。
	if got := httpRequestCount(t, reg, "GET "+oidcLoginPath, http.MethodGet, http.StatusFound); got != 1 {
		t.Errorf("login metric = %v, want 1", got)
	}
	if got := httpRequestCount(t, reg, "GET "+oidcCallbackPath, http.MethodGet, http.StatusOK); got != 1 {
		t.Errorf("callback metric = %v, want 1", got)
	}
}

func TestOIDCCallbackRejectsTamperedAndInvalidFlows(t *testing.T) {
	tamperTests := []struct {
		name       string
		tamper     fakeoidc.Tamper
		wantStatus int
		wantClear  bool
	}{
		{name: "state mismatch", tamper: fakeoidc.Tamper{State: "tampered-state"}, wantStatus: http.StatusBadRequest},
		{name: "expired authorization code", tamper: fakeoidc.Tamper{CodeExpired: true}, wantStatus: http.StatusUnauthorized, wantClear: true},
		{name: "wrong signature", tamper: fakeoidc.Tamper{WrongSignature: true}, wantStatus: http.StatusUnauthorized, wantClear: true},
		{name: "wrong audience", tamper: fakeoidc.Tamper{Audience: "other-client"}, wantStatus: http.StatusUnauthorized, wantClear: true},
		{name: "wrong issuer", tamper: fakeoidc.Tamper{Issuer: "https://evil.example.com"}, wantStatus: http.StatusUnauthorized, wantClear: true},
		{name: "expired id token", tamper: fakeoidc.Tamper{ExpiredIDToken: true}, wantStatus: http.StatusUnauthorized, wantClear: true},
		{name: "nonce mismatch", tamper: fakeoidc.Tamper{Nonce: "wrong-nonce"}, wantStatus: http.StatusUnauthorized, wantClear: true},
	}

	for _, tt := range tamperTests {
		t.Run(tt.name, func(t *testing.T) {
			sessions := &stubSessionStore{}
			srv, fake := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
			fake.SetTamper(tt.tamper)
			handler := srv.Routes()

			loginRec := httptest.NewRecorder()
			handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
			flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
			if flowCookie == nil {
				t.Fatal("missing flow cookie")
			}

			callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))
			cbReq := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
			cbReq.AddCookie(flowCookie)
			cbRec := httptest.NewRecorder()
			handler.ServeHTTP(cbRec, cbReq)

			if cbRec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", cbRec.Code, tt.wantStatus, cbRec.Body.String())
			}
			if sessions.calls != 0 {
				t.Errorf("CreateSessionForIdentity calls = %d, want 0", sessions.calls)
			}
			if sessCookie := findCookie(cbRec.Result().Cookies(), console.SessionCookieName); sessCookie != nil {
				t.Errorf("unexpected session cookie set on failure: %+v", sessCookie)
			}
			cleared := findCookie(cbRec.Result().Cookies(), oidcFlowCookieName)
			if tt.wantClear {
				if cleared == nil || cleared.MaxAge >= 0 {
					t.Errorf("flow cookie = %+v, want cleared", cleared)
				}
			} else if cleared != nil {
				t.Errorf("flow cookie = %+v, want left untouched", cleared)
			}
		})
	}
}

func TestOIDCCallbackEdgeCases(t *testing.T) {
	t.Run("missing flow cookie returns 400", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=abc&state=xyz", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
		}
		if sessions.calls != 0 {
			t.Errorf("sessions.calls = %d, want 0", sessions.calls)
		}
		if cleared := findCookie(rec.Result().Cookies(), oidcFlowCookieName); cleared != nil {
			t.Errorf("missing cookie still wrote Set-Cookie: %+v", cleared)
		}
	})

	t.Run("malformed flow cookie returns 400", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		req := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=abc&state=xyz", nil)
		req.AddCookie(&http.Cookie{Name: oidcFlowCookieName, Value: "not-valid-base64!!!"})
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		if sessions.calls != 0 {
			t.Errorf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("expired flow cookie returns 400", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _, method := newOIDCTestServerWithMethod(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions, newTestRegistry())
		now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
		method.now = func() time.Time { return now }
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))

		// 刚好到 10 分钟过期界限。
		method.now = func() time.Time { return now.Add(flowCookieTTL) }
		cbReq := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		cbReq.AddCookie(flowCookie)
		cbRec := httptest.NewRecorder()
		handler.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body = %s", cbRec.Code, cbRec.Body.String())
		}
		if sessions.calls != 0 {
			t.Errorf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("provider error parameter returns 401", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		loc, _ := url.Parse(loginRec.Header().Get("Location"))
		state := loc.Query().Get("state")

		cbReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("%s?error=access_denied&state=%s", oidcCallbackPath, url.QueryEscape(state)), nil)
		cbReq.AddCookie(flowCookie)
		cbRec := httptest.NewRecorder()
		handler.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401, body = %s", cbRec.Code, cbRec.Body.String())
		}
		if sessions.calls != 0 {
			t.Errorf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("missing code returns 400", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		loc, _ := url.Parse(loginRec.Header().Get("Location"))
		state := loc.Query().Get("state")

		cbReq := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?state="+url.QueryEscape(state), nil)
		cbReq.AddCookie(flowCookie)
		cbRec := httptest.NewRecorder()
		handler.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400, body = %s", cbRec.Code, cbRec.Body.String())
		}
		if sessions.calls != 0 {
			t.Errorf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("HEAD on callback returns 405 without consuming session", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))

		headReq := httptest.NewRequest(http.MethodHead, callbackURL.RequestURI(), nil)
		headReq.AddCookie(flowCookie)
		headRec := httptest.NewRecorder()
		handler.ServeHTTP(headRec, headReq)
		if headRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("HEAD status = %d, want 405", headRec.Code)
		}
		if sessions.calls != 0 {
			t.Fatalf("sessions.calls after HEAD = %d, want 0", sessions.calls)
		}

		// 原来的授权码和流程 Cookie 未被 HEAD 消费，紧接着的 GET 仍应成功。
		getReq := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		getReq.AddCookie(flowCookie)
		getRec := httptest.NewRecorder()
		handler.ServeHTTP(getRec, getReq)
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET after HEAD status = %d, want 200, body = %s", getRec.Code, getRec.Body.String())
		}
	})

	t.Run("replaying same callback fails with 401", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))

		cb1 := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		cb1.AddCookie(flowCookie)
		rec1 := httptest.NewRecorder()
		handler.ServeHTTP(rec1, cb1)
		if rec1.Code != http.StatusOK {
			t.Fatalf("first callback = %d, want 200", rec1.Code)
		}

		// 即使客户端强行重放旧流程 Cookie 和授权码，令牌端点的授权码也已消费。
		cb2 := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		cb2.AddCookie(flowCookie)
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, cb2)
		if rec2.Code != http.StatusUnauthorized {
			t.Fatalf("replayed callback = %d, want 401, body = %s", rec2.Code, rec2.Body.String())
		}
		if sessions.calls != 1 {
			t.Errorf("sessions.calls = %d, want 1", sessions.calls)
		}
	})

	t.Run("nil session creator fails closed with 500", func(t *testing.T) {
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", nil)
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=abc&state=xyz", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
	})

	t.Run("session store error returns 500 without cookie", func(t *testing.T) {
		sessions := &stubSessionStore{err: errors.New("db down")}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))

		cbReq := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		cbReq.AddCookie(flowCookie)
		cbRec := httptest.NewRecorder()
		handler.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500, body = %s", cbRec.Code, cbRec.Body.String())
		}
		if sessCookie := findCookie(cbRec.Result().Cookies(), console.SessionCookieName); sessCookie != nil {
			t.Errorf("unexpected session cookie set on store error: %+v", sessCookie)
		}
	})

	t.Run("state mismatch does not burn the in-progress login", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))

		bad := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=abc&state=not-this-login", nil)
		bad.AddCookie(flowCookie)
		badRec := httptest.NewRecorder()
		handler.ServeHTTP(badRec, bad)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("mismatch status = %d, want 400", badRec.Code)
		}
		if cleared := findCookie(badRec.Result().Cookies(), oidcFlowCookieName); cleared != nil {
			t.Fatalf("mismatch cleared flow cookie: %+v", cleared)
		}

		good := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		good.AddCookie(flowCookie)
		goodRec := httptest.NewRecorder()
		handler.ServeHTTP(goodRec, good)
		if goodRec.Code != http.StatusOK {
			t.Fatalf("callback after mismatch = %d, want 200, body = %s", goodRec.Code, goodRec.Body.String())
		}
	})

	t.Run("forged flow cookie is rejected and does not replace the real one", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))

		forged := *flowCookie
		forged.Value = "x" + forged.Value
		bad := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		bad.AddCookie(&forged)
		badRec := httptest.NewRecorder()
		handler.ServeHTTP(badRec, bad)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("forged status = %d, want 400, body = %s", badRec.Code, badRec.Body.String())
		}
		if cleared := findCookie(badRec.Result().Cookies(), oidcFlowCookieName); cleared != nil {
			t.Fatalf("forged cookie cleared flow cookie: %+v", cleared)
		}

		good := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		good.AddCookie(flowCookie)
		goodRec := httptest.NewRecorder()
		handler.ServeHTTP(goodRec, good)
		if goodRec.Code != http.StatusOK {
			t.Fatalf("callback after forged cookie = %d, want 200, body = %s", goodRec.Code, goodRec.Body.String())
		}
	})

	t.Run("jwks failure returns 502", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, fake := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))
		fake.SetTamper(fakeoidc.Tamper{JWKSFailure: true})

		cbReq := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		cbReq.AddCookie(flowCookie)
		cbRec := httptest.NewRecorder()
		handler.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body = %s", cbRec.Code, cbRec.Body.String())
		}
		if !strings.Contains(cbRec.Body.String(), `"message":"identity provider unavailable"`) {
			t.Errorf("502 body = %s, want sanitized message without upstream details", cbRec.Body.String())
		}
		if sessions.calls != 0 {
			t.Errorf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("duplicate flow cookies rejected with 400 without clearing cookie or calling exchange", func(t *testing.T) {
		client := &spyOAuthClient{
			authURL: "https://idp.example/auth",
			exchangeID: identity.ExternalIdentity{
				Issuer:        "https://idp.example",
				Subject:       "sub-1",
				Email:         "alice@example.com",
				EmailVerified: true,
			},
		}
		sessions := &stubSessionStore{}
		srv := console.New(selfServiceLogger(), 2*time.Second, newTestRegistry(), console.Options{
			Authorizer:  identity.NewMapAuthorizer(),
			Sessions:    sessions,
			AuthMethods: []console.AuthMethod{mustOAuthMethod(t, "oidc", client)},
		})
		h := srv.Routes()

		loginRec := httptest.NewRecorder()
		h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		if flowCookie == nil {
			t.Fatal("missing flow cookie")
		}
		loc, _ := url.Parse(loginRec.Header().Get("Location"))
		state := loc.Query().Get("state")

		cbReq := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=ok&state="+url.QueryEscape(state), nil)
		cbReq.AddCookie(flowCookie)
		cbReq.AddCookie(&http.Cookie{Name: oidcFlowCookieName, Value: "second-cookie-value"})
		cbRec := httptest.NewRecorder()
		h.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusBadRequest {
			t.Fatalf("duplicate flow cookie status = %d %s, want 400", cbRec.Code, cbRec.Body.String())
		}
		if cleared := findCookie(cbRec.Result().Cookies(), oidcFlowCookieName); cleared != nil {
			t.Fatalf("duplicate flow cookie unexpectedly cleared cookie: %+v", cleared)
		}
		if client.exchangeCalls != 0 || sessions.calls != 0 {
			t.Fatalf("duplicate flow cookie side effects: exchange=%d sessions=%d, want 0/0", client.exchangeCalls, sessions.calls)
		}
	})

	t.Run("exchange errors route through WriteMappedError without leaking upstream details", func(t *testing.T) {
		cases := []struct {
			name        string
			exchangeErr error
			wantStatus  int
			wantCode    string
			forbidText  string
		}{
			{
				name:        "wrapped provider unavailable hides internal host",
				exchangeErr: fmt.Errorf("%w: dial tcp 10.2.3.4:443: secret-internal-host refused", identity.ErrProviderUnavailable),
				wantStatus:  http.StatusBadGateway,
				wantCode:    CodeProviderUnavailable,
				forbidText:  "secret-internal-host",
			},
			{
				name:        "context deadline exceeded returns 504",
				exchangeErr: fmt.Errorf("%w: %w", identity.ErrProviderUnavailable, context.DeadlineExceeded),
				wantStatus:  http.StatusGatewayTimeout,
				wantCode:    console.CodeRequestTimeout,
			},
			{
				name:        "nonce mismatch returns 401",
				exchangeErr: fmt.Errorf("verify: %w", identity.ErrNonceMismatch),
				wantStatus:  http.StatusUnauthorized,
				wantCode:    CodeAuthenticationFailed,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client := &spyOAuthClient{
					authURL:     "https://idp.example/auth",
					exchangeErr: tc.exchangeErr,
				}
				sessions := &stubSessionStore{}
				srv := console.New(selfServiceLogger(), 2*time.Second, newTestRegistry(), console.Options{
					Authorizer:  identity.NewMapAuthorizer(),
					Sessions:    sessions,
					AuthMethods: []console.AuthMethod{mustOAuthMethod(t, "oidc", client)},
				})
				h := srv.Routes()

				loginRec := httptest.NewRecorder()
				h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
				flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
				loc, _ := url.Parse(loginRec.Header().Get("Location"))
				state := loc.Query().Get("state")

				cbReq := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=ok&state="+url.QueryEscape(state), nil)
				cbReq.AddCookie(flowCookie)
				cbRec := httptest.NewRecorder()
				h.ServeHTTP(cbRec, cbReq)
				if cbRec.Code != tc.wantStatus {
					t.Fatalf("status = %d %s, want %d", cbRec.Code, cbRec.Body.String(), tc.wantStatus)
				}
				if !strings.Contains(cbRec.Body.String(), `"code":"`+tc.wantCode+`"`) {
					t.Errorf("body = %s, want code %s", cbRec.Body.String(), tc.wantCode)
				}
				if tc.forbidText != "" && strings.Contains(cbRec.Body.String(), tc.forbidText) {
					t.Errorf("body leaked internal details %q: %s", tc.forbidText, cbRec.Body.String())
				}
				if sessions.calls != 0 {
					t.Errorf("sessions.calls = %d, want 0", sessions.calls)
				}
			})
		}
	})
}

type trackingOAuthClient struct {
	selfServiceOIDC
	exchangeCalls int
}

func (c *trackingOAuthClient) Exchange(ctx context.Context, code, codeVerifier, expectedNonce string) (identity.ExternalIdentity, error) {
	c.exchangeCalls++
	return c.selfServiceOIDC.Exchange(ctx, code, codeVerifier, expectedNonce)
}

func TestOAuthAuthMethodIsolatesFlowCookieByID(t *testing.T) {
	if _, err := NewOAuthAuthMethod("OIDC", selfServiceOIDC{}); err == nil {
		t.Error("NewOAuthAuthMethod accepted uppercase id, want error")
	}
	if _, err := NewOAuthAuthMethod("a/b", selfServiceOIDC{}); err == nil {
		t.Error("NewOAuthAuthMethod accepted slash id, want error")
	}
	sharedClient := &trackingOAuthClient{}
	methodA := mustOAuthMethod(t, "oidc-a", sharedClient)
	methodB := mustOAuthMethod(t, "oidc-b", sharedClient)
	sessions := &stubSessionStore{}

	srv := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    sessions,
		AuthMethods: []console.AuthMethod{methodA, methodB},
	})
	h := srv.Routes()

	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc-a/login", nil))
	if loginRec.Code != http.StatusFound {
		t.Fatalf("GET oidc-a/login = %d, want 302", loginRec.Code)
	}
	cookieA := findCookie(loginRec.Result().Cookies(), "ori_oidc-a_flow")
	if cookieA == nil {
		t.Fatal("missing ori_oidc-a_flow cookie")
	}

	replayReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc-b/callback?code=c1&state=any", nil)
	replayReq.AddCookie(&http.Cookie{Name: "ori_oidc-b_flow", Value: cookieA.Value})
	replayRec := httptest.NewRecorder()
	h.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusBadRequest {
		t.Fatalf("replayed callback to oidc-b = %d, want 400", replayRec.Code)
	}
	if sharedClient.exchangeCalls != 0 || sessions.calls != 0 {
		t.Fatalf("unexpected side effects on cross-method cookie replay: exchange=%d sessions=%d", sharedClient.exchangeCalls, sessions.calls)
	}
}

func TestOIDCCallbackBrowserRedirectsErrorsToLogin(t *testing.T) {
	t.Run("missing flow cookie redirects to /login with invalid_state", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)

		req := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=abc&state=xyz", nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)

		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302 (%s)", rec.Code, rec.Body.String())
		}
		loc, err := url.Parse(rec.Header().Get("Location"))
		if err != nil {
			t.Fatalf("parse Location: %v", err)
		}
		if loc.Path != "/login" || loc.Query().Get("auth_error") != "invalid_state" || loc.Query().Get("provider") != "oidc" {
			t.Fatalf("Location = %q, want /login?auth_error=invalid_state&provider=oidc", rec.Header().Get("Location"))
		}
		if sessions.calls != 0 {
			t.Fatalf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("state mismatch redirects without clearing active flow cookie", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		h := srv.Routes()

		loginRec := httptest.NewRecorder()
		h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)

		req := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=abc&state=wrong-state", nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		req.AddCookie(flowCookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", rec.Code)
		}
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if loc.Path != "/login" || loc.Query().Get("auth_error") != "invalid_state" || loc.Query().Get("provider") != "oidc" {
			t.Fatalf("Location = %q, want invalid_state redirect", rec.Header().Get("Location"))
		}
		if cleared := findCookie(rec.Result().Cookies(), oidcFlowCookieName); cleared != nil {
			t.Fatalf("state mismatch unexpectedly cleared flow cookie: %+v", cleared)
		}
		if sessions.calls != 0 {
			t.Fatalf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("provider error preserves return_to in login redirect", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _ := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		h := srv.Routes()

		const returnTo = "/invitations/accept?token=orii_x"
		loginRec := httptest.NewRecorder()
		h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath+"?return_to="+url.QueryEscape(returnTo), nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		locAuth, _ := url.Parse(loginRec.Header().Get("Location"))
		state := locAuth.Query().Get("state")

		cbReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("%s?error=access_denied&state=%s", oidcCallbackPath, url.QueryEscape(state)), nil)
		cbReq.Header.Set("Accept", "text/html,application/xhtml+xml")
		cbReq.AddCookie(flowCookie)
		cbRec := httptest.NewRecorder()
		h.ServeHTTP(cbRec, cbReq)

		if cbRec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", cbRec.Code)
		}
		loc, _ := url.Parse(cbRec.Header().Get("Location"))
		if loc.Path != "/login" || loc.Query().Get("auth_error") != "cancelled" || loc.Query().Get("provider") != "oidc" || loc.Query().Get("return_to") != returnTo {
			t.Fatalf("Location = %q, want cancelled redirect with return_to", cbRec.Header().Get("Location"))
		}
		if sessions.calls != 0 {
			t.Fatalf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("jwks failure redirects browser to /login with provider_unavailable", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, fake := newOIDCTestServer(t, "http://127.0.0.1:8081/api/v1/auth/oidc/callback", sessions)
		h := srv.Routes()

		loginRec := httptest.NewRecorder()
		h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))
		fake.SetTamper(fakeoidc.Tamper{JWKSFailure: true})

		cbReq := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		cbReq.Header.Set("Accept", "text/html,application/xhtml+xml")
		cbReq.AddCookie(flowCookie)
		cbRec := httptest.NewRecorder()
		h.ServeHTTP(cbRec, cbReq)

		if cbRec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", cbRec.Code)
		}
		loc, _ := url.Parse(cbRec.Header().Get("Location"))
		if loc.Path != "/login" || loc.Query().Get("auth_error") != "provider_unavailable" || loc.Query().Get("provider") != "oidc" {
			t.Fatalf("Location = %q, want provider_unavailable redirect", cbRec.Header().Get("Location"))
		}
		if sessions.calls != 0 {
			t.Fatalf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("browser 302 callback failures record err_code and provider in structured logs", func(t *testing.T) {
		fake := fakeoidc.Start(t, "ori-console", "ori-secret")
		const redirectURL = "http://127.0.0.1:8081/api/v1/auth/oidc/callback"
		client, err := oauth.NewOIDCProvider(context.Background(), oauth.OIDCConfig{
			Issuer:       fake.URL(),
			ClientID:     "ori-console",
			ClientSecret: "ori-secret",
			RedirectURL:  redirectURL,
			HTTPClient:   fake.Client(),
		})
		if err != nil {
			t.Fatalf("NewOIDCProvider: %v", err)
		}
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := console.New(logger, 5*time.Second, newTestRegistry(), console.Options{
			Keys:        allowKey{},
			Authorizer:  identity.NewMapAuthorizer(),
			Sessions:    &stubSessionStore{},
			AuthMethods: []console.AuthMethod{mustOAuthMethod(t, "oidc", client)},
		})
		h := srv.Routes()

		// 1. 缺 state cookie 重定向 302 时，访问日志必须记录 err_code=INVALID_LOGIN_STATE。
		badStateReq := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=abc&state=missing", nil)
		badStateReq.Header.Set("Accept", "text/html")
		badStateRec := httptest.NewRecorder()
		h.ServeHTTP(badStateRec, badStateReq)
		if badStateRec.Code != http.StatusFound {
			t.Fatalf("bad state status = %d, want 302", badStateRec.Code)
		}
		var stateEntry map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &stateEntry); err != nil {
			t.Fatalf("decode bad state log: %v\n%s", err, buf.String())
		}
		if stateEntry["err_code"] != CodeInvalidLoginState || stateEntry["provider"] != "oidc" {
			t.Errorf("bad state 302 log = %+v, want err_code=%s provider=oidc", stateEntry, CodeInvalidLoginState)
		}

		// 2. JWKS 故障重定向 302 时，内层 ERROR 日志必须带 provider=oidc 且外层宽日志带 err_code=PROVIDER_UNAVAILABLE。
		buf.Reset()
		loginRec := httptest.NewRecorder()
		h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), oidcFlowCookieName)
		callbackURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))
		buf.Reset()
		fake.SetTamper(fakeoidc.Tamper{JWKSFailure: true})

		cbReq := httptest.NewRequest(http.MethodGet, callbackURL.RequestURI(), nil)
		cbReq.Header.Set("Accept", "text/html")
		cbReq.AddCookie(flowCookie)
		cbRec := httptest.NewRecorder()
		h.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusFound {
			t.Fatalf("jwks failure status = %d, want 302", cbRec.Code)
		}
		var sawProviderErr, sawAccessErrCode bool
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var e map[string]any
			if err := json.Unmarshal(line, &e); err != nil {
				t.Fatalf("decode log: %v\n%s", err, line)
			}
			if e["msg"] == "identity provider unavailable during auth callback" && e["level"] == "ERROR" && e["provider"] == "oidc" {
				sawProviderErr = true
			}
			if e["msg"] == "request" && e["err_code"] == CodeProviderUnavailable {
				sawAccessErrCode = true
			}
		}
		if !sawProviderErr || !sawAccessErrCode {
			t.Errorf("jwks failure logs missing provider or err_code (sawProviderErr=%v sawAccessErrCode=%v):\n%s", sawProviderErr, sawAccessErrCode, buf.String())
		}

		// 3. 外部回调注入超长且含控制字符的 error 参数时，必须截断清洗后再写入 WARN 与访问日志。
		buf.Reset()
		loginRec2 := httptest.NewRecorder()
		h.ServeHTTP(loginRec2, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		flowCookie2 := findCookie(loginRec2.Result().Cookies(), oidcFlowCookieName)
		authLoc, _ := url.Parse(loginRec2.Header().Get("Location"))
		state := authLoc.Query().Get("state")
		buf.Reset()

		hugeErr := "bad\r\nerror\t" + strings.Repeat("A", 200)
		cbQ := url.Values{"state": {state}, "error": {hugeErr}}
		hugeReq := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?"+cbQ.Encode(), nil)
		hugeReq.Header.Set("Accept", "text/html")
		hugeReq.AddCookie(flowCookie2)
		hugeRec := httptest.NewRecorder()
		h.ServeHTTP(hugeRec, hugeReq)
		if hugeRec.Code != http.StatusFound {
			t.Fatalf("huge error callback status = %d, want 302", hugeRec.Code)
		}
		wantSanitized := sanitizeProviderError(hugeErr)
		if len(wantSanitized) != maxProviderErrorLogLen+3 || strings.ContainsAny(wantSanitized, "\r\n\t ") {
			t.Fatalf("sanitizeProviderError = %q (len=%d)", wantSanitized, len(wantSanitized))
		}
		if strings.Contains(buf.String(), strings.Repeat("A", 100)) {
			t.Errorf("oversized untrusted provider_error was not truncated:\n%s", buf.String())
		}
		var sawWarnSanitized, sawAccessSanitized bool
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var e map[string]any
			if err := json.Unmarshal(line, &e); err != nil {
				t.Fatalf("decode log: %v\n%s", err, line)
			}
			if e["msg"] == "identity provider returned error" && e["provider_error"] == wantSanitized {
				sawWarnSanitized = true
			}
			if e["msg"] == "request" && e["provider_error"] == wantSanitized && e["err_code"] == CodeAuthenticationFailed {
				sawAccessSanitized = true
			}
		}
		if !sawWarnSanitized || !sawAccessSanitized {
			t.Errorf("sanitized provider_error missing (warn=%v access=%v):\n%s", sawWarnSanitized, sawAccessSanitized, buf.String())
		}
	})
}
