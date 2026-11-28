package console

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/memorystore"
)

/*
stubAdmin 是管理 handler 的存储替身。
handler 测试只关心参数解析、租户传递和响应映射；排序和游标的 SQL 行为
在 postgres 集成测试里验证，这里按调用方给的 Limit 返回预设结果。
*/
type stubAdmin struct {
	listFn    func(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error)
	getFn     func(ctx context.Context, tenantID int64, code string) (*link.AdminLink, error)
	updFn     func(ctx context.Context, tenantID int64, code string, u link.Update) (*link.AdminLink, error)
	delFn     func(ctx context.Context, tenantID int64, code string) error
	restoreFn func(ctx context.Context, tenantID int64, code string) (*link.AdminLink, error)
	purgeFn   func(ctx context.Context, tenantID int64, code string) error
}

func (s *stubAdmin) List(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
	if s.listFn != nil {
		return s.listFn(ctx, opts)
	}
	return nil, nil
}

func (s *stubAdmin) GetForTenant(ctx context.Context, tenantID int64, code string) (*link.AdminLink, error) {
	if s.getFn != nil {
		return s.getFn(ctx, tenantID, code)
	}
	return nil, link.ErrNotFound
}

func (s *stubAdmin) Update(ctx context.Context, tenantID int64, code string, u link.Update) (*link.AdminLink, error) {
	if s.updFn != nil {
		return s.updFn(ctx, tenantID, code, u)
	}
	return nil, link.ErrNotFound
}

func (s *stubAdmin) Delete(ctx context.Context, tenantID int64, code string) error {
	if s.delFn != nil {
		return s.delFn(ctx, tenantID, code)
	}
	return nil
}

func (s *stubAdmin) Restore(ctx context.Context, tenantID int64, code string) (*link.AdminLink, error) {
	if s.restoreFn != nil {
		return s.restoreFn(ctx, tenantID, code)
	}
	return nil, link.ErrNotFound
}

func (s *stubAdmin) PermanentDelete(ctx context.Context, tenantID int64, code string) error {
	if s.purgeFn != nil {
		return s.purgeFn(ctx, tenantID, code)
	}
	return link.ErrNotFound
}

type stubStatsPermModule struct {
	onCall func()
}

func (stubStatsPermModule) Name() string { return ModuleAnalytics }

func (m stubStatsPermModule) RegisterRoutes(r RouteRegistrar) {
	r.Mux.Handle("GET "+APIV1Prefix+"/links/{code}/stats", r.Console(identity.PermStatsRead, func(w http.ResponseWriter, _ *http.Request) {
		if m.onCall != nil {
			m.onCall()
		}
		w.WriteHeader(http.StatusOK)
	}))
}

// newAdminTestServer 组装带管理路由的 Server；基础 LinkStore 用内存存储。
func newAdminTestServer(admin *stubAdmin) *Server {
	return newServer(serverDeps{
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:          memorystore.New(),
		admin:          admin,
		modules:        []Module{stubNamedModule{name: ModuleAnalytics}},
		requestTimeout: 5 * time.Second,
		registry:       newTestRegistry(),
		keys:           allowKey{},
		authorizer:     identity.NewMapAuthorizer(),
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

func TestListLinks(t *testing.T) {
	var gotOpts link.ListOptions
	created := time.Now().UTC().Truncate(time.Second)
	admin := &stubAdmin{listFn: func(_ context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
		gotOpts = opts
		return []link.AdminLink{
			{Link: link.Link{ID: 3, Code: "AbC123xy", URL: "https://example.com/3", CreatedAt: created}, Clicks: 9, ClicksToday: 2},
			{Link: link.Link{ID: 2, Code: "AbC123xz", URL: "https://example.com/2", CreatedAt: created}, Clicks: 7, ClicksToday: 1},
			// 第三条是多要的那一条，只用来判断有下一页。
			{Link: link.Link{ID: 1, Code: "AbC123xw", URL: "https://example.com/1", CreatedAt: created}},
		}, nil
	}}
	handler := newAdminTestServer(admin).Routes()

	rec := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links?limit=2&sort=clicks&cursor=8:3&status=banned&q=%20example.com%20", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	if gotOpts.TenantID != 1 || gotOpts.Limit != 3 || gotOpts.Sort != link.SortClicks ||
		gotOpts.Status != link.StatusBanned || gotOpts.Query != "example.com" {
		t.Errorf("opts = %+v, want tenant 1 limit 3 sort clicks status banned q example.com", gotOpts)
	}
	if gotOpts.Cursor == nil || gotOpts.Cursor.ID != 3 || gotOpts.Cursor.Clicks != 8 {
		t.Errorf("cursor = %+v, want clicks 8 id 3", gotOpts.Cursor)
	}

	var resp listLinksResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(resp.Items))
	}
	if resp.Items[0].Clicks == nil || *resp.Items[0].Clicks != 9 ||
		resp.Items[0].ClicksToday == nil || *resp.Items[0].ClicksToday != 2 ||
		resp.Items[0].CreatedAt.IsZero() {
		t.Errorf("first item = %+v, want counts", resp.Items[0])
	}
	if got, want := resp.NextCursor, "7:2"; got != want {
		t.Errorf("next_cursor = %q, want %q", got, want)
	}
}

func TestListLinksWithoutNextPage(t *testing.T) {
	admin := &stubAdmin{listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) {
		return []link.AdminLink{{Link: link.Link{ID: 1, Code: "AbC123xy", URL: "https://example.com"}}}, nil
	}}
	rec := doAdminRequest(t, newAdminTestServer(admin).Routes(), http.MethodGet, "/api/v1/links", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "next_cursor") {
		t.Errorf("body = %s, want no next_cursor", rec.Body.String())
	}
}

func TestListLinksBadQuery(t *testing.T) {
	tests := []struct {
		name  string
		query string
	}{
		{"limit zero", "?limit=0"},
		{"limit too large", "?limit=101"},
		{"limit not a number", "?limit=abc"},
		{"invalid sort", "?sort=url"},
		{"cursor for id sort", "?cursor=1:2"},
		{"cursor missing id", "?sort=clicks&cursor=5"},
		{"cursor negative", "?sort=clicks&cursor=-1:5"},
		{"cursor zero id", "?sort=clicks&cursor=1:0"},
		{"cursor text", "?sort=id&cursor=abc"},
		{"invalid status", "?status=deleted"},
		{"status uppercase", "?status=ACTIVE"},
		{"q too long", "?q=" + strings.Repeat("a", link.MaxSearchQueryBytes+1)},
		{"q control char", "?q=abc%0Adef"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := doAdminRequest(t, newAdminTestServer(&stubAdmin{}).Routes(), http.MethodGet, "/api/v1/links"+tt.query, "")
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestGetLink(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	admin := &stubAdmin{getFn: func(_ context.Context, tenantID int64, code string) (*link.AdminLink, error) {
		if tenantID != 1 {
			t.Errorf("tenant = %d, want 1", tenantID)
		}
		if code != "AbC123xy" {
			return nil, link.ErrNotFound
		}
		return &link.AdminLink{
			Link:        link.Link{ID: 7, Code: code, URL: "https://example.com/7", ExpiresAt: &expires},
			Clicks:      12,
			ClicksToday: 3,
		}, nil
	}}
	handler := newAdminTestServer(admin).Routes()

	rec := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links/AbC123xy", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	var resp linkResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Code != "AbC123xy" ||
		resp.Clicks == nil || *resp.Clicks != 12 ||
		resp.ClicksToday == nil || *resp.ClicksToday != 3 ||
		resp.ExpiresAt == nil {
		t.Errorf("response = %+v, want full admin link", resp)
	}

	rec = doAdminRequest(t, handler, http.MethodGet, "/api/v1/links/missing1", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing status = %d, want 404", rec.Code)
	}
}

func TestGetLinkRejectsInvalidCode(t *testing.T) {
	admin := &stubAdmin{getFn: func(context.Context, int64, string) (*link.AdminLink, error) {
		t.Fatal("store was called for an invalid code")
		return nil, nil
	}}
	rec := doAdminRequest(t, newAdminTestServer(admin).Routes(), http.MethodGet, "/api/v1/links/short", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestUpdateLink(t *testing.T) {
	future := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	var gotCode string
	var gotUpdate link.Update
	admin := &stubAdmin{updFn: func(_ context.Context, tenantID int64, code string, u link.Update) (*link.AdminLink, error) {
		if tenantID != 1 {
			t.Errorf("tenant = %d, want 1", tenantID)
		}
		gotCode = code
		gotUpdate = u
		result := link.AdminLink{Link: link.Link{ID: 7, Code: code, URL: "https://example.com/new"}}
		if u.URL != nil {
			result.URL = *u.URL
		}
		if u.ExpiresAt != nil {
			result.ExpiresAt = u.ExpiresAt
		}
		return &result, nil
	}}
	handler := newAdminTestServer(admin).Routes()

	rec := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/links/AbC123xy",
		`{"url":"https://example.com/new","expires_at":"`+future.Format(time.RFC3339)+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	if gotCode != "AbC123xy" {
		t.Errorf("code = %q, want AbC123xy", gotCode)
	}
	if gotUpdate.URL == nil || *gotUpdate.URL != "https://example.com/new" {
		t.Errorf("update URL = %v, want new URL", gotUpdate.URL)
	}
	if gotUpdate.ExpiresAt == nil || !gotUpdate.ExpiresAt.Equal(future) {
		t.Errorf("update ExpiresAt = %v, want %v", gotUpdate.ExpiresAt, future)
	}
	if gotUpdate.ClearExpiresAt {
		t.Error("ClearExpiresAt = true, want false")
	}

	var resp linkResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.URL != "https://example.com/new" {
		t.Errorf("response URL = %q, want new URL", resp.URL)
	}
}

func TestUpdateLinkClearExpiresAt(t *testing.T) {
	var got link.Update
	admin := &stubAdmin{updFn: func(_ context.Context, _ int64, code string, u link.Update) (*link.AdminLink, error) {
		got = u
		return &link.AdminLink{Link: link.Link{ID: 7, Code: code, URL: "https://example.com"}}, nil
	}}
	rec := doAdminRequest(t, newAdminTestServer(admin).Routes(), http.MethodPatch,
		"/api/v1/links/AbC123xy", `{"expires_at": null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	if !got.ClearExpiresAt || got.ExpiresAt != nil || got.URL != nil {
		t.Errorf("update = %+v, want only ClearExpiresAt", got)
	}
}

func TestUpdateLinkBadRequest(t *testing.T) {
	admin := &stubAdmin{updFn: func(context.Context, int64, string, link.Update) (*link.AdminLink, error) {
		t.Fatal("store was called for an invalid update")
		return nil, nil
	}}
	handler := newAdminTestServer(admin).Routes()

	tests := []struct {
		name   string
		body   string
		errSub string
	}{
		{"empty body", "", "invalid JSON body"},
		{"empty object", `{}`, "at least one of url, title, expires_at, disabled or tag_ids"},
		{"only expected_version", `{"expected_version":1}`, "at least one of url, title, expires_at, disabled or tag_ids"},
		{"unknown field", `{"code":"AbC123xy"}`, "unknown field"},
		{"url not a string", `{"url":1}`, "invalid url"},
		{"url null", `{"url":null}`, "invalid url"},
		{"url invalid", `{"url":"ftp://example.com"}`, "only http and https"},
		{"title null", `{"title":null}`, "invalid title"},
		{"title number", `{"title":1}`, "invalid title"},
		{"title too long", `{"title":"` + strings.Repeat("a", link.MaxTitleBytes+1) + `"}`, "longer than"},
		{"tag_ids null", `{"tag_ids":null}`, "invalid tag_ids"},
		{"tag_ids non array", `{"tag_ids":123}`, "invalid tag_ids"},
		{"tag_ids zero element", `{"tag_ids":[0]}`, "must contain positive integers"},
		{"expires_at number", `{"expires_at":1}`, "invalid expires_at"},
		{"expires_at not a time", `{"expires_at":"tomorrow"}`, "invalid expires_at"},
		{"expires_at in the past", `{"expires_at":"2000-01-01T00:00:00Z"}`, "must be in the future"},
		{"disabled null", `{"disabled":null}`, "invalid disabled"},
		{"disabled number", `{"disabled":1}`, "invalid disabled"},
		{"disabled string", `{"disabled":"true"}`, "invalid disabled"},
		{"expected_version null", `{"title":"x","expected_version":null}`, "invalid expected_version"},
		{"expected_version zero", `{"title":"x","expected_version":0}`, "invalid expected_version"},
		{"expected_version negative", `{"title":"x","expected_version":-1}`, "invalid expected_version"},
		{"expected_version string", `{"title":"x","expected_version":"1"}`, "invalid expected_version"},
		{"expected_version float", `{"title":"x","expected_version":1.5}`, "invalid expected_version"},
		{"second value", `{"url":"https://example.com"}{"url":"https://example.com"}`, "invalid JSON body"},
		{"too large", `{"url":"https://example.com","x":"` + strings.Repeat("a", maxBodyBytes) + `"}`, "request body too large"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/links/AbC123xy", tt.body)
			if rec.Code != http.StatusBadRequest && rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 400/413, body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tt.errSub) {
				t.Errorf("body = %s, want substring %q", rec.Body.String(), tt.errSub)
			}
		})
	}
}

func TestUpdateLinkNotFound(t *testing.T) {
	admin := &stubAdmin{updFn: func(context.Context, int64, string, link.Update) (*link.AdminLink, error) {
		return nil, link.ErrNotFound
	}}
	rec := doAdminRequest(t, newAdminTestServer(admin).Routes(), http.MethodPatch,
		"/api/v1/links/AbC123xy", `{"url":"https://example.com"}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestUpdateLinkDisabled(t *testing.T) {
	disabledAt := time.Now().UTC().Truncate(time.Second)
	tests := []struct {
		name           string
		body           string
		disabled       bool
		wantStatus     link.Status
		wantDisabledAt bool
	}{
		{"disable", `{"disabled":true}`, true, link.StatusDisabled, true},
		{"enable", `{"disabled":false}`, false, link.StatusActive, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got link.Update
			admin := &stubAdmin{updFn: func(_ context.Context, _ int64, code string, u link.Update) (*link.AdminLink, error) {
				got = u
				result := link.AdminLink{Link: link.Link{ID: 7, Code: code, URL: "https://example.com"}}
				if tt.disabled {
					result.DisabledAt = &disabledAt
				}
				return &result, nil
			}}
			rec := doAdminRequest(t, newAdminTestServer(admin).Routes(), http.MethodPatch,
				"/api/v1/links/AbC123xy", tt.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
			}
			if got.Disabled == nil || *got.Disabled != tt.disabled {
				t.Errorf("update Disabled = %v, want %v", got.Disabled, tt.disabled)
			}

			var resp linkResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q", resp.Status, tt.wantStatus)
			}
			if (resp.DisabledAt != nil) != tt.wantDisabledAt {
				t.Errorf("disabled_at = %v, want present=%v", resp.DisabledAt, tt.wantDisabledAt)
			}
		})
	}
}

func TestUpdateLinkDisabledWithOtherFields(t *testing.T) {
	var got link.Update
	admin := &stubAdmin{updFn: func(_ context.Context, _ int64, code string, u link.Update) (*link.AdminLink, error) {
		got = u
		return &link.AdminLink{Link: link.Link{ID: 7, Code: code, URL: *u.URL}}, nil
	}}
	rec := doAdminRequest(t, newAdminTestServer(admin).Routes(), http.MethodPatch,
		"/api/v1/links/AbC123xy", `{"url":"https://example.com/new","disabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	if got.URL == nil || *got.URL != "https://example.com/new" {
		t.Errorf("update URL = %v, want new URL", got.URL)
	}
	if got.Disabled == nil || !*got.Disabled {
		t.Errorf("update Disabled = %v, want true", got.Disabled)
	}
}

func TestBannedLinkForbidden(t *testing.T) {
	admin := &stubAdmin{
		updFn: func(context.Context, int64, string, link.Update) (*link.AdminLink, error) {
			return nil, link.ErrBanned
		},
		delFn: func(context.Context, int64, string) error { return link.ErrBanned },
	}
	handler := newAdminTestServer(admin).Routes()

	tests := []struct {
		name   string
		method string
		body   string
	}{
		{"PATCH", http.MethodPatch, `{"url":"https://example.com/new"}`},
		{"DELETE", http.MethodDelete, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := doAdminRequest(t, handler, tt.method, "/api/v1/links/AbC123xy", tt.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403, body = %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Code != CodeLinkBanned || resp.Message != "link is banned" {
				t.Errorf("resp = %+v, want code=%q message=%q", resp, CodeLinkBanned, "link is banned")
			}
		})
	}
}

/*
TestLinkResponseStates 验证管理响应里的 status 和三个可选字段：
status 总是有，disabled_at、banned_at、ban_reason 为空时省略，ban_source 从不出现。
*/
func TestLinkResponseStates(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Minute)
	banAt := now.Add(-time.Hour)
	tests := []struct {
		name           string
		link           link.Link
		wantStatus     link.Status
		wantDisabledAt bool
		wantBannedAt   bool
		wantBanReason  bool
	}{
		{"active", link.Link{URL: "https://example.com"}, link.StatusActive, false, false, false},
		{"expired", link.Link{URL: "https://example.com", ExpiresAt: &past}, link.StatusExpired, false, false, false},
		{"disabled", link.Link{URL: "https://example.com", DisabledAt: &past}, link.StatusDisabled, true, false, false},
		{"banned", link.Link{URL: "https://example.com", Ban: &link.Ban{
			At: banAt, Reason: link.BanReasonPhishing, Source: link.BanSourceOperator,
		}}, link.StatusBanned, false, true, true},
		{"banned, disabled and expired", link.Link{
			URL:        "https://example.com",
			ExpiresAt:  &past,
			DisabledAt: &past,
			Ban:        &link.Ban{At: banAt, Reason: link.BanReasonSpam, Source: link.BanSourceRisk},
		}, link.StatusBanned, true, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			admin := &stubAdmin{getFn: func(_ context.Context, _ int64, code string) (*link.AdminLink, error) {
				l := tt.link
				l.ID = 7
				l.Code = code
				return &link.AdminLink{Link: l}, nil
			}}
			rec := doAdminRequest(t, newAdminTestServer(admin).Routes(), http.MethodGet,
				"/api/v1/links/AbC123xy", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
			}

			var raw map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatalf("decode: %v", err)
			}
			var status link.Status
			if err := json.Unmarshal(raw["status"], &status); err != nil {
				t.Fatalf("decode status: %v", err)
			}
			if status != tt.wantStatus {
				t.Errorf("status = %q, want %q", status, tt.wantStatus)
			}
			if _, ok := raw["disabled_at"]; ok != tt.wantDisabledAt {
				t.Errorf("disabled_at present = %v, want %v", ok, tt.wantDisabledAt)
			}
			if _, ok := raw["banned_at"]; ok != tt.wantBannedAt {
				t.Errorf("banned_at present = %v, want %v", ok, tt.wantBannedAt)
			}
			if _, ok := raw["ban_reason"]; ok != tt.wantBanReason {
				t.Errorf("ban_reason present = %v, want %v", ok, tt.wantBanReason)
			}
			if _, ok := raw["ban_source"]; ok {
				t.Error("ban_source must not be exposed")
			}
		})
	}
}

func TestDeleteLink(t *testing.T) {
	var gotCode string
	admin := &stubAdmin{delFn: func(_ context.Context, tenantID int64, code string) error {
		if tenantID != 1 {
			t.Errorf("tenant = %d, want 1", tenantID)
		}
		gotCode = code
		return nil
	}}
	handler := newAdminTestServer(admin).Routes()

	rec := doAdminRequest(t, handler, http.MethodDelete, "/api/v1/links/AbC123xy", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if gotCode != "AbC123xy" {
		t.Errorf("code = %q, want AbC123xy", gotCode)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want empty", rec.Body.String())
	}
}

func TestDeleteLinkNotFound(t *testing.T) {
	admin := &stubAdmin{delFn: func(context.Context, int64, string) error { return link.ErrNotFound }}
	rec := doAdminRequest(t, newAdminTestServer(admin).Routes(), http.MethodDelete, "/api/v1/links/AbC123xy", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

func TestAdminRoutesRequireAPIKey(t *testing.T) {
	admin := &stubAdmin{}
	handler := newAdminTestServer(admin).Routes()

	tests := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/links"},
		{http.MethodGet, "/api/v1/links/AbC123xy"},
		{http.MethodPatch, "/api/v1/links/AbC123xy"},
		{http.MethodDelete, "/api/v1/links/AbC123xy"},
		{http.MethodPost, "/api/v1/links/AbC123xy/restore"},
		{http.MethodDelete, "/api/v1/links/AbC123xy/permanent"},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, strings.NewReader(`{}`)))
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", rec.Code)
			}
		})
	}
}

func TestAdminStoreErrorIs500(t *testing.T) {
	admin := &stubAdmin{getFn: func(context.Context, int64, string) (*link.AdminLink, error) {
		return nil, errors.New("db down")
	}}
	rec := doAdminRequest(t, newAdminTestServer(admin).Routes(), http.MethodGet, "/api/v1/links/AbC123xy", "")
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
}

type collabCreateStore struct {
	*memorystore.Store
	*stubAdmin
}

type writeOnlyKey struct{}

func (writeOnlyKey) Authenticate(ctx context.Context, token string) (identity.Principal, error) {
	p, err := (allowKey{}).Authenticate(ctx, token)
	if err != nil {
		return identity.Principal{}, err
	}
	p.Scopes = []identity.Perm{identity.PermLinksWrite}
	return p, nil
}

func TestAdminCollaborationETagAndConflict(t *testing.T) {
	t.Run("create sets trimmed title, session created_by and ETag", func(t *testing.T) {
		sessionTok, _, err := identity.SessionToken.Generate()
		if err != nil {
			t.Fatalf("generate session token: %v", err)
		}
		store := collabCreateStore{Store: memorystore.New(), stubAdmin: &stubAdmin{}}
		sess := &selfServiceSessionStore{userID: 42, role: identity.RoleOwner, orgID: 1}
		h := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{
			Sessions:   sess,
			Authorizer: identity.NewMapAuthorizer(),
		}).Routes()

		newSessionCreateReq := func(body string) *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(body))
			req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionTok})
			req.Header.Set("X-Org-ID", "1")
			return req
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newSessionCreateReq(`{"url":"https://example.com/collab","title":"  团队主页  "}`))
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201, body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("ETag"); got != `"v1"` {
			t.Errorf("ETag = %q, want %q", got, `"v1"`)
		}
		var resp linkResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Title != "团队主页" || resp.Version != 1 || resp.CreatedBy == nil || resp.CreatedBy.ID != 42 {
			t.Errorf("resp = %+v, want trimmed title, version=1, created_by=42", resp)
		}

		badRec := httptest.NewRecorder()
		h.ServeHTTP(badRec, newSessionCreateReq(`{"url":"https://example.com/collab","title":123}`))
		if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), "invalid title") {
			t.Errorf("bad title type = (%d, %s), want 400 invalid title", badRec.Code, badRec.Body.String())
		}
		longRec := httptest.NewRecorder()
		h.ServeHTTP(longRec, newSessionCreateReq(`{"url":"https://example.com/collab","title":"`+strings.Repeat("a", link.MaxTitleBytes+1)+`"}`))
		if longRec.Code != http.StatusBadRequest || !strings.Contains(longRec.Body.String(), "longer than") {
			t.Errorf("oversized title = (%d, %s), want 400", longRec.Code, longRec.Body.String())
		}
	})

	t.Run("GET ETag, PATCH title/expected_version and 409 Conflict", func(t *testing.T) {
		uid := int64(42)
		admin := &stubAdmin{
			getFn: func(_ context.Context, _ int64, code string) (*link.AdminLink, error) {
				return &link.AdminLink{
					Link: link.Link{
						ID:        9,
						Code:      code,
						URL:       "https://example.com/v2",
						Title:     "发布页",
						Version:   2,
						CreatedBy: &uid,
					},
					Creator: &link.Creator{ID: 42, Name: "Alice", Email: "alice@example.com"},
				}, nil
			},
			updFn: func(_ context.Context, _ int64, code string, u link.Update) (*link.AdminLink, error) {
				if u.ExpectedVersion == nil || *u.ExpectedVersion != 2 {
					return nil, link.ErrVersionConflict
				}
				return &link.AdminLink{
					Link: link.Link{
						ID:      9,
						Code:    code,
						URL:     "https://example.com/v2",
						Title:   *u.Title,
						Version: 3,
					},
				}, nil
			},
		}
		handler := newAdminTestServer(admin).Routes()

		getRec := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links/AbC123xy", "")
		if getRec.Code != http.StatusOK || getRec.Header().Get("ETag") != `"v2"` {
			t.Fatalf("GET = (%d, ETag=%q), want (200, \"v2\")", getRec.Code, getRec.Header().Get("ETag"))
		}
		var getResp linkResponse
		if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil {
			t.Fatalf("decode GET: %v", err)
		}
		if getResp.CreatedBy == nil || getResp.CreatedBy.Name != "Alice" || getResp.Version != 2 || getResp.Title != "发布页" {
			t.Errorf("GET resp = %+v", getResp)
		}

		patchOK := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/links/AbC123xy",
			`{"title":"新标题","expected_version":2}`)
		if patchOK.Code != http.StatusOK || patchOK.Header().Get("ETag") != `"v3"` {
			t.Fatalf("PATCH OK = (%d, ETag=%q, body=%s), want (200, \"v3\")", patchOK.Code, patchOK.Header().Get("ETag"), patchOK.Body.String())
		}

		conflict := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/links/AbC123xy",
			`{"title":"旧版本覆盖","expected_version":1}`)
		if conflict.Code != http.StatusConflict || !strings.Contains(conflict.Body.String(), link.ErrVersionConflict.Error()) {
			t.Fatalf("PATCH conflict = (%d, %s), want 409 link version conflict", conflict.Code, conflict.Body.String())
		}
	})
}

func TestAdminTrashListRestoreAndPermanentDelete(t *testing.T) {
	t.Run("trashed list bad queries", func(t *testing.T) {
		handler := newAdminTestServer(&stubAdmin{}).Routes()
		for _, q := range []string{
			"?trashed=yes",
			"?trashed=true&status=active",
			"?trashed=true&sort=clicks",
			"?trashed=true&cursor=123",
			"?trashed=true&cursor=0:1",
			"?trashed=true&cursor=100:0",
		} {
			rec := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links"+q, "")
			if rec.Code != http.StatusBadRequest {
				t.Errorf("GET /api/v1/links%s status = %d, want 400 (body=%s)", q, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("trashed cursor encode/decode", func(t *testing.T) {
		delAt := time.Date(2026, 11, 28, 10, 0, 0, 123000, time.UTC)
		var captured link.ListOptions
		admin := &stubAdmin{listFn: func(_ context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
			captured = opts
			return []link.AdminLink{
				{Link: link.Link{ID: 99, Code: "Trsh1111", URL: "https://example.com/1", DeletedAt: &delAt, Version: 1}},
				{Link: link.Link{ID: 88, Code: "Trsh2222", URL: "https://example.com/2", DeletedAt: &delAt, Version: 1}},
			}, nil
		}}
		handler := newAdminTestServer(admin).Routes()

		rec := doAdminRequest(t, handler, http.MethodGet,
			"/api/v1/links?trashed=1&limit=1&cursor=1795860000000000000:120", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if !captured.Trashed || captured.Cursor == nil || captured.Cursor.ID != 120 || captured.Cursor.DeletedAt == nil {
			t.Fatalf("captured = %+v", captured)
		}
		var resp listLinksResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Items) != 1 || resp.Items[0].DeletedAt == nil || resp.NextCursor != "1795860000000123000:99" {
			t.Errorf("resp = %+v", resp)
		}
	})

	t.Run("restore and permanent delete permissions and statuses", func(t *testing.T) {
		admin := &stubAdmin{
			restoreFn: func(_ context.Context, _ int64, code string) (*link.AdminLink, error) {
				switch code {
				case "Ban11111":
					return nil, link.ErrBanned
				case "Miss1111":
					return nil, link.ErrNotFound
				default:
					return &link.AdminLink{Link: link.Link{ID: 7, Code: code, URL: "https://example.com/r", Version: 3}}, nil
				}
			},
			purgeFn: func(_ context.Context, _ int64, code string) error {
				switch code {
				case "Ban11111":
					return link.ErrBanned
				case "Miss1111":
					return link.ErrNotFound
				default:
					return nil
				}
			},
		}

		fullHandler := newAdminTestServer(admin).Routes()
		okRestore := doAdminRequest(t, fullHandler, http.MethodPost, "/api/v1/links/Ok111111/restore", "")
		if okRestore.Code != http.StatusOK || okRestore.Header().Get("ETag") != `"v3"` {
			t.Fatalf("restore = (%d, ETag=%q), want (200, \"v3\")", okRestore.Code, okRestore.Header().Get("ETag"))
		}
		banRestore := doAdminRequest(t, fullHandler, http.MethodPost, "/api/v1/links/Ban11111/restore", "")
		if banRestore.Code != http.StatusForbidden {
			t.Errorf("restore banned status = %d, want 403", banRestore.Code)
		}
		missRestore := doAdminRequest(t, fullHandler, http.MethodPost, "/api/v1/links/Miss1111/restore", "")
		if missRestore.Code != http.StatusNotFound {
			t.Errorf("restore missing status = %d, want 404", missRestore.Code)
		}

		// 只持 links:write（无 links:read）时 restore 返回 204 不泄露链接体。
		writeOnlySrv := newServer(serverDeps{
			logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			store:          memorystore.New(),
			admin:          admin,
			requestTimeout: 5 * time.Second,
			registry:       newTestRegistry(),
			keys:           writeOnlyKey{},
			authorizer:     identity.NewMapAuthorizer(),
		})
		woRec := doAdminRequest(t, writeOnlySrv.Routes(), http.MethodPost, "/api/v1/links/Ok111111/restore", "")
		if woRec.Code != http.StatusNoContent || woRec.Body.Len() != 0 {
			t.Errorf("write-only restore = (%d, %q), want (204, empty)", woRec.Code, woRec.Body.String())
		}

		okPurge := doAdminRequest(t, fullHandler, http.MethodDelete, "/api/v1/links/Ok111111/permanent", "")
		if okPurge.Code != http.StatusNoContent {
			t.Errorf("permanent delete = %d, want 204", okPurge.Code)
		}
		banPurge := doAdminRequest(t, fullHandler, http.MethodDelete, "/api/v1/links/Ban11111/permanent", "")
		if banPurge.Code != http.StatusForbidden {
			t.Errorf("permanent delete banned = %d, want 403", banPurge.Code)
		}
		missPurge := doAdminRequest(t, fullHandler, http.MethodDelete, "/api/v1/links/Miss1111/permanent", "")
		if missPurge.Code != http.StatusNotFound {
			t.Errorf("permanent delete missing = %d, want 404", missPurge.Code)
		}
	})
}

func TestAdminLinkTagsCreateUpdateAndList(t *testing.T) {
	t.Run("create link normalizes tag_ids and maps ErrInvalidTagIDs to 400", func(t *testing.T) {
		var captured *link.Link
		store := struct {
			LinkCreator
			*stubAdmin
		}{
			LinkCreator: createFnStore(func(_ context.Context, l *link.Link) error {
				cp := *l
				captured = &cp
				for _, tid := range l.TagIDs {
					if tid == 999 {
						return link.ErrInvalidTagIDs
					}
				}
				l.ID = 11
				l.Code = "TagC1111"
				l.Version = 1
				l.CreatedAt = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
				l.Tags = []link.TagSummary{
					{ID: 1, Name: "促销", Color: link.TagColorPeach},
					{ID: 2, Name: "官网", Color: link.TagColorMint},
				}
				return nil
			}),
			stubAdmin: &stubAdmin{},
		}
		handler := newServer(serverDeps{
			logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			store:          store,
			admin:          store,
			requestTimeout: 5 * time.Second,
			registry:       newTestRegistry(),
			keys:           allowKey{},
			authorizer:     identity.NewMapAuthorizer(),
		}).Routes()

		rec := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links",
			`{"url":"https://example.com/tag","tag_ids":[2,1,2]}`)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201, body = %s", rec.Code, rec.Body.String())
		}
		if captured == nil || len(captured.TagIDs) != 2 || captured.TagIDs[0] != 1 || captured.TagIDs[1] != 2 {
			t.Fatalf("captured.TagIDs = %+v, want [1, 2]", captured)
		}
		var resp linkResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Tags) != 2 || resp.Tags[0].Name != "促销" {
			t.Errorf("resp.Tags = %+v", resp.Tags)
		}

		badRec := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links",
			`{"url":"https://example.com/tag","tag_ids":[999]}`)
		if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), link.ErrInvalidTagIDs.Error()) {
			t.Errorf("invalid tag_ids store err = (%d, %s), want 400", badRec.Code, badRec.Body.String())
		}

		badType := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links",
			`{"url":"https://example.com/tag","tag_ids":"oops"}`)
		if badType.Code != http.StatusBadRequest || !strings.Contains(badType.Body.String(), "invalid tag_ids") {
			t.Errorf("bad tag_ids type = (%d, %s), want 400 invalid tag_ids", badType.Code, badType.Body.String())
		}
	})

	t.Run("PATCH tag_ids replace, clear and invalid mapping", func(t *testing.T) {
		var captured link.Update
		admin := &stubAdmin{
			updFn: func(_ context.Context, _ int64, code string, u link.Update) (*link.AdminLink, error) {
				captured = u
				if u.TagIDs != nil && len(*u.TagIDs) == 1 && (*u.TagIDs)[0] == 404 {
					return nil, link.ErrInvalidTagIDs
				}
				return &link.AdminLink{
					Link: link.Link{
						ID:      7,
						Code:    code,
						URL:     "https://example.com/t",
						Version: 2,
						Tags:    []link.TagSummary{{ID: 3, Name: "VIP", Color: link.TagColorYellow}},
					},
				}, nil
			},
		}
		handler := newAdminTestServer(admin).Routes()

		rec := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/links/AbC123xy", `{"tag_ids":[5,3]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH tag_ids status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if captured.TagIDs == nil || len(*captured.TagIDs) != 2 || (*captured.TagIDs)[0] != 3 || (*captured.TagIDs)[1] != 5 {
			t.Fatalf("captured.TagIDs = %+v, want [3, 5]", captured.TagIDs)
		}

		clearRec := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/links/AbC123xy", `{"tag_ids":[]}`)
		if clearRec.Code != http.StatusOK || captured.TagIDs == nil || len(*captured.TagIDs) != 0 {
			t.Fatalf("PATCH empty tag_ids = (%d, %v), want (200, empty non-nil slice)", clearRec.Code, captured.TagIDs)
		}

		badRec := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/links/AbC123xy", `{"tag_ids":[404]}`)
		if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), link.ErrInvalidTagIDs.Error()) {
			t.Errorf("PATCH invalid tag_ids = (%d, %s), want 400", badRec.Code, badRec.Body.String())
		}
	})

	t.Run("list tag_id and tag_mode query parsing", func(t *testing.T) {
		var captured link.ListOptions
		admin := &stubAdmin{
			listFn: func(_ context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
				captured = opts
				return []link.AdminLink{}, nil
			},
		}
		handler := newAdminTestServer(admin).Routes()

		rec := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links?tag_id=5,2&tag_id=2,8&tag_mode=any", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET tag filter status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if len(captured.TagIDs) != 3 || captured.TagIDs[0] != 2 || captured.TagIDs[1] != 5 || captured.TagIDs[2] != 8 || captured.TagMode != link.TagMatchAny {
			t.Fatalf("captured = %+v", captured)
		}

		for _, q := range []string{
			"?tag_id=abc",
			"?tag_id=0",
			"?tag_id=1,,2",
			"?tag_id=1&tag_mode=xor",
		} {
			bad := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links"+q, "")
			if bad.Code != http.StatusBadRequest {
				t.Errorf("GET /api/v1/links%s = %d, want 400 (body=%s)", q, bad.Code, bad.Body.String())
			}
		}
	})
}

type createFnStore func(context.Context, *link.Link) error

func (f createFnStore) Create(ctx context.Context, l *link.Link) error {
	return f(ctx, l)
}
