package redirector

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTLSAskEndpoint(t *testing.T) {
	store := &stubStore{
		verifiedDomains: map[string]bool{
			"go.acme.com": true,
		},
	}
	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), store, 5*time.Second, newTestRegistry(), Options{
		DefaultHosts: []string{"s.ori.test"},
	})
	opsHandler := srv.OpsHandler()

	t.Run("verified custom domain returns 200 ok", func(t *testing.T) {
		store.verifyCalls = 0
		rec := httptest.NewRecorder()
		opsHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/tls-ask?domain=Go.Acme.Com.", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d body=%q cc=%q", rec.Code, rec.Body.String(), rec.Header().Get("Cache-Control"))
		}
		if store.verifyCalls != 1 {
			t.Errorf("verifyCalls = %d, want 1", store.verifyCalls)
		}
	})

	t.Run("default host returns 200 with zero store calls", func(t *testing.T) {
		store.verifyCalls = 0
		rec := httptest.NewRecorder()
		opsHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/tls-ask?domain=S.ORI.TEST", nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
			t.Fatalf("status=%d body=%q, want 200 ok", rec.Code, rec.Body.String())
		}
		if store.verifyCalls != 0 {
			t.Errorf("verifyCalls = %d, want 0 for default host", store.verifyCalls)
		}
	})

	t.Run("unverified domain returns 403", func(t *testing.T) {
		store.verifyCalls = 0
		rec := httptest.NewRecorder()
		opsHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/tls-ask?domain=unknown.example.com", nil))
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "DOMAIN_NOT_ALLOWED") {
			t.Fatalf("status=%d body=%s, want 403 DOMAIN_NOT_ALLOWED", rec.Code, rec.Body.String())
		}
		if store.verifyCalls != 1 {
			t.Errorf("verifyCalls = %d, want 1", store.verifyCalls)
		}
	})

	t.Run("invalid or reserved domain returns 400 with zero store calls", func(t *testing.T) {
		store.verifyCalls = 0
		for _, q := range []string{"", "?domain=", "?domain=127.0.0.1", "?domain=localhost", "?domain=bad:8080", "?domain=foo.local"} {
			rec := httptest.NewRecorder()
			opsHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/tls-ask"+q, nil))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_DOMAIN") {
				t.Errorf("query %q -> (%d, %s), want 400 INVALID_DOMAIN", q, rec.Code, rec.Body.String())
			}
		}
		if store.verifyCalls != 0 {
			t.Errorf("verifyCalls = %d, want 0 for invalid inputs", store.verifyCalls)
		}
	})

	t.Run("store error, overload and timeout map to 500, 503, 504", func(t *testing.T) {
		errStore := &stubStore{verifyErr: errors.New("pg down")}
		errSrv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), errStore, time.Second, newTestRegistry(), Options{})
		rec500 := httptest.NewRecorder()
		errSrv.OpsHandler().ServeHTTP(rec500, httptest.NewRequest(http.MethodGet, "/internal/tls-ask?domain=go.acme.com", nil))
		if rec500.Code != http.StatusInternalServerError {
			t.Errorf("store err status = %d, want 500", rec500.Code)
		}

		overloadedSrv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), overloadedStore{}, time.Second, newTestRegistry(), Options{})
		rec503 := httptest.NewRecorder()
		overloadedSrv.OpsHandler().ServeHTTP(rec503, httptest.NewRequest(http.MethodGet, "/internal/tls-ask?domain=go.acme.com", nil))
		if rec503.Code != http.StatusServiceUnavailable {
			t.Errorf("overloaded status = %d, want 503", rec503.Code)
		}

		timeoutSrv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), timeoutStore{}, 20*time.Millisecond, newTestRegistry(), Options{})
		rec504 := httptest.NewRecorder()
		timeoutSrv.OpsHandler().ServeHTTP(rec504, httptest.NewRequest(http.MethodGet, "/internal/tls-ask?domain=go.acme.com", nil))
		if rec504.Code != http.StatusGatewayTimeout {
			t.Errorf("timeout status = %d, want 504", rec504.Code)
		}
	})

	t.Run("public Routes and RoutesBusiness never expose /internal/tls-ask", func(t *testing.T) {
		for _, name := range []string{"Routes", "RoutesBusiness"} {
			h := srv.Routes()
			if name == "RoutesBusiness" {
				h = srv.RoutesBusiness()
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/tls-ask?domain=go.acme.com", nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s exposed /internal/tls-ask: status=%d, want 404", name, rec.Code)
			}
		}
	})
}
