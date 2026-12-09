package linkapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/link/linkapi"
	"ori/internal/tenant"
)

type spySandboxLinkStore struct {
	createCalls atomic.Int32
	updateCalls atomic.Int32
}

func (s *spySandboxLinkStore) Create(_ context.Context, l *link.Link) error {
	s.createCalls.Add(1)
	l.ID = 101
	if l.Code == "" {
		l.Code = "Demo1234"
	}
	return nil
}

func (s *spySandboxLinkStore) List(context.Context, link.ListOptions) ([]link.AdminLink, error) {
	return nil, nil
}
func (s *spySandboxLinkStore) GetForTenant(context.Context, int64, string, *int64) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (s *spySandboxLinkStore) Update(_ context.Context, tenantID int64, code string, _ *int64, u link.Update) (*link.AdminLink, error) {
	s.updateCalls.Add(1)
	rawURL := "https://go.dev/"
	if u.URL != nil {
		rawURL = *u.URL
	}
	return &link.AdminLink{Link: link.Link{ID: 101, TenantID: tenantID, Code: code, URL: rawURL, Version: 2}}, nil
}
func (s *spySandboxLinkStore) Delete(context.Context, int64, string, *int64) (string, error) {
	return "", nil
}
func (s *spySandboxLinkStore) Restore(context.Context, int64, string, *int64) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (s *spySandboxLinkStore) PermanentDelete(context.Context, int64, string, *int64) (string, error) {
	return "", nil
}
func (s *spySandboxLinkStore) BulkAction(context.Context, int64, link.BulkActionRequest) (*link.BulkActionResult, error) {
	return &link.BulkActionResult{}, nil
}

type spySandboxTitleFetcher struct {
	calls           atomic.Int32
	redirectToURL   string
	fetchedRedirect atomic.Int32
}

func (f *spySandboxTitleFetcher) FetchTitle(context.Context, string) (string, error) {
	f.calls.Add(1)
	return "Go Documentation", nil
}

func (f *spySandboxTitleFetcher) FetchTitleWithCheck(_ context.Context, rawURL string, checkURL func(*url.URL) error) (string, error) {
	f.calls.Add(1)
	if checkURL != nil && f.redirectToURL != "" {
		u, err := url.Parse(f.redirectToURL)
		if err != nil {
			return "", err
		}
		if err := checkURL(u); err != nil {
			return "", err
		}
		f.fetchedRedirect.Add(1)
	}
	return "Go Documentation", nil
}

type spySandboxDomainStore struct {
	createCalls atomic.Int32
}

func (s *spySandboxDomainStore) ListDomains(context.Context, int64) ([]link.Domain, error) {
	return nil, nil
}
func (s *spySandboxDomainStore) CreateDomain(_ context.Context, tenantID int64, host string, _ *int64, _ int) (*link.Domain, error) {
	s.createCalls.Add(1)
	return &link.Domain{ID: 1, TenantID: tenantID, Host: host, Status: link.DomainStatusPending}, nil
}
func (s *spySandboxDomainStore) RequestDomainVerify(context.Context, int64, int64) (*link.Domain, error) {
	return nil, link.ErrDomainNotFound
}
func (s *spySandboxDomainStore) DeleteDomain(context.Context, int64, int64, bool) (string, []string, error) {
	return "", nil, link.ErrDomainNotFound
}

type sandboxKeyAuth struct {
	byToken map[string]identity.Principal
}

func (a sandboxKeyAuth) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	if p, ok := a.byToken[token]; ok {
		return p, nil
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}

type sandboxSessionAuth struct {
	byToken map[string]identity.Principal
}

func (a sandboxSessionAuth) AuthenticateSessionForOrg(_ context.Context, token string, _ int64) (identity.Principal, error) {
	if p, ok := a.byToken[token]; ok {
		return p, nil
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}
func (a sandboxSessionAuth) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, identity.ErrUnauthenticated
}
func (a sandboxSessionAuth) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{}, identity.ErrUnauthenticated
}
func (a sandboxSessionAuth) RevokeSession(context.Context, string) error { return nil }

func TestDemoSandboxGuardsLinksAndDomains(t *testing.T) {
	policy := console.NewDemoSandboxPolicy(console.DemoSandboxOptions{
		OrgExternalIDs:     []string{"demo:team"},
		AllowedTargetHosts: []string{"go.dev", "github.com"},
	})
	linkStore := &spySandboxLinkStore{}
	fetcher := &spySandboxTitleFetcher{}
	domainStore := &spySandboxDomainStore{}

	const (
		demoKey  = "orik_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		prodKey  = "orik_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		demoSess = "oris_cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	)
	auth := sandboxKeyAuth{byToken: map[string]identity.Principal{
		demoKey: {
			ActorKind: identity.ActorAPIKey,
			ActorID:   1,
			Tenant:    tenant.Tenant{ID: 10, ExternalID: "demo:team"},
			Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermLinksWrite},
		},
		prodKey: {
			ActorKind: identity.ActorAPIKey,
			ActorID:   2,
			Tenant:    tenant.Tenant{ID: 11, ExternalID: ""},
			Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermLinksWrite},
		},
	}}
	sessAuth := sandboxSessionAuth{byToken: map[string]identity.Principal{
		demoSess: {
			ActorKind: identity.ActorUser,
			ActorID:   1,
			Tenant:    tenant.Tenant{ID: 10, ExternalID: "demo:team"},
			Role:      identity.RoleOwner,
		},
	}}

	srv := console.New(nil, 2*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:        auth,
		Sessions:    sessAuth,
		Authorizer:  identity.NewMapAuthorizer(),
		DemoSandbox: policy,
		Modules: []console.Module{
			linkapi.NewLinksModule(linkStore, linkapi.WithTitleFetcher(fetcher), linkapi.WithLinkDemoSandbox(policy)),
			linkapi.NewDomainsModule(domainStore, linkapi.WithDomainDemoSandbox(policy)),
		},
	})
	handler := srv.Routes()

	doJSON := func(method, path, key string, body any) *httptest.ResponseRecorder {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Demo 组织创建非白名单域名必须返回 403 DEMO_SANDBOX_RESTRICTED 且不得触碰存储。
	rec := doJSON(http.MethodPost, "/api/v1/links", demoKey, map[string]any{"url": "https://evil-casino.example/"})
	if rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) {
		t.Fatalf("demo blocked create = %d %s, want 403 %s", rec.Code, rec.Body.String(), console.CodeDemoSandboxRestricted)
	}
	if linkStore.createCalls.Load() != 0 {
		t.Fatalf("createCalls = %d, want 0 after sandbox block", linkStore.createCalls.Load())
	}

	// Demo 组织创建白名单子域正常放行。
	rec = doJSON(http.MethodPost, "/api/v1/links", demoKey, map[string]any{"url": "https://pkg.go.dev/net/http"})
	if rec.Code != http.StatusCreated || linkStore.createCalls.Load() != 1 {
		t.Fatalf("demo allowlisted create = %d %s (calls=%d), want 201", rec.Code, rec.Body.String(), linkStore.createCalls.Load())
	}

	// Demo 组织 PATCH 将目标改到非白名单域名必须拦截且不得写库。
	rec = doJSON(http.MethodPatch, "/api/v1/links/Demo1234", demoKey, map[string]any{"url": "https://evil-phish.xyz/"})
	if rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) {
		t.Fatalf("demo blocked update = %d %s, want 403 %s", rec.Code, rec.Body.String(), console.CodeDemoSandboxRestricted)
	}
	if linkStore.updateCalls.Load() != 0 {
		t.Fatalf("updateCalls = %d, want 0 after sandbox block", linkStore.updateCalls.Load())
	}

	// Demo 组织 fetch-title 指向非白名单域名不得触发外网抓取。
	rec = doJSON(http.MethodPost, "/api/v1/links/fetch-title", demoKey, map[string]any{"url": "https://evil-phish.xyz/"})
	if rec.Code != http.StatusForbidden || fetcher.calls.Load() != 0 {
		t.Fatalf("demo blocked fetch-title = %d (calls=%d), want 403 and 0 calls", rec.Code, fetcher.calls.Load())
	}

	// Demo 组织 fetch-title 即使首跳在白名单域名上，3xx 重定向跳出白名单时也必须阻断且不访问目标站。
	fetcher.redirectToURL = "https://evil-phish.xyz/secret"
	rec = doJSON(http.MethodPost, "/api/v1/links/fetch-title", demoKey, map[string]any{"url": "https://go.dev/redirect"})
	if rec.Code != http.StatusForbidden || !bytes.Contains(rec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) || fetcher.fetchedRedirect.Load() != 0 {
		t.Fatalf("demo redirect fetch-title = %d %s (redirectHits=%d), want 403 and 0 redirect hits", rec.Code, rec.Body.String(), fetcher.fetchedRedirect.Load())
	}
	fetcher.redirectToURL = ""

	// 非 Demo 生产组织不受沙盒域名白名单约束。
	rec = doJSON(http.MethodPost, "/api/v1/links", prodKey, map[string]any{"url": "https://any-real-site.example/"})
	if rec.Code != http.StatusCreated || linkStore.createCalls.Load() != 2 {
		t.Fatalf("prod create = %d %s (calls=%d), want 201", rec.Code, rec.Body.String(), linkStore.createCalls.Load())
	}

	// Demo 组织禁止绑定新的自定义域名且不得触碰存储。
	domReq := httptest.NewRequest(http.MethodPost, "/api/v1/domains", bytes.NewReader([]byte(`{"host":"go.attacker.example"}`)))
	domReq.Header.Set("Content-Type", "application/json")
	domReq.Header.Set("X-Org-ID", "10")
	domReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: demoSess})
	domRec := httptest.NewRecorder()
	handler.ServeHTTP(domRec, domReq)
	if domRec.Code != http.StatusForbidden || !bytes.Contains(domRec.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) {
		t.Fatalf("demo domain create = %d %s, want 403 %s", domRec.Code, domRec.Body.String(), console.CodeDemoSandboxRestricted)
	}
	if domainStore.createCalls.Load() != 0 {
		t.Fatalf("domainStore.createCalls = %d, want 0 after sandbox block", domainStore.createCalls.Load())
	}
}
