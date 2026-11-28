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
