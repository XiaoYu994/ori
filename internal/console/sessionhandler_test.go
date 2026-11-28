package console

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/identity"
	"ori/internal/tenant"
)

func TestLogout(t *testing.T) {
	validToken := "oris_" + strings.Repeat("12", 32)

	t.Run("revokes session and clears cookie", func(t *testing.T) {
		sessions := &stubSessionStore{}
		reg := newTestRegistry()
		srv := newSessionTestServer(t, true, sessions, reg)
		handler := srv.Routes()

		req := httptest.NewRequest(http.MethodPost, authLogoutPath, nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validToken})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204, body = %s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Errorf("body = %q, want empty", rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if sessions.revokeCalls != 1 || sessions.revokedToken != validToken {
			t.Errorf("revokeCalls=%d token=%q, want 1 / %q", sessions.revokeCalls, sessions.revokedToken, validToken)
		}

		cleared := findCookie(rec.Result().Cookies(), SessionCookieName)
		if cleared == nil || cleared.Value != "" || cleared.MaxAge >= 0 || cleared.Path != "/api/" || !cleared.HttpOnly || !cleared.Secure || cleared.SameSite != http.SameSiteLaxMode {
			t.Errorf("cleared cookie = %+v, want deleted HttpOnly/Secure/Lax/Path=/api/", cleared)
		}
		if got := httpRequestCount(t, reg, "POST "+authLogoutPath, http.MethodPost, http.StatusNoContent); got != 1 {
			t.Errorf("logout metric = %v, want 1", got)
		}
	})

	t.Run("missing or malformed cookie is idempotent 204 without db call", func(t *testing.T) {
		for _, val := range []string{"", "bad-token"} {
			sessions := &stubSessionStore{}
			srv := newSessionTestServer(t, false, sessions, newTestRegistry())
			req := httptest.NewRequest(http.MethodPost, authLogoutPath, nil)
			if val != "" {
				req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: val})
			}
			rec := httptest.NewRecorder()
			srv.Routes().ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want 204", rec.Code)
			}
			if sessions.revokeCalls != 0 {
				t.Errorf("revokeCalls = %d, want 0", sessions.revokeCalls)
			}
			if cleared := findCookie(rec.Result().Cookies(), SessionCookieName); cleared == nil || cleared.MaxAge >= 0 || cleared.Secure {
				t.Errorf("cleared cookie = %+v, want deleted non-secure cookie on http", cleared)
			}
		}
	})

	t.Run("cross-origin logout rejected with 403 without revoking or clearing cookie", func(t *testing.T) {
		for _, hdr := range []struct{ k, v string }{
			{k: "Sec-Fetch-Site", v: "cross-site"},
			{k: "Origin", v: "https://evil.example"},
		} {
			sessions := &stubSessionStore{}
			srv := newSessionTestServer(t, false, sessions, newTestRegistry())
			req := httptest.NewRequest(http.MethodPost, authLogoutPath, nil)
			req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validToken})
			req.Header.Set(hdr.k, hdr.v)
			rec := httptest.NewRecorder()
			srv.Routes().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s=%s status = %d, want 403, body = %s", hdr.k, hdr.v, rec.Code, rec.Body.String())
			}
			if sessions.revokeCalls != 0 {
				t.Errorf("revokeCalls = %d, want 0", sessions.revokeCalls)
			}
			if cleared := findCookie(rec.Result().Cookies(), SessionCookieName); cleared != nil {
				t.Errorf("unexpected Set-Cookie on 403: %+v", cleared)
			}
		}
	})

	t.Run("duplicate session cookies return 401 without revoking or clearing", func(t *testing.T) {
		sessions := &stubSessionStore{}
		srv := newSessionTestServer(t, false, sessions, newTestRegistry())
		req := httptest.NewRequest(http.MethodPost, authLogoutPath, nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validToken})
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "oris_" + strings.Repeat("ab", 32)})
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401, body = %s", rec.Code, rec.Body.String())
		}
		if sessions.revokeCalls != 0 {
			t.Errorf("revokeCalls = %d, want 0", sessions.revokeCalls)
		}
		if cleared := findCookie(rec.Result().Cookies(), SessionCookieName); cleared != nil {
			t.Errorf("cleared cookie on duplicate session cookies: %+v", cleared)
		}
	})

	t.Run("store error returns 500 without clearing cookie", func(t *testing.T) {
		sessions := &stubSessionStore{
			revokeFn: func(context.Context, string) error { return errors.New("db down") },
		}
		srv := newSessionTestServer(t, false, sessions, newTestRegistry())
		req := httptest.NewRequest(http.MethodPost, authLogoutPath, nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validToken})
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if cleared := findCookie(rec.Result().Cookies(), SessionCookieName); cleared != nil {
			t.Errorf("cleared cookie on store error: %+v", cleared)
		}
	})

	t.Run("GET logout returns 405", func(t *testing.T) {
		srv := newSessionTestServer(t, false, &stubSessionStore{}, newTestRegistry())
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, authLogoutPath, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET logout = %d, want 405", rec.Code)
		}
	})
}

func TestMe(t *testing.T) {
	validToken := "oris_" + strings.Repeat("34", 32)
	expires := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

	t.Run("returns user and organizations and ignores X-Org-ID", func(t *testing.T) {
		sessions := &stubSessionStore{
			infoFn: func(_ context.Context, token string) (identity.SessionInfo, error) {
				if token != validToken {
					return identity.SessionInfo{}, identity.ErrUnauthenticated
				}
				return identity.SessionInfo{
					User:      identity.User{ID: 7, Email: "alice@example.com", Name: "Alice"},
					ExpiresAt: expires,
					Orgs: []identity.UserOrg{
						{ID: 1, Name: "acme", Role: identity.RoleOwner},
						{ID: 2, Name: "beta", Role: identity.RoleViewer},
					},
				}, nil
			},
		}
		reg := newTestRegistry()
		srv := newSessionTestServer(t, false, sessions, reg)
		req := httptest.NewRequest(http.MethodGet, mePath, nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validToken})
		req.Header.Set(orgIDHeader, "not-an-org")
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		var resp meResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode /me: %v", err)
		}
		if resp.User.ID != 7 || resp.User.Email != "alice@example.com" || resp.User.Name != "Alice" || !resp.ExpiresAt.Equal(expires) {
			t.Errorf("resp user/expires = %+v", resp)
		}
		if len(resp.Organizations) != 2 || resp.Organizations[0] != (meOrgResponse{ID: 1, Name: "acme", Role: "owner"}) || resp.Organizations[1] != (meOrgResponse{ID: 2, Name: "beta", Role: "viewer"}) {
			t.Errorf("organizations = %+v", resp.Organizations)
		}
		if got := httpRequestCount(t, reg, "GET "+mePath, http.MethodGet, http.StatusOK); got != 1 {
			t.Errorf("/me metric = %v, want 1", got)
		}
	})

	t.Run("empty organizations encodes as JSON array", func(t *testing.T) {
		sessions := &stubSessionStore{
			infoFn: func(context.Context, string) (identity.SessionInfo, error) {
				return identity.SessionInfo{
					User:      identity.User{ID: 8, Email: "bob@example.com", Name: "Bob"},
					ExpiresAt: expires,
				}, nil
			},
		}
		srv := newSessionTestServer(t, false, sessions, newTestRegistry())
		req := httptest.NewRequest(http.MethodGet, mePath, nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validToken})
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"organizations":[]`) {
			t.Errorf("body = %s, want empty JSON array for organizations", rec.Body.String())
		}
	})

	t.Run("unauthorized cases return 401 without Bearer challenge", func(t *testing.T) {
		sessions := &stubSessionStore{
			infoFn: func(context.Context, string) (identity.SessionInfo, error) {
				return identity.SessionInfo{}, identity.ErrUnauthenticated
			},
		}
		srv := newSessionTestServer(t, false, sessions, newTestRegistry())
		handler := srv.Routes()

		cases := []struct {
			name string
			req  func() *http.Request
		}{
			{
				name: "missing cookie",
				req:  func() *http.Request { return httptest.NewRequest(http.MethodGet, mePath, nil) },
			},
			{
				name: "malformed cookie",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, mePath, nil)
					r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "invalid"})
					return r
				},
			},
			{
				name: "api key only",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, mePath, nil)
					authorize(r)
					return r
				},
			},
			{
				name: "unknown or expired session",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, mePath, nil)
					r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validToken})
					return r
				},
			},
			{
				name: "duplicate session cookies",
				req: func() *http.Request {
					r := httptest.NewRequest(http.MethodGet, mePath, nil)
					r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validToken})
					r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "oris_" + strings.Repeat("ab", 32)})
					return r
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, tc.req())
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401, body = %s", rec.Code, rec.Body.String())
				}
				if got := rec.Header().Get("WWW-Authenticate"); got != "" {
					t.Errorf("WWW-Authenticate = %q, want empty on session-only /me", got)
				}
			})
		}
	})

	t.Run("store error returns 500", func(t *testing.T) {
		sessions := &stubSessionStore{
			infoFn: func(context.Context, string) (identity.SessionInfo, error) {
				return identity.SessionInfo{}, errors.New("db down")
			},
		}
		srv := newSessionTestServer(t, false, sessions, newTestRegistry())
		req := httptest.NewRequest(http.MethodGet, mePath, nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validToken})
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500, body = %s", rec.Code, rec.Body.String())
		}
	})
}

type stubSessionStore struct {
	calls        int
	lastID       identity.ExternalIdentity
	lastTTL      time.Duration
	err          error
	nextSess     int64
	authFn       func(ctx context.Context, token string, orgID int64) (identity.Principal, error)
	infoFn       func(ctx context.Context, token string) (identity.SessionInfo, error)
	revokeFn     func(ctx context.Context, token string) error
	revokedToken string
	revokeCalls  int
}

func (s *stubSessionStore) AuthenticateSessionForOrg(ctx context.Context, token string, orgID int64) (identity.Principal, error) {
	if s.authFn != nil {
		return s.authFn(ctx, token, orgID)
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}

func (s *stubSessionStore) CreateSessionForIdentity(_ context.Context, id identity.ExternalIdentity, ttl time.Duration) (identity.IssuedSession, error) {
	s.calls++
	s.lastID = id
	s.lastTTL = ttl
	if s.err != nil {
		return identity.IssuedSession{}, s.err
	}
	s.nextSess++
	token, _, err := identity.SessionToken.Generate()
	if err != nil {
		return identity.IssuedSession{}, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	return identity.IssuedSession{
		User:         identity.User{ID: 100, Email: id.Email, Name: id.Name, CreatedAt: now},
		Session:      identity.Session{ID: s.nextSess, UserID: 100, CreatedAt: now, ExpiresAt: now.Add(ttl)},
		Token:        token,
		CookieMaxAge: ttl,
	}, nil
}

func (s *stubSessionStore) GetSessionInfo(ctx context.Context, token string) (identity.SessionInfo, error) {
	if s.infoFn != nil {
		return s.infoFn(ctx, token)
	}
	return identity.SessionInfo{}, identity.ErrUnauthenticated
}

func (s *stubSessionStore) RevokeSession(ctx context.Context, token string) error {
	s.revokeCalls++
	s.revokedToken = token
	if s.revokeFn != nil {
		return s.revokeFn(ctx, token)
	}
	return nil
}

func newSessionTestServer(t *testing.T, secure bool, sessions SessionStore, reg *prometheus.Registry) *Server {
	t.Helper()
	return New(selfServiceLogger(), &stubStore{}, 5*time.Second, reg, Options{
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    sessions,
		AuthMethods: []AuthMethod{stubRedirectAuthMethod{id: "oidc", secure: secure}},
	})
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func selfServiceLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type selfServiceSessionStore struct {
	userID int64
	role   identity.Role
	orgID  int64
}

func (s *selfServiceSessionStore) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}

func (s *selfServiceSessionStore) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{
		User:      identity.User{ID: s.userID, Email: "owner@example.com", Name: "Owner"},
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}, nil
}

func (s *selfServiceSessionStore) RevokeSession(context.Context, string) error { return nil }

func (s *selfServiceSessionStore) AuthenticateSessionForOrg(_ context.Context, _ string, orgID int64) (identity.Principal, error) {
	if s.orgID != 0 && orgID != s.orgID {
		return identity.Principal{}, tenant.ErrNotFound
	}
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: orgID},
		ActorKind: identity.ActorUser,
		ActorID:   s.userID,
		Role:      s.role,
	}, nil
}

type selfServiceAPIKeyAuth struct {
	scopes []identity.Perm
}

func (a selfServiceAPIKeyAuth) Authenticate(_ context.Context, _ string) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   99,
		Scopes:    a.scopes,
	}, nil
}
