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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

func TestAllErrorCodesSortedUniqueAndValid(t *testing.T) {
	codes := AllErrorCodes()
	if len(codes) == 0 {
		t.Fatal("AllErrorCodes() returned empty slice")
	}
	if !slices.IsSorted(codes) {
		t.Fatalf("AllErrorCodes() is not sorted: %v", codes)
	}
	for i, c := range codes {
		if c == "" {
			t.Fatalf("AllErrorCodes()[%d] is empty", i)
		}
		if i > 0 && codes[i-1] == c {
			t.Fatalf("duplicate error code %q", c)
		}
		for _, r := range c {
			if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
				t.Fatalf("error code %q must be SCREAMING_SNAKE_CASE", c)
			}
		}
	}
}

type stubErrorMapperModule struct {
	name   string
	mapper *ErrorMapper
}

func (m stubErrorMapperModule) Name() string                  { return m.name }
func (m stubErrorMapperModule) RegisterRoutes(RouteRegistrar) {}
func (m stubErrorMapperModule) ErrorMapper() *ErrorMapper     { return m.mapper }

func TestMapCoreErrorAndModuleErrorMapperChain(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{
			name:       "unauthenticated",
			err:        identity.ErrUnauthenticated,
			wantStatus: http.StatusUnauthorized,
			wantCode:   CodeUnauthorized,
		},
		{
			name:       "forbidden",
			err:        identity.ErrForbidden,
			wantStatus: http.StatusForbidden,
			wantCode:   CodeForbidden,
		},
		{
			name:       "org not found",
			err:        identity.ErrOrgNotFound,
			wantStatus: http.StatusNotFound,
			wantCode:   CodeOrgNotFound,
		},
		{
			name:       "expires not future sets expires_at field",
			err:        identity.ErrExpiresNotFuture,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidExpiresAt,
			wantField:  "expires_at",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapped, ok := mapCoreError(tt.err)
			if !ok {
				t.Fatalf("mapCoreError(%v) = false, want true", tt.err)
			}
			if mapped.Status != tt.wantStatus || mapped.Code != tt.wantCode {
				t.Fatalf("mapped = (%d, %q), want (%d, %q)", mapped.Status, mapped.Code, tt.wantStatus, tt.wantCode)
			}
			gotField, _ := mapped.Details["field"].(string)
			if gotField != tt.wantField {
				t.Fatalf("details.field = %q, want %q", gotField, tt.wantField)
			}
		})
	}

	t.Run("Server wires ErrorMapper from modules onto request context, deduplicates shared pointers and skips deadline errors", func(t *testing.T) {
		errDomain := errors.New("custom module failure")
		errBackendDown := errors.New("module 502 failure")
		var mapperCalls int
		sharedFirst := NewErrorMapper(func(err error) (*httpx.APIError, bool) {
			mapperCalls++
			if errors.Is(err, errDomain) {
				return InvalidFieldError("CUSTOM_INVALID", "bad widget", "widget"), true
			}
			// 验证误匹配的 mapper 无法截获 context.DeadlineExceeded（该分支应根本不被调用）。
			if errors.Is(err, context.DeadlineExceeded) {
				return httpx.NewAPIError(http.StatusBadRequest, "SWALLOWED_TIMEOUT", "swallowed"), true
			}
			return nil, false
		})
		secondMapper := NewErrorMapper(func(err error) (*httpx.APIError, bool) {
			mapperCalls++
			if errors.Is(err, errBackendDown) {
				return httpx.NewAPIError(http.StatusBadGateway, "UPSTREAM_DOWN", "upstream down"), true
			}
			return nil, false
		})
		srv := New(slog.New(slog.DiscardHandler), 2*time.Second, prometheus.NewRegistry(), Options{
			Modules: []Module{
				stubErrorMapperModule{name: "first", mapper: sharedFirst},
				stubErrorMapperModule{name: "first_sibling", mapper: sharedFirst},
				stubErrorMapperModule{name: "second", mapper: secondMapper},
				&stubErrorMapperProbeRouteModule{errDomain: errDomain, errBackendDown: errBackendDown},
			},
		})
		if len(srv.errorMappers) != 2 {
			t.Fatalf("len(srv.errorMappers) = %d, want 2 (deduplicated)", len(srv.errorMappers))
		}
		handler := srv.Routes()

		recDomain := httptest.NewRecorder()
		handler.ServeHTTP(recDomain, httptest.NewRequest(http.MethodGet, "/api/v1/probe/domain", nil))
		if recDomain.Code != http.StatusBadRequest || !strings.Contains(recDomain.Body.String(), `"code":"CUSTOM_INVALID"`) {
			t.Fatalf("domain error = (%d, %s)", recDomain.Code, recDomain.Body.String())
		}

		mapperCalls = 0
		recTimeout := httptest.NewRecorder()
		handler.ServeHTTP(recTimeout, httptest.NewRequest(http.MethodGet, "/api/v1/probe/timeout", nil))
		if recTimeout.Code != http.StatusGatewayTimeout || !strings.Contains(recTimeout.Body.String(), `"code":"REQUEST_TIMEOUT"`) {
			t.Fatalf("timeout error = (%d, %s), want 504 REQUEST_TIMEOUT", recTimeout.Code, recTimeout.Body.String())
		}
		if mapperCalls != 0 {
			t.Fatalf("module mappers called %d times for context.DeadlineExceeded, want 0", mapperCalls)
		}

		mapperCalls = 0
		rec502 := httptest.NewRecorder()
		handler.ServeHTTP(rec502, httptest.NewRequest(http.MethodGet, "/api/v1/probe/down", nil))
		if rec502.Code != http.StatusBadGateway || !strings.Contains(rec502.Body.String(), `"code":"UPSTREAM_DOWN"`) {
			t.Fatalf("502 error = (%d, %s), want 502 UPSTREAM_DOWN", rec502.Code, rec502.Body.String())
		}
		if mapperCalls != 2 {
			t.Fatalf("deduplicated mappers called %d times for second mapper hit, want 2", mapperCalls)
		}
	})
}

type stubErrorMapperProbeRouteModule struct {
	errDomain      error
	errBackendDown error
}

func (m *stubErrorMapperProbeRouteModule) Name() string { return "probe_routes" }
func (m *stubErrorMapperProbeRouteModule) RegisterRoutes(r RouteRegistrar) {
	r.Mux.HandleFunc("GET "+APIV1Prefix+"/probe/domain", func(w http.ResponseWriter, req *http.Request) {
		WriteMappedError(r.Logger, w, req, "probe domain", m.errDomain)
	})
	r.Mux.HandleFunc("GET "+APIV1Prefix+"/probe/timeout", func(w http.ResponseWriter, req *http.Request) {
		WriteMappedError(r.Logger, w, req, "probe timeout", fmt.Errorf("wrap: %w", context.DeadlineExceeded))
	})
	r.Mux.HandleFunc("GET "+APIV1Prefix+"/probe/down", func(w http.ResponseWriter, req *http.Request) {
		WriteMappedError(r.Logger, w, req, "probe down", m.errBackendDown)
	})
}

func TestWriteMappedErrorOverrideAndCauseRedaction(t *testing.T) {
	t.Run("5xx APIError logs cause internally and hides it from JSON body", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger, _ := logx.New(&logBuf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelError, Service: "console"})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/links", nil)
		rec := httptest.NewRecorder()
		apiErr := httpx.NewAPIError(http.StatusInternalServerError, CodeInternalError, "internal error").
			WithCause(errors.New("secret postgres dsn"))

		WriteMappedError(logger, rec, req, "create link", apiErr)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["code"] != CodeInternalError || body["message"] != "internal error" {
			t.Errorf("body = %#v, want code=%q message=%q", body, CodeInternalError, "internal error")
		}
		if _, hasLegacyError := body["error"]; hasLegacyError {
			t.Errorf("response unexpectedly contains legacy error key: %#v", body)
		}
		if strings.Contains(rec.Body.String(), "secret postgres dsn") {
			t.Errorf("response leaked internal cause: %s", rec.Body.String())
		}
		if !strings.Contains(logBuf.String(), "secret postgres dsn") {
			t.Errorf("expected internal log to record cause, got: %s", logBuf.String())
		}
	})

	t.Run("explicit APIError override preserves status code and field", func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		rec := httptest.NewRecorder()

		WriteMappedError(
			logger, rec, req, "login",
			InvalidFieldError("INVALID_EMAIL", "please enter a valid work email", "email"),
		)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		var body struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.Code != "INVALID_EMAIL" || body.Message != "please enter a valid work email" || body.Details["field"] != "email" {
			t.Errorf("body = %+v", body)
		}
	})

	t.Run("5xx WriteMappedError with RequestEvent emits single canonical ERROR log", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger, _ := logx.New(&logBuf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo, Service: "console"})
		srv := httpx.New(logger, 5*time.Second, prometheus.NewRegistry())
		handler := srv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("POST /api/v1/links", func(w http.ResponseWriter, r *http.Request) {
				apiErr := httpx.NewAPIError(http.StatusInternalServerError, CodeInternalError, "internal error").
					WithCause(errors.New("db write failed"))
				WriteMappedError(srv.Logger(), w, r, "create link", apiErr, "code", "AbC123xy")
			})
		})

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/links", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}

		lines := bytes.Split(bytes.TrimSpace(logBuf.Bytes()), []byte("\n"))
		if len(lines) != 1 {
			t.Fatalf("log lines = %d, want 1:\n%s", len(lines), logBuf.String())
		}
		var entry map[string]any
		if err := json.Unmarshal(lines[0], &entry); err != nil {
			t.Fatalf("decode log: %v", err)
		}
		if entry["level"] != "ERROR" || entry["msg"] != "request" || entry["op"] != "create link" ||
			entry["err_code"] != CodeInternalError || entry["err"] != "db write failed" || entry["code"] != "AbC123xy" {
			t.Errorf("canonical log = %+v", entry)
		}
	})

	t.Run("context deadline exceeded maps to 504 REQUEST_TIMEOUT", func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/links", nil)
		rec := httptest.NewRecorder()

		WriteMappedError(logger, rec, req, "list links", fmt.Errorf("query: %w", context.DeadlineExceeded))

		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"code":"REQUEST_TIMEOUT"`) {
			t.Errorf("body = %s, want REQUEST_TIMEOUT", rec.Body.String())
		}
	})
}
