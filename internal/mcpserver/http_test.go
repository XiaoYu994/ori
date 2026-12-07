package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ori/internal/mcpserver"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestNewTransportClientValidation(t *testing.T) {
	if _, err := mcpserver.NewTransportClient(nil, mcpserver.ClientOptions{}); err == nil {
		t.Fatal("expected error for nil transport")
	}
	if _, err := mcpserver.NewTransportClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, nil
	}), mcpserver.ClientOptions{Timeout: -time.Second}); err == nil {
		t.Fatal("expected error for negative timeout")
	}
	if _, err := mcpserver.NewRemoteHandler(nil, mcpserver.RemoteHandlerOptions{}); err == nil {
		t.Fatal("expected error for nil client")
	}
}

func TestRemoteHandlerStreamableHTTPProtocols(t *testing.T) {
	for _, tc := range []struct {
		name            string
		protocolVersion string
		wantNegotiated  string
	}{
		{name: "latest 2026-07-28", protocolVersion: "2026-07-28", wantNegotiated: "2026-07-28"},
		{name: "legacy 2025-11-25", protocolVersion: "2025-11-25", wantNegotiated: "2025-11-25"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				methods []string
			)
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if got := r.Header.Get("Authorization"); got != "" {
					t.Errorf("in-process transport unexpectedly sent Authorization header %q", got)
				}
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/links" {
					body := `{"items":[{"code":"remote01","url":"https://example.com/r","clicks":3,"unique_visitors":2,"status":"active","version":1,"created_at":"2026-12-07T00:00:00Z","updated_at":"2026-12-07T00:00:00Z"}]}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
						Request:    r,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":"NOT_FOUND","message":"not found"}`)),
					Request:    r,
				}, nil
			})

			client, err := mcpserver.NewTransportClient(transport, mcpserver.ClientOptions{Version: "test-remote"})
			if err != nil {
				t.Fatalf("NewTransportClient: %v", err)
			}
			h, err := mcpserver.NewRemoteHandler(client, mcpserver.RemoteHandlerOptions{
				Version:                    "test-remote",
				DisableLocalhostProtection: true,
				OnRequestSummary: func(_ context.Context, summary mcp.StreamableHTTPRequestSummary) {
					mu.Lock()
					methods = append(methods, summary.Method)
					mu.Unlock()
				},
			})
			if err != nil {
				t.Fatalf("NewRemoteHandler: %v", err)
			}

			srv := httptest.NewServer(h)
			defer srv.Close()

			// Stateless mode rejects GET with 405 + Allow: POST.
			getResp, err := srv.Client().Get(srv.URL)
			if err != nil {
				t.Fatalf("GET remote mcp: %v", err)
			}
			_ = getResp.Body.Close()
			if getResp.StatusCode != http.StatusMethodNotAllowed || getResp.Header.Get("Allow") != http.MethodPost {
				t.Fatalf("GET status=%d Allow=%q, want 405 POST", getResp.StatusCode, getResp.Header.Get("Allow"))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			mcpClient := mcp.NewClient(&mcp.Implementation{Name: "remote-test", Version: "0.1.0"}, nil)
			session, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:   srv.URL,
				HTTPClient: srv.Client(),
			}, &mcp.ClientSessionOptions{
				ProtocolVersion: tc.protocolVersion,
			})
			if err != nil {
				t.Fatalf("StreamableClientTransport Connect(%s): %v", tc.protocolVersion, err)
			}
			defer func() { _ = session.Close() }()

			if ir := session.InitializeResult(); ir == nil || ir.ProtocolVersion != tc.wantNegotiated {
				t.Fatalf("negotiated protocol = %+v, want %q", ir, tc.wantNegotiated)
			}

			res, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      "list_links",
				Arguments: map[string]any{"limit": 5},
			})
			if err != nil {
				t.Fatalf("CallTool(list_links): %v", err)
			}
			if res.IsError {
				t.Fatalf("unexpected tool error: %s", firstTextContent(t, res))
			}
			var got mcpserver.ListLinksResponse
			if err := json.Unmarshal([]byte(firstTextContent(t, res)), &got); err != nil {
				t.Fatalf("decode list_links: %v", err)
			}
			if len(got.Items) != 1 || got.Items[0].Code != "remote01" {
				t.Fatalf("list_links items = %+v", got.Items)
			}

			mu.Lock()
			gotMethods := slices.Clone(methods)
			mu.Unlock()
			if !slices.Contains(gotMethods, "tools/call") {
				t.Errorf("OnRequestSummary methods = %v, want tools/call", gotMethods)
			}

			// Verify JSONResponse returns application/json directly on raw POST.
			rawBody := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, bytes.NewBufferString(rawBody))
			if err != nil {
				t.Fatalf("new raw POST: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			rawResp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("raw POST: %v", err)
			}
			defer func() { _ = rawResp.Body.Close() }()
			if rawResp.StatusCode != http.StatusOK {
				t.Fatalf("raw POST status = %d, want 200", rawResp.StatusCode)
			}
			if ct := rawResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("raw POST Content-Type = %q, want application/json", ct)
			}
		})
	}
}
