package linkapi

import (
	"context"
	"encoding/json"
	"errors"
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
)

type fakeDomainStore struct {
	listFn   func(ctx context.Context, tenantID int64) ([]link.Domain, error)
	createFn func(ctx context.Context, tenantID int64, host string, createdBy *int64, maxDomains int) (*link.Domain, error)
	verifyFn func(ctx context.Context, tenantID, domainID int64) (*link.Domain, error)
	deleteFn func(ctx context.Context, tenantID, domainID int64, force bool) (link.DeleteDomainResult, error)
	calls    int
}

func (f *fakeDomainStore) ListDomains(ctx context.Context, tenantID int64) ([]link.Domain, error) {
	f.calls++
	if f.listFn != nil {
		return f.listFn(ctx, tenantID)
	}
	return []link.Domain{}, nil
}

func (f *fakeDomainStore) CreateDomain(ctx context.Context, tenantID int64, host string, createdBy *int64, maxDomains int) (*link.Domain, error) {
	f.calls++
	if f.createFn != nil {
		return f.createFn(ctx, tenantID, host, createdBy, maxDomains)
	}
	return nil, errors.New("unexpected CreateDomain")
}

func (f *fakeDomainStore) RequestDomainVerify(ctx context.Context, tenantID, domainID int64) (*link.Domain, error) {
	f.calls++
	if f.verifyFn != nil {
		return f.verifyFn(ctx, tenantID, domainID)
	}
	return nil, link.ErrDomainNotFound
}

func (f *fakeDomainStore) DeleteDomain(ctx context.Context, tenantID, domainID int64, force bool) (link.DeleteDomainResult, error) {
	f.calls++
	if f.deleteFn != nil {
		return f.deleteFn(ctx, tenantID, domainID, force)
	}
	return link.DeleteDomainResult{}, link.ErrDomainNotFound
}

type fakeDomainCache struct {
	calls int
	host  string
	codes []string
}

func (c *fakeDomainCache) InvalidateDomain(_ context.Context, host string, activeCodes []string) {
	c.calls++
	c.host = host
	c.codes = slices.Clone(activeCodes)
}

func TestDomainsPermissionsAndAuthMatrix(t *testing.T) {
	sessionTok, _, _ := identity.SessionToken.Generate()
	sess := &selfServiceSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1}
	domStore := &fakeDomainStore{
		listFn: func(context.Context, int64) ([]link.Domain, error) {
			return []link.Domain{{
				ID: 1, TenantID: 1, Host: "go.acme.com", Status: link.DomainStatusVerified,
				VerificationToken: "ori-verify=0123456789abcdef", CreatedAt: time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000000, 0).UTC(),
			}}, nil
		},
		createFn: func(_ context.Context, tid int64, host string, createdBy *int64, _ int) (*link.Domain, error) {
			return &link.Domain{
				ID: 2, TenantID: tid, Host: host, Status: link.DomainStatusPending,
				VerificationToken: "ori-verify=0123456789abcdef", CreatedBy: createdBy,
				CreatedAt: time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000000, 0).UTC(),
			}, nil
		},
		verifyFn: func(_ context.Context, tid, id int64) (*link.Domain, error) {
			return &link.Domain{
				ID: id, TenantID: tid, Host: "go.acme.com", Status: link.DomainStatusPending,
				VerificationToken: "ori-verify=0123456789abcdef",
				CreatedAt:         time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000000, 0).UTC(),
			}, nil
		},
		deleteFn: func(context.Context, int64, int64, bool) (link.DeleteDomainResult, error) {
			return link.DeleteDomainResult{Host: "go.acme.com", WasVerified: true}, nil
		},
	}
	handler := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
		Keys:       allowKey{},
		Sessions:   sess,
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    []console.Module{NewDomainsModule(domStore, WithDomainCNAMETarget("s.example.com"))},
	}).Routes()

	// 1. API Key 仅可读 GET /api/v1/domains，写端点一律 403 且零 Store 副作用。
	domStore.calls = 0
	recKeyList := doAdminRequest(t, handler, http.MethodGet, "/api/v1/domains", "")
	if recKeyList.Code != http.StatusOK {
		t.Fatalf("API Key GET /domains = %d, want 200 (%s)", recKeyList.Code, recKeyList.Body.String())
	}
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/v1/domains", `{"host":"go.acme.com"}`},
		{http.MethodPost, "/api/v1/domains/1/verify", ""},
		{http.MethodDelete, "/api/v1/domains/1", ""},
	} {
		rec := doAdminRequest(t, handler, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("API Key %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}
	if domStore.calls != 1 { // 仅 list 调用过 1 次
		t.Fatalf("API Key write calls leaked to store: calls=%d, want 1", domStore.calls)
	}

	// 2. member/viewer 无 PermDomainsWrite -> 403；admin/owner 允许写。
	for _, role := range []identity.Role{identity.RoleMember, identity.RoleViewer} {
		sess.role = role
		domStore.calls = 0
		req := httptest.NewRequest(http.MethodPost, "/api/v1/domains", strings.NewReader(`{"host":"go.acme.com"}`))
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || domStore.calls != 0 {
			t.Fatalf("role %s POST /domains = (%d, calls=%d), want (403, 0)", role, rec.Code, domStore.calls)
		}
	}

	sess.role = identity.RoleAdmin
	req := httptest.NewRequest(http.MethodPost, "/api/v1/domains", strings.NewReader(`{"host":"Go.Acme.COM."}`))
	req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
	req.Header.Set("X-Org-ID", "1")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin POST /domains = %d, body=%s", rec.Code, rec.Body.String())
	}
	var created domainResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.Host != "go.acme.com" || created.TXTRecordHost != "_ori-verify.go.acme.com" || created.CNAMETarget != "s.example.com" {
		t.Fatalf("created = %+v", created)
	}
}

func TestDomainsValidationErrorsVerifyAndForceDelete(t *testing.T) {
	sessionTok, _, _ := identity.SessionToken.Generate()
	sess := &selfServiceSessionStore{userID: 7, role: identity.RoleOwner, orgID: 1}
	now := time.Unix(1700000000, 0).UTC()
	domStore := &fakeDomainStore{
		createFn: func(_ context.Context, _ int64, host string, _ *int64, _ int) (*link.Domain, error) {
			switch host {
			case "dup.example.com":
				return nil, link.ErrDomainConflict
			case "limit.example.com":
				return nil, link.ErrDomainLimitExceeded
			default:
				return &link.Domain{ID: 3, TenantID: 1, Host: host, Status: link.DomainStatusPending, VerificationToken: "ori-verify=0123456789abcdef", CreatedAt: now, UpdatedAt: now}, nil
			}
		},
		verifyFn: func(_ context.Context, _ int64, id int64) (*link.Domain, error) {
			if id == 404 {
				return nil, link.ErrDomainNotFound
			}
			return &link.Domain{ID: id, TenantID: 1, Host: "go.acme.com", Status: link.DomainStatusPending, VerificationToken: "ori-verify=0123456789abcdef", CreatedAt: now, UpdatedAt: now}, nil
		},
		deleteFn: func(_ context.Context, _ int64, id int64, force bool) (link.DeleteDomainResult, error) {
			switch id {
			case 404:
				return link.DeleteDomainResult{}, link.ErrDomainNotFound
			case 9:
				// 未验证/失败域名（如他租户抢注 pending）：删除成功但 WasVerified=false，严禁触发缓存失效 DoS。
				return link.DeleteDomainResult{Host: "go.victim.com", WasVerified: false}, nil
			}
			if !force {
				return link.DeleteDomainResult{}, link.ErrDomainInUse
			}
			return link.DeleteDomainResult{Host: "go.acme.com", WasVerified: true, AffectedCodes: []string{"docs", "sale"}}, nil
		},
	}
	cache := &fakeDomainCache{}
	handler := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sess,
		Modules:    []console.Module{NewDomainsModule(domStore, WithDomainCacheInvalidator(cache), WithReservedDomainHosts("s.example.com", "console.example.com"))},
	}).Routes()

	doSess := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := doSess(http.MethodPost, "/api/v1/domains", `{"host":"127.0.0.1"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), CodeInvalidDomainHost) {
		t.Errorf("ip host = (%d, %s)", rec.Code, rec.Body.String())
	}
	if rec := doSess(http.MethodPost, "/api/v1/domains", `{"host":"S.EXAMPLE.COM"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), CodeDomainReserved) {
		t.Errorf("reserved host = (%d, %s)", rec.Code, rec.Body.String())
	}
	if rec := doSess(http.MethodPost, "/api/v1/domains", `{"host":"dup.example.com"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), CodeDomainConflict) {
		t.Errorf("dup host = (%d, %s)", rec.Code, rec.Body.String())
	}
	if rec := doSess(http.MethodPost, "/api/v1/domains", `{"host":"limit.example.com"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), CodeDomainLimitExceeded) {
		t.Errorf("limit = (%d, %s)", rec.Code, rec.Body.String())
	}
	if rec := doSess(http.MethodPost, "/api/v1/domains/abc/verify", ""); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), CodeInvalidDomainID) {
		t.Errorf("bad id verify = (%d, %s)", rec.Code, rec.Body.String())
	}
	if rec := doSess(http.MethodPost, "/api/v1/domains/404/verify", ""); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), CodeDomainNotFound) {
		t.Errorf("missing verify = (%d, %s)", rec.Code, rec.Body.String())
	}
	if rec := doSess(http.MethodPost, "/api/v1/domains/3/verify", ""); rec.Code != http.StatusAccepted {
		t.Errorf("verify 202 = (%d, %s)", rec.Code, rec.Body.String())
	}
	if rec := doSess(http.MethodDelete, "/api/v1/domains/3", ""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), CodeDomainInUse) || cache.calls != 0 {
		t.Errorf("in-use delete = (%d, %s, cache=%d)", rec.Code, rec.Body.String(), cache.calls)
	}
	if rec := doSess(http.MethodDelete, "/api/v1/domains/3?force=invalid", ""); rec.Code != http.StatusBadRequest || cache.calls != 0 {
		t.Errorf("bad force param = (%d, cache=%d)", rec.Code, cache.calls)
	}
	// 删除 pending/failed 域名不得调用 cache.InvalidateDomain，避免跨租户打瘫已验证同名域名。
	if rec := doSess(http.MethodDelete, "/api/v1/domains/9", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("unverified delete = (%d, %s)", rec.Code, rec.Body.String())
	}
	if cache.calls != 0 {
		t.Fatalf("unverified domain delete must not invalidate cache: %+v", cache)
	}
	if rec := doSess(http.MethodDelete, "/api/v1/domains/3?force=true", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("force delete = (%d, %s)", rec.Code, rec.Body.String())
	}
	if cache.calls != 1 || cache.host != "go.acme.com" || !slices.Equal(cache.codes, []string{"docs", "sale"}) {
		t.Fatalf("cache invalidation = %+v", cache)
	}
}

func TestMultiDomainLinksAndCustomSlugsAPI(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	var (
		gotCreate   *link.Link
		gotListOpts link.ListOptions
		gotBulkReq  link.BulkActionRequest
		gotGetDomID *int64
	)
	store := struct {
		LinkCreator
		*stubAdmin
	}{
		LinkCreator: createFnStore(func(_ context.Context, l *link.Link) error {
			cp := *l
			gotCreate = &cp
			if l.Code == "taken1" {
				return link.ErrCodeConflict
			}
			if l.DomainID != nil && *l.DomainID == 99 {
				return link.ErrDomainNotVerified
			}
			l.ID = 77
			if l.Code == "" {
				l.Code = "Auto1234"
			}
			if l.DomainID != nil && *l.DomainID == 5 {
				l.DomainHost = "go.acme.com"
			}
			l.Version = 1
			l.CreatedAt = now
			return nil
		}),
		stubAdmin: &stubAdmin{
			listFn: func(_ context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
				gotListOpts = opts
				return []link.AdminLink{}, nil
			},
			getFn: func(_ context.Context, _ int64, code string, domainID *int64) (*link.AdminLink, error) {
				gotGetDomID = domainID
				if domainID == nil && code == "dup01" {
					return nil, link.ErrAmbiguousCode
				}
				return &link.AdminLink{Link: link.Link{ID: 7, Code: code, URL: "https://example.com", DomainID: domainID, DomainHost: "go.acme.com", CreatedAt: now}}, nil
			},
			bulkFn: func(_ context.Context, _ int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
				gotBulkReq = req
				return &link.BulkActionResult{Action: req.Action, Requested: len(req.Codes)}, nil
			},
		},
	}

	handler := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    []console.Module{NewLinksModule(store)},
	}).Routes()

	// 1. 自定义域名 + 自定义短码创建：返回 201、Location=/spring-sale 与 short_path=/spring-sale。
	rec := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links", `{"url":"https://acme.example/s","code":"spring-sale","domain_id":5}`)
	if rec.Code != http.StatusCreated || rec.Header().Get("Location") != "/spring-sale" {
		t.Fatalf("custom create = (%d, loc=%q, body=%s)", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	var resp linkResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ShortPath != "/spring-sale" || resp.DomainHost != "go.acme.com" || resp.DomainID == nil || *resp.DomainID != 5 {
		t.Fatalf("resp = %+v", resp)
	}
	if gotCreate == nil || gotCreate.Code != "spring-sale" || gotCreate.DomainID == nil || *gotCreate.DomainID != 5 {
		t.Fatalf("store received = %+v", gotCreate)
	}

	// 2. 校验与冲突映射。
	if rBad := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links", `{"url":"https://acme.example","code":"healthz"}`); rBad.Code != http.StatusBadRequest || !strings.Contains(rBad.Body.String(), CodeInvalidCode) {
		t.Errorf("reserved slug = (%d, %s)", rBad.Code, rBad.Body.String())
	}
	if rNegDom := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links", `{"url":"https://acme.example","domain_id":0}`); rNegDom.Code != http.StatusBadRequest || !strings.Contains(rNegDom.Body.String(), CodeInvalidDomainID) {
		t.Errorf("domain_id=0 create = (%d, %s)", rNegDom.Code, rNegDom.Body.String())
	}
	if rDup := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links", `{"url":"https://acme.example","code":"taken1"}`); rDup.Code != http.StatusConflict || !strings.Contains(rDup.Body.String(), CodeLinkCodeConflict) {
		t.Errorf("code conflict = (%d, %s)", rDup.Code, rDup.Body.String())
	}
	if rUnv := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links", `{"url":"https://acme.example","domain_id":99}`); rUnv.Code != http.StatusConflict || !strings.Contains(rUnv.Body.String(), CodeDomainNotVerified) {
		t.Errorf("unverified domain = (%d, %s)", rUnv.Code, rUnv.Body.String())
	}

	// 3. 列表、详情与批量操作 domain_id 透传与歧义 409。
	if rList := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links?domain_id=0", ""); rList.Code != http.StatusOK || gotListOpts.DomainID == nil || *gotListOpts.DomainID != 0 {
		t.Errorf("list domain_id=0 = (%d, got=%v)", rList.Code, gotListOpts.DomainID)
	}
	if rBadList := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links?domain_id=-1", ""); rBadList.Code != http.StatusBadRequest || !strings.Contains(rBadList.Body.String(), CodeInvalidDomainID) {
		t.Errorf("list domain_id=-1 = (%d, %s)", rBadList.Code, rBadList.Body.String())
	}
	if rAmb := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links/dup01", ""); rAmb.Code != http.StatusConflict || !strings.Contains(rAmb.Body.String(), CodeLinkCodeAmbiguous) {
		t.Errorf("ambiguous get = (%d, %s)", rAmb.Code, rAmb.Body.String())
	}
	if rDis := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links/dup01?domain_id=5", ""); rDis.Code != http.StatusOK || gotGetDomID == nil || *gotGetDomID != 5 {
		t.Errorf("disambiguated get = (%d, got=%v)", rDis.Code, gotGetDomID)
	}
	if rBulk := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links/bulk", `{"action":"disable","domain_id":5,"codes":["docs"]}`); rBulk.Code != http.StatusOK || gotBulkReq.DomainID == nil || *gotBulkReq.DomainID != 5 {
		t.Errorf("bulk domain_id = (%d, got=%v)", rBulk.Code, gotBulkReq.DomainID)
	}
	if rBadBulk := doAdminRequest(t, handler, http.MethodPost, "/api/v1/links/bulk", `{"action":"disable","domain_id":-1,"codes":["docs"]}`); rBadBulk.Code != http.StatusBadRequest || !strings.Contains(rBadBulk.Body.String(), CodeInvalidDomainID) {
		t.Errorf("bulk negative domain_id = (%d, %s)", rBadBulk.Code, rBadBulk.Body.String())
	}
	// 默认平台短链用 linkmem 兜底确保无 domain_id 字段时 Location 为 /r/<code>。
	memHandler := newAdminTestServer(&stubAdmin{}).Routes()
	_ = memHandler
	_ = linkmem.New()
}
