package console

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/link"
)

type fixedAuditModule struct {
	handler *auditHandler
}

func (m fixedAuditModule) Name() string { return ModuleAudit }

func (m fixedAuditModule) RegisterRoutes(r RouteRegistrar) {
	r.Mux.Handle("GET "+apiV1Prefix+"/audit-logs", r.UserConsole(identity.PermAuditRead, m.handler.handleList))
}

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

type permissiveAuthorizer struct{}

func (permissiveAuthorizer) Can(identity.Principal, identity.Perm) bool { return true }

type metaCaptureStore struct {
	stubStore
	createMeta audit.Meta
	hasMeta    bool
}

func (m *metaCaptureStore) Create(ctx context.Context, l *link.Link) error {
	m.createMeta, m.hasMeta = audit.MetaFrom(ctx)
	return m.stubStore.Create(ctx, l)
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

	auditHandler := newAuditHandler(selfServiceLogger(), auditStore)
	fixedNow := now.Add(time.Minute)
	auditHandler.now = func() time.Time { return fixedNow }

	makeHandler := func(role identity.Role, authz Authorizer) http.Handler {
		return New(selfServiceLogger(), &stubStore{}, 2*time.Second, prometheus.NewRegistry(), Options{
			Keys:       selfServiceAPIKeyAuth{scopes: identity.AllAPIKeyScopes()},
			Authorizer: authz,
			Sessions:   &selfServiceSessionStore{userID: 7, role: role, orgID: 1},
			Modules:    []Module{fixedAuditModule{handler: auditHandler}},
		}).Routes()
	}

	doSession := func(h http.Handler, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionTok})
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

	// 2. member / viewer 无权查看（403）；未登录返回 401。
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

	// 3. API Key 默认策略拒绝，且即使放开自定义 Authorizer，handler 纵深防御仍拦截（403）。
	for _, h := range []http.Handler{hOwner, makeHandler(identity.RoleOwner, permissiveAuthorizer{})} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/audit-logs", nil)
		req.Header.Set("Authorization", "Bearer "+apiKeyTok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("API Key GET /audit-logs = %d, want 403", rec.Code)
		}
	}

	// 4. 非法查询参数（含旧单整数 cursor）一律返回 400。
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
}

func TestAuditMetaPropagationInMiddlewareAndOrgCreate(t *testing.T) {
	sessionTok, _, _ := identity.SessionToken.Generate()
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()

	capture := &metaCaptureStore{}
	var orgMeta audit.Meta
	var hasOrgMeta bool
	orgs := &fakeOrgStore{
		createFn: func(ctx context.Context, _ int64, name string, _ int) (identity.CreatedOrg, error) {
			orgMeta, hasOrgMeta = audit.MetaFrom(ctx)
			return identity.CreatedOrg{ID: 42, Name: name, Role: identity.RoleOwner, CreatedAt: time.Now().UTC()}, nil
		},
	}

	sess := &selfServiceSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1}
	h := New(selfServiceLogger(), capture, 2*time.Second, prometheus.NewRegistry(), Options{
		Keys:       selfServiceAPIKeyAuth{scopes: identity.AllAPIKeyScopes()},
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sess,
		Modules:    []Module{NewOrgsModule(sess, orgs)},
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

	// 自助建组织：ActorUser + ActorID=7 + 服务端签发 RequestID。
	req = httptest.NewRequest(http.MethodPost, "/api/v1/orgs", strings.NewReader(`{"name":"Meta Org"}`))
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
