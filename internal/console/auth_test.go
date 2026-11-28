package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/logx"
	"ori/internal/tenant"
)

func TestAuthenticate(t *testing.T) {
	const otherKey = "orik_ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100"
	scopedPrincipal := identity.Principal{
		Tenant:    tenant.Tenant{ID: 7},
		ActorKind: identity.ActorAPIKey,
		ActorID:   42,
		Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermStatsRead},
	}
	tests := []struct {
		name          string
		header        string
		keys          APIKeyAuthenticator
		wantStatus    int
		wantPrincipal identity.Principal
	}{
		{name: "missing", wantStatus: http.StatusUnauthorized},
		{name: "basic", header: "Basic " + testAPIKey, wantStatus: http.StatusUnauthorized},
		{name: "malformed", header: "Bearer nope", wantStatus: http.StatusUnauthorized},
		{name: "unknown", header: "Bearer " + otherKey, wantStatus: http.StatusUnauthorized},
		{
			name:       "ok",
			header:     "Bearer " + testAPIKey,
			wantStatus: http.StatusNoContent,
			wantPrincipal: identity.Principal{
				Tenant:    tenant.Tenant{ID: 1},
				ActorKind: identity.ActorAPIKey,
				ActorID:   1,
				Scopes:    identity.AllAPIKeyScopes(),
			},
		},
		{
			name:       "lowercase scheme",
			header:     "bearer " + testAPIKey,
			wantStatus: http.StatusNoContent,
			wantPrincipal: identity.Principal{
				Tenant:    tenant.Tenant{ID: 1},
				ActorKind: identity.ActorAPIKey,
				ActorID:   1,
				Scopes:    identity.AllAPIKeyScopes(),
			},
		},
		{
			name:          "preserves actor id and subset scopes",
			header:        "Bearer " + testAPIKey,
			keys:          principalKey{testAPIKey: scopedPrincipal},
			wantStatus:    http.StatusNoContent,
			wantPrincipal: scopedPrincipal,
		},
		{
			name:       "db error",
			header:     "Bearer " + testAPIKey,
			keys:       failingKey{err: errors.New("db down")},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:   "user principal rejected",
			header: "Bearer " + testAPIKey,
			keys: principalKey{testAPIKey: {
				Tenant:    tenant.Tenant{ID: 1},
				ActorKind: identity.ActorUser,
				Role:      identity.RoleOwner,
			}},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:   "member scope rejected",
			header: "Bearer " + testAPIKey,
			keys: principalKey{testAPIKey: {
				Tenant:    tenant.Tenant{ID: 1},
				ActorKind: identity.ActorAPIKey,
				Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermMembersWrite},
			}},
			wantStatus: http.StatusInternalServerError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keys := tt.keys
			if keys == nil {
				keys = allowKey{}
			}
			var got identity.Principal
			var saw bool
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, saw = principalFrom(r.Context())
				w.WriteHeader(http.StatusNoContent)
			})
			srv := newServer(serverDeps{logger: slog.New(slog.NewTextHandler(io.Discard, nil)), requestTimeout: 5 * time.Second, registry: newTestRegistry(), keys: keys})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			rec := httptest.NewRecorder()
			srv.authenticate(next).ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if tt.wantStatus == http.StatusUnauthorized {
				if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
					t.Errorf("WWW-Authenticate = %q, want Bearer", got)
				}
				if !bytes.Contains(rec.Body.Bytes(), []byte("unauthorized")) {
					t.Errorf("body = %s, want unauthorized", rec.Body.String())
				}
			}
			if tt.wantStatus == http.StatusNoContent {
				if !saw || got.Tenant != tt.wantPrincipal.Tenant ||
					got.ActorKind != tt.wantPrincipal.ActorKind ||
					got.ActorID != tt.wantPrincipal.ActorID ||
					!slices.Equal(got.Scopes, tt.wantPrincipal.Scopes) {
					t.Errorf("principal = %+v, saw = %v, want %+v", got, saw, tt.wantPrincipal)
				}
			}
		})
	}
}

type failingKey struct{ err error }

func (f failingKey) Authenticate(context.Context, string) (identity.Principal, error) {
	return identity.Principal{}, f.err
}

type principalKey map[string]identity.Principal

func (k principalKey) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	p, ok := k[token]
	if !ok {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return p, nil
}

type stubAuthorizer struct {
	allow bool
	perms []identity.Perm
}

func (a *stubAuthorizer) Can(_ identity.Principal, perm identity.Perm) bool {
	a.perms = append(a.perms, perm)
	return a.allow
}

func TestRequirePerm(t *testing.T) {
	tests := []struct {
		name       string
		authz      Authorizer
		principal  *identity.Principal
		perm       identity.Perm
		wantStatus int
		wantNext   bool
		wantBody   string
	}{
		{
			name:       "viewer can read links",
			authz:      identity.NewMapAuthorizer(),
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorUser, Role: identity.RoleViewer},
			perm:       identity.PermLinksRead,
			wantStatus: http.StatusNoContent,
			wantNext:   true,
		},
		{
			name:       "viewer cannot write links",
			authz:      identity.NewMapAuthorizer(),
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorUser, Role: identity.RoleViewer},
			perm:       identity.PermLinksWrite,
			wantStatus: http.StatusForbidden,
			wantBody:   `{"code":"FORBIDDEN","message":"forbidden"}`,
		},
		{
			name:       "member can write links",
			authz:      identity.NewMapAuthorizer(),
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorUser, Role: identity.RoleMember},
			perm:       identity.PermLinksWrite,
			wantStatus: http.StatusNoContent,
			wantNext:   true,
		},
		{
			name:       "member cannot write members",
			authz:      identity.NewMapAuthorizer(),
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorUser, Role: identity.RoleMember},
			perm:       identity.PermMembersWrite,
			wantStatus: http.StatusForbidden,
			wantBody:   `{"code":"FORBIDDEN","message":"forbidden"}`,
		},
		{
			name:       "admin can write members",
			authz:      identity.NewMapAuthorizer(),
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorUser, Role: identity.RoleAdmin},
			perm:       identity.PermMembersWrite,
			wantStatus: http.StatusNoContent,
			wantNext:   true,
		},
		{
			name:       "owner can write members",
			authz:      identity.NewMapAuthorizer(),
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorUser, Role: identity.RoleOwner},
			perm:       identity.PermMembersWrite,
			wantStatus: http.StatusNoContent,
			wantNext:   true,
		},
		{
			name:       "readonly api key can read links",
			authz:      identity.NewMapAuthorizer(),
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorAPIKey, Scopes: []identity.Perm{identity.PermLinksRead}},
			perm:       identity.PermLinksRead,
			wantStatus: http.StatusNoContent,
			wantNext:   true,
		},
		{
			name:       "readonly api key cannot write links",
			authz:      identity.NewMapAuthorizer(),
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorAPIKey, Scopes: []identity.Perm{identity.PermLinksRead}},
			perm:       identity.PermLinksWrite,
			wantStatus: http.StatusForbidden,
			wantBody:   `{"code":"FORBIDDEN","message":"forbidden"}`,
		},
		{
			name:       "missing principal fails closed with 500",
			authz:      identity.NewMapAuthorizer(),
			perm:       identity.PermLinksRead,
			wantStatus: http.StatusInternalServerError,
			wantBody:   `{"code":"INTERNAL_ERROR","message":"internal error"}`,
		},
		{
			name:       "nil authorizer fails closed with 500",
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorUser, Role: identity.RoleOwner},
			perm:       identity.PermLinksRead,
			wantStatus: http.StatusInternalServerError,
			wantBody:   `{"code":"INTERNAL_ERROR","message":"internal error"}`,
		},
		{
			name:       "custom authorizer deny skips next",
			authz:      &stubAuthorizer{allow: false},
			principal:  &identity.Principal{Tenant: tenant.Tenant{ID: 1}, ActorKind: identity.ActorUser, Role: identity.RoleOwner},
			perm:       identity.PermLinksRead,
			wantStatus: http.StatusForbidden,
			wantBody:   `{"code":"FORBIDDEN","message":"forbidden"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			})
			srv := newServer(serverDeps{
				logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
				requestTimeout: 5 * time.Second,
				registry:       newTestRegistry(),
				authorizer:     tt.authz,
			})

			req := httptest.NewRequest(http.MethodGet, "/api/v1/probe", nil)
			if tt.principal != nil {
				req = req.WithContext(withPrincipal(req.Context(), *tt.principal))
			}
			rec := httptest.NewRecorder()
			srv.requirePerm(tt.perm, next).ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if called != tt.wantNext {
				t.Errorf("next called = %v, want %v", called, tt.wantNext)
			}
			if tt.wantBody != "" && rec.Body.String() != tt.wantBody {
				t.Errorf("body = %q, want %q", rec.Body.String(), tt.wantBody)
			}
		})
	}
}

/*
TestRateLimitRunsBeforeRequirePerm 验证限流在鉴权之后、权限校验之前执行：
超限请求应先返回 429 而不是 403，并且不再调用 Authorizer。
*/
func TestRateLimitRunsBeforeRequirePerm(t *testing.T) {
	authz := &stubAuthorizer{allow: false}
	srv := newServer(serverDeps{
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		requestTimeout: 5 * time.Second,
		registry:       newTestRegistry(),
		keys:           tenantKey{testAPIKey: {ID: 1, RateLimit: 1}},
		authorizer:     authz,
		modules:        []Module{probeConsoleModule{}},
	})
	handler := srv.Routes()

	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
	authorize(req1)
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusForbidden {
		t.Fatalf("first status = %d, want 403, body = %s", rec1.Code, rec1.Body.String())
	}
	if len(authz.perms) != 1 {
		t.Fatalf("authz calls after first request = %d, want 1", len(authz.perms))
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
	authorize(req2)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429, body = %s", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("Retry-After") == "" {
		t.Error("expected Retry-After header on 429 response")
	}
	if len(authz.perms) != 1 {
		t.Errorf("authz calls after rate limited request = %d, want 1", len(authz.perms))
	}
}

func TestAuthenticateInjectsTenantIDIntoLogContext(t *testing.T) {
	var buf bytes.Buffer
	baseLogger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo, Service: "console"})
	downstreamLogger := baseLogger.With("component", "cache")

	srv := newServer(serverDeps{
		logger:         baseLogger,
		requestTimeout: 5 * time.Second,
		registry:       newTestRegistry(),
		keys: principalKey{testAPIKey: {
			Tenant:    tenant.Tenant{ID: 77},
			ActorKind: identity.ActorAPIKey,
			ActorID:   10,
			Scopes:    []identity.Perm{identity.PermLinksRead},
		}},
		authorizer: identity.NewMapAuthorizer(),
	})

	wrapped := srv.base.Handler(func(mux *http.ServeMux) {
		mux.Handle("GET /probe", srv.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			downstreamLogger.WarnContext(r.Context(), "cache fallback")
			w.WriteHeader(http.StatusNoContent)
		})))
	})

	req := httptest.NewRequest(http.MethodGet, "/probe", nil)
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	req.Header.Set("X-Request-ID", "req-tenant-77")
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	serverReqID := rec.Header().Get("X-Request-ID")
	if serverReqID == "" || serverReqID == "req-tenant-77" {
		t.Fatalf("server X-Request-ID = %q, want generated server id != inbound", serverReqID)
	}

	var sawDownstream, sawAccess bool
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("decode log: %v\n%s", err, line)
		}
		switch entry["msg"] {
		case "cache fallback":
			sawDownstream = true
			if entry["request_id"] != serverReqID || entry["client_request_id"] != "req-tenant-77" || entry["tenant_id"] != float64(77) || entry["service"] != "console" {
				t.Errorf("downstream log = %+v", entry)
			}
		case "request":
			sawAccess = true
			if entry["request_id"] != serverReqID || entry["client_request_id"] != "req-tenant-77" || entry["tenant_id"] != float64(77) ||
				entry["actor"] != "api_key:10" || entry["route"] != "GET /probe" {
				t.Errorf("access log missing enriched fields: %+v", entry)
			}
		}
	}
	if !sawDownstream || !sawAccess {
		t.Fatalf("sawDownstream=%v sawAccess=%v\n%s", sawDownstream, sawAccess, buf.String())
	}
}
