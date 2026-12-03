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
	"ori/internal/link"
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

func TestMapDomainErrorAndFieldDetails(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{
			name:       "link validation url",
			err:        &link.ValidationError{Field: "url", Reason: "url is required"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidURL,
			wantField:  "url",
		},
		{
			name:       "link validation tag_ids",
			err:        &link.ValidationError{Field: "tag_ids", Reason: "too many tags"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidTagIDs,
			wantField:  "tag_ids",
		},
		{
			name:       "tag conflict sets name field",
			err:        fmt.Errorf("rename tag: %w", link.ErrTagConflict),
			wantStatus: http.StatusConflict,
			wantCode:   CodeTagConflict,
			wantField:  "name",
		},
		{
			name:       "invalid email sets email field",
			err:        identity.ErrInvalidEmail,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidEmail,
			wantField:  "email",
		},
		{
			name:       "org not found",
			err:        identity.ErrOrgNotFound,
			wantStatus: http.StatusNotFound,
			wantCode:   CodeOrgNotFound,
		},
		{
			name:       "link validation code",
			err:        &link.ValidationError{Field: "code", Reason: "invalid slug"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidCode,
			wantField:  "code",
		},
		{
			name:       "link validation host",
			err:        &link.ValidationError{Field: "host", Reason: "invalid host"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidDomainHost,
			wantField:  "host",
		},
		{
			name:       "link validation domain_id",
			err:        &link.ValidationError{Field: "domain_id", Reason: "invalid domain_id"},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidDomainID,
			wantField:  "domain_id",
		},
		{
			name:       "link code conflict",
			err:        link.ErrCodeConflict,
			wantStatus: http.StatusConflict,
			wantCode:   CodeLinkCodeConflict,
			wantField:  "code",
		},
		{
			name:       "link code ambiguous",
			err:        link.ErrAmbiguousCode,
			wantStatus: http.StatusConflict,
			wantCode:   CodeLinkCodeAmbiguous,
		},
		{
			name:       "domain not found",
			err:        link.ErrDomainNotFound,
			wantStatus: http.StatusNotFound,
			wantCode:   CodeDomainNotFound,
		},
		{
			name:       "domain not verified",
			err:        link.ErrDomainNotVerified,
			wantStatus: http.StatusConflict,
			wantCode:   CodeDomainNotVerified,
			wantField:  "domain_id",
		},
		{
			name:       "domain conflict",
			err:        link.ErrDomainConflict,
			wantStatus: http.StatusConflict,
			wantCode:   CodeDomainConflict,
			wantField:  "host",
		},
		{
			name:       "domain limit exceeded",
			err:        link.ErrDomainLimitExceeded,
			wantStatus: http.StatusForbidden,
			wantCode:   CodeDomainLimitExceeded,
		},
		{
			name:       "domain in use",
			err:        link.ErrDomainInUse,
			wantStatus: http.StatusConflict,
			wantCode:   CodeDomainInUse,
		},
		{
			name:       "domain reserved",
			err:        link.ErrDomainReserved,
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeDomainReserved,
			wantField:  "host",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapped, ok := mapDomainError(tt.err)
			if !ok {
				t.Fatalf("mapDomainError(%v) = false, want true", tt.err)
			}
			if mapped.Status != tt.wantStatus {
				t.Errorf("status = %d, want %d", mapped.Status, tt.wantStatus)
			}
			if mapped.Code != tt.wantCode {
				t.Errorf("code = %q, want %q", mapped.Code, tt.wantCode)
			}
			gotField, _ := mapped.Details["field"].(string)
			if gotField != tt.wantField {
				t.Errorf("details.field = %q, want %q", gotField, tt.wantField)
			}
		})
	}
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
			InvalidFieldError(CodeInvalidEmail, "please enter a valid work email", "email"),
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
		if body.Code != CodeInvalidEmail || body.Message != "please enter a valid work email" || body.Details["field"] != "email" {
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
