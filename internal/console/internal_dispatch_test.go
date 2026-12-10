package console

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
	"ori/internal/tenant"
)

type internalDispatchProbeModule struct {
	transport *http.RoundTripper
	onWrite   func(w http.ResponseWriter, r *http.Request)
}

func (m *internalDispatchProbeModule) Name() string { return "internal_dispatch_probe" }

func (m *internalDispatchProbeModule) RegisterRoutes(r RouteRegistrar) {
	*m.transport = r.InternalAPITransport
	r.Mux.Handle("POST "+APIV1Prefix+"/probe", r.Console(identity.PermLinksWrite, m.onWrite))
}

func TestInternalAPITransportLogs5xxRootCauseWithoutPollutingOuterEvent(t *testing.T) {
	t.Run("5xx emits structured ERROR with op and cause while preserving outer RequestEvent", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo, Service: "console"})

		var transport http.RoundTripper
		mod := &internalDispatchProbeModule{
			transport: &transport,
			onWrite: func(w http.ResponseWriter, r *http.Request) {
				logx.SetAction(r.Context(), "probe.create")
				logx.SetResource(r.Context(), "probe", "p1")
				WriteMappedError(logger, w, r, "create probe", errors.New("pg connection refused"), "code", "p1")
			},
		}
		srv := New(logger, 5*time.Second, newTestRegistry(), Options{
			Keys:       allowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules:    []Module{mod},
		})
		_ = srv.Routes()
		if transport == nil {
			t.Fatal("InternalAPITransport was not wired")
		}

		outerCtx, outerEv := logx.WithRequestEvent(context.Background())
		logx.SetAction(outerCtx, "mcp.rpc")
		outerCtx = withAuthenticatedContext(outerCtx, identity.Principal{
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   7,
			Scopes:    identity.AllAPIKeyScopes(),
		})
		req := httptest.NewRequest(http.MethodPost, "http://internal.ori"+APIV1Prefix+"/probe", nil).WithContext(outerCtx)

		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip err = %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.ReadAll(resp.Body)

		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", resp.StatusCode)
		}
		if snap := outerEv.Snapshot(); snap.Action != "mcp.rpc" || snap.ErrorCode != "" || snap.Op != "" {
			t.Fatalf("outer RequestEvent polluted: %+v", snap)
		}

		entries := logEntries(t, &buf)
		if len(entries) != 1 {
			t.Fatalf("log entries = %d, want 1:\n%s", len(entries), buf.String())
		}
		e := entries[0]
		if e["level"] != "ERROR" || e["msg"] != "internal api dispatch failed" ||
			e["op"] != "create probe" || e["err"] != "pg connection refused" ||
			e["err_code"] != CodeInternalError || e["action"] != "probe.create" ||
			e["resource"] != "probe:p1" || e["method"] != http.MethodPost ||
			e["path"] != APIV1Prefix+"/probe" || logStatus(t, e) != http.StatusInternalServerError ||
			e["code"] != "p1" {
			t.Fatalf("unexpected 5xx internal dispatch log: %+v", e)
		}
	})

	t.Run("4xx does not emit ERROR log", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo, Service: "console"})

		var transport http.RoundTripper
		mod := &internalDispatchProbeModule{
			transport: &transport,
			onWrite: func(w http.ResponseWriter, r *http.Request) {
				httpx.WriteError(logger, r.Context(), w, http.StatusNotFound, CodeNotFound, "not found")
			},
		}
		srv := New(logger, 5*time.Second, newTestRegistry(), Options{
			Keys:       allowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules:    []Module{mod},
		})
		_ = srv.Routes()

		ctx := withAuthenticatedContext(context.Background(), identity.Principal{
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   7,
			Scopes:    identity.AllAPIKeyScopes(),
		})
		req := httptest.NewRequest(http.MethodPost, "http://internal.ori"+APIV1Prefix+"/probe", nil).WithContext(ctx)
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip err = %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", resp.StatusCode)
		}
		if entries := logEntries(t, &buf); len(entries) != 0 {
			t.Fatalf("4xx emitted unexpected logs: %+v", entries)
		}
	})

	t.Run("client canceled during sub-request does not emit ERROR log", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo, Service: "console"})

		ctx, cancel := context.WithCancel(context.Background())
		var transport http.RoundTripper
		mod := &internalDispatchProbeModule{
			transport: &transport,
			onWrite: func(w http.ResponseWriter, r *http.Request) {
				cancel()
				w.WriteHeader(http.StatusInternalServerError)
			},
		}
		srv := New(logger, 5*time.Second, newTestRegistry(), Options{
			Keys:       allowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules:    []Module{mod},
		})
		_ = srv.Routes()

		ctx = withAuthenticatedContext(ctx, identity.Principal{
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   7,
			Scopes:    identity.AllAPIKeyScopes(),
		})
		req := httptest.NewRequest(http.MethodPost, "http://internal.ori"+APIV1Prefix+"/probe", nil).WithContext(ctx)
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip err = %v", err)
		}
		_ = resp.Body.Close()
		if entries := logEntries(t, &buf); len(entries) != 0 {
			t.Fatalf("canceled client emitted unexpected logs: %+v", entries)
		}
	})
}
