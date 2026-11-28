package console

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.yaml.in/yaml/v3"

	"ori/internal/audit"
	"ori/internal/events"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/memorystore"
	"ori/internal/safehttp"
)

type contractMemberStore struct{}

func (contractMemberStore) ListMembers(context.Context, int64) ([]identity.Member, error) {
	return nil, nil
}
func (contractMemberStore) UpdateMemberRole(context.Context, identity.UpdateMemberRoleParams) (identity.Member, error) {
	return identity.Member{}, nil
}
func (contractMemberStore) RemoveMember(context.Context, identity.RemoveMemberParams) error {
	return nil
}

type contractAuditStore struct {
	events []audit.Event
}

func (c contractAuditStore) ListAuditLogs(context.Context, audit.ListOptions) ([]audit.Event, error) {
	return c.events, nil
}

type contractLinkStore struct {
	mem   *memorystore.Store
	admin *stubAdmin
}

func (c *contractLinkStore) Create(ctx context.Context, l *link.Link) error {
	return c.mem.Create(ctx, l)
}

func (c *contractLinkStore) List(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
	return c.admin.List(ctx, opts)
}

func (c *contractLinkStore) GetForTenant(ctx context.Context, tenantID int64, code string) (*link.AdminLink, error) {
	return c.admin.GetForTenant(ctx, tenantID, code)
}

func (c *contractLinkStore) Update(ctx context.Context, tenantID int64, code string, u link.Update) (*link.AdminLink, error) {
	return c.admin.Update(ctx, tenantID, code, u)
}

func (c *contractLinkStore) Delete(ctx context.Context, tenantID int64, code string) error {
	return c.admin.Delete(ctx, tenantID, code)
}

func (c *contractLinkStore) Restore(ctx context.Context, tenantID int64, code string) (*link.AdminLink, error) {
	return c.admin.Restore(ctx, tenantID, code)
}

func (c *contractLinkStore) PermanentDelete(ctx context.Context, tenantID int64, code string) error {
	return c.admin.PermanentDelete(ctx, tenantID, code)
}

func (c *contractLinkStore) Stats(ctx context.Context, tenantID int64, code string, opts link.StatsOptions) (*link.Stats, error) {
	return c.admin.Stats(ctx, tenantID, code, opts)
}

func loadOpenAPISpec(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "api", "openapi.yaml"))
	if err != nil {
		t.Fatalf("read api/openapi.yaml: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal api/openapi.yaml: %v", err)
	}
	return doc
}

func asMap(t *testing.T, v any, path string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want map[string]any", path, v)
	}
	return m
}

func asSlice(t *testing.T, v any, path string) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s is %T, want []any", path, v)
	}
	return s
}

func TestOpenAPISpecVersionAndErrorCodeSync(t *testing.T) {
	doc := loadOpenAPISpec(t)
	if ver, _ := doc["openapi"].(string); ver != "3.1.0" {
		t.Fatalf("openapi version = %q, want 3.1.0", ver)
	}

	components := asMap(t, doc["components"], "components")
	schemas := asMap(t, components["schemas"], "components.schemas")
	specCodes := readSchemaEnumStrings(t, schemas, "ErrorCode")
	slices.Sort(specCodes)

	codeCodes := AllErrorCodes()
	if !slices.Equal(specCodes, codeCodes) {
		t.Fatalf("ErrorCode enum drift between api/openapi.yaml and internal/console/errors.go:\nopenapi(%d)=%v\nconsole(%d)=%v",
			len(specCodes), specCodes, len(codeCodes), codeCodes)
	}

	targetTypes := audit.AllTargetTypes()
	wantTargets := make([]string, 0, len(targetTypes))
	for _, tt := range targetTypes {
		wantTargets = append(wantTargets, string(tt))
	}
	slices.Sort(wantTargets)
	specTargets := readSchemaEnumStrings(t, schemas, "AuditTargetType")
	slices.Sort(specTargets)
	if !slices.Equal(specTargets, wantTargets) {
		t.Fatalf("AuditTargetType enum drift:\nopenapi=%v\naudit=%v", specTargets, wantTargets)
	}

	metaKeys := audit.AllMetaFilterKeys()
	wantMetaKeys := make([]string, 0, len(metaKeys))
	for _, mk := range metaKeys {
		wantMetaKeys = append(wantMetaKeys, string(mk))
	}
	slices.Sort(wantMetaKeys)
	specMetaKeys := readSchemaEnumStrings(t, schemas, "AuditMetaFilterKey")
	slices.Sort(specMetaKeys)
	if !slices.Equal(specMetaKeys, wantMetaKeys) {
		t.Fatalf("AuditMetaFilterKey enum drift:\nopenapi=%v\naudit=%v", specMetaKeys, wantMetaKeys)
	}

	sseEventTypes := events.AllEventTypes()
	wantEventTypes := make([]string, 0, len(sseEventTypes))
	for _, et := range sseEventTypes {
		wantEventTypes = append(wantEventTypes, string(et))
	}
	slices.Sort(wantEventTypes)
	specEventTypes := readSchemaEnumStrings(t, schemas, "SSEEventType")
	slices.Sort(specEventTypes)
	if !slices.Equal(specEventTypes, wantEventTypes) {
		t.Fatalf("SSEEventType enum drift:\nopenapi=%v\nevents=%v", specEventTypes, wantEventTypes)
	}

	sseResourceTypes := events.AllResourceTypes()
	wantResourceTypes := make([]string, 0, len(sseResourceTypes))
	for _, rt := range sseResourceTypes {
		wantResourceTypes = append(wantResourceTypes, string(rt))
	}
	slices.Sort(wantResourceTypes)
	specResourceTypes := readSchemaEnumStrings(t, schemas, "SSEResourceType")
	slices.Sort(specResourceTypes)
	if !slices.Equal(specResourceTypes, wantResourceTypes) {
		t.Fatalf("SSEResourceType enum drift:\nopenapi=%v\nevents=%v", specResourceTypes, wantResourceTypes)
	}
}

func readSchemaEnumStrings(t *testing.T, schemas map[string]any, name string) []string {
	t.Helper()
	s := asMap(t, schemas[name], "components.schemas."+name)
	enumRaw := asSlice(t, s["enum"], "components.schemas."+name+".enum")
	out := make([]string, 0, len(enumRaw))
	for i, item := range enumRaw {
		str, ok := item.(string)
		if !ok || str == "" {
			t.Fatalf("%s.enum[%d] = %#v, want non-empty string", name, i, item)
		}
		out = append(out, str)
	}
	return out
}

func TestOpenAPIRoutesCoverAllRegisteredConsoleRoutes(t *testing.T) {
	doc := loadOpenAPISpec(t)
	pathsMap := asMap(t, doc["paths"], "paths")

	cipher := newTestWebhookCipher(t)
	sessions := &selfServiceSessionStore{userID: 1, role: identity.RoleOwner, orgID: 1}
	oidcMethod := mustOAuthMethod(t, "oidc", selfServiceOIDC{})
	githubMethod := mustOAuthMethod(t, "github", selfServiceOIDC{})
	otpStore := &stubOTPStore{}
	emailMethod, err := NewEmailOTPAuthMethod("email", EmailOTPOptions{Store: otpStore, Sender: &stubEmailOTPMailer{}})
	if err != nil {
		t.Fatalf("NewEmailOTPAuthMethod: %v", err)
	}
	phoneMethod, err := NewPhoneOTPAuthMethod("phone", PhoneOTPOptions{Store: otpStore, Sender: &stubSMSSender{}})
	if err != nil {
		t.Fatalf("NewPhoneOTPAuthMethod: %v", err)
	}

	admin := &stubAdmin{}
	memEvents := events.NewMemoryBroker()
	t.Cleanup(func() { _ = memEvents.Close() })
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), &contractLinkStore{mem: memorystore.New(), admin: admin}, 5*time.Second, prometheus.NewRegistry(), Options{
		Keys:           tenantKey{testAPIKey: {ID: 1}},
		Authorizer:     identity.NewMapAuthorizer(),
		Sessions:       sessions,
		IdentityBinder: &stubIdentityBinder{},
		AuthMethods:    []AuthMethod{oidcMethod, githubMethod, emailMethod, phoneMethod},
		Idempotency:    newFakeIdempotencyStore(),
		Modules: []Module{
			NewOrgsModule(sessions, &fakeOrgStore{}),
			NewMembersModule(contractMemberStore{}),
			NewInvitationsModule(sessions, &fakeInvitationStore{}),
			NewAPIKeysModule(&fakeAPIKeyStore{}),
			NewAuditModule(contractAuditStore{}),
			NewWebhooksModule(&stubWebhookStore{}, cipher, safehttp.URLValidationOptions{}),
			NewStatsModule(admin),
			NewOverviewModule(&stubOverviewStore{}),
			NewAccountModule(sessions, &stubAccountStore{}),
			NewTagsModule(&stubTagStore{}),
			NewEventsModule(memEvents, EventsOptions{}),
		},
	})

	mux := http.NewServeMux()
	srv.registerRoutes(mux)

	// 1. 正向校验：api/openapi.yaml 中每个 /api/v1/* 操作都能在完全装配的 console mux 匹配到精确路由模式。
	oaRoutes := make(map[string]struct{})
	for routePath, pathItemAny := range pathsMap {
		if !strings.HasPrefix(routePath, apiV1Prefix) {
			continue
		}
		pathItem := asMap(t, pathItemAny, "paths."+routePath)
		concretePath := routePath
		concretePath = strings.ReplaceAll(concretePath, "{code}", "AbC123xy")
		concretePath = strings.ReplaceAll(concretePath, "{id}", "1")
		concretePath = strings.ReplaceAll(concretePath, "{user_id}", "2")

		for _, method := range []string{"get", "post", "patch", "delete"} {
			if _, hasOp := pathItem[method]; !hasOp {
				continue
			}
			upperMethod := strings.ToUpper(method)
			wantPattern := upperMethod + " " + routePath
			oaRoutes[wantPattern] = struct{}{}

			req := httptest.NewRequest(upperMethod, concretePath, nil)
			_, gotPattern := mux.Handler(req)
			if gotPattern != wantPattern {
				t.Errorf("openapi operation %q resolved on ServeMux to %q, want %q", wantPattern, gotPattern, wantPattern)
			}
		}
	}

	// 2. 反向守门：扫描 internal/console 非测试源码中的 Handle("METHOD ...") 声明，防止新增路由漏写 api/openapi.yaml。
	staticRoutes := collectStaticConsoleRoutes(t)
	for _, pat := range staticRoutes {
		if _, ok := oaRoutes[pat]; !ok {
			t.Errorf("registered console route %q is missing from api/openapi.yaml", pat)
		}
	}
}

func collectStaticConsoleRoutes(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob go files: %v", err)
	}
	reHandle := regexp.MustCompile(`Handle\("((?:GET|POST|PATCH|DELETE))\s+"\s*\+\s*([A-Za-z0-9_]+)(?:\s*\+\s*"([^"]*)")?`)
	constMap := map[string]string{
		"apiV1Prefix":      apiV1Prefix,
		"capabilitiesPath": capabilitiesPath,
		"authLogoutPath":   authLogoutPath,
		"mePath":           mePath,
	}

	var out []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for _, m := range reHandle.FindAllStringSubmatch(string(raw), -1) {
			method, sym, suffix := m[1], m[2], m[3]
			prefix, ok := constMap[sym]
			if !ok {
				continue
			}
			out = append(out, method+" "+prefix+suffix)
		}
	}
	return out
}

func TestOpenAPILiveHTTPResponsesConformToSchemas(t *testing.T) {
	doc := loadOpenAPISpec(t)
	components := asMap(t, doc["components"], "components")
	schemas := asMap(t, components["schemas"], "components.schemas")

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var createdCode string
	admin := &stubAdmin{
		listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) {
			return []link.AdminLink{{
				Link: link.Link{
					ID:        1,
					Code:      createdCode,
					URL:       "https://example.com/contract",
					Version:   1,
					TenantID:  1,
					CreatedAt: now,
				},
			}}, nil
		},
		updFn: func(context.Context, int64, string, link.Update) (*link.AdminLink, error) {
			return nil, fmt.Errorf("update link: %w", link.ErrVersionConflict)
		},
	}
	store := &contractLinkStore{mem: memorystore.New(), admin: admin}
	idemStore := newFakeIdempotencyStore()
	sessions := &selfServiceSessionStore{userID: 1, role: identity.RoleOwner, orgID: 1}

	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, prometheus.NewRegistry(), Options{
		Keys:            tenantKey{testAPIKey: {ID: 1}},
		Authorizer:      identity.NewMapAuthorizer(),
		Sessions:        sessions,
		IdentityBinder:  &stubIdentityBinder{},
		AuthMethods:     []AuthMethod{mustOAuthMethod(t, "oidc", selfServiceOIDC{})},
		Idempotency:     idemStore,
		RiskScanEnabled: true,
		PublicBaseURL:   "https://s.example.com",
		Modules: []Module{
			NewTagsModule(&stubTagStore{
				items: []link.Tag{{ID: 1, TenantID: 1, Name: "promo", Color: link.TagColorMint, LinkCount: 1, CreatedAt: now, UpdatedAt: now}},
			}),
			NewAuditModule(contractAuditStore{
				events: []audit.Event{
					{
						ID:         12,
						TenantID:   1,
						ActorKind:  audit.ActorUser,
						ActorEmail: "owner@example.com",
						ActorName:  "Owner",
						Action:     audit.ActionLinkUpdate,
						TargetType: audit.TargetLink,
						TargetID:   "AbCd1234",
						RequestID:  "req-oa-1",
						Metadata:   json.RawMessage(`{"previous_url":"https://legacy.example.com","url":"https://example.com/v2"}`),
						CreatedAt:  now,
					},
					{
						ID:         11,
						TenantID:   1,
						ActorKind:  audit.ActorSystem,
						Action:     audit.ActionLinkCreate,
						TargetType: audit.TargetLink,
						TargetID:   "AbCd1234",
						Metadata:   json.RawMessage(`{"url":"https://legacy.example.com"}`),
						CreatedAt:  now.Add(-time.Minute),
					},
					{
						ID:         10,
						TenantID:   1,
						ActorKind:  audit.ActorSystem,
						Action:     audit.ActionOrgCreate,
						TargetType: audit.TargetOrg,
						TargetID:   "1",
						Metadata:   json.RawMessage(`{}`),
						CreatedAt:  now.Add(-2 * time.Minute),
					},
				},
			}),
			NewOrgsModule(sessions, &fakeOrgStore{
				createFn: func(_ context.Context, _ int64, name string, _ int) (identity.CreatedOrg, error) {
					return identity.CreatedOrg{ID: 9, Name: name, Role: identity.RoleOwner, CreatedAt: now}, nil
				},
			}),
			NewOverviewModule(&stubOverviewStore{
				fn: func(_ context.Context, _ int64, opts link.OrgOverviewOptions) (*link.OrgOverview, error) {
					ov := defaultStubOverview(opts)
					pct := 25.0
					ov.Summary = link.OrgOverviewSummary{
						Clicks:                  10,
						BotClicks:               1,
						PreviousClicks:          8,
						PreviousBotClicks:       0,
						ClicksChangePct:         &pct,
						UniqueVisitors:          5,
						PreviousUniqueVisitors:  4,
						UniqueVisitorsChangePct: &pct,
						TotalLinks:              2,
						ActiveLinks:             2,
						LinkUsage:               2,
						LinkQuota:               100,
					}
					ov.Daily = []link.OrgOverviewDay{{
						Day:            ov.From,
						Clicks:         10,
						BotClicks:      1,
						Visitors:       5,
						PreviousDay:    ov.PreviousFrom,
						PreviousClicks: 8,
						MA7Clicks:      1.43,
						MA7HumanClicks: 1.29,
					}}
					ov.TopLinks = []link.OrgOverviewTopLink{{
						Rank:        1,
						ID:          1,
						Code:        "AbC123xy",
						URL:         "https://example.com/contract",
						Title:       "Contract Link",
						Status:      link.StatusActive,
						Clicks:      10,
						BotClicks:   1,
						TotalClicks: 10,
						Tags:        []link.TagSummary{{ID: 1, Name: "promo", Color: link.TagColorMint}},
					}}
					ov.Tags = []link.OrgOverviewTagStats{{
						Rank:            1,
						ID:              1,
						Name:            "promo",
						Color:           link.TagColorMint,
						LinkCount:       1,
						ActiveLinkCount: 1,
						Clicks:          10,
						BotClicks:       1,
					}}
					ov.Untagged = link.OrgOverviewUntaggedStats{
						LinkCount:       1,
						ActiveLinkCount: 1,
					}
					return ov, nil
				},
			}),
		},
	})
	h := srv.Routes()

	doJSON := func(method, target, body string, hdrs ...[2]string) (*httptest.ResponseRecorder, any) {
		t.Helper()
		var bodyReader io.Reader
		if body != "" {
			bodyReader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, bodyReader)
		authorize(req)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, kv := range hdrs {
			req.Header.Set(kv[0], kv[1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var decoded any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("%s %s returned non-JSON (%d): %q: %v", method, target, rec.Code, rec.Body.String(), err)
			}
		}
		return rec, decoded
	}

	assertErrorConformance := func(t *testing.T, rec *httptest.ResponseRecorder, decoded any, wantStatus int, wantCode string) map[string]any {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status = %d, want %d, body = %s", rec.Code, wantStatus, rec.Body.String())
		}
		obj, ok := decoded.(map[string]any)
		if !ok {
			t.Fatalf("error body is %T, want object", decoded)
		}
		if _, hasLegacy := obj["error"]; hasLegacy {
			t.Fatalf("error body must not contain legacy 'error' key: %v", obj)
		}
		validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/ErrorResponse"}, decoded, "ErrorResponse")
		if obj["code"] != wantCode {
			t.Fatalf("code = %v, want %q", obj["code"], wantCode)
		}
		return obj
	}

	// 1. Capabilities 200
	recCap, bodyCap := doJSON(http.MethodGet, "/api/v1/capabilities", "")
	if recCap.Code != http.StatusOK {
		t.Fatalf("GET /capabilities = %d", recCap.Code)
	}
	validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/CapabilitiesResponse"}, bodyCap, "CapabilitiesResponse")

	// 2. Create link 201 + Idempotency replay 201 + Idempotency mismatch 422
	linkPayload := `{"url":"https://example.com/contract"}`
	recCreate, bodyCreate := doJSON(http.MethodPost, "/api/v1/links", linkPayload, [2]string{IdempotencyHeader, "oa-link-1"})
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("POST /links = %d, body = %s", recCreate.Code, recCreate.Body.String())
	}
	validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/LinkResponse"}, bodyCreate, "LinkResponse")
	createdCode = bodyCreate.(map[string]any)["code"].(string)

	recReplay, bodyReplay := doJSON(http.MethodPost, "/api/v1/links", linkPayload, [2]string{IdempotencyHeader, "oa-link-1"})
	if recReplay.Code != http.StatusCreated || recReplay.Header().Get(IdempotencyReplayedHeader) != "true" {
		t.Fatalf("replay = (%d, replayed=%q)", recReplay.Code, recReplay.Header().Get(IdempotencyReplayedHeader))
	}
	validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/LinkResponse"}, bodyReplay, "LinkResponse")

	recReuse, bodyReuse := doJSON(http.MethodPost, "/api/v1/links", `{"url":"https://example.com/different"}`, [2]string{IdempotencyHeader, "oa-link-1"})
	assertErrorConformance(t, recReuse, bodyReuse, http.StatusUnprocessableEntity, CodeIdempotencyKeyReused)

	// 3. In-progress 409
	inProgKey := "oa-link-inprog"
	inProgHash := sha256.Sum256([]byte(inProgKey))
	_, _ = idemStore.BeginIdempotency(context.Background(), identity.IdempotencyBeginParams{
		ScopeKind:   identity.IdempotencyScopeTenant,
		ScopeID:     1,
		MethodRoute: "POST /api/v1/links",
		KeyHash:     inProgHash[:],
		RequestHash: computeIdempotencyRequestHash(http.MethodPost, "POST /api/v1/links", []byte(linkPayload)),
		LeaseTTL:    30 * time.Second,
	})
	recInProg, bodyInProg := doJSON(http.MethodPost, "/api/v1/links", linkPayload, [2]string{IdempotencyHeader, inProgKey})
	assertErrorConformance(t, recInProg, bodyInProg, http.StatusConflict, CodeIdempotencyInProgress)
	if recInProg.Header().Get("Retry-After") != "1" {
		t.Errorf("in-progress Retry-After = %q, want 1", recInProg.Header().Get("Retry-After"))
	}

	// 4. Validation error 400 with details.field
	recBadURL, bodyBadURL := doJSON(http.MethodPost, "/api/v1/links", `{"url":"ftp://bad"}`)
	badURLObj := assertErrorConformance(t, recBadURL, bodyBadURL, http.StatusBadRequest, CodeInvalidURL)
	if details, _ := badURLObj["details"].(map[string]any); details["field"] != "url" {
		t.Errorf("bad url details = %#v, want field=url", badURLObj["details"])
	}

	// 5. Optimistic version conflict 409
	recVer, bodyVer := doJSON(http.MethodPatch, "/api/v1/links/"+createdCode, `{"title":"v2","expected_version":1}`)
	assertErrorConformance(t, recVer, bodyVer, http.StatusConflict, CodeLinkVersionConflict)

	// 6. List links 200 & Not found 404
	recList, bodyList := doJSON(http.MethodGet, "/api/v1/links", "")
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /links = %d", recList.Code)
	}
	validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/ListLinksResponse"}, bodyList, "ListLinksResponse")

	recNotFound, bodyNotFound := doJSON(http.MethodGet, "/api/v1/links/NotFound1", "")
	assertErrorConformance(t, recNotFound, bodyNotFound, http.StatusNotFound, CodeLinkNotFound)

	// 7. Tags list 200 + create/replay 201
	recTags, bodyTags := doJSON(http.MethodGet, "/api/v1/tags", "")
	if recTags.Code != http.StatusOK {
		t.Fatalf("GET /tags = %d", recTags.Code)
	}
	validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/ListTagsResponse"}, bodyTags, "ListTagsResponse")

	recTag1, bodyTag1 := doJSON(http.MethodPost, "/api/v1/tags", `{"name":"promo","color":"mint"}`, [2]string{IdempotencyHeader, "oa-tag-1"})
	if recTag1.Code != http.StatusCreated {
		t.Fatalf("POST /tags = %d, body = %s", recTag1.Code, recTag1.Body.String())
	}
	validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/TagResponse"}, bodyTag1, "TagResponse")

	recTag2, bodyTag2 := doJSON(http.MethodPost, "/api/v1/tags", `{"name":"promo","color":"mint"}`, [2]string{IdempotencyHeader, "oa-tag-1"})
	if recTag2.Code != http.StatusCreated || recTag2.Header().Get(IdempotencyReplayedHeader) != "true" {
		t.Fatalf("POST /tags replay = (%d, replayed=%q)", recTag2.Code, recTag2.Header().Get(IdempotencyReplayedHeader))
	}
	validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/TagResponse"}, bodyTag2, "TagResponse")

	// 8. Audit logs list 200 (with target & meta filters + composite next_cursor) & invalid cursor 400
	sessionTok, _, _ := identity.SessionToken.Generate()
	doSessionJSON := func(target string) (*httptest.ResponseRecorder, any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var decoded any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("GET %s returned non-JSON (%d): %v", target, rec.Code, err)
			}
		}
		return rec, decoded
	}
	recAudit, bodyAudit := doSessionJSON("/api/v1/audit-logs?limit=2&target_type=link&target_id=AbCd1234&meta_key=previous_url&meta_value=https://legacy.example.com")
	if recAudit.Code != http.StatusOK {
		t.Fatalf("GET /audit-logs = %d, body = %s", recAudit.Code, recAudit.Body.String())
	}
	validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/ListAuditLogsResponse"}, bodyAudit, "ListAuditLogsResponse")

	recBadAuditCursor, bodyBadAuditCursor := doSessionJSON("/api/v1/audit-logs?cursor=123")
	assertErrorConformance(t, recBadAuditCursor, bodyBadAuditCursor, http.StatusBadRequest, CodeInvalidRequest)

	// 9. Org overview 200 & validation error 400 with details.field=days
	recOv, bodyOv := doJSON(http.MethodGet, "/api/v1/analytics/overview?days=7", "")
	if recOv.Code != http.StatusOK {
		t.Fatalf("GET /analytics/overview = %d, body = %s", recOv.Code, recOv.Body.String())
	}
	validateSchema(t, schemas, map[string]any{"$ref": "#/components/schemas/OrgOverviewResponse"}, bodyOv, "OrgOverviewResponse")

	recOvBad, bodyOvBad := doJSON(http.MethodGet, "/api/v1/analytics/overview?days=14", "")
	ovBadObj := assertErrorConformance(t, recOvBad, bodyOvBad, http.StatusBadRequest, CodeInvalidRequest)
	if details, _ := ovBadObj["details"].(map[string]any); details["field"] != "days" {
		t.Errorf("bad overview days details = %#v, want field=days", ovBadObj["details"])
	}
}

func validateSchema(t *testing.T, schemas map[string]any, rawSchema map[string]any, val any, path string) {
	t.Helper()
	if err := matchSchema(schemas, rawSchema, val, path); err != nil {
		t.Fatalf("OpenAPI schema mismatch at %s: %v", path, err)
	}
}

func matchSchema(schemas map[string]any, rawSchema map[string]any, val any, path string) error {
	schema := rawSchema
	if ref, ok := rawSchema["$ref"].(string); ok {
		const prefix = "#/components/schemas/"
		if !strings.HasPrefix(ref, prefix) {
			return fmt.Errorf("%s unsupported $ref %q", path, ref)
		}
		target, ok := schemas[strings.TrimPrefix(ref, prefix)].(map[string]any)
		if !ok {
			return fmt.Errorf("%s unknown ref %q", path, ref)
		}
		schema = target
	}

	if oneOf, ok := schema["oneOf"].([]any); ok {
		for _, sub := range oneOf {
			if subMap, ok := sub.(map[string]any); ok {
				if err := matchSchema(schemas, subMap, val, path); err == nil {
					return nil
				}
			}
		}
		return fmt.Errorf("%s value %#v matched none of oneOf", path, val)
	}

	if enumVals, ok := schema["enum"].([]any); ok {
		matched := false
		for _, candidate := range enumVals {
			if fmt.Sprint(candidate) == fmt.Sprint(val) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s value %#v not in enum %v", path, val, enumVals)
		}
	}

	schemaType, _ := schema["type"].(string)
	switch schemaType {
	case "null":
		if val != nil {
			return fmt.Errorf("%s = %#v, want null", path, val)
		}
		return nil
	case "string":
		if _, ok := val.(string); !ok {
			return fmt.Errorf("%s is %T, want string", path, val)
		}
		return nil
	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("%s is %T, want boolean", path, val)
		}
		return nil
	case "integer":
		f, ok := val.(float64)
		if !ok || math.Trunc(f) != f {
			return fmt.Errorf("%s = %#v (%T), want integer", path, val, val)
		}
		return nil
	case "number":
		if _, ok := val.(float64); !ok {
			return fmt.Errorf("%s is %T, want number", path, val)
		}
		return nil
	case "array":
		arr, ok := val.([]any)
		if !ok {
			return fmt.Errorf("%s is %T, want array", path, val)
		}
		itemSchema, _ := schema["items"].(map[string]any)
		if itemSchema != nil {
			for i, item := range arr {
				if err := matchSchema(schemas, itemSchema, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
		return nil
	case "object":
		obj, ok := val.(map[string]any)
		if !ok {
			return fmt.Errorf("%s is %T, want object", path, val)
		}
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, rk := range reqRaw {
				key, _ := rk.(string)
				if _, exists := obj[key]; !exists {
					return fmt.Errorf("%s missing required field %q", path, key)
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		addProps := schema["additionalProperties"]
		for k, v := range obj {
			if propSchema, exists := props[k].(map[string]any); exists {
				if err := matchSchema(schemas, propSchema, v, path+"."+k); err != nil {
					return err
				}
				continue
			}
			switch ap := addProps.(type) {
			case bool:
				if !ap {
					return fmt.Errorf("%s has unexpected property %q (additionalProperties: false)", path, k)
				}
			case map[string]any:
				if err := matchSchema(schemas, ap, v, path+"."+k); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return nil
}
