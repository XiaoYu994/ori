package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/logx"
	"ori/internal/tenant"
)

func decodeJSONLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	raw := bytes.TrimSpace(buf.Bytes())
	if len(raw) == 0 {
		return nil
	}
	lines := bytes.Split(raw, []byte("\n"))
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

func TestConsoleCanonicalLogDiagnosticsAndNoDoubleWarn(t *testing.T) {
	validSession := "oris_" + strings.Repeat("12", 32)
	readOnlyPrincipal := identity.Principal{
		Tenant:    tenant.Tenant{ID: 7, ExternalID: "org-7", RateLimit: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   11,
		Scopes:    []identity.Perm{identity.PermLinksRead},
	}

	t.Run("401 records distinct auth_reason and 403 records required_perm", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := New(logger, 5*time.Second, newTestRegistry(), Options{
			Keys:       principalKey{testAPIKey: readOnlyPrincipal},
			Sessions:   &stubSessionStore{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules:    []Module{probeConsoleModule{}},
		})
		handler := srv.Routes()

		cases := []struct {
			name       string
			setup      func(*http.Request)
			wantStatus int
			wantKey    string
			wantVal    string
		}{
			{
				name:       "invalid bearer format",
				setup:      func(r *http.Request) { r.Header.Set("Authorization", "Bearer bad") },
				wantStatus: http.StatusUnauthorized,
				wantKey:    "auth_reason",
				wantVal:    "invalid_bearer_format",
			},
			{
				name:       "unknown api key",
				setup:      func(r *http.Request) { r.Header.Set("Authorization", "Bearer orik_"+strings.Repeat("ab", 32)) },
				wantStatus: http.StatusUnauthorized,
				wantKey:    "auth_reason",
				wantVal:    "invalid_api_key",
			},
			{
				name:       "missing session cookie",
				setup:      func(*http.Request) {},
				wantStatus: http.StatusUnauthorized,
				wantKey:    "auth_reason",
				wantVal:    "missing_session_cookie",
			},
			{
				name: "duplicate session cookie",
				setup: func(r *http.Request) {
					r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validSession})
					r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validSession})
				},
				wantStatus: http.StatusUnauthorized,
				wantKey:    "auth_reason",
				wantVal:    "duplicate_session_cookie",
			},
			{
				name: "forbidden includes required_perm without leaking to response",
				setup: func(r *http.Request) {
					r.Header.Set("Authorization", "Bearer "+testAPIKey)
				},
				wantStatus: http.StatusForbidden,
				wantKey:    "required_perm",
				wantVal:    string(identity.PermLinksWrite),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				buf.Reset()
				req := httptest.NewRequest(http.MethodPost, "/api/v1/probe", nil)
				tc.setup(req)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
				}
				if tc.wantStatus == http.StatusForbidden && strings.Contains(rec.Body.String(), string(identity.PermLinksWrite)) {
					t.Fatalf("403 response body leaked permission name: %s", rec.Body.String())
				}
				entries := decodeJSONLogLines(t, &buf)
				if len(entries) != 1 {
					t.Fatalf("expected 1 canonical log line, got %d:\n%s", len(entries), buf.String())
				}
				if entries[0][tc.wantKey] != tc.wantVal {
					t.Errorf("%s = %v, want %q (entry=%+v)", tc.wantKey, entries[0][tc.wantKey], tc.wantVal, entries[0])
				}
			})
		}
	})

	t.Run("CSRF rejection and body read error emit single WARN canonical log with cause", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := New(logger, 5*time.Second, newTestRegistry(), Options{
			Keys:       allowKey{},
			Sessions:   &stubSessionStore{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules: []Module{funcModule{
				name: "body-read-test",
				reg: func(r RouteRegistrar) {
					r.Mux.Handle("POST /api/v1/body-test", r.Console(identity.PermLinksWrite, func(w http.ResponseWriter, req *http.Request) {
						_, ok := ReadSmallRequestBody(r.Logger, w, req)
						if !ok {
							return
						}
						w.WriteHeader(http.StatusNoContent)
					}))
				},
			}},
		})
		handler := srv.Routes()

		// 1. 跨站 CSRF 拒收只输出 1 条含 err 与 err_code=CSRF_REJECTED 的 WARN 访问日志。
		csrfReq := httptest.NewRequest(http.MethodPost, "https://console.example.com/api/v1/body-test", nil)
		csrfReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validSession})
		csrfReq.Header.Set("Origin", "https://evil.example.net")
		csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
		csrfRec := httptest.NewRecorder()
		handler.ServeHTTP(csrfRec, csrfReq)
		if csrfRec.Code != http.StatusForbidden {
			t.Fatalf("csrf status = %d, want 403", csrfRec.Code)
		}
		entries := decodeJSONLogLines(t, &buf)
		if len(entries) != 1 {
			t.Fatalf("csrf expected 1 log line, got %d:\n%s", len(entries), buf.String())
		}
		if entries[0]["level"] != "WARN" || entries[0]["err_code"] != CodeCSRFRejected || entries[0]["op"] != "check csrf" || entries[0]["err"] == nil {
			t.Errorf("csrf canonical log = %+v", entries[0])
		}

		// 2. 读请求体出错只输出 1 条含 op 与 err 的 WARN 访问日志。
		buf.Reset()
		badBodyReq := httptest.NewRequest(http.MethodPost, "/api/v1/body-test", failingBodyReader{err: errors.New("unexpected EOF")})
		badBodyReq.Header.Set("Authorization", "Bearer "+testAPIKey)
		badBodyRec := httptest.NewRecorder()
		handler.ServeHTTP(badBodyRec, badBodyReq)
		if badBodyRec.Code != http.StatusBadRequest {
			t.Fatalf("body read status = %d, want 400", badBodyRec.Code)
		}
		entries = decodeJSONLogLines(t, &buf)
		if len(entries) != 1 {
			t.Fatalf("body read expected 1 log line, got %d:\n%s", len(entries), buf.String())
		}
		if entries[0]["level"] != "WARN" || entries[0]["op"] != "read request body" || !strings.Contains(fmt.Sprint(entries[0]["err"]), "unexpected EOF") {
			t.Errorf("body read canonical log = %+v", entries[0])
		}
	})

	t.Run("rate limit logs limit_scope and redis fallback includes request_id and tenant_id", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		failingRedis := &fakeRateLimitScripter{
			eval: func(context.Context, []string, ...any) ([]int64, error) {
				return nil, errors.New("redis down")
			},
		}
		srv := New(logger, 5*time.Second, newTestRegistry(), Options{
			Keys:           tenantKey{testAPIKey: {ID: 42, RateLimit: 1}},
			Authorizer:     identity.NewMapAuthorizer(),
			Modules:        []Module{probeConsoleModule{}},
			RateLimitRedis: failingRedis,
		})
		handler := srv.Routes()

		// 首次请求触发 Redis 限流降级 WARN（应携带 request_id 与 tenant_id）并放行。
		rec1 := doRateLimitedRequest(t, handler, testAPIKey)
		if rec1.Code != http.StatusCreated {
			t.Fatalf("first request = %d, want 201", rec1.Code)
		}
		entries := decodeJSONLogLines(t, &buf)
		var fallbackLog map[string]any
		for _, e := range entries {
			if e["msg"] == "rate limit redis fallback to local" {
				fallbackLog = e
			}
		}
		if fallbackLog == nil || fallbackLog["scope"] != "tenant" ||
			fallbackLog["request_id"] == nil || fallbackLog["tenant_id"] != float64(42) {
			t.Fatalf("rate limit fallback log = %+v, want request_id and tenant_id=42", fallbackLog)
		}

		// 第二次请求命中本地兜底租户限流 429，应记录 limit_scope="tenant"。
		buf.Reset()
		rec2 := doRateLimitedRequest(t, handler, testAPIKey)
		if rec2.Code != http.StatusTooManyRequests {
			t.Fatalf("second request = %d, want 429", rec2.Code)
		}
		entries = decodeJSONLogLines(t, &buf)
		if len(entries) != 1 || entries[0]["limit_scope"] != "tenant" || entries[0]["err_code"] != CodeRateLimitExceeded {
			t.Errorf("429 canonical log = %+v, want single line with limit_scope=tenant", entries)
		}
	})

	t.Run("idempotency replay marks idempotency_replayed in access log", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		idem := newFakeIdempotencyStore()
		srv := New(logger, 5*time.Second, newTestRegistry(), Options{
			Keys:        allowKey{},
			Authorizer:  identity.NewMapAuthorizer(),
			Idempotency: idem,
			Modules: []Module{funcModule{
				name: "idem-log-test",
				reg: func(r RouteRegistrar) {
					r.Mux.Handle("POST /api/v1/idem-test", r.Console(identity.PermLinksWrite, WrapModuleIdempotency(r, IdempotencyScopeTenant, "POST /api/v1/idem-test", func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(http.StatusCreated)
						_, _ = w.Write([]byte(`{"ok":true}`))
					})))
				},
			}},
		})
		handler := srv.Routes()

		send := func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/idem-test", strings.NewReader(`{"x":1}`))
			req.Header.Set("Authorization", "Bearer "+testAPIKey)
			req.Header.Set(IdempotencyHeader, "idem-log-key-1")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			return rec
		}

		if rec := send(); rec.Code != http.StatusCreated {
			t.Fatalf("first idem status = %d, want 201", rec.Code)
		}
		buf.Reset()
		if rec := send(); rec.Code != http.StatusCreated || rec.Header().Get(IdempotencyReplayedHeader) != "true" {
			t.Fatalf("replayed idem = (%d, header=%q), want (201, true)", rec.Code, rec.Header().Get(IdempotencyReplayedHeader))
		}
		entries := decodeJSONLogLines(t, &buf)
		if len(entries) != 1 || entries[0]["idempotency_replayed"] != true {
			t.Errorf("replayed access log = %+v, want idempotency_replayed=true", entries)
		}
	})
}

type funcModule struct {
	name string
	reg  func(RouteRegistrar)
}

func (m funcModule) Name() string                    { return m.name }
func (m funcModule) RegisterRoutes(r RouteRegistrar) { m.reg(r) }
func (m funcModule) ErrorCodes() []string            { return nil }
func (m funcModule) ErrorMapper() *ErrorMapper       { return nil }

type failingBodyReader struct {
	err error
}

func (r failingBodyReader) Read([]byte) (int, error) {
	return 0, r.err
}
