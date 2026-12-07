package httpx

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// newTestRegistry 返回一个独立的 Registry，并注册 Go 运行时指标。
// 每次新建，避免测试之间重复注册同名指标。
func newTestRegistry() *prometheus.Registry {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector())
	return registry
}

// newTestServer 返回一个不输出日志的底座 Server，供各个测试复用。
func newTestServer() *Server {
	return New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, newTestRegistry())
}

/*
这是 httptest 的写法示例：不启动真正的服务器，直接把请求交给 handler。
*/
func TestHealthz(t *testing.T) {
	srv := newTestServer()

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler(nil).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got, want := rec.Body.String(), "ok\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestLoggerIncludesRequestID(t *testing.T) {
	var buf bytes.Buffer
	srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 5*time.Second, newTestRegistry())
	handler := srv.Handler(func(mux *http.ServeMux) {
		mux.HandleFunc("GET /ping", func(w http.ResponseWriter, r *http.Request) {
			srv.Logger().InfoContext(r.Context(), "inside handler")
			w.WriteHeader(http.StatusNoContent)
		})
	})

	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set(requestIDHeader, "req-test-01")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	serverReqID := rec.Header().Get(requestIDHeader)
	if serverReqID == "" || serverReqID == "req-test-01" {
		t.Fatalf("response %s = %q, want server-generated id", requestIDHeader, serverReqID)
	}
	assertLogsShareRequestID(t, &buf, serverReqID, "inside handler", "request")
	if !strings.Contains(buf.String(), `"client_request_id":"req-test-01"`) {
		t.Fatalf("logs missing client_request_id: %s", buf.String())
	}
}

func TestStreamRouteSkipsTimeoutSlowLogAndDurationHistogram(t *testing.T) {
	var buf bytes.Buffer
	reg := newTestRegistry()
	srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 30*time.Millisecond, reg)
	srv.SetAccessLog(AccessLogOptions{
		SampleRate:    1,
		SlowThreshold: 5 * time.Millisecond,
	})
	srv.SetStreamRoutes("GET /events")

	var streamHasDeadline, normalHasDeadline bool
	handler := srv.Handler(func(mux *http.ServeMux) {
		mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
			_, streamHasDeadline = r.Context().Deadline()
			time.Sleep(40 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		})
		mux.HandleFunc("GET /normal", func(w http.ResponseWriter, r *http.Request) {
			_, normalHasDeadline = r.Context().Deadline()
			time.Sleep(10 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		})
	})

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/events", nil))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/normal", nil))

	if streamHasDeadline {
		t.Fatal("stream route should not have requestTimeout deadline on context")
	}
	if !normalHasDeadline {
		t.Fatal("normal route should retain requestTimeout deadline on context")
	}

	entries := logEntries(t, &buf)
	if len(entries) != 2 {
		t.Fatalf("expected 2 access log entries, got %d:\n%s", len(entries), buf.String())
	}
	for _, entry := range entries {
		switch entry["route"] {
		case "GET /events":
			if entry["level"] != "INFO" {
				t.Errorf("stream log level = %v, want INFO", entry["level"])
			}
			if _, hasSlow := entry["slow"]; hasSlow {
				t.Errorf("stream log unexpectedly marked slow: %+v", entry)
			}
		case "GET /normal":
			if entry["level"] != "WARN" || entry["slow"] != true {
				t.Errorf("normal slow log = %+v, want level=WARN slow=true", entry)
			}
		default:
			t.Errorf("unexpected log route: %+v", entry)
		}
	}

	statusOK := strconv.Itoa(http.StatusOK)
	if got := testutil.ToFloat64(srv.metrics.requests.WithLabelValues("GET /events", http.MethodGet, statusOK)); got != 1 {
		t.Errorf("requests{GET /events} = %v, want 1", got)
	}
	if n := testutil.CollectAndCount(srv.metrics.duration); n != 1 {
		t.Errorf("duration histogram series = %d, want 1 (only GET /normal)", n)
	}
}

func TestBusinessHandlerObservesUnmountedOpsPaths(t *testing.T) {
	exp := setupHTTPTestTracer(t)

	var buf bytes.Buffer
	var level slog.LevelVar
	level.Set(slog.LevelInfo)
	srv := New(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: &level})), 5*time.Second, newTestRegistry())
	var seenIPs []string
	biz := srv.BusinessHandler(func(mux *http.ServeMux) {
		// 模拟自定义域名短链或 SPA 业务路由接管这些路径时，不应被误当成内部运维端点。
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
			seenIPs = append(seenIPs, ClientIPFrom(r.Context()))
			w.WriteHeader(http.StatusOK)
		})
	})

	// 1. /metrics 与 /readyz 在 BusinessHandler 上返回 404，必须完整记录访问日志、指标、ClientIP 与 Span。
	for _, path := range []string{"/metrics", "/readyz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "198.51.100.10:1234"
		rec := httptest.NewRecorder()
		biz.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("BusinessHandler GET %s = %d, want 404", path, rec.Code)
		}
	}

	// 2. 业务注册的 /healthz 返回 200 时也不应被按探针静默到 DEBUG，仍须按普通 INFO 记录访问日志与 Span。
	reqHealth := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	reqHealth.RemoteAddr = "198.51.100.11:1234"
	recHealth := httptest.NewRecorder()
	biz.ServeHTTP(recHealth, reqHealth)
	if recHealth.Code != http.StatusOK {
		t.Fatalf("BusinessHandler GET /healthz = %d, want 200", recHealth.Code)
	}
	if len(seenIPs) != 1 || seenIPs[0] != "198.51.100.11" {
		t.Errorf("BusinessHandler /healthz ClientIPFrom = %v, want [198.51.100.11]", seenIPs)
	}

	entries := logEntries(t, &buf)
	if len(entries) != 3 {
		t.Fatalf("BusinessHandler access logs = %d, want 3:\n%s", len(entries), buf.String())
	}
	byPath := make(map[string]map[string]any, len(entries))
	for _, e := range entries {
		p, _ := e["path"].(string)
		byPath[p] = e
	}
	if byPath["/metrics"]["level"] != "WARN" || byPath["/metrics"]["ip"] != "198.51.100.10" {
		t.Errorf("/metrics business log = %+v, want WARN with client ip", byPath["/metrics"])
	}
	if byPath["/readyz"]["level"] != "WARN" || byPath["/readyz"]["ip"] != "198.51.100.10" {
		t.Errorf("/readyz business log = %+v, want WARN with client ip", byPath["/readyz"])
	}
	if byPath["/healthz"]["level"] != "INFO" || byPath["/healthz"]["ip"] != "198.51.100.11" {
		t.Errorf("/healthz business log = %+v, want INFO with client ip", byPath["/healthz"])
	}

	if got := testutil.ToFloat64(srv.metrics.requests.WithLabelValues(routeUnmatched, http.MethodGet, strconv.Itoa(http.StatusNotFound))); got != 2 {
		t.Errorf("unmatched 404 counter = %v, want 2 (/metrics and /readyz)", got)
	}
	if got := testutil.ToFloat64(srv.metrics.requests.WithLabelValues("GET /healthz", http.MethodGet, strconv.Itoa(http.StatusOK))); got != 1 {
		t.Errorf("business GET /healthz counter = %v, want 1", got)
	}
	if spans := exp.GetSpans(); len(spans) != 3 {
		t.Errorf("BusinessHandler spans = %d, want 3 (/metrics, /readyz, /healthz)", len(spans))
	}

	// 3. 同一 Server 的 OpsHandler 仍跳过 /metrics 观测与探针 Span/INFO 日志。
	buf.Reset()
	exp.Reset()
	srv.SetReadiness()
	ops := srv.OpsHandler()
	for _, path := range []string{"/metrics", "/healthz", "/readyz"} {
		rec := httptest.NewRecorder()
		ops.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("OpsHandler GET %s = %d, want 200", path, rec.Code)
		}
	}
	if buf.Len() != 0 {
		t.Errorf("OpsHandler logged quiet ops requests at INFO: %s", buf.String())
	}
	if spans := exp.GetSpans(); len(spans) != 0 {
		t.Errorf("OpsHandler produced %d spans, want 0", len(spans))
	}
}
