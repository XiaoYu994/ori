package console

import (
	"bytes"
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

	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/tenant"
)

// testAPIKey 是测试用的固定密钥，符合 orik_ 加 64 位小写十六进制。
const testAPIKey = "orik_00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

// allowKey 只接受 testAPIKey，并把它映射成租户 1 的全权限 API Key。
type allowKey struct{}

func (allowKey) Authenticate(_ context.Context, token string) (identity.Principal, error) {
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

func authorize(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
}

// probeConsoleModule 是 console 壳层测试用的轻量业务探针模块，用于验证路由挂载、鉴权、限流、超时、CSRF 与幂等。
type probeConsoleModule struct {
	name      string
	onWrite   func(w http.ResponseWriter, r *http.Request)
	onRead    func(w http.ResponseWriter, r *http.Request)
	writeIdem bool
}

func (m probeConsoleModule) Name() string {
	if m.name != "" {
		return m.name
	}
	return "probe"
}

func (m probeConsoleModule) RegisterRoutes(r RouteRegistrar) {
	writeFn := m.onWrite
	if writeFn == nil {
		writeFn = func(w http.ResponseWriter, req *http.Request) {
			if httpx.IsClientGone(r.Logger, req) {
				return
			}
			w.WriteHeader(http.StatusCreated)
		}
	}
	readFn := m.onRead
	if readFn == nil {
		readFn = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}
	}
	postHandler := writeFn
	if m.writeIdem {
		postHandler = WrapModuleIdempotency(r, IdempotencyScopeTenant, "POST "+APIV1Prefix+"/probe", writeFn)
	}
	r.Mux.Handle("POST "+APIV1Prefix+"/probe", r.Console(identity.PermLinksWrite, postHandler))
	r.Mux.Handle("GET "+APIV1Prefix+"/probe", r.Console(identity.PermLinksRead, readFn))
	r.Mux.Handle("PATCH "+APIV1Prefix+"/probe/{id}", r.Console(identity.PermLinksWrite, writeFn))
	r.Mux.Handle("DELETE "+APIV1Prefix+"/probe/{id}", r.Console(identity.PermLinksWrite, writeFn))
}

// newTestRegistry 返回一个独立的 Registry，并注册 Go 运行时指标。
// 每次新建，避免测试之间重复注册同名指标。
func newTestRegistry() *prometheus.Registry {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector())
	return registry
}

func httpRequestCount(t *testing.T, reg *prometheus.Registry, route, method string, status int) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	wantStatus := fmt.Sprintf("%d", status)
	for _, mf := range families {
		if mf.GetName() != "ori_http_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			if labels["route"] == route && labels["method"] == method && labels["status"] == wantStatus {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func logEntries(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	entries := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("decode log: %v\n%s", err, line)
		}
		entries = append(entries, entry)
	}
	return entries
}

func logStatus(t *testing.T, entry map[string]any) int {
	t.Helper()
	status, ok := entry["status"].(float64)
	if !ok {
		t.Fatalf("status = %#v, want number", entry["status"])
	}
	return int(status)
}

/*
TestConsoleRouteIsolation 验证 console 进程的路由边界：
只挂载管理 API 与运维端点，公开跳转与剖析端点一律 404。
*/
func TestConsoleRouteIsolation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := New(logger, 5*time.Second, newTestRegistry(), Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    []Module{probeConsoleModule{}},
	})
	handler := srv.Routes()

	t.Run("console mounts module routes", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
		authorize(req)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusCreated, rec.Body.String())
		}
	})

	t.Run("console has no redirect or pprof route", func(t *testing.T) {
		for _, path := range []string{"/r/AbC123xy", "/debug/pprof/"} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("GET %s = %d, want %d", path, rec.Code, http.StatusNotFound)
			}
		}
	})

	t.Run("console exposes operational endpoints", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET /healthz = %d, want %d", rec.Code, http.StatusOK)
		}

		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET /metrics = %d, want %d", rec.Code, http.StatusOK)
		}
		if !strings.Contains(rec.Body.String(), "go_goroutines") {
			t.Error("GET /metrics body does not contain go_goroutines")
		}
	})
}

func TestConsoleClientCanceled(t *testing.T) {
	called := 0
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, newTestRegistry(), Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules: []Module{probeConsoleModule{
			onWrite: func(w http.ResponseWriter, r *http.Request) {
				if httpx.IsClientGone(slog.New(slog.DiscardHandler), r) {
					return
				}
				called++
				w.WriteHeader(http.StatusCreated)
			},
		}},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
	authorize(req)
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
	if called != 0 {
		t.Errorf("handler called = %d, want 0", called)
	}
}

func TestConsoleGatewayTimeout(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	srv := New(logger, 20*time.Millisecond, newTestRegistry(), Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules: []Module{probeConsoleModule{
			onWrite: func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
				WriteMappedError(logger, w, r, "slow probe", fmt.Errorf("slow probe: %w", r.Context().Err()))
			},
		}},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
	authorize(req)
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want %d, body = %s", rec.Code, http.StatusGatewayTimeout, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if !strings.Contains(rec.Body.String(), "request timed out") {
		t.Errorf("body = %q, want it to mention the timeout", rec.Body.String())
	}

	var access map[string]any
	for _, entry := range logEntries(t, &buf) {
		if entry["msg"] == "request" {
			access = entry
		}
	}
	if access == nil {
		t.Fatalf("missing access log\n%s", buf.String())
	}
	if got := logStatus(t, access); got != http.StatusGatewayTimeout {
		t.Errorf("logged status = %d, want %d", got, http.StatusGatewayTimeout)
	}
}

/*
TestConsoleMetricsRouteLabel 验证 console 的模块路由用 ServeMux 模式做 route label。
*/
func TestConsoleMetricsRouteLabel(t *testing.T) {
	reg := newTestRegistry()
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, reg, Options{
		Keys:       allowKey{},
		Authorizer: identity.NewMapAuthorizer(),
		Modules:    []Module{probeConsoleModule{}},
	})
	handler := srv.Routes()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
	authorize(req)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want %d, body = %s", rec.Code, http.StatusCreated, rec.Body.String())
	}
	if got := httpRequestCount(t, reg, "POST /api/v1/probe", http.MethodPost, http.StatusCreated); got != 1 {
		t.Errorf("requests{route=%q, method=%q, status=%d} = %v, want 1", "POST /api/v1/probe", http.MethodPost, http.StatusCreated, got)
	}

	// 没有密钥也走同一个路由，route label 不应该是 unmatched。
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
	if got := httpRequestCount(t, reg, "POST /api/v1/probe", http.MethodPost, http.StatusUnauthorized); got != 1 {
		t.Errorf("requests{route=%q, method=%q, status=%d} = %v, want 1", "POST /api/v1/probe", http.MethodPost, http.StatusUnauthorized, got)
	}
}
