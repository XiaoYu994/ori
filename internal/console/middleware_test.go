package console

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/tenant"
)

type middlewareCountingSessionMgr struct {
	getInfoCalls int
	info         identity.SessionInfo
}

func (m *middlewareCountingSessionMgr) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}

func (m *middlewareCountingSessionMgr) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	m.getInfoCalls++
	return m.info, nil
}

func (m *middlewareCountingSessionMgr) RevokeSession(context.Context, string) error {
	return nil
}

func (m *middlewareCountingSessionMgr) AuthenticateSessionForOrg(context.Context, string, int64) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorUser,
		ActorID:   7,
		Role:      identity.RoleOwner,
	}, nil
}

type middlewareAllowAllAuthorizer struct{}

func (middlewareAllowAllAuthorizer) Can(identity.Principal, identity.Perm) bool { return true }

type middlewareAPIKeyAuth struct{}

func (middlewareAPIKeyAuth) Authenticate(context.Context, string) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   99,
		Scopes:    identity.AllAPIKeyScopes(),
	}, nil
}

type middlewareSpyStore struct {
	calls int
}

func (s *middlewareSpyStore) Create(context.Context, *link.Link) error { s.calls++; return nil }
func (s *middlewareSpyStore) List(context.Context, link.ListOptions) ([]link.AdminLink, error) {
	s.calls++
	return nil, nil
}
func (s *middlewareSpyStore) GetForTenant(context.Context, int64, string) (*link.AdminLink, error) {
	s.calls++
	return nil, link.ErrNotFound
}
func (s *middlewareSpyStore) Update(context.Context, int64, string, link.Update) (*link.AdminLink, error) {
	s.calls++
	return nil, link.ErrNotFound
}
func (s *middlewareSpyStore) Delete(context.Context, int64, string) error { s.calls++; return nil }
func (s *middlewareSpyStore) Restore(context.Context, int64, string) (*link.AdminLink, error) {
	s.calls++
	return nil, link.ErrNotFound
}
func (s *middlewareSpyStore) PermanentDelete(context.Context, int64, string) error {
	s.calls++
	return link.ErrNotFound
}

func (s *middlewareSpyStore) ListMembers(context.Context, int64) ([]identity.Member, error) {
	s.calls++
	return nil, nil
}
func (s *middlewareSpyStore) UpdateMemberRole(context.Context, identity.UpdateMemberRoleParams) (identity.Member, error) {
	s.calls++
	return identity.Member{}, nil
}
func (s *middlewareSpyStore) RemoveMember(context.Context, identity.RemoveMemberParams) error {
	s.calls++
	return nil
}

func (s *middlewareSpyStore) ListInvitations(context.Context, int64) ([]identity.Invitation, error) {
	s.calls++
	return nil, nil
}
func (s *middlewareSpyStore) CreateOrgInvitation(context.Context, identity.CreateInvitationParams) (identity.IssuedInvitation, error) {
	s.calls++
	return identity.IssuedInvitation{}, nil
}
func (s *middlewareSpyStore) RevokeInvitation(context.Context, identity.RevokeInvitationParams) error {
	s.calls++
	return nil
}
func (s *middlewareSpyStore) PreviewInvitation(context.Context, string, int64) (identity.InvitationPreview, error) {
	s.calls++
	return identity.InvitationPreview{}, nil
}
func (s *middlewareSpyStore) AcceptInvitation(context.Context, identity.AcceptInvitationParams) (identity.AcceptedInvitation, error) {
	s.calls++
	return identity.AcceptedInvitation{}, nil
}

func (s *middlewareSpyStore) ListOrgAPIKeys(context.Context, int64) ([]identity.APIKeyInfo, error) {
	s.calls++
	return nil, nil
}
func (s *middlewareSpyStore) IssueOrgAPIKey(context.Context, identity.IssueOrgAPIKeyParams) (identity.IssuedOrgAPIKey, error) {
	s.calls++
	return identity.IssuedOrgAPIKey{}, nil
}
func (s *middlewareSpyStore) RevokeOrgAPIKey(context.Context, int64, int64) error {
	s.calls++
	return nil
}

type metaCaptureStore struct {
	stubStore
	createMeta audit.Meta
	hasMeta    bool
}

func (m *metaCaptureStore) Create(ctx context.Context, l *link.Link) error {
	m.createMeta, m.hasMeta = audit.MetaFrom(ctx)
	return m.stubStore.Create(ctx, l)
}

type stubUserConsoleModule struct {
	calls *int
}

func (m stubUserConsoleModule) Name() string { return "user_console_probe" }

func (m stubUserConsoleModule) RegisterRoutes(r RouteRegistrar) {
	hit := func(w http.ResponseWriter, _ *http.Request) {
		*m.calls++
		w.WriteHeader(http.StatusOK)
	}
	r.Mux.Handle("GET "+APIV1Prefix+"/probe-user", r.UserConsole(identity.PermMembersRead, hit))
	r.Mux.Handle("POST "+APIV1Prefix+"/probe-user", r.UserConsole(identity.PermMembersWrite, hit))
	r.Mux.Handle("DELETE "+APIV1Prefix+"/probe-user/{id}", r.UserConsole(identity.PermAPIKeysWrite, hit))
}

type stubSessionWriteModule struct {
	sessions SessionManager
	onCall   func(ctx context.Context)
}

func (m stubSessionWriteModule) Name() string { return "session_write_probe" }

func (m stubSessionWriteModule) RegisterRoutes(r RouteRegistrar) {
	r.Mux.Handle("POST "+APIV1Prefix+"/probe-session-write", r.IPRateLimit(
		RequireSession(r.Logger, m.sessions, r.CSRF, SessionGuardOptions{WriteAction: true})(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if m.onCall != nil {
				m.onCall(req.Context())
			}
			w.WriteHeader(http.StatusCreated)
		})),
	))
}

func TestUserConsoleRouteDefenseInDepth(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	spy := &middlewareSpyStore{}
	sess := &middlewareCountingSessionMgr{}
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()

	h := New(logger, spy, 2*time.Second, prometheus.NewRegistry(), Options{
		Keys:       middlewareAPIKeyAuth{},
		Authorizer: middlewareAllowAllAuthorizer{},
		Sessions:   sess,
		Modules:    []Module{stubUserConsoleModule{calls: &spy.calls}},
	}).Routes()

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/probe-user", ""},
		{http.MethodPost, "/api/v1/probe-user", `{}`},
		{http.MethodDelete, "/api/v1/probe-user/2", ""},
	}

	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
			req.Header.Set("Authorization", "Bearer "+apiKeyTok)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
			if spy.calls != 0 {
				t.Fatalf("store calls = %d, want 0", spy.calls)
			}
		})
	}
}

func TestAuditMetaPropagationInMiddlewareAndOrgCreate(t *testing.T) {
	sessionTok, _, _ := identity.SessionToken.Generate()
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()

	capture := &metaCaptureStore{}
	var orgMeta audit.Meta
	var hasOrgMeta bool

	sess := &selfServiceSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1}
	h := New(selfServiceLogger(), capture, 2*time.Second, prometheus.NewRegistry(), Options{
		Keys:       selfServiceAPIKeyAuth{scopes: identity.AllAPIKeyScopes()},
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sess,
		Modules: []Module{stubSessionWriteModule{
			sessions: sess,
			onCall: func(ctx context.Context) {
				orgMeta, hasOrgMeta = audit.MetaFrom(ctx)
			},
		}},
	}).Routes()

	// 会话创建短链：ActorUser + ActorID=7 + 服务端签发 RequestID（忽略伪造 X-Request-ID）。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com/a"}`))
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionTok})
	req.Header.Set("X-Org-ID", "1")
	req.Header.Set("X-Request-ID", "req-session-create")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("session create = %d (%s)", rec.Code, rec.Body.String())
	}
	sessReqID := rec.Header().Get("X-Request-ID")
	if sessReqID == "" || sessReqID == "req-session-create" {
		t.Fatalf("server X-Request-ID = %q", sessReqID)
	}
	if !capture.hasMeta || capture.createMeta.ActorKind != audit.ActorUser || capture.createMeta.ActorID == nil || *capture.createMeta.ActorID != 7 || capture.createMeta.RequestID != sessReqID {
		t.Fatalf("session create audit meta = (%+v, %v), want RequestID=%q", capture.createMeta, capture.hasMeta, sessReqID)
	}

	// API Key 创建短链：ActorAPIKey + ActorID=99 + 服务端签发 RequestID。
	capture.hasMeta = false
	req = httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com/b"}`))
	req.Header.Set("Authorization", "Bearer "+apiKeyTok)
	req.Header.Set("X-Request-ID", "req-key-create")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("api key create = %d (%s)", rec.Code, rec.Body.String())
	}
	keyReqID := rec.Header().Get("X-Request-ID")
	if keyReqID == "" || keyReqID == "req-key-create" {
		t.Fatalf("server X-Request-ID = %q", keyReqID)
	}
	if !capture.hasMeta || capture.createMeta.ActorKind != audit.ActorAPIKey || capture.createMeta.ActorID == nil || *capture.createMeta.ActorID != 99 || capture.createMeta.RequestID != keyReqID {
		t.Fatalf("api key create audit meta = (%+v, %v), want RequestID=%q", capture.createMeta, capture.hasMeta, keyReqID)
	}

	// 纯用户会话写请求（RequireSession WriteAction）：ActorUser + ActorID=7 + 服务端签发 RequestID。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/probe-session-write", strings.NewReader(`{}`))
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionTok})
	req.Header.Set("X-Request-ID", "req-org-create")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create org = %d (%s)", rec.Code, rec.Body.String())
	}
	orgReqID := rec.Header().Get("X-Request-ID")
	if orgReqID == "" || orgReqID == "req-org-create" {
		t.Fatalf("server X-Request-ID = %q", orgReqID)
	}
	if !hasOrgMeta || orgMeta.ActorKind != audit.ActorUser || orgMeta.ActorID == nil || *orgMeta.ActorID != 7 || orgMeta.RequestID != orgReqID {
		t.Fatalf("org create audit meta = (%+v, %v), want RequestID=%q", orgMeta, hasOrgMeta, orgReqID)
	}
}

func TestRequireSessionCanceledContextZeroSideEffects(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sess := &middlewareCountingSessionMgr{}
	nextCalls := 0
	mw := RequireSession(logger, sess, http.NewCrossOriginProtection(), SessionGuardOptions{WriteAction: true})(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			nextCalls++
		}),
	)

	sessionTok, _, _ := identity.SessionToken.Generate()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs", nil).WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionTok})
	rec := httptest.NewRecorder()

	mw.ServeHTTP(rec, req)
	if sess.getInfoCalls != 0 || nextCalls != 0 {
		t.Fatalf("side effects on canceled ctx: getInfoCalls=%d nextCalls=%d, want 0/0", sess.getInfoCalls, nextCalls)
	}
}
