package analytics

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ori/internal/analytics/click"
	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/tenant"
)

type stubOverviewStore struct {
	fn    func(ctx context.Context, tenantID int64, opts OrgOverviewOptions) (*OrgOverview, error)
	calls int
}

func (s *stubOverviewStore) OrgOverview(ctx context.Context, tenantID int64, opts OrgOverviewOptions) (*OrgOverview, error) {
	s.calls++
	if s.fn != nil {
		return s.fn(ctx, tenantID, opts)
	}
	return defaultStubOverview(opts), nil
}

func defaultStubOverview(opts OrgOverviewOptions) *OrgOverview {
	days := opts.Days
	if days == 0 {
		days = DefaultOverviewDays
	}
	to := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	from := to.AddDate(0, 0, -(days - 1))
	prevTo := from.AddDate(0, 0, -1)
	prevFrom := from.AddDate(0, 0, -days)
	return &OrgOverview{
		Days:         days,
		From:         from,
		To:           to,
		PreviousFrom: prevFrom,
		PreviousTo:   prevTo,
	}
}

type principalKey map[string]identity.Principal

func (k principalKey) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	p, ok := k[token]
	if !ok {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return p, nil
}

type overviewSessionStore struct {
	userID int64
	role   identity.Role
	orgID  int64
}

func (s *overviewSessionStore) AuthenticateSessionForOrg(_ context.Context, token string, orgID int64) (identity.Principal, error) {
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
func (*overviewSessionStore) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}
func (*overviewSessionStore) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{}, identity.ErrUnauthenticated
}
func (*overviewSessionStore) RevokeSession(context.Context, string) error { return nil }

func newOverviewTestServer(store OverviewReader, keys console.APIKeyAuthenticator, sessions console.SessionStore) *console.Server {
	var modules []console.Module
	if store != nil {
		modules = append(modules, NewOverviewModule(store))
	}
	return console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), apiTestLinkStore{}, 5*time.Second, newTestRegistry(), console.Options{
		Keys:       keys,
		Sessions:   sessions,
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    modules,
	})
}

func TestOverviewHandlerSuccessAndZeroFill(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	from := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	prevFrom := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	prevTo := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	lastClicked := now.Add(-10 * time.Minute)
	pct := 50.0

	var gotTenant int64
	var gotDays int
	store := &stubOverviewStore{
		fn: func(_ context.Context, tenantID int64, opts OrgOverviewOptions) (*OrgOverview, error) {
			gotTenant = tenantID
			gotDays = opts.Days
			return &OrgOverview{
				Days:         opts.Days,
				From:         from,
				To:           to,
				PreviousFrom: prevFrom,
				PreviousTo:   prevTo,
				Summary: OrgOverviewSummary{
					Clicks:                  30,
					BotClicks:               3,
					PreviousClicks:          20,
					PreviousBotClicks:       2,
					ClicksChangePct:         &pct,
					UniqueVisitors:          12,
					PreviousUniqueVisitors:  8,
					UniqueVisitorsChangePct: &pct,
					TotalLinks:              4,
					ActiveLinks:             3,
					DisabledLinks:           1,
					LinkUsage:               5,
					LinkQuota:               100,
				},
				Daily: []OrgOverviewDay{
					{
						Day:               from,
						Clicks:            5,
						BotClicks:         1,
						Visitors:          3,
						PreviousDay:       prevFrom,
						PreviousClicks:    2,
						PreviousBotClicks: 0,
						PreviousVisitors:  1,
						MA7Clicks:         4.5,
						MA7HumanClicks:    4.0,
					},
				},
				Dimensions: OrgOverviewDimensions{
					ReferrersTotal: 27,
					Referrers:      []OrgOverviewDimensionItem{{Value: "direct", Clicks: 20, PreviousClicks: 10}},
					Devices:        []OrgOverviewDimensionItem{{Value: click.DeviceMobile, Clicks: 20, PreviousClicks: 10}},
					DevicesTotal:   30,
					OS:             []OrgOverviewDimensionItem{{Value: click.OSIOS, Clicks: 27, PreviousClicks: 18}},
					OSTotal:        27,
					Triggers:       []OrgOverviewDimensionItem{{Value: click.TriggerQR, Clicks: 7, PreviousClicks: 3}},
					TriggersTotal:  27,
				},
				TopLinks: []OrgOverviewTopLink{
					{
						Rank:          1,
						ID:            1,
						Code:          "AbC123xy",
						URL:           "https://example.com",
						Title:         "Main",
						Status:        link.StatusActive,
						Clicks:        25,
						BotClicks:     2,
						TotalClicks:   90,
						LastClickedAt: &lastClicked,
						Tags: []link.TagSummary{
							{ID: 3, Name: "promo", Color: link.TagColorMint},
						},
					},
				},
				Tags: []OrgOverviewTagStats{
					{
						Rank:            1,
						ID:              3,
						Name:            "promo",
						Color:           link.TagColorMint,
						LinkCount:       2,
						ActiveLinkCount: 2,
						Clicks:          25,
						BotClicks:       2,
						PreviousClicks:  10,
					},
				},
				Untagged: OrgOverviewUntaggedStats{
					LinkCount:       2,
					ActiveLinkCount: 1,
					Clicks:          5,
					PreviousClicks:  10,
				},
			}, nil
		},
	}

	srv := newOverviewTestServer(store, allowAllStatsKey{}, nil)
	h := srv.Routes()

	rec := doAPIRequest(t, h, http.MethodGet, "/api/v1/analytics/overview")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /analytics/overview = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotTenant != 1 || gotDays != 7 {
		t.Fatalf("called store with (tenant=%d, days=%d), want (1, 7)", gotTenant, gotDays)
	}

	var resp orgOverviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Days != 7 || resp.From != "2026-11-22" || resp.To != "2026-11-28" {
		t.Errorf("window = %+v", resp)
	}
	if len(resp.Dimensions.Devices) != 5 || len(resp.Dimensions.OS) != 7 || len(resp.Dimensions.Triggers) != 2 {
		t.Fatalf("fixed dimensions length = (%d, %d, %d), want (5, 7, 2)",
			len(resp.Dimensions.Devices), len(resp.Dimensions.OS), len(resp.Dimensions.Triggers))
	}
	if resp.Dimensions.Devices[1].Value != click.DeviceMobile || resp.Dimensions.Devices[1].Clicks != 20 || resp.Dimensions.Devices[1].PreviousClicks != 10 {
		t.Errorf("mobile device = %+v", resp.Dimensions.Devices[1])
	}
	// 非固定空切片不能序列化成 null。
	var rawMap map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rawMap); err != nil {
		t.Fatalf("decode raw map: %v", err)
	}
	dimsMap := rawMap["dimensions"].(map[string]any)
	for _, k := range []string{"referrers", "countries", "browsers"} {
		if arr, ok := dimsMap[k].([]any); !ok || arr == nil {
			t.Errorf("dimensions.%s = %#v, want non-nil array", k, dimsMap[k])
		}
	}

	for _, days := range []int{30, 90} {
		recRange := doAPIRequest(t, h, http.MethodGet, fmt.Sprintf("/api/v1/analytics/overview?days=%d", days))
		if recRange.Code != http.StatusOK || gotDays != days {
			t.Errorf("days=%d -> status=%d gotDays=%d", days, recRange.Code, gotDays)
		}
	}
}

func TestOverviewHandlerRejectsInvalidDaysWithoutQueryingStore(t *testing.T) {
	store := &stubOverviewStore{}
	h := newOverviewTestServer(store, allowAllStatsKey{}, nil).Routes()

	for _, raw := range []string{"0", "-7", "14", "91", "abc"} {
		rec := doAPIRequest(t, h, http.MethodGet, "/api/v1/analytics/overview?days="+raw)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("days=%q status = %d, want 400", raw, rec.Code)
		}
		var errBody struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("decode error: %v", err)
		}
		if errBody.Code != console.CodeInvalidRequest || errBody.Details["field"] != "days" {
			t.Errorf("days=%q error = %+v, want INVALID_REQUEST + field=days", raw, errBody)
		}
	}
	if store.calls != 0 {
		t.Fatalf("store.calls = %d, want 0 when days invalid", store.calls)
	}
}

func TestOverviewHandlerAuthAndCapabilitiesGating(t *testing.T) {
	store := &stubOverviewStore{}
	statsKey := "orik_" + strings.Repeat("11", 32)
	linksKey := "orik_" + strings.Repeat("22", 32)
	keys := principalKey{
		statsKey: {
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   10,
			Scopes:    []identity.Perm{identity.PermStatsRead},
		},
		linksKey: {
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   11,
			Scopes:    []identity.Perm{identity.PermLinksRead},
		},
	}
	sessions := &overviewSessionStore{userID: 7, role: identity.RoleViewer, orgID: 1}
	srv := newOverviewTestServer(store, keys, sessions)
	h := srv.Routes()

	// 仅挂载 ModuleOverview 时 /api/v1/capabilities.features.analytics 必须为 true。
	capRec := httptest.NewRecorder()
	h.ServeHTTP(capRec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities = %d", capRec.Code)
	}
	var caps struct {
		Features struct {
			Analytics bool `json:"analytics"`
		} `json:"features"`
	}
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode caps: %v", err)
	}
	if !caps.Features.Analytics {
		t.Fatalf("features.analytics = false, want true when overview module mounted")
	}

	// API Key：只有 links:read 时返回 403 且不调用 store。
	reqDenied := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/overview", nil)
	reqDenied.Header.Set("Authorization", "Bearer "+linksKey)
	recDenied := httptest.NewRecorder()
	h.ServeHTTP(recDenied, reqDenied)
	if recDenied.Code != http.StatusForbidden {
		t.Fatalf("links-only key status = %d, want 403", recDenied.Code)
	}
	if store.calls != 0 {
		t.Fatalf("store.calls = %d, want 0 on forbidden", store.calls)
	}

	// API Key：stats:read 放行。
	reqOK := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/overview", nil)
	reqOK.Header.Set("Authorization", "Bearer "+statsKey)
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("stats:read key status = %d, want 200", recOK.Code)
	}

	// 会话鉴权：viewer 角色具备 stats:read 权限可正常访问。
	validSessToken := "oris_" + strings.Repeat("ab", 32)
	reqSess := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/overview", nil)
	reqSess.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: validSessToken})
	reqSess.Header.Set("X-Org-ID", "1")
	recSess := httptest.NewRecorder()
	h.ServeHTTP(recSess, reqSess)
	if recSess.Code != http.StatusOK {
		t.Fatalf("viewer session status = %d, want 200 (%s)", recSess.Code, recSess.Body.String())
	}
	if got := recSess.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("viewer session Cache-Control = %q, want no-store", got)
	}

	// 取消的请求直接跳过，不调用 store。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	reqCanceled := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/overview", nil).WithContext(canceledCtx)
	reqCanceled.Header.Set("Authorization", "Bearer "+statsKey)
	callsBefore := store.calls
	h.ServeHTTP(httptest.NewRecorder(), reqCanceled)
	if store.calls != callsBefore {
		t.Fatalf("store called on canceled request")
	}

	// 未挂载 ModuleOverview / ModuleAnalytics 时返回 404 且 capabilities.analytics = false。
	disabledSrv := newOverviewTestServer(nil, keys, sessions)
	disabledRec := httptest.NewRecorder()
	reqDisabled := httptest.NewRequest(http.MethodGet, "/api/v1/analytics/overview", nil)
	reqDisabled.Header.Set("Authorization", "Bearer "+statsKey)
	disabledSrv.Routes().ServeHTTP(disabledRec, reqDisabled)
	if disabledRec.Code != http.StatusNotFound {
		t.Fatalf("disabled overview status = %d, want 404", disabledRec.Code)
	}

	// Store 返回 ErrAnalyticsDisabled 时映射为 400 ANALYTICS_DISABLED。
	errStore := &stubOverviewStore{
		fn: func(context.Context, int64, OrgOverviewOptions) (*OrgOverview, error) {
			return nil, fmt.Errorf("org overview: %w", link.ErrAnalyticsDisabled)
		},
	}
	errSrv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), apiTestLinkStore{}, 5*time.Second, newTestRegistry(), console.Options{
		Keys:       allowAllStatsKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    []console.Module{NewOverviewModule(errStore)},
	})
	recErr := doAPIRequest(t, errSrv.Routes(), http.MethodGet, "/api/v1/analytics/overview")
	if recErr.Code != http.StatusBadRequest {
		t.Fatalf("ErrAnalyticsDisabled status = %d, want 400 (%s)", recErr.Code, recErr.Body.String())
	}
}
