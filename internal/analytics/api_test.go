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

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/analytics/click"
	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/tenant"
)

const testAPIKey = "orik_00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

type allowAllStatsKey struct{}

func (allowAllStatsKey) Authenticate(_ context.Context, token string) (identity.Principal, error) {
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

func newTestRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector())
	return reg
}

type stubStatsReader struct {
	fn    func(ctx context.Context, tenantID int64, code string, opts StatsOptions) (*Stats, error)
	calls int
}

func (s *stubStatsReader) Stats(ctx context.Context, tenantID int64, code string, opts StatsOptions) (*Stats, error) {
	s.calls++
	if s.fn != nil {
		return s.fn(ctx, tenantID, code, opts)
	}
	return nil, link.ErrNotFound
}

func newStatsTestHandler(stats StatsReader) http.Handler {
	var modules []console.Module
	if m := NewStatsModule(stats); m != nil {
		modules = append(modules, m)
	}
	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, newTestRegistry(), console.Options{
		Keys:       allowAllStatsKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    modules,
	})
	return srv.Routes()
}

func doAPIRequest(t *testing.T, handler http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestStatsResponseZeroFill(t *testing.T) {
	from := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	lastClicked := time.Date(2026, 11, 10, 9, 30, 0, 0, time.UTC)
	var gotOpts StatsOptions
	reader := &stubStatsReader{fn: func(_ context.Context, tenantID int64, code string, opts StatsOptions) (*Stats, error) {
		if tenantID != 1 || code != "AbC123xy" {
			t.Errorf("Stats(%d, %q), want (1, AbC123xy)", tenantID, code)
		}
		gotOpts = opts
		return &Stats{
			Code:           code,
			Granularity:    opts.Granularity,
			TotalClicks:    100,
			LastClickedAt:  &lastClicked,
			RangeClicks:    7,
			RangeBotClicks: 1,
			From:           from,
			To:             to,
			Clicks:         []DayClicks{{Day: from, Clicks: 5}, {Day: to, Clicks: 2, BotClicks: 1}},
			Referrers:      []DimensionCount{{Value: "news.ycombinator.com", Clicks: 4}},
			Countries:      []DimensionCount{{Value: "US", Clicks: 4}},
			Devices:        []DimensionCount{{Value: "mobile", Clicks: 5}, {Value: "bot", Clicks: 1}},
			OS:             []DimensionCount{{Value: click.OSIOS, Clicks: 5}},
			Browsers:       []DimensionCount{{Value: click.BrowserWeChat, Clicks: 4}},
			Triggers:       []DimensionCount{{Value: click.TriggerQR, Clicks: 2}},
			DailyVisitors:  []DayVisitors{{Day: from, Visitors: 3}},
			UniqueVisitors: 3,
		}, nil
	}}
	handler := newStatsTestHandler(reader)

	rec := doAPIRequest(t, handler, http.MethodGet,
		"/api/v1/links/AbC123xy/stats?from=2026-11-08T00:00:00Z&to=2026-11-10T00:00:00Z")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	if !gotOpts.From.Equal(from) || !gotOpts.To.Equal(to) || gotOpts.Granularity != StatsGranularityDay {
		t.Errorf("opts = %+v, want %v..%v day", gotOpts, from, to)
	}

	var resp linkStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Granularity != StatsGranularityDay || len(resp.HourlyClicks) != 0 {
		t.Fatalf("granularity/hourly = %q/%d, want day/0", resp.Granularity, len(resp.HourlyClicks))
	}
	if len(resp.Clicks) != 3 || len(resp.DailyVisitors) != 3 {
		t.Fatalf("days = %d/%d, want 3/3", len(resp.Clicks), len(resp.DailyVisitors))
	}
	if resp.Clicks[0].Clicks != 5 || resp.Clicks[1].Clicks != 0 || resp.Clicks[2].Clicks != 2 || resp.Clicks[2].BotClicks != 1 {
		t.Errorf("clicks = %+v, want (5,0), (0,0), (2,1)", resp.Clicks)
	}
	if resp.DailyVisitors[0].Visitors != 3 || resp.DailyVisitors[1].Visitors != 0 {
		t.Errorf("visitors = %+v, want 3,0,...", resp.DailyVisitors)
	}
	if len(resp.Devices) != 5 || len(resp.OS) != 7 || len(resp.Triggers) != 2 {
		t.Fatalf("fixed categories = %d/%d/%d, want 5/7/2", len(resp.Devices), len(resp.OS), len(resp.Triggers))
	}
	if resp.Devices[0].Device != "desktop" || resp.Devices[0].Clicks != 0 ||
		resp.Devices[1].Device != "mobile" || resp.Devices[1].Clicks != 5 {
		t.Errorf("devices = %+v, want desktop 0, mobile 5", resp.Devices)
	}
	if resp.OS[0].OS != click.OSIOS || resp.OS[0].Clicks != 5 {
		t.Errorf("os = %+v, want ios 5 first", resp.OS)
	}
	if resp.Triggers[0].Trigger != click.TriggerClick || resp.Triggers[1].Trigger != click.TriggerQR || resp.Triggers[1].Clicks != 2 {
		t.Errorf("triggers = %+v, want click 0, qr 2", resp.Triggers)
	}
	if len(resp.Referrers) != 1 || resp.Referrers[0].Referrer != "news.ycombinator.com" {
		t.Errorf("referrers = %+v", resp.Referrers)
	}
	if len(resp.Countries) != 1 || resp.Countries[0].Country != "US" {
		t.Errorf("countries = %+v", resp.Countries)
	}
	if len(resp.Browsers) != 1 || resp.Browsers[0].Browser != click.BrowserWeChat {
		t.Errorf("browsers = %+v", resp.Browsers)
	}
	if resp.UniqueVisitors != 3 || resp.TotalClicks != 100 || resp.RangeClicks != 7 || resp.RangeBotClicks != 1 {
		t.Errorf("totals = %+v, want total 100 range 7 bot 1 unique 3", resp)
	}
	if resp.LastClickedAt == nil || !resp.LastClickedAt.Equal(lastClicked) {
		t.Errorf("LastClickedAt = %v, want %v", resp.LastClickedAt, lastClicked)
	}
	if resp.From != "2026-11-08T00:00:00Z" || resp.To != "2026-11-10T00:00:00Z" {
		t.Errorf("from/to = %q/%q", resp.From, resp.To)
	}
}

func TestStatsHourlyZeroFillAndDefaultRange(t *testing.T) {
	var gotOpts StatsOptions
	reader := &stubStatsReader{fn: func(_ context.Context, _ int64, code string, opts StatsOptions) (*Stats, error) {
		gotOpts = opts
		return &Stats{
			Code:           code,
			Granularity:    opts.Granularity,
			From:           opts.From,
			To:             opts.To,
			RangeClicks:    4,
			RangeBotClicks: 1,
			HourlyClicks: []HourClicks{
				{Hour: opts.From, Clicks: 3, BotClicks: 1},
				{Hour: opts.To, Clicks: 1, BotClicks: 0},
			},
			DailyVisitors: []DayVisitors{{Day: link.DayStart(opts.To), Visitors: 2}},
		}, nil
	}}
	handler := newStatsTestHandler(reader)

	rec := doAPIRequest(t, handler, http.MethodGet, "/api/v1/links/AbC123xy/stats?granularity=hour")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	if gotOpts.Granularity != StatsGranularityHour || gotOpts.To.Sub(gotOpts.From) != 23*time.Hour {
		t.Fatalf("default hourly opts = %+v, want 23h span", gotOpts)
	}

	var resp linkStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Granularity != StatsGranularityHour || len(resp.Clicks) != 0 || len(resp.HourlyClicks) != 24 {
		t.Fatalf("hourly response = gran:%q clicks:%d hourly:%d, want hour/0/24", resp.Granularity, len(resp.Clicks), len(resp.HourlyClicks))
	}
	if resp.HourlyClicks[0].Clicks != 3 || resp.HourlyClicks[0].BotClicks != 1 || resp.HourlyClicks[12].Clicks != 0 || resp.HourlyClicks[23].Clicks != 1 {
		t.Errorf("hourly buckets = %+v", resp.HourlyClicks)
	}
}

func TestStatsDefaultRange(t *testing.T) {
	reader := &stubStatsReader{fn: func(_ context.Context, _ int64, _ string, opts StatsOptions) (*Stats, error) {
		if got := opts.To.Sub(opts.From); got != 7*24*time.Hour {
			t.Errorf("range = %v, want 7 days", got)
		}
		if opts.To.Hour() != 0 || opts.To.Minute() != 0 || opts.To.Location() != time.UTC {
			t.Errorf("to = %v, want UTC midnight", opts.To)
		}
		if opts.Granularity != StatsGranularityDay {
			t.Errorf("granularity = %q, want day", opts.Granularity)
		}
		return &Stats{From: opts.From, To: opts.To, Granularity: opts.Granularity}, nil
	}}
	rec := doAPIRequest(t, newStatsTestHandler(reader), http.MethodGet, "/api/v1/links/AbC123xy/stats")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
}

func TestStatsBadRangeAndInvalidCode(t *testing.T) {
	reader := &stubStatsReader{fn: func(context.Context, int64, string, StatsOptions) (*Stats, error) {
		t.Fatal("store was called for invalid args")
		return nil, nil
	}}
	handler := newStatsTestHandler(reader)

	tests := []struct{ name, query, errSub string }{
		{"invalid granularity", "?granularity=minute", "invalid granularity"},
		{"invalid from", "?from=2026-11-01", "invalid from"},
		{"invalid to", "?to=tomorrow", "invalid to"},
		{"from after to", "?from=2026-11-10T00:00:00Z&to=2026-11-08T00:00:00Z", "from must not be after to"},
		{"too wide daily", "?from=2026-01-01T00:00:00Z&to=2026-06-01T00:00:00Z", "must not exceed 90 days"},
		{"hourly from after to", "?granularity=hour&from=2026-11-08T12:00:00Z&to=2026-11-08T10:00:00Z", "from must not be after to"},
		{"too wide hourly", "?granularity=hour&from=2026-11-01T00:00:00Z&to=2026-11-10T00:00:00Z", "must not exceed 168 hours"},
		{"negative domain_id", "?domain_id=-1", "invalid domain_id"},
		{"non-numeric domain_id", "?domain_id=abc", "invalid domain_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := doAPIRequest(t, handler, http.MethodGet, "/api/v1/links/AbC123xy/stats"+tt.query)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tt.errSub) {
				t.Errorf("body = %s, want substring %q", rec.Body.String(), tt.errSub)
			}
		})
	}

	// 非法短码直接返回 404 且绝不查库。
	badCodeRec := doAPIRequest(t, handler, http.MethodGet, "/api/v1/links/x/stats")
	if badCodeRec.Code != http.StatusNotFound || reader.calls != 0 {
		t.Fatalf("invalid code = (%d, calls=%d), want (404, 0)", badCodeRec.Code, reader.calls)
	}

	// domain_id=0 / 正整数透传到 Store；ErrAmbiguousCode 映射 409 LINK_CODE_AMBIGUOUS。
	for _, rawID := range []string{"0", "5"} {
		var gotDomainID *int64
		passReader := &stubStatsReader{fn: func(_ context.Context, _ int64, _ string, opts StatsOptions) (*Stats, error) {
			gotDomainID = opts.DomainID
			return &Stats{Code: "AbC123xy", Granularity: StatsGranularityDay, From: opts.From, To: opts.To}, nil
		}}
		rec := doAPIRequest(t, newStatsTestHandler(passReader), http.MethodGet, "/api/v1/links/AbC123xy/stats?domain_id="+rawID)
		if rec.Code != http.StatusOK || gotDomainID == nil || fmt.Sprintf("%d", *gotDomainID) != rawID {
			t.Fatalf("domain_id=%s -> status=%d gotDomainID=%v", rawID, rec.Code, gotDomainID)
		}
	}
	ambigReader := &stubStatsReader{fn: func(context.Context, int64, string, StatsOptions) (*Stats, error) {
		return nil, link.ErrAmbiguousCode
	}}
	ambigRec := doAPIRequest(t, newStatsTestHandler(ambigReader), http.MethodGet, "/api/v1/links/AbC123xy/stats")
	if ambigRec.Code != http.StatusConflict || !strings.Contains(ambigRec.Body.String(), console.CodeLinkCodeAmbiguous) {
		t.Fatalf("ambiguous stats = (%d, %s), want 409 LINK_CODE_AMBIGUOUS", ambigRec.Code, ambigRec.Body.String())
	}
}

func TestStatsSingleDayAndSingleHourRange(t *testing.T) {
	t.Run("single day", func(t *testing.T) {
		wantDay := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
		reader := &stubStatsReader{fn: func(_ context.Context, _ int64, _ string, opts StatsOptions) (*Stats, error) {
			if !opts.From.Equal(wantDay) || !opts.To.Equal(wantDay) || opts.Granularity != StatsGranularityDay {
				t.Fatalf("opts = %+v, want single day %v", opts, wantDay)
			}
			return &Stats{
				Code:           "AbC123xy",
				Granularity:    StatsGranularityDay,
				TotalClicks:    10,
				RangeClicks:    6,
				RangeBotClicks: 1,
				From:           opts.From,
				To:             opts.To,
				Clicks:         []DayClicks{{Day: wantDay, Clicks: 6, BotClicks: 1}},
				DailyVisitors:  []DayVisitors{{Day: wantDay, Visitors: 4}},
				UniqueVisitors: 4,
			}, nil
		}}

		rec := doAPIRequest(t, newStatsTestHandler(reader), http.MethodGet,
			"/api/v1/links/AbC123xy/stats?from=2026-11-11T00:00:00Z&to=2026-11-11T23:59:59Z")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
		}
		var resp linkStatsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Clicks) != 1 || resp.Clicks[0].Day != "2026-11-11" || resp.Clicks[0].Clicks != 6 {
			t.Errorf("clicks = %+v, want single day 2026-11-11 with 6 clicks", resp.Clicks)
		}
		if len(resp.DailyVisitors) != 1 || resp.DailyVisitors[0].Visitors != 4 {
			t.Errorf("daily_visitors = %+v, want single day with 4 visitors", resp.DailyVisitors)
		}
	})

	t.Run("single hour", func(t *testing.T) {
		wantHour := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
		reader := &stubStatsReader{fn: func(_ context.Context, _ int64, _ string, opts StatsOptions) (*Stats, error) {
			if !opts.From.Equal(wantHour) || !opts.To.Equal(wantHour) || opts.Granularity != StatsGranularityHour {
				t.Fatalf("opts = %+v, want single hour %v", opts, wantHour)
			}
			return &Stats{
				Code:         "AbC123xy",
				Granularity:  StatsGranularityHour,
				From:         opts.From,
				To:           opts.To,
				HourlyClicks: []HourClicks{{Hour: wantHour, Clicks: 3, BotClicks: 0}},
			}, nil
		}}

		rec := doAPIRequest(t, newStatsTestHandler(reader), http.MethodGet,
			"/api/v1/links/AbC123xy/stats?granularity=hour&from=2026-11-11T10:15:00Z&to=2026-11-11T10:45:00Z")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
		}
		var resp linkStatsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.HourlyClicks) != 1 || resp.HourlyClicks[0].Clicks != 3 {
			t.Errorf("hourly_clicks = %+v, want single hour with 3 clicks", resp.HourlyClicks)
		}
	})
}

func TestStatsNotFoundAndPermGuard(t *testing.T) {
	reader := &stubStatsReader{fn: func(context.Context, int64, string, StatsOptions) (*Stats, error) {
		return nil, link.ErrNotFound
	}}
	rec := doAPIRequest(t, newStatsTestHandler(reader), http.MethodGet, "/api/v1/links/AbC123xy/stats")
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}

	// 缺少 stats:read 作用域时拒绝且不触及 Store；未挂载模块时 404。
	linksOnlyKey := "orik_" + strings.Repeat("33", 32)
	keys := principalKey{
		linksOnlyKey: {
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   11,
			Scopes:    []identity.Perm{identity.PermLinksRead},
		},
	}
	denyReader := &stubStatsReader{}
	denySrv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, newTestRegistry(), console.Options{
		Keys:       keys,
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    []console.Module{NewStatsModule(denyReader)},
	})
	reqDeny := httptest.NewRequest(http.MethodGet, "/api/v1/links/AbC123xy/stats", nil)
	reqDeny.Header.Set("Authorization", "Bearer "+linksOnlyKey)
	recDeny := httptest.NewRecorder()
	denySrv.Routes().ServeHTTP(recDeny, reqDeny)
	if recDeny.Code != http.StatusForbidden || denyReader.calls != 0 {
		t.Fatalf("links-only key = (%d, calls=%d), want (403, 0)", recDeny.Code, denyReader.calls)
	}

	reqUnauth := httptest.NewRequest(http.MethodGet, "/api/v1/links/AbC123xy/stats", nil)
	recUnauth := httptest.NewRecorder()
	denySrv.Routes().ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized || denyReader.calls != 0 {
		t.Fatalf("unauthenticated stats = (%d, calls=%d), want (401, 0)", recUnauth.Code, denyReader.calls)
	}

	disabledRec := doAPIRequest(t, newStatsTestHandler(nil), http.MethodGet, "/api/v1/links/AbC123xy/stats")
	if disabledRec.Code != http.StatusNotFound {
		t.Fatalf("unmounted stats module = %d, want 404", disabledRec.Code)
	}
}
