package identityapi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/identity/fakegithub"
	"ori/internal/identity/fakeoidc"
	"ori/internal/identity/oauth"
	"ori/internal/link"
	"ori/internal/memorystore"
	"ori/internal/tenant"
)

const (
	oidcLoginPath      = "/api/v1/auth/oidc/login"
	oidcCallbackPath   = "/api/v1/auth/oidc/callback"
	githubLoginPath    = "/api/v1/auth/github/login"
	githubCallbackPath = "/api/v1/auth/github/callback"
	authLogoutPath     = "/api/v1/auth/logout"
	mePath             = "/api/v1/me"
	orgIDHeader        = "X-Org-ID"
	testAPIKey         = "orik_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	maxBodyBytes       = 1 << 20
)

type loginResponse struct {
	User      console.LoginUserResponse `json:"user"`
	ExpiresAt time.Time                 `json:"expires_at"`
}

type featureCapabilities struct {
	Analytics bool `json:"analytics"`
	Webhooks  bool `json:"webhooks"`
	RiskScan  bool `json:"risk_scan"`
	Email     bool `json:"email"`
	Events    bool `json:"events"`
}

type capabilitiesResponse struct {
	AuthMethods   []console.AuthMethodDescriptor `json:"auth_methods"`
	Features      featureCapabilities            `json:"features"`
	PublicBaseURL string                         `json:"public_base_url,omitempty"`
}

func newTestServer() *console.Server {
	return console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), newNoopLinkStore(), 5*time.Second, newTestRegistry(), console.Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
	})
}

type stubAuthorizer struct {
	allow bool
}

func (a *stubAuthorizer) Can(identity.Principal, identity.Perm) bool {
	return a.allow
}

func runAuthorizeAtFake(t *testing.T, authorizeURL string) *url.URL {
	t.Helper()
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(authorizeURL)
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("fake authorize status = %d, want 302", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse callback Location: %v", err)
	}
	return loc
}

func httpRequestCount(t *testing.T, reg *prometheus.Registry, route, method string, status int) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	wantStatus := fmt.Sprintf("%d", status)
	for _, mf := range families {
		if mf.GetName() != "ori_http_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			if labels["route"] == route && labels["method"] == method && labels["status"] == wantStatus {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

type allowKey struct{}

func (allowKey) Authenticate(_ context.Context, _ string) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   1,
		Scopes:    identity.AllAPIKeyScopes(),
	}, nil
}

type stubSessionAuth struct {
	fn func(ctx context.Context, token string, orgID int64) (identity.Principal, error)
}

func (s *stubSessionAuth) AuthenticateSessionForOrg(ctx context.Context, token string, orgID int64) (identity.Principal, error) {
	if s.fn != nil {
		return s.fn(ctx, token, orgID)
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}
func (*stubSessionAuth) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}
func (*stubSessionAuth) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{}, identity.ErrUnauthenticated
}
func (*stubSessionAuth) RevokeSession(context.Context, string) error { return nil }

type noopLinkStore struct {
	*memorystore.Store
}

func newNoopLinkStore() noopLinkStore {
	return noopLinkStore{Store: memorystore.New()}
}

func (noopLinkStore) List(context.Context, link.ListOptions) ([]link.AdminLink, error) {
	return []link.AdminLink{}, nil
}
func (noopLinkStore) GetForTenant(context.Context, int64, string) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (noopLinkStore) Update(context.Context, int64, string, link.Update) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (noopLinkStore) Delete(context.Context, int64, string) error { return link.ErrNotFound }
func (noopLinkStore) Restore(context.Context, int64, string) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (noopLinkStore) PermanentDelete(context.Context, int64, string) error { return link.ErrNotFound }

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
		User: identity.User{
			ID:        100,
			Email:     id.Email,
			Name:      id.Name,
			CreatedAt: now,
		},
		Session: identity.Session{
			ID:        s.nextSess,
			UserID:    100,
			CreatedAt: now,
			ExpiresAt: now.Add(ttl),
		},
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

type middlewareAPIKeyAuth struct{}

func (middlewareAPIKeyAuth) Authenticate(_ context.Context, _ string) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   99,
		Scopes:    identity.AllAPIKeyScopes(),
	}, nil
}

func newTestRegistry() *prometheus.Registry {
	return prometheus.NewRegistry()
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func mustOAuthMethod(t *testing.T, id string, client OAuthClient) *OAuthAuthMethod {
	t.Helper()
	m, err := NewOAuthAuthMethod(id, client)
	if err != nil {
		t.Fatalf("NewOAuthAuthMethod(%q): %v", id, err)
	}
	return m
}

func newOIDCTestServer(t *testing.T, redirectURL string, sessions console.SessionStore) (*console.Server, *fakeoidc.Server) {
	t.Helper()
	srv, fake, _ := newOIDCTestServerWithMethod(t, redirectURL, sessions, newTestRegistry())
	return srv, fake
}

func newOIDCTestServerWithRegistry(t *testing.T, redirectURL string, sessions console.SessionStore, reg *prometheus.Registry) (*console.Server, *fakeoidc.Server) {
	t.Helper()
	srv, fake, _ := newOIDCTestServerWithMethod(t, redirectURL, sessions, reg)
	return srv, fake
}

func newOIDCTestServerWithMethod(t *testing.T, redirectURL string, sessions console.SessionStore, reg *prometheus.Registry) (*console.Server, *fakeoidc.Server, *OAuthAuthMethod) {
	t.Helper()
	const (
		clientID     = "ori-console"
		clientSecret = "ori-console-secret"
	)
	fake := fakeoidc.Start(t, clientID, clientSecret)
	provider, err := oauth.NewOIDCProvider(context.Background(), oauth.OIDCConfig{
		Issuer:       fake.URL(),
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  redirectURL,
		HTTPClient:   fake.Client(),
	})
	if err != nil {
		t.Fatalf("NewOIDCProvider: %v", err)
	}
	method := mustOAuthMethod(t, "oidc", provider)
	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), newNoopLinkStore(), 5*time.Second, reg, console.Options{
		Keys:        allowKey{},
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    sessions,
		AuthMethods: []console.AuthMethod{method},
		SessionTTL:  24 * time.Hour,
	})
	return srv, fake, method
}

func newGitHubTestServer(t *testing.T, redirectURL string, sessions console.SessionStore) (*console.Server, *fakegithub.Server) {
	t.Helper()
	return newGitHubTestServerWithRegistry(t, redirectURL, sessions, newTestRegistry())
}

func newGitHubTestServerWithRegistry(t *testing.T, redirectURL string, sessions console.SessionStore, reg *prometheus.Registry) (*console.Server, *fakegithub.Server) {
	t.Helper()
	const (
		clientID     = "gh-console"
		clientSecret = "gh-console-secret"
	)
	fake := fakegithub.Start(t, clientID, clientSecret)
	provider, err := oauth.NewGitHubProvider(oauth.GitHubConfig{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  redirectURL,
		AuthURL:      fake.AuthURL(),
		TokenURL:     fake.TokenURL(),
		APIBaseURL:   fake.APIBaseURL(),
		HTTPClient:   fake.Client(),
	})
	if err != nil {
		t.Fatalf("NewGitHubProvider: %v", err)
	}
	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), newNoopLinkStore(), 5*time.Second, reg, console.Options{
		Keys:        allowKey{},
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    sessions,
		AuthMethods: []console.AuthMethod{mustOAuthMethod(t, "github", provider)},
		SessionTTL:  24 * time.Hour,
	})
	return srv, fake
}

func newDualAuthTestServer(t *testing.T, sessions console.SessionStore) (*console.Server, *fakeoidc.Server, *fakegithub.Server) {
	t.Helper()
	const sharedSecret = "shared-console-secret"
	fakeOIDC := fakeoidc.Start(t, "ori-console", sharedSecret)
	oidcProvider, err := oauth.NewOIDCProvider(context.Background(), oauth.OIDCConfig{
		Issuer:       fakeOIDC.URL(),
		ClientID:     "ori-console",
		ClientSecret: sharedSecret,
		RedirectURL:  "http://127.0.0.1:8081/api/v1/auth/oidc/callback",
		HTTPClient:   fakeOIDC.Client(),
	})
	if err != nil {
		t.Fatalf("NewOIDCProvider: %v", err)
	}
	fakeGH := fakegithub.Start(t, "gh-console", sharedSecret)
	ghProvider, err := oauth.NewGitHubProvider(oauth.GitHubConfig{
		ClientID:     "gh-console",
		ClientSecret: sharedSecret,
		RedirectURL:  "http://127.0.0.1:8081/api/v1/auth/github/callback",
		AuthURL:      fakeGH.AuthURL(),
		TokenURL:     fakeGH.TokenURL(),
		APIBaseURL:   fakeGH.APIBaseURL(),
		HTTPClient:   fakeGH.Client(),
	})
	if err != nil {
		t.Fatalf("NewGitHubProvider: %v", err)
	}
	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), newNoopLinkStore(), 5*time.Second, newTestRegistry(), console.Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sessions,
		AuthMethods: []console.AuthMethod{
			mustOAuthMethod(t, "oidc", oidcProvider),
			mustOAuthMethod(t, "github", ghProvider),
		},
		SessionTTL: 24 * time.Hour,
	})
	return srv, fakeOIDC, fakeGH
}
