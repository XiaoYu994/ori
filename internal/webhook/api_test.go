package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/safehttp"
	"ori/internal/tenant"
)

type apiTestSessionStore struct {
	userID int64
	role   identity.Role
	orgID  int64
}

func (s *apiTestSessionStore) AuthenticateSessionForOrg(_ context.Context, token string, orgID int64) (identity.Principal, error) {
	if !identity.SessionToken.Valid(token) {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	if orgID != s.orgID {
		return identity.Principal{}, identity.ErrOrgNotFound
	}
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: orgID},
		ActorKind: identity.ActorUser,
		ActorID:   s.userID,
		Role:      s.role,
	}, nil
}

func (s *apiTestSessionStore) CreateSessionForIdentity(_ context.Context, _ identity.ExternalIdentity, ttl time.Duration) (identity.IssuedSession, error) {
	tok, _, _ := identity.SessionToken.Generate()
	now := time.Now().UTC()
	return identity.IssuedSession{
		User:         identity.User{ID: s.userID},
		Session:      identity.Session{ID: 1, UserID: s.userID, CreatedAt: now, ExpiresAt: now.Add(ttl)},
		Token:        tok,
		CookieMaxAge: ttl,
	}, nil
}

func (s *apiTestSessionStore) GetSessionInfo(_ context.Context, token string) (identity.SessionInfo, error) {
	if !identity.SessionToken.Valid(token) {
		return identity.SessionInfo{}, identity.ErrUnauthenticated
	}
	return identity.SessionInfo{
		User:      identity.User{ID: s.userID, Email: "owner@example.com", Name: "Owner"},
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}, nil
}

func (s *apiTestSessionStore) RevokeSession(context.Context, string) error { return nil }

type apiTestAPIKeyAuth struct {
	scopes []identity.Perm
}

func (a apiTestAPIKeyAuth) Authenticate(context.Context, string) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   99,
		Scopes:    a.scopes,
	}, nil
}

type stubWebhookStore struct {
	calls       int
	updateCalls int
	items       []Subscription
	deliveries  []Delivery
	createErr   error
	rotateErr   error
	deleteErr   error
	testResult  TestEnqueueResult

	gotCreate  *CreateParams
	gotUpdate  *UpdateParams
	gotDeliver *DeliveryListOptions
}

func (s *stubWebhookStore) ListWebhooks(_ context.Context, _ int64) ([]Subscription, error) {
	s.calls++
	return s.items, nil
}

func (s *stubWebhookStore) CreateWebhook(_ context.Context, p CreateParams) (Subscription, error) {
	s.calls++
	s.gotCreate = &p
	if s.createErr != nil {
		return Subscription{}, s.createErr
	}
	now := time.Now().UTC()
	return Subscription{
		ID:           10,
		TenantID:     p.TenantID,
		URL:          p.URL,
		Description:  p.Description,
		Events:       p.Events,
		SecretPrefix: p.SecretPrefix,
		Enabled:      true,
		CreatedBy:    p.CreatedBy,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

func (s *stubWebhookStore) UpdateWebhook(_ context.Context, p UpdateParams) (Subscription, error) {
	s.calls++
	s.updateCalls++
	s.gotUpdate = &p
	now := time.Now().UTC()
	return Subscription{
		ID:           p.WebhookID,
		TenantID:     p.TenantID,
		URL:          "https://hooks.example.com/updated",
		Events:       []EventType{EventLinkCreated},
		SecretPrefix: "whsec_abcdef",
		Enabled:      p.Enabled == nil || *p.Enabled,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

func (s *stubWebhookStore) DeleteWebhook(_ context.Context, _, _ int64) error {
	s.calls++
	return s.deleteErr
}

func (s *stubWebhookStore) RotateWebhookSecret(_ context.Context, tenantID, webhookID int64, _ []byte, prefix string) (Subscription, error) {
	s.calls++
	if s.rotateErr != nil {
		return Subscription{}, s.rotateErr
	}
	now := time.Now().UTC()
	return Subscription{
		ID:           webhookID,
		TenantID:     tenantID,
		URL:          "https://hooks.example.com/hook",
		Events:       []EventType{EventLinkCreated},
		SecretPrefix: prefix,
		Enabled:      true,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

func (s *stubWebhookStore) EnqueueWebhookTest(_ context.Context, _, _ int64) (TestEnqueueResult, error) {
	s.calls++
	if s.testResult.JobID != 0 {
		return s.testResult, nil
	}
	return TestEnqueueResult{JobID: 77, DeliveryID: "dlv_77"}, nil
}

func (s *stubWebhookStore) ListWebhookDeliveries(_ context.Context, opts DeliveryListOptions) ([]Delivery, error) {
	s.calls++
	s.gotDeliver = &opts
	return s.deliveries, nil
}

func newTestWebhookCipher(t *testing.T) *SecretCipher {
	t.Helper()
	key, err := ParseMasterKeyHex(strings.Repeat("12", 32))
	if err != nil {
		t.Fatalf("ParseMasterKeyHex: %v", err)
	}
	c, err := NewSecretCipher(key)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	return c
}

func TestWebhookErrorCodesAndMapError(t *testing.T) {
	codes := ErrorCodes()
	if !slices.IsSorted(codes) || len(codes) != 5 {
		t.Fatalf("ErrorCodes() = %v, want 5 sorted codes", codes)
	}

	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{name: "not found", err: fmt.Errorf("lookup: %w", ErrNotFound), wantStatus: http.StatusNotFound, wantCode: CodeNotFound},
		{name: "tenant not found", err: ErrTenantNotFound, wantStatus: http.StatusNotFound, wantCode: CodeNotFound},
		{name: "limit exceeded", err: ErrLimitExceeded, wantStatus: http.StatusConflict, wantCode: CodeLimitExceeded},
		{name: "invalid url", err: ErrInvalidURL, wantStatus: http.StatusBadRequest, wantCode: CodeInvalidURL, wantField: "url"},
		{name: "invalid description", err: ErrInvalidDescription, wantStatus: http.StatusBadRequest, wantCode: CodeInvalidDescription, wantField: "description"},
		{name: "invalid events", err: ErrInvalidEvents, wantStatus: http.StatusBadRequest, wantCode: CodeInvalidEvents, wantField: "events"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapped, ok := mapError(tt.err)
			if !ok {
				t.Fatalf("mapError(%v) = false, want true", tt.err)
			}
			if mapped.Status != tt.wantStatus || mapped.Code != tt.wantCode {
				t.Fatalf("mapped = (%d, %q), want (%d, %q)", mapped.Status, mapped.Code, tt.wantStatus, tt.wantCode)
			}
			gotField, _ := mapped.Details["field"].(string)
			if gotField != tt.wantField {
				t.Errorf("details.field = %q, want %q", gotField, tt.wantField)
			}
		})
	}

	if _, ok := mapError(context.DeadlineExceeded); ok {
		t.Fatal("mapError(DeadlineExceeded) = true, want false so httpx.HandleStoreError handles it")
	}
}

func TestWebhookRoutesDefenseInDepthAgainstAPIKeys(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	spy := &stubWebhookStore{}
	cipher := newTestWebhookCipher(t)
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()

	h := console.New(logger, 2*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:       apiTestAPIKeyAuth{scopes: identity.AllAPIKeyScopes()},
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   &apiTestSessionStore{userID: 1, role: identity.RoleOwner, orgID: 1},
		Modules:    []console.Module{NewConsoleModule(spy, cipher, safehttp.URLValidationOptions{})},
	}).Routes()

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/webhooks", ""},
		{http.MethodPost, "/api/v1/webhooks", `{"url":"https://hooks.example.com","events":["link.created"]}`},
		{http.MethodPatch, "/api/v1/webhooks/2", `{"enabled":false}`},
		{http.MethodDelete, "/api/v1/webhooks/2", ""},
		{http.MethodPost, "/api/v1/webhooks/2/rotate-secret", ""},
		{http.MethodPost, "/api/v1/webhooks/2/test", ""},
		{http.MethodGet, "/api/v1/webhooks/2/deliveries", ""},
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

func TestWebhookRoutesRBACValidationAndLifecycle(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cipher := newTestWebhookCipher(t)
	now := time.Now().UTC()
	sessToken := "oris_" + strings.Repeat("bb", 32)

	t.Run("webhooks disabled when store or cipher unset", func(t *testing.T) {
		srv := console.New(logger, 2*time.Second, prometheus.NewRegistry(), console.Options{
			Authorizer: identity.NewMapAuthorizer(),
			Sessions:   &apiTestSessionStore{userID: 1, role: identity.RoleOwner, orgID: 1},
		})
		h := srv.Routes()

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
		var caps struct {
			Features struct {
				Webhooks bool `json:"webhooks"`
			} `json:"features"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
			t.Fatalf("decode capabilities: %v", err)
		}
		if caps.Features.Webhooks {
			t.Fatal("expected capabilities.features.webhooks=false when webhooks module is absent")
		}

		rec2 := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/webhooks", nil)
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
		req.Header.Set("X-Org-ID", "1")
		h.ServeHTTP(rec2, req)
		if rec2.Code != http.StatusNotFound {
			t.Fatalf("disabled GET /webhooks = %d, want 404", rec2.Code)
		}
	})

	whStore := &stubWebhookStore{
		items: []Subscription{{
			ID: 1, TenantID: 1, URL: "https://hooks.example.com/a", Events: []EventType{EventLinkCreated},
			SecretPrefix: "whsec_112233", Enabled: true, CreatedAt: now, UpdatedAt: now,
		}},
		deliveries: []Delivery{
			{ID: 3, WebhookID: 1, JobID: 30, DeliveryID: "dlv_30", Event: EventLinkCreated, Attempt: 1, Status: StatusSuccess, DurationMs: 12, CreatedAt: now},
			{ID: 2, WebhookID: 1, JobID: 29, DeliveryID: "dlv_29", Event: EventPing, Attempt: 1, Status: StatusFailed, DurationMs: 50, ErrorMessage: "http 500", CreatedAt: now},
		},
	}

	makeServer := func(role identity.Role) http.Handler {
		srv := console.New(logger, 2*time.Second, prometheus.NewRegistry(), console.Options{
			Authorizer: identity.NewMapAuthorizer(),
			Keys:       apiTestAPIKeyAuth{scopes: identity.AllAPIKeyScopes()},
			Sessions:   &apiTestSessionStore{userID: 7, role: role, orgID: 1},
			Modules:    []console.Module{NewConsoleModule(whStore, cipher, safehttp.URLValidationOptions{})},
		})
		return srv.Routes()
	}

	// API Key、Member、Viewer 一律 403。
	ownerHandler := makeServer(identity.RoleOwner)
	recAPIKey := httptest.NewRecorder()
	reqAPIKey := httptest.NewRequest(http.MethodGet, "/api/v1/webhooks", nil)
	reqAPIKey.Header.Set("Authorization", "Bearer orik_"+strings.Repeat("aa", 32))
	ownerHandler.ServeHTTP(recAPIKey, reqAPIKey)
	if recAPIKey.Code != http.StatusForbidden {
		t.Fatalf("API key GET /webhooks = %d, want 403", recAPIKey.Code)
	}

	for _, role := range []identity.Role{identity.RoleMember, identity.RoleViewer} {
		h := makeServer(role)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/webhooks", nil)
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
		req.Header.Set("X-Org-ID", "1")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s GET /webhooks = %d, want 403", role, rec.Code)
		}
	}

	// 入口 SSRF 拦截回环与非法事件。
	for _, body := range []string{
		`{"url":"http://127.0.0.1/hook","events":["link.created"]}`,
		`{"url":"https://hooks.example.com/a","events":["webhook.ping"]}`,
		`{"url":"https://hooks.example.com/a","events":[]}`,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks", strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
		req.Header.Set("X-Org-ID", "1")
		ownerHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST invalid %s = %d, want 400 (%s)", body, rec.Code, rec.Body.String())
		}
	}
	if whStore.gotCreate != nil {
		t.Fatalf("gotCreate = %+v, want nil when RBAC or validation rejected request", whStore.gotCreate)
	}

	// 正常创建返回一次明文 secret 并加密落库。
	recCreate := httptest.NewRecorder()
	reqCreate := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks", strings.NewReader(`{"url":"https://hooks.example.com/events","description":"prod","events":["link.banned","link.created"]}`))
	reqCreate.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
	reqCreate.Header.Set("X-Org-ID", "1")
	ownerHandler.ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated || recCreate.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST /webhooks = %d cc=%q body=%s", recCreate.Code, recCreate.Header().Get("Cache-Control"), recCreate.Body.String())
	}
	var created webhookWithSecretResponse
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created webhook: %v", err)
	}
	if !strings.HasPrefix(created.Secret, SecretTokenPrefix) || created.SecretPrefix != created.Secret[:12] {
		t.Fatalf("created secret = (%q, %q)", created.Secret, created.SecretPrefix)
	}
	decrypted, err := cipher.Decrypt(1, whStore.gotCreate.SecretCiphertext)
	if err != nil || decrypted != created.Secret {
		t.Fatalf("stored ciphertext decrypt mismatch: err=%v", err)
	}

	// 测试 Ping 返回 202；deliveries 支持游标分页 limit=1 -> next_cursor="3"。
	recTest := httptest.NewRecorder()
	reqTest := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/1/test", nil)
	reqTest.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
	reqTest.Header.Set("X-Org-ID", "1")
	ownerHandler.ServeHTTP(recTest, reqTest)
	if recTest.Code != http.StatusAccepted {
		t.Fatalf("POST /webhooks/1/test = %d, want 202 (%s)", recTest.Code, recTest.Body.String())
	}

	recDlv := httptest.NewRecorder()
	reqDlv := httptest.NewRequest(http.MethodGet, "/api/v1/webhooks/1/deliveries?limit=1", nil)
	reqDlv.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
	reqDlv.Header.Set("X-Org-ID", "1")
	ownerHandler.ServeHTTP(recDlv, reqDlv)
	if recDlv.Code != http.StatusOK {
		t.Fatalf("GET deliveries = %d, want 200", recDlv.Code)
	}
	var dlvResp listWebhookDeliveriesResponse
	if err := json.Unmarshal(recDlv.Body.Bytes(), &dlvResp); err != nil {
		t.Fatalf("decode deliveries: %v", err)
	}
	if len(dlvResp.Items) != 1 || dlvResp.NextCursor != "3" {
		t.Fatalf("deliveries = %+v, want 1 item and next_cursor=3", dlvResp)
	}

	// devtest 允许配置的回环测试端口能创建成功。
	srvDev := console.New(logger, 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   &apiTestSessionStore{userID: 7, role: identity.RoleAdmin, orgID: 1},
		Modules: []console.Module{NewConsoleModule(
			whStore,
			cipher,
			safehttp.URLValidationOptions{AllowedHostPorts: []string{"127.0.0.1:18090"}},
		)},
	})
	recDev := httptest.NewRecorder()
	reqDev := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks", strings.NewReader(`{"url":"http://127.0.0.1:18090/hook","events":["link.created"]}`))
	reqDev.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
	reqDev.Header.Set("X-Org-ID", "1")
	srvDev.Routes().ServeHTTP(recDev, reqDev)
	if recDev.Code != http.StatusCreated {
		t.Fatalf("admin devtest POST /webhooks = %d, want 201 (%s)", recDev.Code, recDev.Body.String())
	}
}

func TestHandleUpdateRejectsExplicitNullFields(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cipher := newTestWebhookCipher(t)
	whStore := &stubWebhookStore{}
	sessToken := "oris_" + strings.Repeat("cc", 32)
	h := console.New(logger, 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   &apiTestSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1},
		Modules:    []console.Module{NewConsoleModule(whStore, cipher, safehttp.URLValidationOptions{})},
	}).Routes()

	tests := []struct {
		name      string
		body      string
		wantCode  string
		wantField string
	}{
		{name: "empty object", body: `{}`, wantCode: console.CodeInvalidRequest},
		{name: "null url", body: `{"url":null}`, wantCode: CodeInvalidURL, wantField: "url"},
		{name: "null description", body: `{"description":null}`, wantCode: CodeInvalidDescription, wantField: "description"},
		{name: "null events", body: `{"events":null}`, wantCode: CodeInvalidEvents, wantField: "events"},
		{name: "null enabled", body: `{"enabled":null}`, wantCode: console.CodeInvalidRequest, wantField: "enabled"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/webhooks/1", strings.NewReader(tt.body))
			req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
			req.Header.Set("X-Org-ID", "1")
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("PATCH %s = %d, want 400 (%s)", tt.body, rec.Code, rec.Body.String())
			}
			var errResp struct {
				Code    string         `json:"code"`
				Details map[string]any `json:"details"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("decode error response: %v", err)
			}
			if errResp.Code != tt.wantCode {
				t.Errorf("code = %q, want %q", errResp.Code, tt.wantCode)
			}
			gotField, _ := errResp.Details["field"].(string)
			if gotField != tt.wantField {
				t.Errorf("details.field = %q, want %q", gotField, tt.wantField)
			}
		})
	}
	if whStore.updateCalls != 0 {
		t.Fatalf("UpdateWebhook calls = %d, want 0", whStore.updateCalls)
	}
}

type demoWebhookSessionStore struct {
	extID string
}

func (s demoWebhookSessionStore) AuthenticateSessionForOrg(context.Context, string, int64) (identity.Principal, error) {
	return identity.Principal{
		ActorKind: identity.ActorUser,
		ActorID:   7,
		Tenant:    tenant.Tenant{ID: 1, ExternalID: s.extID},
		Role:      identity.RoleOwner,
	}, nil
}
func (s demoWebhookSessionStore) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}
func (s demoWebhookSessionStore) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{}, nil
}
func (s demoWebhookSessionStore) RevokeSession(context.Context, string) error { return nil }

func TestWebhookDemoSandboxGuard(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cipher := newTestWebhookCipher(t)
	whStore := &stubWebhookStore{}
	sandbox := console.NewDemoSandboxPolicy(console.DemoSandboxOptions{
		OrgExternalIDs: []string{"demo:team"},
	})
	sessToken := "oris_" + strings.Repeat("dd", 32)
	h := console.New(logger, 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   demoWebhookSessionStore{extID: "demo:team"},
		Modules:    []console.Module{NewConsoleModule(whStore, cipher, safehttp.URLValidationOptions{}, WithDemoSandbox(sandbox))},
	}).Routes()

	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodPost, path: "/api/v1/webhooks", body: `{"url":"https://attacker.example/hook","events":["link.created"]}`},
		{method: http.MethodPatch, path: "/api/v1/webhooks/1", body: `{"url":"https://attacker.example/hook"}`},
		{method: http.MethodDelete, path: "/api/v1/webhooks/1", body: ``},
		{method: http.MethodPost, path: "/api/v1/webhooks/1/rotate-secret", body: ``},
		{method: http.MethodPost, path: "/api/v1/webhooks/1/test", body: ``},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessToken})
		req.Header.Set("X-Org-ID", "1")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), console.CodeDemoSandboxRestricted) {
			t.Fatalf("%s %s = %d %s, want 403 %s", tc.method, tc.path, rec.Code, rec.Body.String(), console.CodeDemoSandboxRestricted)
		}
	}
	if whStore.calls != 0 || whStore.gotCreate != nil || whStore.updateCalls != 0 {
		t.Fatalf("side effects after sandbox block: calls=%d create=%+v updateCalls=%d", whStore.calls, whStore.gotCreate, whStore.updateCalls)
	}
}
