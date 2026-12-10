package mcpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/analytics"
	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/link/linkapi"
	"ori/internal/mcpserver"
	"ori/internal/mcpserver/mcpapi"
	"ori/internal/tenant"
)

const (
	tenantAFullKey = "orik_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tenantAReadKey = "orik_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tenantBFullKey = "orik_cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	testSessionTok = "oris_dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

type stubKeyAuth struct {
	principals map[string]identity.Principal
	calls      atomic.Int64
}

func (a *stubKeyAuth) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	a.calls.Add(1)
	p, ok := a.principals[token]
	if !ok {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return p, nil
}

type stubSessionStore struct {
	calls atomic.Int64
}

func (s *stubSessionStore) AuthenticateSessionForOrg(context.Context, string, int64) (identity.Principal, error) {
	s.calls.Add(1)
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1, RateLimit: 100},
		ActorKind: identity.ActorUser,
		ActorID:   7,
		Role:      identity.RoleOwner,
	}, nil
}

func (s *stubSessionStore) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}

func (s *stubSessionStore) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{}, identity.ErrUnauthenticated
}

func (s *stubSessionStore) RevokeSession(context.Context, string) error { return nil }

type stubAnalyticsStore struct{}

func (stubAnalyticsStore) Stats(_ context.Context, _ int64, code string, opts analytics.StatsOptions) (*analytics.Stats, error) {
	return &analytics.Stats{
		Code:           code,
		TotalClicks:    42,
		UniqueVisitors: 18,
		RangeBotClicks: 2,
		Granularity:    opts.Granularity,
		From:           opts.From,
		To:             opts.To,
	}, nil
}

func (stubAnalyticsStore) OrgOverview(_ context.Context, tenantID int64, opts analytics.OrgOverviewOptions) (*analytics.OrgOverview, error) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	days := opts.Days
	if days <= 0 {
		days = 30
	}
	return &analytics.OrgOverview{
		Days:         days,
		From:         now.AddDate(0, 0, -days),
		To:           now,
		PreviousFrom: now.AddDate(0, 0, -2*days),
		PreviousTo:   now.AddDate(0, 0, -days),
		Summary: analytics.OrgOverviewSummary{
			Clicks:         tenantID * 100,
			UniqueVisitors: tenantID * 30,
		},
	}, nil
}

type memAdminLinkStore struct {
	mu    sync.Mutex
	seq   int64
	links []*link.AdminLink
}

func (s *memAdminLinkStore) Create(_ context.Context, l *link.Link) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.Code == "" {
		l.Code = fmt.Sprintf("code%04d", s.seq+1)
	}
	for _, existing := range s.links {
		if existing.Code == l.Code {
			return link.ErrCodeConflict
		}
	}
	s.seq++
	now := time.Now().UTC()
	l.ID = s.seq
	l.Version = 1
	l.CreatedAt = now
	cp := *l
	s.links = append(s.links, &link.AdminLink{Link: cp})
	return nil
}

func (s *memAdminLinkStore) List(_ context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []link.AdminLink
	for i := len(s.links) - 1; i >= 0; i-- {
		item := s.links[i]
		if item.TenantID != opts.TenantID {
			continue
		}
		out = append(out, *item)
		if opts.Limit > 0 && len(out) >= opts.Limit {
			break
		}
	}
	return out, nil
}

func (s *memAdminLinkStore) GetForTenant(_ context.Context, tenantID int64, code string, _ *int64) (*link.AdminLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.links {
		if item.TenantID == tenantID && item.Code == code {
			cp := *item
			return &cp, nil
		}
	}
	return nil, link.ErrNotFound
}

func (s *memAdminLinkStore) Update(_ context.Context, tenantID int64, code string, _ *int64, u link.Update) (*link.AdminLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.links {
		if item.TenantID != tenantID || item.Code != code {
			continue
		}
		if u.ExpectedVersion != nil && item.Version != *u.ExpectedVersion {
			return nil, link.ErrVersionConflict
		}
		if u.URL != nil {
			item.URL = *u.URL
		}
		if u.Title != nil {
			item.Title = *u.Title
		}
		item.Version++
		cp := *item
		return &cp, nil
	}
	return nil, link.ErrNotFound
}

func (s *memAdminLinkStore) Delete(context.Context, int64, string, *int64) (link.DeleteResult, error) {
	return link.DeleteResult{}, link.ErrNotFound
}

func (s *memAdminLinkStore) Restore(context.Context, int64, string, *int64) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}

func (s *memAdminLinkStore) PermanentDelete(context.Context, int64, string, *int64) (link.DeleteResult, error) {
	return link.DeleteResult{}, link.ErrNotFound
}

func (s *memAdminLinkStore) BulkAction(_ context.Context, _ int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
	return &link.BulkActionResult{Action: req.Action}, nil
}

func (s *memAdminLinkStore) countForTenant(tenantID int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, item := range s.links {
		if item.TenantID == tenantID {
			n++
		}
	}
	return n
}

type authRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (rt authRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	if rt.token != "" {
		clone.Header.Set("Authorization", "Bearer "+rt.token)
	}
	return rt.base.RoundTrip(clone)
}

func newBearerClient(base *http.Client, token string) *http.Client {
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &http.Client{
		Transport: authRoundTripper{base: transport, token: token},
		Timeout:   base.Timeout,
	}
}

func firstText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("empty tool content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("unexpected content type %T", res.Content[0])
	}
	return tc.Text
}

type testConsoleEnv struct {
	srv      *httptest.Server
	keyAuth  *stubKeyAuth
	sessions *stubSessionStore
	links    *memAdminLinkStore
}

func setupConsoleEnv(t *testing.T, tenantARateLimit int) *testConsoleEnv {
	t.Helper()
	if tenantARateLimit <= 0 {
		tenantARateLimit = 100
	}
	keyAuth := &stubKeyAuth{
		principals: map[string]identity.Principal{
			tenantAFullKey: {
				Tenant:    tenant.Tenant{ID: 1, RateLimit: tenantARateLimit},
				ActorKind: identity.ActorAPIKey,
				ActorID:   101,
				Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermLinksWrite, identity.PermStatsRead},
			},
			tenantAReadKey: {
				Tenant:    tenant.Tenant{ID: 1, RateLimit: tenantARateLimit},
				ActorKind: identity.ActorAPIKey,
				ActorID:   102,
				Scopes:    []identity.Perm{identity.PermLinksRead},
			},
			tenantBFullKey: {
				Tenant:    tenant.Tenant{ID: 2, RateLimit: 100},
				ActorKind: identity.ActorAPIKey,
				ActorID:   201,
				Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermLinksWrite, identity.PermStatsRead},
			},
		},
	}
	sessions := &stubSessionStore{}
	links := &memAdminLinkStore{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	consoleSrv := console.New(logger, 5*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:       keyAuth,
		Sessions:   sessions,
		Authorizer: identity.NewMapAuthorizer(),
		Modules: []console.Module{
			linkapi.NewLinksModule(links),
			analytics.NewStatsModule(stubAnalyticsStore{}),
			analytics.NewOverviewModule(stubAnalyticsStore{}),
			mcpapi.NewConsoleModule(mcpapi.Options{Version: "test-e2e"}),
		},
	})
	httpSrv := httptest.NewServer(consoleSrv.Routes())
	t.Cleanup(httpSrv.Close)

	return &testConsoleEnv{
		srv:      httpSrv,
		keyAuth:  keyAuth,
		sessions: sessions,
		links:    links,
	}
}

func TestRemoteMCPAuthAndMethodGuards(t *testing.T) {
	env := setupConsoleEnv(t, 100)
	endpoint := env.srv.URL + "/api/v1/mcp"
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`

	t.Run("missing Authorization returns 401 Bearer without calling stores", func(t *testing.T) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := env.srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
		if got := resp.Header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want Bearer", got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if env.keyAuth.calls.Load() != 0 || env.sessions.calls.Load() != 0 {
			t.Errorf("unexpected auth calls: key=%d session=%d", env.keyAuth.calls.Load(), env.sessions.calls.Load())
		}
	})

	t.Run("browser session cookie is rejected on /api/v1/mcp", func(t *testing.T) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("X-Org-ID", "1")
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: testSessionTok})
		resp, err := env.srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST with cookie: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
		if env.sessions.calls.Load() != 0 {
			t.Errorf("session store was consulted %d times, want 0", env.sessions.calls.Load())
		}
	})

	t.Run("GET /api/v1/mcp returns 405 Method Not Allowed", func(t *testing.T) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint, nil)
		req.Header.Set("Authorization", "Bearer "+tenantAFullKey)
		resp, err := env.srv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET status = %d, want 405", resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); !strings.Contains(allow, http.MethodPost) {
			t.Errorf("Allow = %q, want POST", allow)
		}
	})
}

func TestRemoteMCPMethodNotAllowedWithWebDistDir(t *testing.T) {
	webDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<html>ori-console</html>"), 0o600); err != nil {
		t.Fatalf("write index.html: %v", err)
	}

	keyAuth := &stubKeyAuth{
		principals: map[string]identity.Principal{
			tenantAFullKey: {
				Tenant:    tenant.Tenant{ID: 1, RateLimit: 100},
				ActorKind: identity.ActorAPIKey,
				ActorID:   101,
				Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermLinksWrite, identity.PermStatsRead},
			},
		},
	}
	sessions := &stubSessionStore{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	consoleSrv := console.New(logger, 5*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:       keyAuth,
		Sessions:   sessions,
		Authorizer: identity.NewMapAuthorizer(),
		WebDistDir: webDir,
		Modules: []console.Module{
			linkapi.NewLinksModule(&memAdminLinkStore{}),
			mcpapi.NewConsoleModule(mcpapi.Options{Version: "test-web-spa"}),
		},
	})
	httpSrv := httptest.NewServer(consoleSrv.Routes())
	t.Cleanup(httpSrv.Close)

	endpoint := httpSrv.URL + "/api/v1/mcp"
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodDelete} {
		t.Run(method+"_returns_405_with_Allow_POST", func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), method, endpoint, nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("Authorization", "Bearer "+tenantAFullKey)
			resp, err := httpSrv.Client().Do(req)
			if err != nil {
				t.Fatalf("%s /api/v1/mcp: %v", method, err)
			}
			rawBody, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("%s status = %d body=%s, want 405", method, resp.StatusCode, string(rawBody))
			}
			if got := resp.Header.Get("Allow"); got != http.MethodPost {
				t.Errorf("%s Allow = %q, want %q", method, got, http.MethodPost)
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s Cache-Control = %q, want no-store", method, got)
			}
			if method != http.MethodHead {
				var errResp struct {
					Code string `json:"code"`
				}
				if err := json.Unmarshal(rawBody, &errResp); err != nil {
					t.Fatalf("%s decode body %q: %v", method, string(rawBody), err)
				}
				if errResp.Code != console.CodeMethodNotAllowed {
					t.Errorf("%s code = %q, want %q", method, errResp.Code, console.CodeMethodNotAllowed)
				}
			}
		})
	}
	if keyAuth.calls.Load() != 0 || sessions.calls.Load() != 0 {
		t.Fatalf("disallowed methods must not invoke auth stores: key=%d session=%d", keyAuth.calls.Load(), sessions.calls.Load())
	}

	// 验证 POST /api/v1/mcp 与 SPA 首页在挂载 WebDistDir 后均正常工作。
	reqPost, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	reqPost.Header.Set("Authorization", "Bearer "+tenantAFullKey)
	reqPost.Header.Set("Content-Type", "application/json")
	reqPost.Header.Set("Accept", "application/json, text/event-stream")
	postResp, err := httpSrv.Client().Do(reqPost)
	if err != nil {
		t.Fatalf("POST /api/v1/mcp: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusOK {
		t.Fatalf("POST status = %d, want 200", postResp.StatusCode)
	}

	spaResp, err := httpSrv.Client().Get(httpSrv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	spaBody, _ := io.ReadAll(spaResp.Body)
	_ = spaResp.Body.Close()
	if spaResp.StatusCode != http.StatusOK || !strings.Contains(string(spaBody), "ori-console") {
		t.Fatalf("GET / status=%d body=%q, want 200 ori-console", spaResp.StatusCode, string(spaBody))
	}
}

func TestRemoteMCPEndToEndToolsResourcesAndScopes(t *testing.T) {
	env := setupConsoleEnv(t, 100)
	endpoint := env.srv.URL + "/api/v1/mcp"

	capResp, err := env.srv.Client().Get(env.srv.URL + "/api/v1/capabilities")
	if err != nil {
		t.Fatalf("GET /capabilities: %v", err)
	}
	defer func() { _ = capResp.Body.Close() }()
	var capBody struct {
		Features struct {
			MCP bool `json:"mcp"`
		} `json:"features"`
	}
	if err := json.NewDecoder(capResp.Body).Decode(&capBody); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if !capBody.Features.MCP {
		t.Fatal("capabilities.features.mcp = false, want true")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, protoVer := range []string{"2026-07-28", "2025-11-25"} {
		t.Run("protocol_"+protoVer, func(t *testing.T) {
			mcpClient := mcp.NewClient(&mcp.Implementation{Name: "e2e-client", Version: "1.0.0"}, nil)
			session, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:   endpoint,
				HTTPClient: newBearerClient(env.srv.Client(), tenantAFullKey),
			}, &mcp.ClientSessionOptions{ProtocolVersion: protoVer})
			if err != nil {
				t.Fatalf("Connect(%s): %v", protoVer, err)
			}
			defer func() { _ = session.Close() }()

			tools, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatalf("ListTools: %v", err)
			}
			var names []string
			for _, tool := range tools.Tools {
				names = append(names, tool.Name)
			}
			slices.Sort(names)
			want := []string{"create_link", "get_link", "get_link_stats", "get_org_overview", "list_links", "update_link"}
			if !slices.Equal(names, want) {
				t.Fatalf("tools = %v, want %v", names, want)
			}

			createRes, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: "create_link",
				Arguments: map[string]any{
					"url":   "https://example.com/remote-" + protoVer,
					"title": "Remote " + protoVer,
				},
			})
			if err != nil || createRes.IsError {
				t.Fatalf("create_link failed: err=%v isErr=%v", err, createRes != nil && createRes.IsError)
			}
			var created mcpserver.Link
			if err := json.Unmarshal([]byte(firstText(t, createRes)), &created); err != nil {
				t.Fatalf("decode created link: %v", err)
			}
			if created.Code == "" || created.Title != "Remote "+protoVer {
				t.Fatalf("created = %+v", created)
			}

			getRes, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      "get_link",
				Arguments: map[string]any{"code": created.Code},
			})
			if err != nil || getRes.IsError {
				t.Fatalf("get_link failed: err=%v", err)
			}

			updRes, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: "update_link",
				Arguments: map[string]any{
					"code":             created.Code,
					"title":            "Updated " + protoVer,
					"expected_version": created.Version,
				},
			})
			if err != nil || updRes.IsError {
				t.Fatalf("update_link failed: err=%v", err)
			}

			statsRes, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      "get_link_stats",
				Arguments: map[string]any{"code": created.Code},
			})
			if err != nil || statsRes.IsError {
				t.Fatalf("get_link_stats failed: err=%v", err)
			}
			var stats mcpserver.LinkStatsResponse
			if err := json.Unmarshal([]byte(firstText(t, statsRes)), &stats); err != nil {
				t.Fatalf("decode stats: %v", err)
			}
			if stats.TotalClicks != 42 {
				t.Fatalf("stats.TotalClicks = %d, want 42", stats.TotalClicks)
			}

			resRead, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: mcpserver.Overview30dResourceURI})
			if err != nil {
				t.Fatalf("ReadResource: %v", err)
			}
			if len(resRead.Contents) != 1 || !strings.Contains(resRead.Contents[0].Text, `"clicks": 100`) {
				t.Fatalf("ReadResource contents = %+v", resRead.Contents)
			}
		})
	}

	beforeCount := env.links.countForTenant(1)
	readClient := mcp.NewClient(&mcp.Implementation{Name: "readonly-client", Version: "1.0.0"}, nil)
	readSess, err := readClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: newBearerClient(env.srv.Client(), tenantAReadKey),
	}, nil)
	if err != nil {
		t.Fatalf("Connect readonly: %v", err)
	}
	defer func() { _ = readSess.Close() }()

	denied, err := readSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "create_link",
		Arguments: map[string]any{"url": "https://example.com/should-not-exist"},
	})
	if err != nil {
		t.Fatalf("CallTool(create_link) transport error: %v", err)
	}
	if !denied.IsError {
		t.Fatalf("expected IsError=true for links:read key, got %s", firstText(t, denied))
	}
	var apiErr mcpserver.APIError
	if err := json.Unmarshal([]byte(firstText(t, denied)), &apiErr); err != nil {
		t.Fatalf("decode denied error: %v", err)
	}
	if apiErr.StatusCode != http.StatusForbidden || apiErr.Code != console.CodeForbidden {
		t.Fatalf("denied error = %+v, want 403 FORBIDDEN", apiErr)
	}
	if afterCount := env.links.countForTenant(1); afterCount != beforeCount {
		t.Fatalf("readonly key mutated link store: before=%d after=%d", beforeCount, afterCount)
	}
}

func TestRemoteMCPSingleRateLimitTokenAndSingleAuthLookup(t *testing.T) {
	// RateLimit = 1: 若内部转发重复经过 rateLimit，单次 tools/call 会立刻自触发 429。
	env := setupConsoleEnv(t, 1)
	endpoint := env.srv.URL + "/api/v1/mcp"

	rawReq := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"rate-test","version":"1.0"},"io.modelcontextprotocol/clientCapabilities":{}},"name":"create_link","arguments":{"url":"https://example.com/single-token"}}}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, bytes.NewBufferString(rawReq))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+tenantAFullKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", "create_link")

	resp, err := env.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/mcp: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s, want 200", resp.StatusCode, string(respBody))
	}
	if !strings.Contains(string(respBody), "https://example.com/single-token") {
		t.Fatalf("unexpected body: %s", string(respBody))
	}
	if got := env.keyAuth.calls.Load(); got != 1 {
		t.Fatalf("APIKeyAuthenticator.Authenticate calls = %d, want 1 (no double auth lookup)", got)
	}
}

func TestRemoteMCPConcurrentMultiTenantIsolation(t *testing.T) {
	env := setupConsoleEnv(t, 100)
	endpoint := env.srv.URL + "/api/v1/mcp"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := range 4 {
		for _, tc := range []struct {
			tenantName string
			token      string
			urlPrefix  string
		}{
			{"tenantA", tenantAFullKey, "https://tenant-a.example/"},
			{"tenantB", tenantBFullKey, "https://tenant-b.example/"},
		} {
			wg.Add(1)
			go func(idx int, name, token, prefix string) {
				defer wg.Done()
				c := mcp.NewClient(&mcp.Implementation{Name: name, Version: "1.0.0"}, nil)
				sess, err := c.Connect(ctx, &mcp.StreamableClientTransport{
					Endpoint:   endpoint,
					HTTPClient: newBearerClient(env.srv.Client(), token),
				}, nil)
				if err != nil {
					errCh <- fmt.Errorf("%s connect: %w", name, err)
					return
				}
				defer func() { _ = sess.Close() }()

				res, err := sess.CallTool(ctx, &mcp.CallToolParams{
					Name:      "create_link",
					Arguments: map[string]any{"url": fmt.Sprintf("%s%d", prefix, idx)},
				})
				if err != nil {
					errCh <- fmt.Errorf("%s create_link: %w", name, err)
					return
				}
				if res.IsError {
					errCh <- fmt.Errorf("%s create_link returned tool error", name)
					return
				}
				listRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
					Name:      "list_links",
					Arguments: map[string]any{"limit": 20},
				})
				if err != nil {
					errCh <- fmt.Errorf("%s list_links: %w", name, err)
					return
				}
				if listRes.IsError {
					errCh <- fmt.Errorf("%s list_links returned tool error", name)
					return
				}
				var list mcpserver.ListLinksResponse
				if err := json.Unmarshal([]byte(listRes.Content[0].(*mcp.TextContent).Text), &list); err != nil {
					errCh <- fmt.Errorf("%s decode list: %w", name, err)
					return
				}
				for _, item := range list.Items {
					if !strings.HasPrefix(item.URL, prefix) {
						errCh <- fmt.Errorf("%s leaked cross-tenant URL %q", name, item.URL)
						return
					}
				}
			}(i, tc.tenantName, tc.token, tc.urlPrefix)
		}
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
