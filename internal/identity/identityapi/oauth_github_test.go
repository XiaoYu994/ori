package identityapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/identity/fakegithub"
)

func TestGitHubAuthFlows(t *testing.T) {
	t.Run("standalone github enables /me and logout while leaving oidc 404", func(t *testing.T) {
		sessions := &stubSessionStore{
			infoFn: func(_ context.Context, token string) (identity.SessionInfo, error) {
				return identity.SessionInfo{
					User:      identity.User{ID: 12, Email: "octocat@example.com", Name: "The Octocat"},
					ExpiresAt: time.Now().UTC().Add(time.Hour),
				}, nil
			},
		}
		srv, _ := newGitHubTestServer(t, "http://127.0.0.1:8081/api/v1/auth/github/callback", sessions)
		handler := srv.Routes()

		for _, path := range []string{oidcLoginPath, oidcCallbackPath} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("GET %s without OIDC = %d, want 404", path, rec.Code)
			}
		}

		// 只配 GitHub 时登出与 /me 照常启用。
		token, _, err := identity.SessionToken.Generate()
		if err != nil {
			t.Fatalf("SessionToken.Generate: %v", err)
		}
		meRec := httptest.NewRecorder()
		meReq := httptest.NewRequest(http.MethodGet, mePath, nil)
		meReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: token})
		handler.ServeHTTP(meRec, meReq)
		if meRec.Code != http.StatusOK {
			t.Fatalf("GET /me = %d, want 200, body = %s", meRec.Code, meRec.Body.String())
		}

		logoutRec := httptest.NewRecorder()
		logoutReq := httptest.NewRequest(http.MethodPost, authLogoutPath, nil)
		logoutReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: token})
		handler.ServeHTTP(logoutRec, logoutReq)
		if logoutRec.Code != http.StatusNoContent {
			t.Fatalf("POST /logout = %d, want 204", logoutRec.Code)
		}
	})

	t.Run("login redirect sets ori_github_flow cookie without nonce", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			redirectURL string
			wantSecure  bool
		}{
			{name: "http", redirectURL: "http://127.0.0.1:8081/api/v1/auth/github/callback", wantSecure: false},
			{name: "https", redirectURL: "https://console.example.com/api/v1/auth/github/callback", wantSecure: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, fake := newGitHubTestServer(t, tc.redirectURL, &stubSessionStore{})
				rec := httptest.NewRecorder()
				srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, githubLoginPath, nil))
				if rec.Code != http.StatusFound {
					t.Fatalf("status = %d, want 302", rec.Code)
				}
				loc, err := url.Parse(rec.Header().Get("Location"))
				if err != nil {
					t.Fatalf("parse Location: %v", err)
				}
				if !strings.HasPrefix(loc.String(), fake.AuthURL()+"?") {
					t.Fatalf("Location = %q, want prefix %q", loc.String(), fake.AuthURL()+"?")
				}
				q := loc.Query()
				if q.Get("client_id") != "gh-console" || q.Get("redirect_uri") != tc.redirectURL || q.Get("scope") != "read:user user:email" ||
					q.Get("state") == "" || q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" || q.Has("nonce") {
					t.Fatalf("github authorize query = %v", q)
				}
				flowCookie := findCookie(rec.Result().Cookies(), githubFlowCookieName)
				if flowCookie == nil || !flowCookie.HttpOnly || flowCookie.SameSite != http.SameSiteLaxMode ||
					flowCookie.Path != githubCallbackPath || flowCookie.MaxAge != int(flowCookieTTL/time.Second) || flowCookie.Secure != tc.wantSecure {
					t.Fatalf("flowCookie = %+v, want HttpOnly/Lax/Path=%s/MaxAge=600/Secure=%v", flowCookie, githubCallbackPath, tc.wantSecure)
				}
			})
		}
	})

	t.Run("callback success creates session and clears flow cookie", func(t *testing.T) {
		sessions := &stubSessionStore{}
		reg := newTestRegistry()
		srv, fake := newGitHubTestServerWithRegistry(t, "https://console.example.com/api/v1/auth/github/callback", sessions, reg)
		fake.SetUser(fakegithub.User{
			ID:     202601,
			Login:  "octo-dev",
			Name:   "Octo Dev",
			Emails: []fakegithub.Email{{Email: "octo@example.com", Primary: true, Verified: true}},
		})
		handler := srv.Routes()

		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, githubLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), githubFlowCookieName)
		cbURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))

		// 验证 HEAD 回调返回 405 且不消费一次性流程。
		headReq := httptest.NewRequest(http.MethodHead, cbURL.RequestURI(), nil)
		headReq.AddCookie(flowCookie)
		headRec := httptest.NewRecorder()
		handler.ServeHTTP(headRec, headReq)
		if headRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("HEAD callback = %d, want 405", headRec.Code)
		}

		cbReq := httptest.NewRequest(http.MethodGet, cbURL.RequestURI(), nil)
		cbReq.AddCookie(flowCookie)
		cbRec := httptest.NewRecorder()
		handler.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusOK {
			t.Fatalf("GET callback = %d, want 200, body = %s", cbRec.Code, cbRec.Body.String())
		}
		wantID := identity.ExternalIdentity{
			Issuer:        identity.GitHubIssuer,
			Subject:       "202601",
			Email:         "octo@example.com",
			EmailVerified: true,
			Name:          "Octo Dev",
		}
		if sessions.calls != 1 || sessions.lastID != wantID {
			t.Fatalf("sessions calls=%d lastID=%+v, want %+v", sessions.calls, sessions.lastID, wantID)
		}
		sessCookie := findCookie(cbRec.Result().Cookies(), console.SessionCookieName)
		if sessCookie == nil || !identity.SessionToken.Valid(sessCookie.Value) || !sessCookie.Secure {
			t.Fatalf("sessCookie = %+v, want valid Secure session cookie", sessCookie)
		}
		clearedFlow := findCookie(cbRec.Result().Cookies(), githubFlowCookieName)
		if clearedFlow == nil || clearedFlow.MaxAge >= 0 || clearedFlow.Path != githubCallbackPath {
			t.Fatalf("clearedFlow = %+v, want deleted cookie", clearedFlow)
		}
		if got := httpRequestCount(t, reg, "GET "+githubLoginPath, http.MethodGet, http.StatusFound); got != 1 {
			t.Errorf("github login metric = %v, want 1", got)
		}
		if got := httpRequestCount(t, reg, "GET "+githubCallbackPath, http.MethodGet, http.StatusOK); got != 1 {
			t.Errorf("github callback metric = %v, want 1", got)
		}
	})

	t.Run("cross provider flow cookie replay is rejected without clearing", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, _, _ := newDualAuthTestServer(t, sessions)
		handler := srv.Routes()

		oidcLoginRec := httptest.NewRecorder()
		handler.ServeHTTP(oidcLoginRec, httptest.NewRequest(http.MethodGet, oidcLoginPath, nil))
		oidcCookie := findCookie(oidcLoginRec.Result().Cookies(), oidcFlowCookieName)
		oidcLoc, _ := url.Parse(oidcLoginRec.Header().Get("Location"))

		ghLoginRec := httptest.NewRecorder()
		handler.ServeHTTP(ghLoginRec, httptest.NewRequest(http.MethodGet, githubLoginPath, nil))
		ghCookie := findCookie(ghLoginRec.Result().Cookies(), githubFlowCookieName)
		ghLoc, _ := url.Parse(ghLoginRec.Header().Get("Location"))

		// OIDC Cookie 重放进 GitHub 回调：即使两者 secret 相同，purpose 前缀不同也会拒绝。
		reqToGH := httptest.NewRequest(http.MethodGet, githubCallbackPath+"?code=abc&state="+url.QueryEscape(oidcLoc.Query().Get("state")), nil)
		reqToGH.AddCookie(&http.Cookie{Name: githubFlowCookieName, Value: oidcCookie.Value})
		recToGH := httptest.NewRecorder()
		handler.ServeHTTP(recToGH, reqToGH)
		if recToGH.Code != http.StatusBadRequest {
			t.Fatalf("OIDC cookie on GitHub callback = %d, want 400", recToGH.Code)
		}
		if cleared := findCookie(recToGH.Result().Cookies(), githubFlowCookieName); cleared != nil {
			t.Fatalf("OIDC cookie replay unexpectedly cleared GitHub flow cookie: %+v", cleared)
		}

		// GitHub Cookie 重放进 OIDC 回调：既过不了 HMAC 校验，也缺 nonce。
		reqToOIDC := httptest.NewRequest(http.MethodGet, oidcCallbackPath+"?code=abc&state="+url.QueryEscape(ghLoc.Query().Get("state")), nil)
		reqToOIDC.AddCookie(&http.Cookie{Name: oidcFlowCookieName, Value: ghCookie.Value})
		recToOIDC := httptest.NewRecorder()
		handler.ServeHTTP(recToOIDC, reqToOIDC)
		if recToOIDC.Code != http.StatusBadRequest {
			t.Fatalf("GitHub cookie on OIDC callback = %d, want 400", recToOIDC.Code)
		}
		if cleared := findCookie(recToOIDC.Result().Cookies(), oidcFlowCookieName); cleared != nil {
			t.Fatalf("GitHub cookie replay unexpectedly cleared OIDC flow cookie: %+v", cleared)
		}
		if sessions.calls != 0 {
			t.Fatalf("sessions.calls = %d, want 0", sessions.calls)
		}
	})

	t.Run("error mappings and state mismatch preserve flow cookie", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv, fake := newGitHubTestServer(t, "http://127.0.0.1:8081/api/v1/auth/github/callback", sessions)
		handler := srv.Routes()

		// state 不符返回 400 且不删除正在进行的流程 Cookie。
		loginRec := httptest.NewRecorder()
		handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, githubLoginPath, nil))
		flowCookie := findCookie(loginRec.Result().Cookies(), githubFlowCookieName)
		cbURL := runAuthorizeAtFake(t, loginRec.Header().Get("Location"))

		badStateReq := httptest.NewRequest(http.MethodGet, githubCallbackPath+"?code=abc&state=wrong", nil)
		badStateReq.AddCookie(flowCookie)
		badStateRec := httptest.NewRecorder()
		handler.ServeHTTP(badStateRec, badStateReq)
		if badStateRec.Code != http.StatusBadRequest || findCookie(badStateRec.Result().Cookies(), githubFlowCookieName) != nil {
			t.Fatalf("state mismatch = %d, cookies = %+v", badStateRec.Code, badStateRec.Result().Cookies())
		}

		// 紧接着同一份有效回调仍然能成功。
		okReq := httptest.NewRequest(http.MethodGet, cbURL.RequestURI(), nil)
		okReq.AddCookie(flowCookie)
		okRec := httptest.NewRecorder()
		handler.ServeHTTP(okRec, okReq)
		if okRec.Code != http.StatusOK {
			t.Fatalf("valid callback after mismatch = %d, want 200", okRec.Code)
		}

		errorCases := []struct {
			name       string
			tamper     fakegithub.Tamper
			query      func(state string) string
			wantStatus int
		}{
			{
				name: "provider error param returns 401",
				query: func(state string) string {
					return fmt.Sprintf("%s?error=access_denied&state=%s", githubCallbackPath, url.QueryEscape(state))
				},
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "missing code returns 400",
				query:      func(state string) string { return githubCallbackPath + "?state=" + url.QueryEscape(state) },
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "bad_verification_code returns 401",
				tamper:     fakegithub.Tamper{TokenError: "bad_verification_code"},
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "incorrect_client_credentials returns 502",
				tamper:     fakegithub.Tamper{TokenError: "incorrect_client_credentials"},
				wantStatus: http.StatusBadGateway,
			},
			{
				name:       "user api 500 returns 502",
				tamper:     fakegithub.Tamper{UserStatus: http.StatusInternalServerError},
				wantStatus: http.StatusBadGateway,
			},
		}
		for _, tc := range errorCases {
			t.Run(tc.name, func(t *testing.T) {
				fake.SetTamper(tc.tamper)
				t.Cleanup(func() { fake.SetTamper(fakegithub.Tamper{}) })

				lRec := httptest.NewRecorder()
				handler.ServeHTTP(lRec, httptest.NewRequest(http.MethodGet, githubLoginPath, nil))
				fCookie := findCookie(lRec.Result().Cookies(), githubFlowCookieName)
				loc, _ := url.Parse(lRec.Header().Get("Location"))

				var reqURI string
				if tc.query != nil {
					reqURI = tc.query(loc.Query().Get("state"))
				} else {
					reqURI = runAuthorizeAtFake(t, loc.String()).RequestURI()
				}
				cReq := httptest.NewRequest(http.MethodGet, reqURI, nil)
				cReq.AddCookie(fCookie)
				cRec := httptest.NewRecorder()
				handler.ServeHTTP(cRec, cReq)
				if cRec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d, body = %s", cRec.Code, tc.wantStatus, cRec.Body.String())
				}
			})
		}
	})
}

type deadlineSpyOAuthClient struct {
	spyOAuthClient
	onExchange func(ctx context.Context)
}

func (c *deadlineSpyOAuthClient) Exchange(ctx context.Context, code, codeVerifier, expectedNonce string) (identity.ExternalIdentity, error) {
	if c.onExchange != nil {
		c.onExchange(ctx)
	}
	return c.spyOAuthClient.Exchange(ctx, code, codeVerifier, expectedNonce)
}

func TestGitHubCallbackUsesIndependentRouteTimeout(t *testing.T) {
	tests := []struct {
		name           string
		requestTimeout time.Duration
		wantMin        time.Duration
		wantMax        time.Duration
	}{
		{
			name:           "global 5s request_timeout does not clip callback below oauthCallbackTimeout",
			requestTimeout: 5 * time.Second,
			wantMin:        oauthCallbackTimeout - time.Second,
			wantMax:        oauthCallbackTimeout + time.Second,
		},
		{
			name:           "larger global request_timeout is preserved",
			requestTimeout: 25 * time.Second,
			wantMin:        24 * time.Second,
			wantMax:        26 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var observedRemaining time.Duration
			client := &deadlineSpyOAuthClient{
				spyOAuthClient: spyOAuthClient{
					authURL: "https://github.com/login/oauth/authorize",
					exchangeID: identity.ExternalIdentity{
						Issuer:        identity.GitHubIssuer,
						Subject:       "42",
						Email:         "octo@example.com",
						EmailVerified: true,
						Name:          "Octo",
					},
				},
				onExchange: func(ctx context.Context) {
					dl, ok := ctx.Deadline()
					if !ok {
						t.Error("callback context missing deadline")
					}
					observedRemaining = time.Until(dl)
				},
			}
			method := mustOAuthMethod(t, "github", client)
			srv := console.New(selfServiceLogger(), tc.requestTimeout, newTestRegistry(), console.Options{
				Sessions:    &stubSessionStore{},
				AuthMethods: []console.AuthMethod{method},
			})
			handler := srv.Routes()

			loginRec := httptest.NewRecorder()
			handler.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, githubLoginPath, nil))
			if loginRec.Code != http.StatusFound {
				t.Fatalf("GET login = %d, want 302", loginRec.Code)
			}
			flowCookie := findCookie(loginRec.Result().Cookies(), githubFlowCookieName)
			loc, err := url.Parse(loginRec.Header().Get("Location"))
			if err != nil {
				t.Fatalf("parse login Location: %v", err)
			}

			cbReq := httptest.NewRequest(http.MethodGet, githubCallbackPath+"?code=abc&state="+url.QueryEscape(loc.Query().Get("state")), nil)
			cbReq.AddCookie(flowCookie)
			cbRec := httptest.NewRecorder()
			handler.ServeHTTP(cbRec, cbReq)
			if cbRec.Code != http.StatusOK {
				t.Fatalf("GET callback = %d, want 200, body = %s", cbRec.Code, cbRec.Body.String())
			}
			if observedRemaining < tc.wantMin || observedRemaining > tc.wantMax {
				t.Fatalf("callback remaining deadline = %s, want within [%s, %s]", observedRemaining, tc.wantMin, tc.wantMax)
			}
		})
	}
}
