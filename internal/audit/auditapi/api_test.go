package auditapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/audit"
	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/tenant"
)

type fakeAuditLogStore struct {
	listFn   func(ctx context.Context, opts audit.ListOptions) ([]audit.Event, error)
	lastOpts audit.ListOptions
	calls    int
}

func (f *fakeAuditLogStore) ListAuditLogs(ctx context.Context, opts audit.ListOptions) ([]audit.Event, error) {
	f.calls++
	f.lastOpts = opts
	return f.listFn(ctx, opts)
}

type noopLinkStore struct{}

func (noopLinkStore) Create(context.Context, *link.Link) error { return nil }
func (noopLinkStore) List(context.Context, link.ListOptions) ([]link.AdminLink, error) {
	return nil, nil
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
	userID int64
	role   identity.Role
	orgID  int64
}

func (s *stubSessionStore) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}

func (s *stubSessionStore) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{
		User: identity.User{ID: s.userID, Email: "owner@example.com", Name: "Owner"},
	}, nil
}

func (s *stubSessionStore) RevokeSession(context.Context, string) error { return nil }

func (s *stubSessionStore) AuthenticateSessionForOrg(context.Context, string, int64) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: s.orgID},
		ActorKind: identity.ActorUser,
		ActorID:   s.userID,
		Role:      s.role,
	}, nil
}

type allowAPIKeyAuth struct{}

func (allowAPIKeyAuth) Authenticate(_ context.Context, _ string) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   99,
		Scopes:    identity.AllAPIKeyScopes(),
	}, nil
}

type permissiveAuthorizer struct{}

func (permissiveAuthorizer) Can(identity.Principal, identity.Perm) bool { return true }

type fixedAuditModule struct {
	handler *auditHandler
}

func (m fixedAuditModule) Name() string { return console.ModuleAudit }

func (m fixedAuditModule) RegisterRoutes(r console.RouteRegistrar) {
	r.Mux.Handle("GET "+console.APIV1Prefix+"/audit-logs", r.UserConsole(identity.PermAuditRead, m.handler.handleList))
}

func newTestRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector())
	return reg
}

func TestNewModuleNilReturnsNil(t *testing.T) {
	if got := NewModule(nil); got != nil {
		t.Fatalf("NewModule(nil) = %v, want nil", got)
	}
}

func TestAuditLogsHandlerPermissionsValidationAndPagination(t *testing.T) {
	sessionTok, _, _ := identity.SessionToken.Generate()
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	actorID := int64(7)

	auditStore := &fakeAuditLogStore{
		listFn: func(_ context.Context, opts audit.ListOptions) ([]audit.Event, error) {
			if opts.Action == audit.ActionLinkBan {
				return []audit.Event{
					{
						ID:         5,
						TenantID:   opts.TenantID,
						ActorKind:  audit.ActorSystem,
						Action:     audit.ActionLinkBan,
						TargetType: audit.TargetLink,
						TargetID:   "AbC12345",
						RequestID:  "job:42",
						Metadata:   json.RawMessage(`{"reason":"phishing"}`),
						CreatedAt:  now,
					},
				}, nil
			}
			// Limit=3 表示请求方 pageLimit=2，返回 3 条触发 next_cursor。
			return []audit.Event{
				{
					ID:         12,
					TenantID:   opts.TenantID,
					ActorKind:  audit.ActorUser,
					ActorID:    &actorID,
					ActorEmail: "alice@example.com",
					ActorName:  "Alice",
					Action:     audit.ActionAPIKeyIssue,
					TargetType: audit.TargetAPIKey,
					TargetID:   "9",
					RequestID:  "req-12",
					Metadata:   json.RawMessage(`{"scopes":["links:read"]}`),
					CreatedAt:  now,
				},
				{
					ID:         11,
					TenantID:   opts.TenantID,
					ActorKind:  audit.ActorOperator,
					Action:     audit.ActionLinkUnban,
					TargetType: audit.TargetLink,
					TargetID:   "AbC12345",
					Metadata:   json.RawMessage(`{}`),
					CreatedAt:  now.Add(-time.Minute),
				},
				{
					ID:         10,
					TenantID:   opts.TenantID,
					ActorKind:  audit.ActorAPIKey,
					ActorID:    &actorID,
					Action:     audit.ActionLinkCreate,
					TargetType: audit.TargetLink,
					TargetID:   "XyZ98765",
					Metadata:   json.RawMessage(`{}`),
					CreatedAt:  now.Add(-2 * time.Minute),
				},
			}, nil
		},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := newAuditHandler(logger, auditStore)
	fixedNow := now.Add(time.Minute)
	handler.now = func() time.Time { return fixedNow }

	makeHandler := func(role identity.Role, authz console.Authorizer) http.Handler {
		return console.New(logger, noopLinkStore{}, 2*time.Second, newTestRegistry(), console.Options{
			Keys:       allowAPIKeyAuth{},
			Authorizer: authz,
			Sessions:   &stubSessionStore{userID: 7, role: role, orgID: 1},
			Modules:    []console.Module{fixedAuditModule{handler: handler}},
		}).Routes()
	}

	doSession := func(h http.Handler, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. owner / admin 成功读取，带 Cache-Control: no-store、默认 30 天时间窗与复合 next_cursor。
	hOwner := makeHandler(identity.RoleOwner, identity.NewMapAuthorizer())
	rec := doSession(hOwner, "/api/v1/audit-logs?limit=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner GET /audit-logs = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var resp listAuditLogsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	wantCursor := strconv.FormatInt(now.Add(-time.Minute).UTC().UnixNano(), 10) + ":11"
	if len(resp.Items) != 2 || resp.NextCursor != wantCursor {
		t.Fatalf("resp = %+v, want 2 items and next_cursor=%s", resp, wantCursor)
	}
	if resp.Items[0].ActorEmail != "alice@example.com" || resp.Items[0].ActorName != "Alice" || resp.Items[0].RequestID != "req-12" {
		t.Fatalf("first item = %+v", resp.Items[0])
	}
	if auditStore.lastOpts.From == nil || !auditStore.lastOpts.From.Equal(fixedNow.UTC().Add(-audit.DefaultListWindow)) || auditStore.lastOpts.To != nil {
		t.Fatalf("default time window = (%v, %v), want from=%v to=nil", auditStore.lastOpts.From, auditStore.lastOpts.To, fixedNow.UTC().Add(-audit.DefaultListWindow))
	}

	// admin + action + target_type + target_id + request_id + meta_key/meta_value + 复合 cursor + to 锚定 30 天窗。
	hAdmin := makeHandler(identity.RoleAdmin, identity.NewMapAuthorizer())
	cursorTS := now.Add(-10 * time.Minute).UTC()
	compositeCursor := strconv.FormatInt(cursorTS.UnixNano(), 10) + ":20"
	toAnchor := now.Add(-5 * time.Minute).UTC()
	q := url.Values{}
	q.Set("action", "link.ban")
	q.Set("cursor", compositeCursor)
	q.Set("limit", "5")
	q.Set("to", toAnchor.Format(time.RFC3339))
	q.Set("target_type", "link")
	q.Set("target_id", "AbC12345")
	q.Set("request_id", "job:42")
	q.Set("meta_key", "previous_url")
	q.Set("meta_value", "https://legacy.example.com/v1")
	rec = doSession(hAdmin, "/api/v1/audit-logs?"+q.Encode())
	if rec.Code != http.StatusOK {
		t.Fatalf("admin filtered GET /audit-logs = %d (%s)", rec.Code, rec.Body.String())
	}
	if auditStore.lastOpts.TenantID != 1 || auditStore.lastOpts.Action != audit.ActionLinkBan ||
		auditStore.lastOpts.Limit != 6 || auditStore.lastOpts.Cursor == nil ||
		auditStore.lastOpts.Cursor.ID != 20 || !auditStore.lastOpts.Cursor.CreatedAt.Equal(cursorTS) ||
		auditStore.lastOpts.TargetType != audit.TargetLink || auditStore.lastOpts.TargetID != "AbC12345" ||
		auditStore.lastOpts.RequestID != "job:42" ||
		auditStore.lastOpts.MetaKey != audit.MetaKeyPreviousURL || auditStore.lastOpts.MetaValue != "https://legacy.example.com/v1" ||
		auditStore.lastOpts.To == nil || !auditStore.lastOpts.To.Equal(toAnchor) ||
		auditStore.lastOpts.From == nil || !auditStore.lastOpts.From.Equal(toAnchor.Add(-audit.DefaultListWindow)) {
		t.Fatalf("lastOpts = %+v", auditStore.lastOpts)
	}

	// 2. member / viewer 无权查看（403）；未登录返回 401；均有零存储调用。
	callsBeforeDeny := auditStore.calls
	for _, role := range []identity.Role{identity.RoleMember, identity.RoleViewer} {
		rec = doSession(makeHandler(role, identity.NewMapAuthorizer()), "/api/v1/audit-logs")
		if rec.Code != http.StatusForbidden {
			t.Errorf("role %s GET /audit-logs = %d, want 403", role, rec.Code)
		}
	}
	unauthRec := httptest.NewRecorder()
	hOwner.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/api/v1/audit-logs", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated GET /audit-logs = %d, want 401", unauthRec.Code)
	}

	// 3. API Key 默认策略拒绝，且即使放开自定义 Authorizer，r.UserConsole 纵深防御仍拦截（403 + no-store）且不触达存储。
	for _, h := range []http.Handler{hOwner, makeHandler(identity.RoleOwner, permissiveAuthorizer{})} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/audit-logs", nil)
		req.Header.Set("Authorization", "Bearer "+apiKeyTok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("API Key GET /audit-logs = %d, want 403", rec.Code)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("API Key 403 Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
	}
	if auditStore.calls != callsBeforeDeny {
		t.Fatalf("auditStore.calls increased on denied requests: before=%d after=%d", callsBeforeDeny, auditStore.calls)
	}

	// 4. 非法查询参数（含旧单整数 cursor）一律返回 400 且不触达存储。
	tooOldFrom := fixedNow.Add(-(audit.MaxListWindow + time.Hour)).UTC().Format(time.RFC3339)
	spanFrom := fixedNow.Add(-400 * 24 * time.Hour).UTC().Format(time.RFC3339)
	spanTo := fixedNow.UTC().Format(time.RFC3339)
	callsBeforeInvalid := auditStore.calls
	for _, bad := range []string{
		"/api/v1/audit-logs?limit=0",
		"/api/v1/audit-logs?limit=101",
		"/api/v1/audit-logs?limit=abc",
		"/api/v1/audit-logs?action=unknown.op",
		"/api/v1/audit-logs?cursor=0",
		"/api/v1/audit-logs?cursor=20",
		"/api/v1/audit-logs?cursor=-5",
		"/api/v1/audit-logs?cursor=notnum",
		"/api/v1/audit-logs?cursor=0:20",
		"/api/v1/audit-logs?cursor=1700000000000000000:0",
		"/api/v1/audit-logs?from=bad-time",
		"/api/v1/audit-logs?to=bad-time",
		"/api/v1/audit-logs?from=" + fixedNow.Format(time.RFC3339) + "&to=" + now.Add(-time.Hour).Format(time.RFC3339),
		"/api/v1/audit-logs?from=" + tooOldFrom,
		"/api/v1/audit-logs?from=" + spanFrom + "&to=" + spanTo,
		"/api/v1/audit-logs?target_type=invalid",
		"/api/v1/audit-logs?target_id=AbCd1234",
		"/api/v1/audit-logs?target_type=link&target_id=ab%00cd",
		"/api/v1/audit-logs?target_type=link&target_id=" + strings.Repeat("x", audit.MaxTargetIDLen+1),
		"/api/v1/audit-logs?request_id=req%001",
		"/api/v1/audit-logs?request_id=" + strings.Repeat("r", audit.MaxRequestIDLen+1),
		"/api/v1/audit-logs?meta_key=url",
		"/api/v1/audit-logs?meta_value=https://example.com",
		"/api/v1/audit-logs?meta_key=ip&meta_value=1.2.3.4",
		"/api/v1/audit-logs?meta_key=url&meta_value=https://example.com/%00",
		"/api/v1/audit-logs?meta_key=url&meta_value=" + strings.Repeat("m", audit.MaxMetaValueLen+1),
	} {
		rec := doSession(hOwner, bad)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400 (%s)", bad, rec.Code, rec.Body.String())
		}
	}
	if auditStore.calls != callsBeforeInvalid {
		t.Errorf("auditStore.calls increased on invalid query params: before=%d after=%d", callsBeforeInvalid, auditStore.calls)
	}

	// 5. 客户端已取消请求时直接短路，不触达存储。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledReq := httptest.NewRequest(http.MethodGet, "/api/v1/audit-logs", nil).WithContext(canceledCtx)
	canceledReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
	canceledReq.Header.Set("X-Org-ID", "1")
	canceledRec := httptest.NewRecorder()
	NewModule(auditStore) // 确保对外构造器路径也被覆盖。
	hOwner.ServeHTTP(canceledRec, canceledReq)
	if auditStore.calls != callsBeforeInvalid {
		t.Errorf("auditStore.calls increased on canceled request: before=%d after=%d", callsBeforeInvalid, auditStore.calls)
	}
}
