package redirector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/analytics/click"
	"ori/internal/link"
)

func newTestRegistry() *prometheus.Registry {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector())
	return registry
}

type stubStore struct {
	links           map[string]*link.Link
	hostLinks       map[string]*link.Link
	verifiedDomains map[string]bool
	verifyErr       error
	calls           int
	verifyCalls     int
}

func (s *stubStore) GetByHostCode(_ context.Context, host, code string) (*link.Link, error) {
	s.calls++
	if s.hostLinks != nil {
		if l, ok := s.hostLinks[host+"\x00"+code]; ok {
			return l, nil
		}
	}
	if host == "" {
		if l, ok := s.links[code]; ok {
			return l, nil
		}
	}
	return nil, link.ErrNotFound
}

func (s *stubStore) IsVerifiedDomain(_ context.Context, host string) (bool, error) {
	s.verifyCalls++
	if s.verifyErr != nil {
		return false, s.verifyErr
	}
	return s.verifiedDomains[host], nil
}

type recordSink struct {
	mu     sync.Mutex
	clicks []click.Click
}

func (s *recordSink) Record(c click.Click) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clicks = append(s.clicks, c)
}

func TestRedirectSuccess(t *testing.T) {
	future := time.Now().Add(time.Hour).UTC()
	store := &stubStore{links: map[string]*link.Link{
		"AbC123xy": {ID: 1, Code: "AbC123xy", URL: "https://example.com/path?q=1"},
		"ExP123xy": {ID: 2, Code: "ExP123xy", URL: "https://example.com/exp", ExpiresAt: &future},
	}}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{})
	handler := srv.Routes()

	for _, tt := range []struct {
		code string
		want string
	}{
		{code: "AbC123xy", want: "https://example.com/path?q=1"},
		{code: "ExP123xy", want: "https://example.com/exp"},
	} {
		t.Run(tt.code, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/"+tt.code, nil))
			if rec.Code != http.StatusFound {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
			}
			if got := rec.Header().Get("Location"); got != tt.want {
				t.Errorf("Location = %q, want %q", got, tt.want)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
		})
	}
}

func TestRedirectNotFound(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{}}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{})

	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil))

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if got, want := rec.Body.String(), `{"code":"LINK_NOT_FOUND","message":"link not found"}`; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

/*
TestRedirectInvalidCode 验证非法短码在进入存储之前就被拒绝。
否则任意字符串都会先查 Redis 和数据库，超长 code 还会变成超长的缓存 key。
*/
func TestRedirectInvalidCode(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{}}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{})
	handler := srv.Routes()

	tests := []struct {
		name string
		code string
	}{
		{"too short", "ab"},
		{"leading hyphen", "-abc"},
		{"invalid character", "AbC$1234"},
		{"too long", strings.Repeat("A", 65)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/"+tt.code, nil))

			if rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
			}
		})
	}
	if store.calls != 0 {
		t.Errorf("store GetByHostCode calls = %d, want 0", store.calls)
	}
}

func TestRedirectRecordsClick(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{
		"AbC123xy": {ID: 42, Code: "AbC123xy", URL: "https://example.com/recorded"},
	}}
	sink := &recordSink{}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{Clicks: sink})
	handler := srv.Routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/missing1", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.clicks) != 1 || sink.clicks[0].LinkID != 42 {
		t.Errorf("recorded = %v, want link 42", sink.clicks)
	}
}

func TestRedirectHeadDoesNotRecordClick(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{
		"AbC123xy": {ID: 42, Code: "AbC123xy", URL: "https://example.com/recorded"},
	}}
	sink := &recordSink{}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{Clicks: sink})

	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/r/AbC123xy", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "https://example.com/recorded" {
		t.Errorf("Location = %q, want %q", loc, "https://example.com/recorded")
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.clicks) != 0 {
		t.Errorf("recorded = %v, want none", sink.clicks)
	}
}

/*
TestRedirectCanceledDuringGetDoesNotRecordClick 模拟查询返回时客户端已经断开。
singleflight 的等待者会遇到这个窗口：存储仍返回链接，但响应已经没人接收。
*/
func TestRedirectCanceledDuringGetDoesNotRecordClick(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store := &cancelOnGetStore{
		l:      &link.Link{ID: 7, Code: "AbC123xy", URL: "https://example.com/x"},
		cancel: cancel,
	}
	sink := &recordSink{}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{Clicks: sink})

	req := httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, req)

	if rec.Code == http.StatusFound {
		t.Errorf("status = %d, want request to stop before the redirect", rec.Code)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.clicks) != 0 {
		t.Errorf("recorded = %v, want none", sink.clicks)
	}
}

type cancelOnGetStore struct {
	l      *link.Link
	cancel context.CancelFunc
}

func (s *cancelOnGetStore) GetByHostCode(context.Context, string, string) (*link.Link, error) {
	s.cancel()
	return s.l, nil
}

func (s *cancelOnGetStore) IsVerifiedDomain(context.Context, string) (bool, error) {
	return false, nil
}

func TestRedirectRecordsClickMetadata(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{
		"AbC123xy": {ID: 42, TenantID: 7, Code: "AbC123xy", URL: "https://example.com/target"},
	}}
	sink := &recordSink{}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{
		Clicks:            sink,
		VisitorSalt:       []byte("test-salt"),
		TrustProxyHeaders: true,
	})

	req := httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil)
	req.Header.Set("Referer", "https://www.News.Example.com/story")
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Version/17.0 Mobile/15E148 Safari/604.1")
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.clicks) != 1 {
		t.Fatalf("clicks = %d, want 1", len(sink.clicks))
	}
	got := sink.clicks[0]
	if got.TenantID != 7 || got.LinkID != 42 || got.Referrer != "news.example.com" {
		t.Errorf("click = %+v, want tenant 7, link 42 and referrer news.example.com", got)
	}
	if got.Device != click.DeviceMobile || got.OS != click.OSIOS || got.Browser != click.BrowserSafari ||
		got.Trigger != click.TriggerClick || got.Country != click.CountryUnknown {
		t.Errorf("metadata = %+v, want mobile/ios/safari/click/unknown", got)
	}
	if len(got.VisitorHash) != 16 {
		t.Errorf("VisitorHash length = %d, want 16", len(got.VisitorHash))
	}
	if got.At.IsZero() {
		t.Error("At is zero")
	}
}

type stubCountryLookup struct {
	country string
}

func (s stubCountryLookup) LookupCountry(string) string { return s.country }

func TestRedirectQRTriggerAndGeoCountryResolution(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{
		"AbC123xy": {ID: 42, Code: "AbC123xy", URL: "https://example.com/target?keep=1"},
	}}
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}

	t.Run("qr marker sets trigger without leaking to target location", func(t *testing.T) {
		sink := &recordSink{}
		srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{
			Clicks: sink,
		})
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/AbC123xy?qr=1", nil))
		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "https://example.com/target?keep=1" {
			t.Errorf("Location = %q, want target URL without qr=1", loc)
		}
		sink.mu.Lock()
		defer sink.mu.Unlock()
		if len(sink.clicks) != 1 || sink.clicks[0].Trigger != click.TriggerQR {
			t.Errorf("clicks = %+v, want single qr trigger", sink.clicks)
		}
	})

	t.Run("trusted proxy accepts country header and invalid header falls back to mmdb", func(t *testing.T) {
		sink := &recordSink{}
		srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{
			Clicks:            sink,
			TrustProxyHeaders: true,
			TrustedProxyCIDRs: trusted,
			GeoCountryHeader:  "CF-IPCountry",
			GeoLookup:         stubCountryLookup{country: "JP"},
		})

		req := httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil)
		req.RemoteAddr = "10.0.0.5:4567"
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		req.Header.Set("CF-IPCountry", "us")
		srv.Routes().ServeHTTP(httptest.NewRecorder(), req)

		req2 := httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil)
		req2.RemoteAddr = "10.0.0.5:4567"
		req2.Header.Set("X-Forwarded-For", "203.0.113.9")
		req2.Header.Set("CF-IPCountry", "XX")
		srv.Routes().ServeHTTP(httptest.NewRecorder(), req2)

		sink.mu.Lock()
		defer sink.mu.Unlock()
		if len(sink.clicks) != 2 || sink.clicks[0].Country != "US" || sink.clicks[1].Country != "JP" {
			t.Errorf("countries = %+v, want US then JP", sink.clicks)
		}
	})

	t.Run("untrusted peer cannot spoof geo country header", func(t *testing.T) {
		sink := &recordSink{}
		srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{
			Clicks:            sink,
			TrustProxyHeaders: true,
			TrustedProxyCIDRs: trusted,
			GeoCountryHeader:  "CF-IPCountry",
			GeoLookup:         stubCountryLookup{country: "DE"},
		})

		req := httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil)
		req.RemoteAddr = "198.51.100.8:1234"
		req.Header.Set("CF-IPCountry", "US")
		srv.Routes().ServeHTTP(httptest.NewRecorder(), req)

		sink.mu.Lock()
		defer sink.mu.Unlock()
		if len(sink.clicks) != 1 || sink.clicks[0].Country != "DE" {
			t.Errorf("country = %+v, want fallback DE (spoofed header ignored)", sink.clicks)
		}
	})

	t.Run("bot request still redirects 302 and omits visitor hash", func(t *testing.T) {
		sink := &recordSink{}
		srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{
			Clicks:      sink,
			VisitorSalt: []byte("salt"),
		})
		req := httptest.NewRequest(http.MethodGet, "/r/AbC123xy?qr=1", nil)
		req.Header.Set("User-Agent", "WhatsApp/2.23.20.0 A")
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", rec.Code)
		}
		sink.mu.Lock()
		defer sink.mu.Unlock()
		if len(sink.clicks) != 1 || !sink.clicks[0].IsBot || sink.clicks[0].VisitorHash != nil || sink.clicks[0].Device != click.DeviceBot {
			t.Errorf("bot click = %+v, want IsBot=true Device=bot VisitorHash=nil", sink.clicks)
		}
	})
}

/*
TestCodeAndRouteNamespaces 验证短码和路由分属不同命名空间：
/r/ 下的短码不会占用 /healthz，两个路径可以同时工作。
*/
func TestCodeAndRouteNamespaces(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{
		"healthz1": {Code: "healthz1", URL: "https://example.com/healthz"},
	}}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{})
	handler := srv.Routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
		t.Errorf("GET /healthz = %d %q, want 200 %q", rec.Code, rec.Body.String(), "ok\n")
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/healthz1", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://example.com/healthz" {
		t.Errorf("GET /r/healthz1 = %d Location=%q, want 302 %q", rec.Code, rec.Header().Get("Location"), "https://example.com/healthz")
	}
}

func TestRedirectClientCanceled(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{}}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{})

	req := httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil)
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, req)

	if rec.Code == http.StatusInternalServerError {
		t.Errorf("status = %d, want not 500", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want empty", rec.Body.String())
	}
}

// TestStoreOverloadedReturns503 验证存储层的临时过载错误映射成 503，而不是 500。
func TestStoreOverloadedReturns503(t *testing.T) {
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), overloadedStore{}, 5*time.Second, newTestRegistry(), Options{})

	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

type overloadedStore struct{}

func (overloadedStore) GetByHostCode(context.Context, string, string) (*link.Link, error) {
	return nil, overloadedError{}
}

func (overloadedStore) IsVerifiedDomain(context.Context, string) (bool, error) {
	return false, overloadedError{}
}

type overloadedError struct{}

func (overloadedError) Error() string   { return "overloaded" }
func (overloadedError) Temporary() bool { return true }

type timeoutStore struct{}

func (timeoutStore) GetByHostCode(ctx context.Context, _, _ string) (*link.Link, error) {
	<-ctx.Done()
	return nil, fmt.Errorf("get link: %w", ctx.Err())
}

func (timeoutStore) IsVerifiedDomain(ctx context.Context, _ string) (bool, error) {
	<-ctx.Done()
	return false, fmt.Errorf("check domain: %w", ctx.Err())
}

func TestRedirectGatewayTimeout(t *testing.T) {
	var buf bytes.Buffer
	srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), timeoutStore{}, 20*time.Millisecond, newTestRegistry(), Options{})

	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/abc12345", nil))

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusGatewayTimeout, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if !strings.Contains(rec.Body.String(), "request timed out") {
		t.Errorf("body = %q, want it to mention the timeout", rec.Body.String())
	}

	var accessEntry map[string]any
	var logCount int
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		logCount++
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("decode log: %v\n%s", err, line)
		}
		if entry["msg"] == "request" {
			accessEntry = entry
		}
	}
	if logCount != 1 {
		t.Fatalf("expected 1 canonical access log line, got %d:\n%s", logCount, buf.String())
	}
	if accessEntry == nil {
		t.Fatalf("missing canonical request log:\n%s", buf.String())
	}
	if status, _ := accessEntry["status"].(float64); int(status) != http.StatusGatewayTimeout {
		t.Errorf("logged status = %v, want %d", accessEntry["status"], http.StatusGatewayTimeout)
	}
	if accessEntry["code"] != "abc12345" {
		t.Errorf("access log code = %v, want abc12345", accessEntry["code"])
	}
	if accessEntry["op"] != "get link" {
		t.Errorf("access log op = %v, want %q", accessEntry["op"], "get link")
	}
	if accessEntry["err_code"] != "REQUEST_TIMEOUT" {
		t.Errorf("access log err_code = %v, want REQUEST_TIMEOUT", accessEntry["err_code"])
	}
	if accessEntry["resource"] != "link:abc12345" {
		t.Errorf("access log resource = %v, want link:abc12345", accessEntry["resource"])
	}
}

func TestRedirectMetricsRouteLabel(t *testing.T) {
	reg := newTestRegistry()
	store := &stubStore{links: map[string]*link.Link{
		"AbC123xy": {ID: 42, Code: "AbC123xy", URL: "https://example.com"},
	}}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, reg, Options{})

	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var gotCount float64
	var found bool
	for _, mf := range families {
		if mf.GetName() == "ori_rate_limited_total" {
			t.Fatal("redirector registered console-only metric ori_rate_limited_total")
		}
		if mf.GetName() != "ori_http_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			if labels["route"] == "GET /r/{code}" && labels["method"] == http.MethodGet && labels["status"] == "302" {
				found = true
				gotCount = m.GetCounter().GetValue()
			}
		}
	}
	if !found || gotCount != 1 {
		t.Errorf("requests{route=GET /r/{code}, method=GET, status=302} found=%v count=%v, want true/1", found, gotCount)
	}
}

/*
TestRedirectorRouteIsolation 验证 redirector 进程只提供公开跳转与运维端点，
管理、认证、成员和 pprof 路径一律返回 404。
*/
func TestRedirectorRouteIsolation(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{}}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{})
	handler := srv.Routes()

	for _, rt := range []struct {
		method string
		path   string
		body   string
	}{
		{method: http.MethodPost, path: "/api/v1/links", body: `{"url":"https://example.com"}`},
		{method: http.MethodGet, path: "/api/v1/links"},
		{method: http.MethodGet, path: "/api/v1/links/AbC123xy"},
		{method: http.MethodGet, path: "/api/v1/links/AbC123xy/stats"},
		{method: http.MethodGet, path: "/api/v1/capabilities"},
		{method: http.MethodGet, path: "/api/v1/auth/oidc/login"},
		{method: http.MethodGet, path: "/api/v1/auth/oidc/callback"},
		{method: http.MethodGet, path: "/api/v1/auth/github/login"},
		{method: http.MethodGet, path: "/api/v1/auth/github/callback"},
		{method: http.MethodPost, path: "/api/v1/auth/logout"},
		{method: http.MethodGet, path: "/api/v1/me"},
		{method: http.MethodGet, path: "/api/v1/members"},
		{method: http.MethodPatch, path: "/api/v1/members/2", body: `{"role":"member"}`},
		{method: http.MethodDelete, path: "/api/v1/members/2"},
		{method: http.MethodGet, path: "/debug/pprof/"},
		{method: http.MethodGet, path: "/internal/tls-ask?domain=go.acme.com"},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body)))
		if rec.Code != http.StatusNotFound {
			t.Errorf("redirector %s %s = %d, want 404", rt.method, rt.path, rec.Code)
		}
	}
	bizRec := httptest.NewRecorder()
	srv.RoutesBusiness().ServeHTTP(bizRec, httptest.NewRequest(http.MethodGet, "/internal/tls-ask?domain=go.acme.com", nil))
	if bizRec.Code != http.StatusNotFound {
		t.Errorf("redirector business /internal/tls-ask = %d, want 404", bizRec.Code)
	}
	if store.verifyCalls != 0 {
		t.Errorf("verifyCalls = %d, want 0 when tls-ask hit public handlers", store.verifyCalls)
	}

	for _, path := range []string{"/healthz", "/metrics"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("redirector GET %s = %d, want 200", path, rec.Code)
		}
	}
}

func TestRedirectVisitorHashAndAccessLogShareClientIP(t *testing.T) {
	var buf bytes.Buffer
	store := &stubStore{links: map[string]*link.Link{
		"AbC123xy": {ID: 42, Code: "AbC123xy", URL: "https://example.com/target"},
	}}
	sink := &recordSink{}
	salt := []byte("test-salt")
	srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), store, 5*time.Second, newTestRegistry(), Options{
		Clicks:            sink,
		VisitorSalt:       salt,
		TrustProxyHeaders: true,
		TrustedProxyCIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	})

	req := httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil)
	req.RemoteAddr = "10.0.0.5:4567"
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.2")
	req.Header.Set("User-Agent", "Mozilla/5.0")

	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatalf("decode access log: %v\n%s", err, buf.String())
	}
	if entry["ip"] != "203.0.113.9" {
		t.Errorf("access log ip = %v, want 203.0.113.9", entry["ip"])
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.clicks) != 1 {
		t.Fatalf("clicks = %d, want 1", len(sink.clicks))
	}
	got := sink.clicks[0]
	want := click.NewClick(click.Input{LinkID: 42, At: got.At, UserAgent: req.UserAgent(), ClientIP: "203.0.113.9", Salt: salt})
	if !bytes.Equal(got.VisitorHash, want.VisitorHash) {
		t.Errorf("VisitorHash = %x, want %x (for client IP 203.0.113.9)", got.VisitorHash, want.VisitorHash)
	}
}

func TestRedirectNotFoundHTMLNegotiation(t *testing.T) {
	var logBuf bytes.Buffer
	store := &stubStore{links: map[string]*link.Link{}}
	srv := New(slog.New(slog.NewJSONHandler(&logBuf, nil)), store, 5*time.Second, newTestRegistry(), Options{})
	handler := srv.Routes()

	t.Run("browser Accept returns Ori HTML 404 page with security headers and wide-event error code", func(t *testing.T) {
		logBuf.Reset()
		req := httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Errorf("Content-Type = %q, want text/html; charset=utf-8", ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		if vary := rec.Header().Get("Vary"); !strings.Contains(vary, "Accept") {
			t.Errorf("Vary = %q, want contains Accept", vary)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
			t.Errorf("CSP = %q, want default-src 'none'", csp)
		}
		body := rec.Body.String()
		for _, want := range []string{"短链接无法访问", "该短链接不存在或已失效。", "/r/AbC123xy"} {
			if !strings.Contains(body, want) {
				t.Errorf("HTML body missing %q", want)
			}
		}

		var entry map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
			t.Fatalf("decode access log: %v\n%s", err, logBuf.String())
		}
		if entry["err_code"] != "LINK_NOT_FOUND" {
			t.Errorf("access log err_code = %v, want LINK_NOT_FOUND", entry["err_code"])
		}
		if entry["action"] != "link.redirect" || entry["resource"] != "link:AbC123xy" {
			t.Errorf("access log action/resource = (%v, %v), want (link.redirect, link:AbC123xy)", entry["action"], entry["resource"])
		}
	})

	t.Run("HEAD with browser Accept returns 404 HTML headers without body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/r/AbC123xy", nil)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Errorf("Content-Type = %q, want text/html; charset=utf-8", ct)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD body length = %d, want 0", rec.Body.Len())
		}
	})

	t.Run("invalid HTML-like or overlong code is escaped, truncated, and bypasses store", func(t *testing.T) {
		store.calls = 0
		req := httptest.NewRequest(http.MethodGet, "/r/%3Cscript%3Ealert(1)%3C%2Fscript%3E", nil)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		if store.calls != 0 {
			t.Errorf("store calls = %d, want 0", store.calls)
		}
		body := rec.Body.String()
		if strings.Contains(body, "<script>") {
			t.Errorf("HTML body contains unescaped <script> tag")
		}
		if !strings.Contains(body, "&lt;script&gt;") {
			t.Errorf("HTML body missing escaped path")
		}

		longReq := httptest.NewRequest(http.MethodGet, "/r/"+strings.Repeat("A", 512), nil)
		longReq.Header.Set("Accept", "text/html")
		longRec := httptest.NewRecorder()
		handler.ServeHTTP(longRec, longReq)
		if longRec.Code != http.StatusNotFound {
			t.Fatalf("long status = %d, want 404", longRec.Code)
		}
		if strings.Contains(longRec.Body.String(), strings.Repeat("A", 100)) {
			t.Errorf("overlong path was not truncated in HTML body")
		}
	})

	t.Run("non-HTML or JSON-preferred Accept keeps JSON error contract", func(t *testing.T) {
		cases := []string{
			"",
			"*/*",
			"application/json",
			"application/json, text/html;q=0.5",
			"text/html;q=0",
		}
		for _, accept := range cases {
			req := httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil)
			if accept != "" {
				req.Header.Set("Accept", accept)
			}
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Errorf("Accept=%q status = %d, want 404", accept, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Accept=%q Content-Type = %q, want application/json", accept, ct)
			}
			if got, want := rec.Body.String(), `{"code":"LINK_NOT_FOUND","message":"link not found"}`; got != want {
				t.Errorf("Accept=%q body = %q, want %q", accept, got, want)
			}
		}
	})
}

func TestRedirectAccessLogBusinessContext(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	store := &stubStore{links: map[string]*link.Link{
		"AbC123xy": {
			ID:       42,
			TenantID: 9,
			Code:     "AbC123xy",
			URL:      "https://Example.COM:8443/path?secret_token=topsecret",
		},
	}}
	srv := New(logger, store, 5*time.Second, newTestRegistry(), Options{})
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	raw := logBuf.String()
	if strings.Contains(raw, "topsecret") || strings.Contains(raw, "secret_token") {
		t.Fatalf("redirect access log leaked query string: %s", raw)
	}
	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
		t.Fatalf("decode access log: %v\n%s", err, raw)
	}
	if entry["action"] != "link.redirect" || entry["resource"] != "link:AbC123xy" {
		t.Errorf("action/resource = (%v, %v), want (link.redirect, link:AbC123xy)", entry["action"], entry["resource"])
	}
	if entry["tenant_id"] != float64(9) || entry["link_id"] != float64(42) {
		t.Errorf("tenant_id/link_id = (%v, %v), want (9, 42)", entry["tenant_id"], entry["link_id"])
	}
	if entry["dest_host"] != "example.com" {
		t.Errorf("dest_host = %v, want example.com", entry["dest_host"])
	}
}

func TestRedirectNonASCIIURLEscapesLocation(t *testing.T) {
	store := &stubStore{links: map[string]*link.Link{
		"AbC123xy": {
			ID:       42,
			TenantID: 9,
			Code:     "AbC123xy",
			URL:      "https://example.com/文档?q=短链",
		},
	}}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{})
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/AbC123xy", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	want := "https://example.com/%e6%96%87%e6%a1%a3?q=%e7%9f%ad%e9%93%be"
	if got := rec.Header().Get("Location"); got != want {
		t.Errorf("Location = %q, want %q", got, want)
	}
}

func TestMultiDomainRedirectRouting(t *testing.T) {
	store := &stubStore{
		hostLinks: map[string]*link.Link{
			"\x00def12345":           {ID: 1, TenantID: 1, Code: "def12345", URL: "https://default.example/1"},
			"go.acme.com\x00docs":    {ID: 2, TenantID: 2, DomainHost: "go.acme.com", Code: "docs", URL: "https://acme.example/docs"},
			"go.beta.com\x00docs":    {ID: 3, TenantID: 3, DomainHost: "go.beta.com", Code: "docs", URL: "https://beta.example/docs"},
			"stale.acme.com\x00docs": {ID: 4, TenantID: 4, DomainHost: "stale.acme.com", Code: "docs", URL: "https://stale.example/docs"},
		},
		verifiedDomains: map[string]bool{
			"go.acme.com": true,
			"go.beta.com": true,
		},
	}

	var logBuf bytes.Buffer
	srv := New(slog.New(slog.NewJSONHandler(&logBuf, nil)), store, 5*time.Second, newTestRegistry(), Options{
		DefaultHosts: []string{"S.Ori.Test."},
	})
	handler := srv.Routes()
	bizHandler := srv.RoutesBusiness()

	t.Run("default host serves /r/{code} and rejects root /{code} with zero store calls", func(t *testing.T) {
		before := store.calls
		req := httptest.NewRequest(http.MethodGet, "https://s.ori.test/def12345", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || store.calls != before {
			t.Fatalf("root on default host = (%d, calls=%d), want (404, 0)", rec.Code, store.calls-before)
		}

		beforeVerify := store.verifyCalls
		req2 := httptest.NewRequest(http.MethodGet, "https://S.ORI.TEST.:8443/r/def12345", nil)
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusFound || rec2.Header().Get("Location") != "https://default.example/1" {
			t.Fatalf("/r/ on default host = (%d, %q)", rec2.Code, rec2.Header().Get("Location"))
		}
		if store.verifyCalls != beforeVerify {
			t.Fatalf("default host should not call IsVerifiedDomain, got +%d calls", store.verifyCalls-beforeVerify)
		}
	})

	t.Run("custom domain serves root /{slug} and /r/{slug} with host isolation and domain_host log", func(t *testing.T) {
		for _, path := range []string{"/docs", "/r/docs"} {
			logBuf.Reset()
			req := httptest.NewRequest(http.MethodGet, "https://Go.Acme.com.:443"+path, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://acme.example/docs" {
				t.Fatalf("custom %s = (%d, %q), want acme target", path, rec.Code, rec.Header().Get("Location"))
			}
			var entry map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &entry); err != nil {
				t.Fatalf("decode access log: %v\n%s", err, logBuf.String())
			}
			if entry["domain_host"] != "go.acme.com" {
				t.Errorf("access log domain_host = %v, want go.acme.com", entry["domain_host"])
			}
		}

		// 同短码在不同自定义域名间完全隔离。
		betaReq := httptest.NewRequest(http.MethodGet, "https://go.beta.com/docs", nil)
		betaRec := httptest.NewRecorder()
		handler.ServeHTTP(betaRec, betaReq)
		if betaRec.Code != http.StatusFound || betaRec.Header().Get("Location") != "https://beta.example/docs" {
			t.Fatalf("beta host /docs = (%d, %q), want beta target", betaRec.Code, betaRec.Header().Get("Location"))
		}
	})

	t.Run("reserved slug at custom domain root is rejected with zero store calls", func(t *testing.T) {
		before := store.calls
		for _, reserved := range []string{"/healthz", "/api", "/admin", "/r"} {
			req := httptest.NewRequest(http.MethodGet, "https://go.acme.com"+reserved, nil)
			rec := httptest.NewRecorder()
			bizHandler.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Errorf("custom domain root %s = %d, want 404", reserved, rec.Code)
			}
		}
		if store.calls != before {
			t.Errorf("store calls for reserved slugs = %d, want 0", store.calls-before)
		}
	})

	t.Run("local/ip host uses default prefix mode even when DefaultHosts is set", func(t *testing.T) {
		before := store.calls
		rootReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/def12345", nil)
		rootRec := httptest.NewRecorder()
		handler.ServeHTTP(rootRec, rootReq)
		if rootRec.Code != http.StatusNotFound || store.calls != before {
			t.Fatalf("127.0.0.1 root = (%d, calls=%d), want (404, 0)", rootRec.Code, store.calls-before)
		}

		prefReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/r/def12345", nil)
		prefRec := httptest.NewRecorder()
		handler.ServeHTTP(prefRec, prefReq)
		if prefRec.Code != http.StatusFound || prefRec.Header().Get("Location") != "https://default.example/1" {
			t.Fatalf("127.0.0.1 /r/ = (%d, %q)", prefRec.Code, prefRec.Header().Get("Location"))
		}
	})

	t.Run("unverified or deleted custom domain is blocked before GetByHostCode even with stale cached link", func(t *testing.T) {
		beforeCalls := store.calls
		beforeVerify := store.verifyCalls
		for _, path := range []string{"/docs", "/r/docs"} {
			req := httptest.NewRequest(http.MethodGet, "https://stale.acme.com"+path, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("unverified custom domain %s status = %d, want 404", path, rec.Code)
			}
		}
		if store.calls != beforeCalls {
			t.Fatalf("GetByHostCode calls for unverified domain = %d, want 0", store.calls-beforeCalls)
		}
		if store.verifyCalls != beforeVerify+2 {
			t.Fatalf("IsVerifiedDomain calls = %d, want +2", store.verifyCalls-beforeVerify)
		}
	})

	t.Run("IsVerifiedDomain store overload returns 503 without calling GetByHostCode", func(t *testing.T) {
		errStore := &stubStore{
			hostLinks: map[string]*link.Link{
				"go.acme.com\x00docs": {ID: 2, TenantID: 2, DomainHost: "go.acme.com", Code: "docs", URL: "https://acme.example/docs"},
			},
			verifyErr: overloadedError{},
		}
		errSrv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), errStore, 5*time.Second, newTestRegistry(), Options{
			DefaultHosts: []string{"s.ori.test"},
		})
		rec := httptest.NewRecorder()
		errSrv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://go.acme.com/docs", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("overloaded IsVerifiedDomain status = %d, want 503", rec.Code)
		}
		if errStore.calls != 0 {
			t.Fatalf("GetByHostCode calls when IsVerifiedDomain errored = %d, want 0", errStore.calls)
		}
	})

	t.Run("malformed Host returns 404 with zero store calls", func(t *testing.T) {
		before := store.calls
		req := httptest.NewRequest(http.MethodGet, "/r/def12345", nil)
		req.Host = "bad host/slash"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || store.calls != before {
			t.Fatalf("malformed host = (%d, calls=%d), want (404, 0)", rec.Code, store.calls-before)
		}
	})

	t.Run("404 access logs record low-cardinality not_found_reason at INFO level", func(t *testing.T) {
		var buf bytes.Buffer
		logSrv := New(slog.New(slog.NewJSONHandler(&buf, nil)), store, 5*time.Second, newTestRegistry(), Options{
			DefaultHosts: []string{"s.ori.test"},
		})
		logHandler := logSrv.Routes()

		cases := []struct {
			name       string
			host       string
			path       string
			wantReason string
		}{
			{name: "invalid host", host: "bad host/slash", path: "/r/AbC123xy", wantReason: "invalid_host"},
			{name: "invalid code", host: "s.ori.test", path: "/r/a", wantReason: "invalid_code"},
			{name: "unverified domain", host: "stale.acme.com", path: "/docs", wantReason: "unverified_domain"},
			{name: "missing link", host: "go.acme.com", path: "/missing", wantReason: "not_found"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				buf.Reset()
				req := httptest.NewRequest(http.MethodGet, "https://example.invalid"+tc.path, nil)
				req.Host = tc.host
				rec := httptest.NewRecorder()
				logHandler.ServeHTTP(rec, req)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("status = %d, want 404", rec.Code)
				}
				var entry map[string]any
				if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
					t.Fatalf("decode log: %v\n%s", err, buf.String())
				}
				if entry["level"] != "INFO" || entry["not_found_reason"] != tc.wantReason {
					t.Errorf("404 log = %+v, want level=INFO not_found_reason=%q", entry, tc.wantReason)
				}
			})
		}
	})
}
