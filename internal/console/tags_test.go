package console

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"shortlink/internal/identity"
	"shortlink/internal/link"
	"shortlink/internal/memorystore"
	"shortlink/internal/tenant"
)

type stubTagStore struct {
	items     []link.Tag
	listErr   error
	createErr error
	updateErr error
	deleteErr error

	gotTenant int64
	gotName   string
	gotColor  link.TagColor
	gotUpdate link.TagUpdate
}

func (s *stubTagStore) ListTags(_ context.Context, tenantID int64) ([]link.Tag, error) {
	s.gotTenant = tenantID
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.items, nil
}

func (s *stubTagStore) CreateTag(_ context.Context, tenantID int64, name string, color link.TagColor) (*link.Tag, error) {
	s.gotTenant = tenantID
	s.gotName = name
	s.gotColor = color
	if s.createErr != nil {
		return nil, s.createErr
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	return &link.Tag{
		ID:        7,
		TenantID:  tenantID,
		Name:      name,
		Color:     color,
		LinkCount: 0,
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}

func (s *stubTagStore) UpdateTag(_ context.Context, tenantID, tagID int64, u link.TagUpdate) (*link.Tag, error) {
	s.gotTenant = tenantID
	s.gotUpdate = u
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	name := "更新标签"
	if u.Name != nil {
		name = *u.Name
	}
	color := link.DefaultTagColor
	if u.Color != nil {
		color = *u.Color
	}
	now := time.Date(2026, 11, 28, 12, 1, 0, 0, time.UTC)
	return &link.Tag{
		ID:        tagID,
		TenantID:  tenantID,
		Name:      name,
		Color:     color,
		LinkCount: 3,
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}

func (s *stubTagStore) DeleteTag(_ context.Context, tenantID, _ int64) error {
	s.gotTenant = tenantID
	return s.deleteErr
}

func newTagsTestServer(store TagStore, keys APIKeyAuthenticator) *Server {
	return newServer(serverDeps{
		logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:          memorystore.New(),
		admin:          &stubAdmin{},
		keys:           keys,
		authorizer:     identity.NewMapAuthorizer(),
		modules:        []Module{NewTagsModule(store)},
		requestTimeout: 5 * time.Second,
		registry:       newTestRegistry(),
	})
}

type readOnlyLinksKey struct{}

func (readOnlyLinksKey) Authenticate(_ context.Context, _ string) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   10,
		Scopes:    []identity.Perm{identity.PermLinksRead},
	}, nil
}

func TestTagsModuleCRUDAndPermissions(t *testing.T) {
	store := &stubTagStore{
		items: []link.Tag{
			{ID: 1, TenantID: 1, Name: "促销", Color: link.TagColorPeach, LinkCount: 4},
		},
	}
	handler := newTagsTestServer(store, allowKey{}).Routes()

	// GET /api/v1/tags
	listRec := doAdminRequest(t, handler, http.MethodGet, "/api/v1/tags", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tags = %d, body = %s", listRec.Code, listRec.Body.String())
	}
	var listResp listTagsResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].LinkCount != 4 {
		t.Fatalf("listResp = %+v", listResp)
	}

	// POST /api/v1/tags
	createRec := doAdminRequest(t, handler, http.MethodPost, "/api/v1/tags", `{"name":"  渠道投放  ","color":"mint"}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/tags = %d, body = %s", createRec.Code, createRec.Body.String())
	}
	if store.gotName != "渠道投放" || store.gotColor != link.TagColorMint {
		t.Errorf("store got (%q, %q)", store.gotName, store.gotColor)
	}

	// POST 错误映射：400 / 409 / 403
	for _, tc := range []struct {
		name   string
		body   string
		err    error
		status int
	}{
		{"bad name type", `{"name":123}`, nil, http.StatusBadRequest},
		{"empty name", `{"name":"   "}`, nil, http.StatusBadRequest},
		{"bad color", `{"name":"ok","color":"neon"}`, nil, http.StatusBadRequest},
		{"unknown field", `{"name":"ok","extra":1}`, nil, http.StatusBadRequest},
		{"conflict", `{"name":"ok"}`, link.ErrTagConflict, http.StatusConflict},
		{"limit exceeded", `{"name":"ok"}`, link.ErrTagLimitExceeded, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.createErr = tc.err
			rec := doAdminRequest(t, handler, http.MethodPost, "/api/v1/tags", tc.body)
			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d (body=%s)", rec.Code, tc.status, rec.Body.String())
			}
			store.createErr = nil
		})
	}

	// PATCH /api/v1/tags/{id}
	patchRec := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/tags/7", `{"color":"sky"}`)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/tags/7 = %d, body = %s", patchRec.Code, patchRec.Body.String())
	}
	for _, badBody := range []string{`{}`, `{"name":null}`, `{"color":null}`, `{"color":""}`, `{"name":""}`} {
		rec := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/tags/7", badBody)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s = %d, want 400 (body=%s)", badBody, rec.Code, rec.Body.String())
		}
	}
	store.updateErr = link.ErrTagNotFound
	notFoundRec := doAdminRequest(t, handler, http.MethodPatch, "/api/v1/tags/999", `{"name":"x"}`)
	if notFoundRec.Code != http.StatusNotFound {
		t.Errorf("PATCH not found = %d, want 404", notFoundRec.Code)
	}
	store.updateErr = nil

	// DELETE /api/v1/tags/{id}
	delRec := doAdminRequest(t, handler, http.MethodDelete, "/api/v1/tags/7", "")
	if delRec.Code != http.StatusNoContent {
		t.Errorf("DELETE /api/v1/tags/7 = %d, want 204", delRec.Code)
	}
	badIDRec := doAdminRequest(t, handler, http.MethodDelete, "/api/v1/tags/abc", "")
	if badIDRec.Code != http.StatusBadRequest {
		t.Errorf("DELETE invalid id = %d, want 400", badIDRec.Code)
	}

	// 权限校验：仅 links:read 不能写标签。
	roHandler := newTagsTestServer(store, readOnlyLinksKey{}).Routes()
	roGet := doAdminRequest(t, roHandler, http.MethodGet, "/api/v1/tags", "")
	if roGet.Code != http.StatusOK {
		t.Errorf("read-only GET /api/v1/tags = %d, want 200", roGet.Code)
	}
	roPost := doAdminRequest(t, roHandler, http.MethodPost, "/api/v1/tags", `{"name":"ro"}`)
	if roPost.Code != http.StatusForbidden || !strings.Contains(roPost.Body.String(), "forbidden") {
		t.Errorf("read-only POST /api/v1/tags = (%d, %s), want 403", roPost.Code, roPost.Body.String())
	}
}
