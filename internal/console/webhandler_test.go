package console

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/identity"
	"ori/internal/platform/logx"
)

func TestWebSPAHandlerReturnsJSONNotFoundForReservedAPIPaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>console</html>"), 0o600); err != nil {
		t.Fatalf("write index.html: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := New(logger, 2*time.Second, prometheus.NewRegistry(), Options{
		Authorizer: identity.NewMapAuthorizer(),
		WebDistDir: dir,
	}).Routes()

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for _, p := range []string{"/api/v1/does-not-exist", "/api/unknown"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, p, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s %s = %d, want 404 (%s)", method, p, rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("%s %s Content-Type = %q, want application/json", method, p, ct)
			}
			var errResp struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("%s %s decode body: %v", method, p, err)
			}
			if errResp.Code != CodeNotFound {
				t.Fatalf("%s %s code = %q, want %q", method, p, errResp.Code, CodeNotFound)
			}
		}
	}
}

func TestWebSPAHandlerPreservesAPIMethodNotAllowed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>console</html>"), 0o600); err != nil {
		t.Fatalf("write index.html: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := New(logger, 2*time.Second, prometheus.NewRegistry(), Options{
		Authorizer: identity.NewMapAuthorizer(),
		WebDistDir: dir,
		Modules: []Module{stubPostOnlyAPIModule{
			path: APIV1Prefix + "/probe-post-only",
		}},
	}).Routes()

	cases := []struct {
		method    string
		path      string
		wantAllow string
	}{
		{method: http.MethodPost, path: "/api/v1/capabilities", wantAllow: "GET, HEAD"},
		{method: http.MethodDelete, path: "/api/v1/capabilities", wantAllow: "GET, HEAD"},
		{method: http.MethodGet, path: "/api/v1/probe-post-only", wantAllow: "POST"},
		{method: http.MethodHead, path: "/api/v1/probe-post-only", wantAllow: "POST"},
		{method: http.MethodDelete, path: "/api/v1/probe-post-only", wantAllow: "POST"},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s = %d, want 405 (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Allow"); got != tc.wantAllow {
			t.Errorf("%s %s Allow = %q, want %q", tc.method, tc.path, got, tc.wantAllow)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s %s Cache-Control = %q, want no-store", tc.method, tc.path, got)
		}
		if tc.method != http.MethodHead {
			var errResp struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("%s %s decode body: %v (%s)", tc.method, tc.path, err, rec.Body.String())
			}
			if errResp.Code != CodeMethodNotAllowed {
				t.Errorf("%s %s code = %q, want %q", tc.method, tc.path, errResp.Code, CodeMethodNotAllowed)
			}
		}
	}

	// 非 API 路径仍由 SPA 正常托管，未知 API 路径继续返回 404 JSON。
	recSPA := httptest.NewRecorder()
	h.ServeHTTP(recSPA, httptest.NewRequest(http.MethodGet, "/orgs/1/links", nil))
	if recSPA.Code != http.StatusOK || !strings.Contains(recSPA.Body.String(), "<html>console</html>") {
		t.Fatalf("GET /orgs/1/links = %d (%s), want 200 index.html", recSPA.Code, recSPA.Body.String())
	}

	recMissing := httptest.NewRecorder()
	h.ServeHTTP(recMissing, httptest.NewRequest(http.MethodDelete, "/api/v1/does-not-exist", nil))
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("DELETE /api/v1/does-not-exist = %d, want 404 (%s)", recMissing.Code, recMissing.Body.String())
	}
}

type stubPostOnlyAPIModule struct {
	path string
}

func (m stubPostOnlyAPIModule) Name() string { return "stub_post_only" }

func (m stubPostOnlyAPIModule) RegisterRoutes(r RouteRegistrar) {
	r.Mux.HandleFunc("POST "+m.path, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
}

func TestRequireSessionSetsAccessLogUserActor(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(logx.WrapContext(slog.NewJSONHandler(&buf, nil)))
	tok, _, err := identity.SessionToken.Generate()
	if err != nil {
		t.Fatalf("generate session token: %v", err)
	}

	sess := &middlewareCountingSessionMgr{
		info: identity.SessionInfo{
			SessionID: 5,
			User:      identity.User{ID: 42, Email: "alice@example.com", Name: "Alice"},
			ExpiresAt: time.Now().UTC().Add(time.Hour),
		},
	}

	h := New(logger, 2*time.Second, prometheus.NewRegistry(), Options{
		Authorizer: middlewareAllowAllAuthorizer{},
		Sessions:   sess,
		Modules: []Module{stubSessionWriteModule{
			sessions: sess,
			onCall:   func(context.Context) {},
		}},
	}).Routes()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/probe-session-write", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}

	var accessEntry map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("decode log: %v", err)
		}
		if entry["msg"] == "request" {
			accessEntry = entry
		}
	}
	if accessEntry == nil {
		t.Fatalf("missing request access log line: %s", buf.String())
	}
	if accessEntry["actor"] != "user:42" {
		t.Fatalf("access log actor = %v, want %q", accessEntry["actor"], "user:42")
	}
}
