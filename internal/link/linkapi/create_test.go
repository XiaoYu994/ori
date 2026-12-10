package linkapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/link/linkmem"
	"ori/internal/tenant"
)

func TestCreateLink(t *testing.T) {
	mem := linkmem.New()
	handler := newLinksTestServer(mem).Routes()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com/path?q=1"}`))
	req.Header.Set("Content-Type", "application/json")
	authorize(req)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want %d, body = %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	var resp linkResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Code) != link.CodeLength {
		t.Errorf("code length = %d, want %d", len(resp.Code), link.CodeLength)
	}
	if resp.URL != "https://example.com/path?q=1" {
		t.Errorf("url = %q, want %q", resp.URL, "https://example.com/path?q=1")
	}
	if resp.ExpiresAt != nil {
		t.Errorf("expires_at = %v, want nil", resp.ExpiresAt)
	}
	if got, want := rec.Header().Get("Location"), "/r/"+resp.Code; got != want {
		t.Errorf("Location = %q, want %q", got, want)
	}

	saved, err := mem.GetByHostCode(context.Background(), "", resp.Code)
	if err != nil {
		t.Fatalf("GetByHostCode: %v", err)
	}
	if saved.URL != "https://example.com/path?q=1" {
		t.Errorf("stored url = %q, want %q", saved.URL, "https://example.com/path?q=1")
	}
}

func TestCreateWithExpiresAt(t *testing.T) {
	mem := linkmem.New()
	handler := newLinksTestServer(mem).Routes()

	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	body := `{"url":"https://example.com/exp","expires_at":"` + expires.Format(time.RFC3339) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(body))
	authorize(req)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want %d, body = %s", rec.Code, http.StatusCreated, rec.Body.String())
	}
	var resp linkResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.ExpiresAt == nil || !resp.ExpiresAt.Equal(expires) {
		t.Fatalf("expires_at = %v, want %v", resp.ExpiresAt, expires)
	}

	saved, err := mem.GetByHostCode(context.Background(), "", resp.Code)
	if err != nil {
		t.Fatalf("GetByHostCode: %v", err)
	}
	if saved.ExpiresAt == nil || !saved.ExpiresAt.Equal(expires) {
		t.Fatalf("stored expires_at = %v, want %v", saved.ExpiresAt, expires)
	}
}

func TestCreateBadRequest(t *testing.T) {
	handler := newLinksTestServer(linkmem.New()).Routes()

	tests := []struct {
		name   string
		body   string
		want   int
		errSub string
	}{
		{"empty body", "", http.StatusBadRequest, "invalid JSON body"},
		{"invalid json", `{`, http.StatusBadRequest, "invalid JSON body"},
		{"missing url", `{}`, http.StatusBadRequest, ""},
		{"invalid url", `{"url":"ftp://example.com"}`, http.StatusBadRequest, ""},
		{"expired", `{"url":"https://example.com","expires_at":"2000-01-01T00:00:00Z"}`, http.StatusBadRequest, "must be in the future"},
		{"expires_at not a time", `{"url":"https://example.com","expires_at":"tomorrow"}`, http.StatusBadRequest, "invalid expires_at"},
		{"expires_at number", `{"url":"https://example.com","expires_at":1}`, http.StatusBadRequest, "invalid expires_at"},
		{"unknown field", `{"url":"https://example.com","expire_at":"2030-01-01T00:00:00Z"}`, http.StatusBadRequest, `unknown field`},
		{"tenant in body", `{"url":"https://example.com","tenant_id":1}`, http.StatusBadRequest, "unknown field"},
		{"url with space", `{"url":"https://example.com/a b"}`, http.StatusBadRequest, ""},
		{"trailing garbage", `{"url":"https://example.com"}x`, http.StatusBadRequest, "invalid JSON body"},
		{"second value", `{"url":"https://example.com"}{"url":"https://example.com"}`, http.StatusBadRequest, "invalid JSON body"},
		{"too large", `{"url":"` + strings.Repeat("a", console.MaxRequestBodyBytes) + `"}`, http.StatusRequestEntityTooLarge, ""},
		{"valid prefix + oversized tail", `{"url":"https://example.com/ok"}` + strings.Repeat(" ", console.MaxRequestBodyBytes), http.StatusRequestEntityTooLarge, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(tt.body))
			authorize(req)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d, body = %s", rec.Code, tt.want, rec.Body.String())
			}
			if tt.errSub != "" && !strings.Contains(rec.Body.String(), tt.errSub) {
				t.Errorf("body = %s, want substring %q", rec.Body.String(), tt.errSub)
			}
		})
	}
}

func TestCreateFullyEscapedURLWithExpiresAt(t *testing.T) {
	const prefix = "https://example.com/"
	raw := prefix + strings.Repeat("a", link.MaxURLLength-len(prefix))
	var b strings.Builder
	b.WriteString(`{"url":"`)
	for i := 0; i < len(raw); i++ {
		fmt.Fprintf(&b, `\u%04x`, raw[i])
	}
	b.WriteString(`","expires_at":"2030-01-01T00:00:00.000000000+00:00"}`)
	b.WriteString(strings.Repeat(" ", 32))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(b.String()))
	authorize(req)
	rec := httptest.NewRecorder()
	newLinksTestServer(linkmem.New()).Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d, body bytes = %d, limit = %d, resp = %s",
			rec.Code, http.StatusCreated, b.Len(), console.MaxRequestBodyBytes, rec.Body.String())
	}
}

func TestCreateMaxLengthURLAccepted(t *testing.T) {
	const prefix = "https://example.com/?q="
	u := prefix + strings.Repeat("&", link.MaxURLLength-len(prefix))
	if len(u) != link.MaxURLLength {
		t.Fatalf("url length = %d, want %d", len(u), link.MaxURLLength)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"`+u+`"}`))
	authorize(req)
	rec := httptest.NewRecorder()
	newLinksTestServer(linkmem.New()).Routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want %d, body = %s", rec.Code, http.StatusCreated, rec.Body.String())
	}
}

func TestCreateAssignsTenantFromAPIKey(t *testing.T) {
	mem := linkmem.New()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com/tenant"}`))
	authorize(req)
	rec := httptest.NewRecorder()
	newLinksTestServer(mem).Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusCreated, rec.Body.String())
	}

	var resp linkResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got, err := mem.GetByHostCode(context.Background(), "", resp.Code)
	if err != nil {
		t.Fatalf("GetByHostCode: %v", err)
	}
	if got.TenantID != 1 {
		t.Errorf("TenantID = %d, want 1", got.TenantID)
	}
}

func TestCreateWithoutAPIKeyDoesNotStore(t *testing.T) {
	store := &countingStore{}
	rec := httptest.NewRecorder()
	newLinksTestServer(store).Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
	if store.creates != 0 {
		t.Errorf("creates = %d, want 0", store.creates)
	}
}

type quotaStore struct{}

func (quotaStore) Create(context.Context, *link.Link) error {
	return fmt.Errorf("insert link: %w", link.ErrQuotaExceeded)
}

func TestCreateQuotaExceeded(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com/quota"}`))
	authorize(req)
	rec := httptest.NewRecorder()
	newLinksTestServer(quotaStore{}).Routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if got, want := rec.Body.String(), `{"code":"LINK_QUOTA_EXCEEDED","message":"link quota exceeded"}`; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

func TestLinkRoutePermissions(t *testing.T) {
	tests := []struct {
		method    string
		path      string
		body      string
		wantPerm  identity.Perm
		wantAllow []identity.Perm
		wantOK    int
	}{
		{method: http.MethodPost, path: "/api/v1/links", body: `{"url":"https://example.com/authz"}`, wantPerm: identity.PermLinksWrite, wantOK: http.StatusCreated},
		{method: http.MethodGet, path: "/api/v1/links", wantPerm: identity.PermLinksRead, wantOK: http.StatusOK},
		{method: http.MethodGet, path: "/api/v1/links/AbC123xy", wantPerm: identity.PermLinksRead, wantOK: http.StatusOK},
		{method: http.MethodPatch, path: "/api/v1/links/AbC123xy", body: `{"disabled":true}`, wantPerm: identity.PermLinksWrite, wantAllow: []identity.Perm{identity.PermLinksWrite, identity.PermLinksRead}, wantOK: http.StatusOK},
		{method: http.MethodDelete, path: "/api/v1/links/AbC123xy", wantPerm: identity.PermLinksWrite, wantOK: http.StatusNoContent},
		{method: http.MethodGet, path: "/api/v1/links/AbC123xy/stats", wantPerm: identity.PermStatsRead, wantOK: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			store := &countingStore{}
			adminCalls := 0
			admin := &stubAdmin{
				listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) { adminCalls++; return nil, nil },
				getFn: func(context.Context, int64, string, *int64) (*link.AdminLink, error) {
					adminCalls++
					return &link.AdminLink{Link: link.Link{ID: 1, Code: "AbC123xy", URL: "https://example.com"}}, nil
				},
				updFn: func(context.Context, int64, string, *int64, link.Update) (*link.AdminLink, error) {
					adminCalls++
					return &link.AdminLink{Link: link.Link{ID: 1, Code: "AbC123xy", URL: "https://example.com"}}, nil
				},
				delFn: func(context.Context, int64, string, *int64) (link.DeleteResult, error) {
					adminCalls++
					return link.DeleteResult{}, nil
				},
			}
			statsMod := stubStatsPermModule{onCall: func() { adminCalls++ }}

			deny := &stubAuthorizer{allow: false}
			denySrv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
				Keys:       allowKey{},
				Authorizer: deny,
				Modules:    []console.Module{NewLinksModule(newCombinedStore(store, admin)), statsMod},
			})
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			authorize(req)
			rec := httptest.NewRecorder()
			denySrv.Routes().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("deny status = %d, want 403, body = %s", rec.Code, rec.Body.String())
			}
			if !slices.Equal(deny.perms, []identity.Perm{tt.wantPerm}) {
				t.Errorf("deny asked perms = %v, want [%s]", deny.perms, tt.wantPerm)
			}
			if store.creates != 0 || adminCalls != 0 {
				t.Errorf("side effects when forbidden: creates=%d adminCalls=%d", store.creates, adminCalls)
			}

			allow := &stubAuthorizer{allow: true}
			allowSrv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
				Keys:       allowKey{},
				Authorizer: allow,
				Modules:    []console.Module{NewLinksModule(newCombinedStore(store, admin)), statsMod},
			})
			req = httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			authorize(req)
			rec = httptest.NewRecorder()
			allowSrv.Routes().ServeHTTP(rec, req)
			if rec.Code != tt.wantOK {
				t.Fatalf("allow status = %d, want %d, body = %s", rec.Code, tt.wantOK, rec.Body.String())
			}
			wantAllow := tt.wantAllow
			if wantAllow == nil {
				wantAllow = []identity.Perm{tt.wantPerm}
			}
			if !slices.Equal(allow.perms, wantAllow) {
				t.Errorf("allow asked perms = %v, want %v", allow.perms, wantAllow)
			}
		})
	}
}

func TestLinkRouteAPIKeyScopes(t *testing.T) {
	routes := []struct {
		name     string
		method   string
		path     string
		body     string
		needPerm identity.Perm
		wantOK   int
	}{
		{name: "create", method: http.MethodPost, path: "/api/v1/links", body: `{"url":"https://example.com/s"}`, needPerm: identity.PermLinksWrite, wantOK: http.StatusCreated},
		{name: "list", method: http.MethodGet, path: "/api/v1/links", needPerm: identity.PermLinksRead, wantOK: http.StatusOK},
		{name: "detail", method: http.MethodGet, path: "/api/v1/links/AbC123xy", needPerm: identity.PermLinksRead, wantOK: http.StatusOK},
		{name: "update", method: http.MethodPatch, path: "/api/v1/links/AbC123xy", body: `{"disabled":true}`, needPerm: identity.PermLinksWrite, wantOK: http.StatusOK},
		{name: "delete", method: http.MethodDelete, path: "/api/v1/links/AbC123xy", needPerm: identity.PermLinksWrite, wantOK: http.StatusNoContent},
		{name: "stats", method: http.MethodGet, path: "/api/v1/links/AbC123xy/stats", needPerm: identity.PermStatsRead, wantOK: http.StatusOK},
	}

	keySets := []struct {
		name   string
		scopes []identity.Perm
	}{
		{name: "all", scopes: identity.AllAPIKeyScopes()},
		{name: "links_read", scopes: []identity.Perm{identity.PermLinksRead}},
		{name: "links_write", scopes: []identity.Perm{identity.PermLinksWrite}},
		{name: "stats_read", scopes: []identity.Perm{identity.PermStatsRead}},
		{name: "read_and_stats", scopes: []identity.Perm{identity.PermLinksRead, identity.PermStatsRead}},
	}

	for _, ks := range keySets {
		for _, rt := range routes {
			t.Run(ks.name+"/"+rt.name, func(t *testing.T) {
				store := &countingStore{}
				admin := &stubAdmin{
					listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) { return nil, nil },
					getFn: func(context.Context, int64, string, *int64) (*link.AdminLink, error) {
						return &link.AdminLink{Link: link.Link{Code: "AbC123xy", URL: "https://example.com"}}, nil
					},
					updFn: func(context.Context, int64, string, *int64, link.Update) (*link.AdminLink, error) {
						return &link.AdminLink{Link: link.Link{Code: "AbC123xy", URL: "https://example.com"}}, nil
					},
					delFn: func(context.Context, int64, string, *int64) (link.DeleteResult, error) {
						return link.DeleteResult{}, nil
					},
				}
				srv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
					Keys: principalKey{testAPIKey: {
						Tenant:    tenant.Tenant{ID: 1},
						ActorKind: identity.ActorAPIKey,
						ActorID:   10,
						Scopes:    ks.scopes,
					}},
					Authorizer: identity.NewMapAuthorizer(),
					Modules:    []console.Module{NewLinksModule(newCombinedStore(store, admin)), stubStatsPermModule{}},
				})

				req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
				authorize(req)
				rec := httptest.NewRecorder()
				srv.Routes().ServeHTTP(rec, req)

				want := http.StatusForbidden
				if slices.Contains(ks.scopes, rt.needPerm) {
					want = rt.wantOK
					if rt.name == "update" && !slices.Contains(ks.scopes, identity.PermLinksRead) {
						want = http.StatusNoContent
					}
				}
				if rec.Code != want {
					t.Fatalf("status = %d, want %d, body = %s", rec.Code, want, rec.Body.String())
				}
				if rt.name == "update" && want == http.StatusNoContent && rec.Body.Len() != 0 {
					t.Errorf("body = %q, want empty", rec.Body.String())
				}
				if rt.name == "update" && want == http.StatusOK && !strings.Contains(rec.Body.String(), `"url":"https://example.com"`) {
					t.Errorf("body = %s, want updated link", rec.Body.String())
				}
				if want == http.StatusForbidden && rec.Body.String() != `{"code":"FORBIDDEN","message":"forbidden"}` {
					t.Errorf("body = %q, want forbidden", rec.Body.String())
				}
			})
		}
	}
}

func TestLinkRouteUserRolePermissions(t *testing.T) {
	validToken := "oris_" + strings.Repeat("ef", 32)
	routes := []struct {
		name     string
		method   string
		path     string
		body     string
		needPerm identity.Perm
		wantOK   int
	}{
		{name: "create", method: http.MethodPost, path: "/api/v1/links", body: `{"url":"https://example.com/s"}`, needPerm: identity.PermLinksWrite, wantOK: http.StatusCreated},
		{name: "list", method: http.MethodGet, path: "/api/v1/links", needPerm: identity.PermLinksRead, wantOK: http.StatusOK},
		{name: "detail", method: http.MethodGet, path: "/api/v1/links/AbC123xy", needPerm: identity.PermLinksRead, wantOK: http.StatusOK},
		{name: "update", method: http.MethodPatch, path: "/api/v1/links/AbC123xy", body: `{"disabled":true}`, needPerm: identity.PermLinksWrite, wantOK: http.StatusOK},
		{name: "delete", method: http.MethodDelete, path: "/api/v1/links/AbC123xy", needPerm: identity.PermLinksWrite, wantOK: http.StatusNoContent},
		{name: "stats", method: http.MethodGet, path: "/api/v1/links/AbC123xy/stats", needPerm: identity.PermStatsRead, wantOK: http.StatusOK},
	}

	roles := []identity.Role{
		identity.RoleViewer,
		identity.RoleMember,
		identity.RoleAdmin,
		identity.RoleOwner,
	}

	authz := identity.NewMapAuthorizer()
	for _, role := range roles {
		for _, rt := range routes {
			t.Run(string(role)+"/"+rt.name, func(t *testing.T) {
				store := &countingStore{}
				admin := &stubAdmin{
					listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) { return nil, nil },
					getFn: func(context.Context, int64, string, *int64) (*link.AdminLink, error) {
						return &link.AdminLink{Link: link.Link{Code: "AbC123xy", URL: "https://example.com"}}, nil
					},
					updFn: func(context.Context, int64, string, *int64, link.Update) (*link.AdminLink, error) {
						return &link.AdminLink{Link: link.Link{Code: "AbC123xy", URL: "https://example.com"}}, nil
					},
					delFn: func(context.Context, int64, string, *int64) (link.DeleteResult, error) {
						return link.DeleteResult{}, nil
					},
				}
				sessions := &stubSessionAuth{
					fn: func(context.Context, string, int64) (identity.Principal, error) {
						return identity.Principal{
							Tenant:    tenant.Tenant{ID: 1},
							ActorKind: identity.ActorUser,
							ActorID:   10,
							Role:      role,
						}, nil
					},
				}
				srv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
					Keys:       allowKey{},
					Sessions:   sessions,
					Authorizer: authz,
					Modules:    []console.Module{NewLinksModule(newCombinedStore(store, admin)), stubStatsPermModule{}},
				})

				req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
				req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: validToken})
				req.Header.Set("X-Org-ID", "1")
				rec := httptest.NewRecorder()
				srv.Routes().ServeHTTP(rec, req)

				want := http.StatusForbidden
				if authz.Can(identity.Principal{ActorKind: identity.ActorUser, Role: role}, rt.needPerm) {
					want = rt.wantOK
				}
				if rec.Code != want {
					t.Fatalf("status = %d, want %d, body = %s", rec.Code, want, rec.Body.String())
				}
			})
		}
	}
}

type countingLinkCreator struct {
	LinkCreator
	calls int
}

func (c *countingLinkCreator) Create(ctx context.Context, l *link.Link) error {
	c.calls++
	return c.LinkCreator.Create(ctx, l)
}

func TestCreateLinkIdempotencyReplay(t *testing.T) {
	idemStore := newFakeIdemStore()
	creator := &countingLinkCreator{LinkCreator: linkmem.New()}
	srv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
		Keys:        allowKey{},
		Authorizer:  identity.NewMapAuthorizer(),
		Idempotency: idemStore,
		Modules:     []console.Module{NewLinksModule(newCombinedStore(creator, nil))},
	})
	handler := srv.Routes()

	var firstCode string
	for i := range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com/idem"}`))
		authorize(req)
		req.Header.Set(console.IdempotencyHeader, "srv-link-key")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("attempt %d status = %d, body = %s", i, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		code, _ := out["code"].(string)
		if code == "" {
			t.Fatalf("empty short code: %v", out)
		}
		if i == 0 {
			firstCode = code
			if rec.Header().Get(console.IdempotencyReplayedHeader) != "" {
				t.Fatalf("attempt 0 unexpectedly replayed")
			}
		} else {
			if code != firstCode {
				t.Fatalf("replayed code = %q, want %q", code, firstCode)
			}
			if rec.Header().Get(console.IdempotencyReplayedHeader) != "true" {
				t.Fatalf("attempt 1 missing Idempotency-Replayed: true")
			}
		}
	}
	if creator.calls != 1 {
		t.Fatalf("creator.calls = %d, want 1 (replay must not invoke store.Create again)", creator.calls)
	}
}

func TestAnalyticsDisabledOmitsClickFieldsAndRejectsClickSort(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	var listCalls int
	admin := &stubAdmin{
		listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) {
			listCalls++
			return []link.AdminLink{{
				Link:        link.Link{ID: 1, Code: "AbC123xy", URL: "https://example.com", CreatedAt: now},
				Clicks:      99,
				ClicksToday: 12,
			}}, nil
		},
		getFn: func(context.Context, int64, string, *int64) (*link.AdminLink, error) {
			return &link.AdminLink{
				Link:        link.Link{ID: 1, Code: "AbC123xy", URL: "https://example.com", CreatedAt: now},
				Clicks:      99,
				ClicksToday: 12,
			}, nil
		},
		updFn: func(_ context.Context, _ int64, code string, _ *int64, u link.Update) (*link.AdminLink, error) {
			return &link.AdminLink{
				Link:        link.Link{ID: 1, Code: code, URL: *u.URL, CreatedAt: now},
				Clicks:      99,
				ClicksToday: 12,
			}, nil
		},
	}

	// 不挂载 ModuleAnalytics 时，统计端点 404，clicks/clicks_today 字段省略，按点击排序返回 400 且不查库。
	srv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    []console.Module{NewLinksModule(newCombinedStore(linkmem.New(), admin))},
	})
	h := srv.Routes()

	assertNoClickFields := func(label string, body []byte) {
		t.Helper()
		s := string(body)
		if strings.Contains(s, `"clicks"`) || strings.Contains(s, `"clicks_today"`) || strings.Contains(s, `"unique_visitors"`) {
			t.Errorf("%s leaked click/uv fields when analytics disabled: %s", label, s)
		}
	}

	createRec := doAdminRequest(t, h, http.MethodPost, "/api/v1/links", `{"url":"https://example.com/a"}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /links = %d, want 201 (%s)", createRec.Code, createRec.Body.String())
	}
	assertNoClickFields("POST /links", createRec.Body.Bytes())

	getRec := doAdminRequest(t, h, http.MethodGet, "/api/v1/links/AbC123xy", "")
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /links/code = %d, want 200", getRec.Code)
	}
	assertNoClickFields("GET /links/code", getRec.Body.Bytes())

	patchRec := doAdminRequest(t, h, http.MethodPatch, "/api/v1/links/AbC123xy", `{"url":"https://example.com/b"}`)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH /links/code = %d, want 200", patchRec.Code)
	}
	assertNoClickFields("PATCH /links/code", patchRec.Body.Bytes())

	listRec := doAdminRequest(t, h, http.MethodGet, "/api/v1/links?sort=id", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /links?sort=id = %d, want 200", listRec.Code)
	}
	assertNoClickFields("GET /links?sort=id", listRec.Body.Bytes())
	if listCalls != 1 {
		t.Fatalf("listCalls = %d, want 1", listCalls)
	}

	for _, sortVal := range []string{"clicks", "clicks_today", "unique_visitors"} {
		rec := doAdminRequest(t, h, http.MethodGet, "/api/v1/links?sort="+sortVal, "")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "analytics is disabled") {
			t.Errorf("GET /links?sort=%s = %d %s, want 400 analytics is disabled", sortVal, rec.Code, rec.Body.String())
		}
	}
	if listCalls != 1 {
		t.Errorf("listCalls after rejected click sorts = %d, want 1 (must not query store)", listCalls)
	}

	statsRec := doAdminRequest(t, h, http.MethodGet, "/api/v1/links/AbC123xy/stats", "")
	if statsRec.Code != http.StatusNotFound {
		t.Errorf("GET /stats when analytics disabled = %d, want 404", statsRec.Code)
	}
}

func TestHandleListMapsErrAnalyticsDisabledToBadRequest(t *testing.T) {
	admin := &stubAdmin{
		listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) {
			return nil, fmt.Errorf("list links: %w", link.ErrAnalyticsDisabled)
		},
	}
	srv := newAdminTestServer(admin)

	rec := doAdminRequest(t, srv.Routes(), http.MethodGet, "/api/v1/links?sort=clicks", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), link.ErrAnalyticsDisabled.Error()) {
		t.Fatalf("GET /links?sort=clicks = %d %s, want 400 %q", rec.Code, rec.Body.String(), link.ErrAnalyticsDisabled.Error())
	}
}
