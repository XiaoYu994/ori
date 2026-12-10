package linkapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/link/linkmem"
	"ori/internal/tenant"
)

const testAPIKey = "orik_00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

type allowKey struct{}

func (allowKey) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	if token == testAPIKey {
		return identity.Principal{
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   1,
			Scopes:    identity.AllAPIKeyScopes(),
		}, nil
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}

func authorize(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
}

func newTestRegistry() *prometheus.Registry {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector())
	return registry
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type stubAdmin struct {
	listFn    func(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error)
	getFn     func(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error)
	updFn     func(ctx context.Context, tenantID int64, code string, domainID *int64, u link.Update) (*link.AdminLink, error)
	delFn     func(ctx context.Context, tenantID int64, code string, domainID *int64) (link.DeleteResult, error)
	restoreFn func(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error)
	purgeFn   func(ctx context.Context, tenantID int64, code string, domainID *int64) (link.DeleteResult, error)
	bulkFn    func(ctx context.Context, tenantID int64, req link.BulkActionRequest) (*link.BulkActionResult, error)
}

func (s *stubAdmin) List(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
	if s.listFn != nil {
		return s.listFn(ctx, opts)
	}
	return nil, nil
}
func (s *stubAdmin) GetForTenant(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error) {
	if s.getFn != nil {
		return s.getFn(ctx, tenantID, code, domainID)
	}
	return nil, link.ErrNotFound
}
func (s *stubAdmin) Update(ctx context.Context, tenantID int64, code string, domainID *int64, u link.Update) (*link.AdminLink, error) {
	if s.updFn != nil {
		return s.updFn(ctx, tenantID, code, domainID, u)
	}
	return nil, link.ErrNotFound
}
func (s *stubAdmin) Delete(ctx context.Context, tenantID int64, code string, domainID *int64) (link.DeleteResult, error) {
	if s.delFn != nil {
		return s.delFn(ctx, tenantID, code, domainID)
	}
	return link.DeleteResult{}, nil
}
func (s *stubAdmin) Restore(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error) {
	if s.restoreFn != nil {
		return s.restoreFn(ctx, tenantID, code, domainID)
	}
	return nil, link.ErrNotFound
}
func (s *stubAdmin) PermanentDelete(ctx context.Context, tenantID int64, code string, domainID *int64) (link.DeleteResult, error) {
	if s.purgeFn != nil {
		return s.purgeFn(ctx, tenantID, code, domainID)
	}
	return link.DeleteResult{}, link.ErrNotFound
}
func (s *stubAdmin) BulkAction(ctx context.Context, tenantID int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
	if s.bulkFn != nil {
		return s.bulkFn(ctx, tenantID, req)
	}
	return &link.BulkActionResult{Action: req.Action, Requested: len(req.Codes)}, nil
}

type combinedLinkStore struct {
	LinkCreator
	LinkAdminStore
}

func newCombinedStore(creator LinkCreator, admin LinkAdminStore) LinkStore {
	if creator == nil {
		creator = linkmem.New()
	}
	if admin == nil {
		admin = &stubAdmin{}
	}
	return combinedLinkStore{LinkCreator: creator, LinkAdminStore: admin}
}

type stubNamedModule struct{ name string }

func (m stubNamedModule) Name() string                          { return m.name }
func (m stubNamedModule) RegisterRoutes(console.RouteRegistrar) {}

type stubStatsPermModule struct{ onCall func() }

func (stubStatsPermModule) Name() string { return console.ModuleAnalytics }
func (m stubStatsPermModule) RegisterRoutes(r console.RouteRegistrar) {
	r.Mux.Handle("GET "+console.APIV1Prefix+"/links/{code}/stats", r.Console(identity.PermStatsRead, func(w http.ResponseWriter, _ *http.Request) {
		if m.onCall != nil {
			m.onCall()
		}
		w.WriteHeader(http.StatusOK)
	}))
}

func newLinksTestServer(creator LinkCreator) *console.Server {
	return console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    []console.Module{NewLinksModule(newCombinedStore(creator, nil))},
	})
}

func newAdminTestServer(admin *stubAdmin) *console.Server {
	return console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules: []console.Module{
			NewLinksModule(newCombinedStore(linkmem.New(), admin)),
			stubNamedModule{name: console.ModuleAnalytics},
		},
	})
}

func doAdminRequest(t *testing.T, handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	authorize(req)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

type countingStore struct{ creates int }

func (s *countingStore) Create(context.Context, *link.Link) error {
	s.creates++
	return nil
}

type stubAuthorizer struct {
	allow bool
	perms []identity.Perm
}

func (a *stubAuthorizer) Can(_ identity.Principal, perm identity.Perm) bool {
	a.perms = append(a.perms, perm)
	return a.allow
}

type principalKey map[string]identity.Principal

func (k principalKey) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	p, ok := k[token]
	if !ok {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return p, nil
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

type fakeIdemEntry struct {
	id          int64
	requestHash []byte
	status      string
	resp        *console.IdempotencyResponse
}

type fakeIdemStore struct {
	nextID  int64
	entries map[string]*fakeIdemEntry
}

func newFakeIdemStore() *fakeIdemStore {
	return &fakeIdemStore{entries: make(map[string]*fakeIdemEntry)}
}

func (f *fakeIdemStore) key(scope console.IdempotencyScope, scopeID int64, route string, keyHash []byte) string {
	return fmt.Sprintf("%s:%d:%s:%x", scope, scopeID, route, keyHash)
}

func (f *fakeIdemStore) BeginIdempotency(_ context.Context, p console.IdempotencyBeginParams) (console.IdempotencyBeginResult, error) {
	k := f.key(p.ScopeKind, p.ScopeID, p.MethodRoute, p.KeyHash)
	if e, ok := f.entries[k]; ok {
		if !bytes.Equal(e.requestHash, p.RequestHash) {
			return console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeHashMismatch}, nil
		}
		if e.status == "in_progress" {
			return console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeInProgress}, nil
		}
		return console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeCompleted, Response: e.resp}, nil
	}
	f.nextID++
	f.entries[k] = &fakeIdemEntry{id: f.nextID, requestHash: bytes.Clone(p.RequestHash), status: "in_progress"}
	return console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeAcquired, RecordID: f.nextID}, nil
}

func (f *fakeIdemStore) CompleteIdempotency(_ context.Context, _ console.IdempotencyScope, _, recordID int64, resp console.IdempotencyResponse, _ time.Duration) error {
	for _, e := range f.entries {
		if e.id == recordID {
			e.status = "completed"
			hdr := make(map[string]string, len(resp.Headers))
			for k, v := range resp.Headers {
				hdr[k] = v
			}
			e.resp = &console.IdempotencyResponse{StatusCode: resp.StatusCode, Headers: hdr, Body: bytes.Clone(resp.Body)}
			return nil
		}
	}
	return errors.New("missing record")
}

func (f *fakeIdemStore) ReleaseIdempotency(_ context.Context, _ console.IdempotencyScope, _, recordID int64) error {
	for k, e := range f.entries {
		if e.id == recordID && e.status == "in_progress" {
			delete(f.entries, k)
			return nil
		}
	}
	return nil
}
