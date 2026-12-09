package auditapi

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/audit"
	"ori/internal/console"
	"ori/internal/identity"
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

func (m fixedAuditModule) StreamRoutes() []string {
	return []string{"GET " + console.APIV1Prefix + "/audit-logs/export"}
}

func (m fixedAuditModule) RegisterRoutes(r console.RouteRegistrar) {
	m.handler.shutdownCh = r.ShutdownCh
	r.Mux.Handle("GET "+console.APIV1Prefix+"/audit-logs", r.UserConsole(identity.PermAuditRead, m.handler.handleList))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/audit-logs/export", r.StreamUserConsole(identity.PermAuditRead, m.handler.handleExport))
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
		return console.New(logger, 2*time.Second, newTestRegistry(), console.Options{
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
	if auditStore.lastOpts.From == nil || !auditStore.lastOpts.From.Equal(fixedNow.UTC().Add(-audit.DefaultListWindow)) ||
		auditStore.lastOpts.To == nil || !auditStore.lastOpts.To.Equal(fixedNow.UTC().Add(time.Minute)) {
		t.Fatalf("default time window = (%v, %v), want from=%v to=%v", auditStore.lastOpts.From, auditStore.lastOpts.To, fixedNow.UTC().Add(-audit.DefaultListWindow), fixedNow.UTC().Add(time.Minute))
	}

	// admin + action + target_type + target_id + request_id + meta_key/meta_value + 复合 cursor + to 锚定 30 天窗。
	hAdmin := makeHandler(identity.RoleAdmin, identity.NewMapAuthorizer())
	cursorTS := now.Add(-10 * time.Minute).UTC()
	compositeCursor := strconv.FormatInt(cursorTS.UnixNano(), 10) + ":20"
	toAnchor := now.Add(-5 * time.Minute).UTC()
	q := url.Values{}
	q.Set("action", "link.ban")
	q.Set("actor_kind", "api_key")
	q.Set("actor_id", "99")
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
		auditStore.lastOpts.ActorKind != audit.ActorAPIKey || auditStore.lastOpts.ActorID == nil || *auditStore.lastOpts.ActorID != 99 ||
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
		"/api/v1/audit-logs?actor_kind=bot",
		"/api/v1/audit-logs?actor_id=7",
		"/api/v1/audit-logs?actor_kind=system&actor_id=7",
		"/api/v1/audit-logs?actor_kind=operator&actor_id=7",
		"/api/v1/audit-logs?actor_kind=user&actor_id=0",
		"/api/v1/audit-logs?actor_kind=api_key&actor_id=-1",
		"/api/v1/audit-logs?actor_kind=api_key&actor_id=abc",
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

func TestAuditLogsExport(t *testing.T) {
	sessionTok, _, _ := identity.SessionToken.Generate()
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()
	fixedNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	t.Run("multipage_keyset_snapshot_and_formula_sanitization", func(t *testing.T) {
		actorID := int64(9)
		var capturedOpts []audit.ListOptions
		auditStore := &fakeAuditLogStore{
			listFn: func(_ context.Context, opts audit.ListOptions) ([]audit.Event, error) {
				capturedOpts = append(capturedOpts, opts)
				if opts.Limit != auditExportBatchSize+1 {
					return nil, fmt.Errorf("unexpected limit %d", opts.Limit)
				}
				if opts.Cursor == nil {
					batch := make([]audit.Event, 0, auditExportBatchSize+1)
					for i := range auditExportBatchSize + 1 {
						id := int64(3000 - i)
						batch = append(batch, audit.Event{
							ID:         id,
							TenantID:   opts.TenantID,
							ActorKind:  audit.ActorUser,
							ActorID:    &actorID,
							ActorEmail: "+evil@example.com",
							ActorName:  "=cmd|' /C calc'!A0",
							Action:     audit.ActionLinkBulkImport,
							TargetType: audit.TargetImportJob,
							TargetID:   "-42",
							RequestID:  "@req-1",
							Metadata:   json.RawMessage("{\n  \"summary\": \"=1+1\"\n}"),
							CreatedAt:  fixedNow.Add(-time.Duration(i) * time.Second),
						})
					}
					return batch, nil
				}
				return []audit.Event{
					{
						ID:         2499,
						TenantID:   opts.TenantID,
						ActorKind:  audit.ActorSystem,
						Action:     audit.ActionLinkUpdate,
						TargetType: audit.TargetLink,
						TargetID:   "abc123",
						CreatedAt:  fixedNow.Add(-10 * time.Minute),
					},
				}, nil
			},
		}

		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		h := newAuditHandler(logger, auditStore)
		h.now = func() time.Time { return fixedNow }
		srv := console.New(logger, 2*time.Second, newTestRegistry(), console.Options{
			Keys:       allowAPIKeyAuth{},
			Authorizer: permissiveAuthorizer{},
			Sessions:   &stubSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1},
			Modules:    []console.Module{fixedAuditModule{handler: h}},
		})

		req := httptest.NewRequest(http.MethodGet, console.APIV1Prefix+"/audit-logs/export", nil)
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
			t.Fatalf("Content-Type = %q", ct)
		}
		if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="audit-logs.csv"` {
			t.Fatalf("Content-Disposition = %q", cd)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q", cc)
		}

		if len(capturedOpts) != 2 || capturedOpts[0].To == nil || !capturedOpts[0].To.Equal(fixedNow) {
			t.Fatalf("expected To anchored to %v across pages, got %+v", fixedNow, capturedOpts)
		}
		expectedCursorTime := fixedNow.Add(-time.Duration(auditExportBatchSize-1) * time.Second)
		if capturedOpts[1].Cursor == nil || capturedOpts[1].Cursor.ID != int64(3000-(auditExportBatchSize-1)) || !capturedOpts[1].Cursor.CreatedAt.Equal(expectedCursorTime) {
			t.Fatalf("unexpected page 2 cursor: %+v", capturedOpts[1].Cursor)
		}

		records, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
		if err != nil {
			t.Fatalf("parse csv: %v", err)
		}
		if len(records) != auditExportBatchSize+2 {
			t.Fatalf("rows = %d, want %d", len(records), auditExportBatchSize+2)
		}
		wantHeader := "id,created_at,actor_kind,actor_id,actor_email,actor_name,action,target_type,target_id,request_id,metadata"
		if strings.Join(records[0], ",") != wantHeader {
			t.Fatalf("header = %q, want %q", strings.Join(records[0], ","), wantHeader)
		}
		if records[1][4] != "'+evil@example.com" || records[1][5] != "'=cmd|' /C calc'!A0" || records[1][8] != "'-42" || records[1][9] != "'@req-1" {
			t.Fatalf("sanitization failed on row 1: %v", records[1])
		}
		if records[1][10] != `{"summary":"=1+1"}` {
			t.Fatalf("metadata = %q, want compact JSON", records[1][10])
		}
		lastRow := records[len(records)-1]
		if lastRow[0] != "2499" || lastRow[10] != "" {
			t.Fatalf("last row = %v", lastRow)
		}
	})

	t.Run("api_key_rejected_and_invalid_query_returns_json", func(t *testing.T) {
		auditStore := &fakeAuditLogStore{
			listFn: func(context.Context, audit.ListOptions) ([]audit.Event, error) {
				return nil, nil
			},
		}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		h := newAuditHandler(logger, auditStore)
		srv := console.New(logger, 2*time.Second, newTestRegistry(), console.Options{
			Keys:       allowAPIKeyAuth{},
			Authorizer: permissiveAuthorizer{},
			Sessions:   &stubSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1},
			Modules:    []console.Module{fixedAuditModule{handler: h}},
		})

		apiKeyReq := httptest.NewRequest(http.MethodGet, console.APIV1Prefix+"/audit-logs/export", nil)
		apiKeyReq.Header.Set("Authorization", "Bearer "+apiKeyTok)
		apiKeyRec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(apiKeyRec, apiKeyReq)
		if apiKeyRec.Code != http.StatusForbidden {
			t.Fatalf("API Key status = %d, want 403", apiKeyRec.Code)
		}
		if apiKeyRec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", apiKeyRec.Header().Get("Cache-Control"))
		}

		badReq := httptest.NewRequest(http.MethodGet, console.APIV1Prefix+"/audit-logs/export?action=invalid.action", nil)
		badReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		badReq.Header.Set("X-Org-ID", "1")
		badRec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("bad query status = %d, want 400", badRec.Code)
		}
		if ct := badRec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("Content-Type = %q, want JSON", ct)
		}
		if auditStore.calls != 0 {
			t.Fatalf("auditStore.calls = %d, want 0", auditStore.calls)
		}
	})

	t.Run("client_disconnect_stops_paging_and_exempts_short_timeout", func(t *testing.T) {
		mod := NewModule(&fakeAuditLogStore{})
		sr, ok := mod.(console.StreamRouteProvider)
		if !ok {
			t.Fatal("audit module does not implement StreamRouteProvider")
		}
		if routes := sr.StreamRoutes(); len(routes) != 1 || routes[0] != "GET "+console.APIV1Prefix+"/audit-logs/export" {
			t.Fatalf("StreamRoutes = %v", routes)
		}

		var (
			mu    sync.Mutex
			calls int
		)
		pageTwoCanceled := make(chan struct{})
		auditStore := &fakeAuditLogStore{
			listFn: func(ctx context.Context, _ audit.ListOptions) ([]audit.Event, error) {
				mu.Lock()
				calls++
				callNum := calls
				mu.Unlock()
				if callNum == 1 {
					time.Sleep(60 * time.Millisecond)
					batch := make([]audit.Event, 0, auditExportBatchSize+1)
					for i := range auditExportBatchSize + 1 {
						id := int64(5000 - i)
						batch = append(batch, audit.Event{
							ID:         id,
							ActorKind:  audit.ActorSystem,
							Action:     audit.ActionLinkCreate,
							TargetType: audit.TargetLink,
							TargetID:   strings.Repeat("x", 60),
							CreatedAt:  fixedNow.Add(-time.Duration(i) * time.Second),
						})
					}
					return batch, nil
				}
				<-ctx.Done()
				close(pageTwoCanceled)
				return nil, ctx.Err()
			},
		}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		h := newAuditHandler(logger, auditStore)
		h.now = func() time.Time { return fixedNow }
		srv := console.New(logger, 40*time.Millisecond, newTestRegistry(), console.Options{
			Keys:       allowAPIKeyAuth{},
			Authorizer: permissiveAuthorizer{},
			Sessions:   &stubSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1},
			Modules:    []console.Module{fixedAuditModule{handler: h}},
		})
		ts := httptest.NewServer(srv.Routes())
		defer ts.Close()

		req, err := http.NewRequest(http.MethodGet, ts.URL+console.APIV1Prefix+"/audit-logs/export", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		buf := make([]byte, 128)
		if _, err := resp.Body.Read(buf); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("read first chunk: %v", err)
		}
		_ = resp.Body.Close()

		select {
		case <-pageTwoCanceled:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for page 2 context cancellation")
		}
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 2 {
			t.Fatalf("ListAuditLogs calls = %d, want 2", gotCalls)
		}
	})

	t.Run("sets_SkipSearchProbe_after_1000_exported_rows_and_forwards_actor_filter", func(t *testing.T) {
		var capturedOpts []audit.ListOptions
		auditStore := &fakeAuditLogStore{
			listFn: func(_ context.Context, opts audit.ListOptions) ([]audit.Event, error) {
				capturedOpts = append(capturedOpts, opts)
				batchIdx := len(capturedOpts)
				if batchIdx <= 2 {
					batch := make([]audit.Event, 0, auditExportBatchSize+1)
					for i := range auditExportBatchSize + 1 {
						id := int64(5000 - (batchIdx-1)*auditExportBatchSize - i)
						batch = append(batch, audit.Event{
							ID:         id,
							TenantID:   opts.TenantID,
							ActorKind:  audit.ActorSystem,
							Action:     audit.ActionLinkBan,
							TargetType: audit.TargetLink,
							TargetID:   "abc123",
							CreatedAt:  fixedNow.Add(-time.Duration((batchIdx-1)*auditExportBatchSize+i) * time.Second),
						})
					}
					return batch, nil
				}
				return []audit.Event{
					{
						ID:         1,
						TenantID:   opts.TenantID,
						ActorKind:  audit.ActorSystem,
						Action:     audit.ActionLinkBan,
						TargetType: audit.TargetLink,
						TargetID:   "abc123",
						CreatedAt:  fixedNow.Add(-2000 * time.Second),
					},
				}, nil
			},
		}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		h := newAuditHandler(logger, auditStore)
		h.now = func() time.Time { return fixedNow }
		srv := console.New(logger, 2*time.Second, newTestRegistry(), console.Options{
			Keys:       allowAPIKeyAuth{},
			Authorizer: permissiveAuthorizer{},
			Sessions:   &stubSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1},
			Modules:    []console.Module{fixedAuditModule{handler: h}},
		})

		req := httptest.NewRequest(http.MethodGet, console.APIV1Prefix+"/audit-logs/export?actor_kind=system&meta_key=reason&meta_value=phishing", nil)
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if len(capturedOpts) != 3 {
			t.Fatalf("batches = %d, want 3", len(capturedOpts))
		}
		if capturedOpts[0].ActorKind != audit.ActorSystem || capturedOpts[0].SkipSearchProbe || capturedOpts[1].SkipSearchProbe {
			t.Fatalf("first two batches unexpected opts: %+v", capturedOpts[:2])
		}
		if !capturedOpts[2].SkipSearchProbe {
			t.Fatalf("3rd batch after 1000 rows should set SkipSearchProbe=true: %+v", capturedOpts[2])
		}
	})
}
