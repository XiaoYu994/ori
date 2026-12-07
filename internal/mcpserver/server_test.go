package mcpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ori/internal/mcpserver"
)

const testAPIKey = "orik_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func setupTestSession(t *testing.T, handler http.HandlerFunc) (*mcp.ClientSession, *httptest.Server) {
	t.Helper()

	apiServer := httptest.NewServer(handler)
	t.Cleanup(apiServer.Close)

	client, err := mcpserver.NewClient(apiServer.URL, testAPIKey, mcpserver.ClientOptions{
		HTTPClient: apiServer.Client(),
		Version:    "test-v1",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	srv, err := mcpserver.NewServer(client, mcpserver.ServerOptions{Version: "test-v1"})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	clientSession, err := mcpClient.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })

	return clientSession, apiServer
}

func firstTextContent(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatalf("expected non-empty tool content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

func TestListToolsAndResources(t *testing.T) {
	session, _ := setupTestSession(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP call during discovery: %s %s", r.Method, r.URL.String())
		w.WriteHeader(http.StatusInternalServerError)
	})

	ctx := context.Background()
	toolsRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	gotTools := make([]string, 0, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		gotTools = append(gotTools, tool.Name)
		if tool.Description == "" {
			t.Errorf("tool %q has empty description", tool.Name)
		}
		if tool.InputSchema == nil {
			t.Errorf("tool %q has nil InputSchema", tool.Name)
		}
	}
	slices.Sort(gotTools)

	wantTools := []string{
		"create_link",
		"get_link",
		"get_link_stats",
		"get_org_overview",
		"list_links",
		"update_link",
	}
	if !slices.Equal(gotTools, wantTools) {
		t.Fatalf("ListTools = %v, want %v", gotTools, wantTools)
	}

	resourcesRes, err := session.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	if len(resourcesRes.Resources) != 1 {
		t.Fatalf("ListResources count = %d, want 1", len(resourcesRes.Resources))
	}
	res := resourcesRes.Resources[0]
	if res.URI != mcpserver.Overview30dResourceURI {
		t.Errorf("resource URI = %q, want %q", res.URI, mcpserver.Overview30dResourceURI)
	}
	if res.MIMEType != "application/json" {
		t.Errorf("resource MIMEType = %q, want application/json", res.MIMEType)
	}
}

func TestCallToolsEndToEnd(t *testing.T) {
	type capturedReq struct {
		method string
		path   string
		query  string
		auth   string
		ua     string
		idem   string
		ct     string
		body   []byte
	}
	var last capturedReq
	var calls atomic.Int32

	session, _ := setupTestSession(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		bodyBytes, _ := io.ReadAll(r.Body)
		last = capturedReq{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			auth:   r.Header.Get("Authorization"),
			ua:     r.Header.Get("User-Agent"),
			idem:   r.Header.Get("Idempotency-Key"),
			ct:     r.Header.Get("Content-Type"),
			body:   bodyBytes,
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/links":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{
				"code": "launch-2026",
				"domain_id": 9,
				"domain_host": "go.acme.test",
				"short_path": "/r/launch-2026",
				"url": "https://example.com/launch",
				"title": "Launch Page",
				"version": 1,
				"status": "active",
				"expires_at": "2027-01-01T00:00:00Z",
				"created_at": "2026-12-04T07:00:00Z",
				"clicks": 0,
				"clicks_today": 0,
				"unique_visitors": 0
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/links":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"items": [{
					"code": "AbC123xy",
					"short_path": "/r/AbC123xy",
					"url": "https://example.com",
					"version": 2,
					"status": "active",
					"created_at": "2026-12-04T07:00:00Z"
				}],
				"next_cursor": "42"
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/links/AbC123xy":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"code": "AbC123xy",
				"short_path": "/r/AbC123xy",
				"url": "https://example.com",
				"version": 3,
				"status": "active",
				"created_at": "2026-12-04T07:00:00Z"
			}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/links/AbC123xy":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"code": "AbC123xy",
				"short_path": "/r/AbC123xy",
				"url": "https://example.com/v2",
				"version": 4,
				"status": "active",
				"created_at": "2026-12-04T07:00:00Z"
			}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/links/WriteOnly":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/links/AbC123xy/stats":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"code": "AbC123xy",
				"granularity": "hour",
				"total_clicks": 120,
				"range_clicks": 15,
				"range_bot_clicks": 2,
				"from": "2026-12-03T00:00:00Z",
				"to": "2026-12-04T00:00:00Z",
				"hourly_clicks": [{"hour": "2026-12-04T00:00:00Z", "clicks": 15, "bot_clicks": 2}],
				"referrers": [{"referrer": "github.com", "clicks": 10}],
				"countries": [{"country": "US", "clicks": 8}],
				"devices": [{"device": "desktop", "clicks": 12}],
				"os": [{"os": "macos", "clicks": 9}],
				"browsers": [{"browser": "chrome", "clicks": 11}],
				"triggers": [{"trigger": "click", "clicks": 15}],
				"daily_visitors": [{"day": "2026-12-04", "visitors": 7}],
				"unique_visitors": 7
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/analytics/overview":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"days": 30,
				"from": "2026-11-05",
				"to": "2026-12-04",
				"previous_from": "2026-10-06",
				"previous_to": "2026-11-04",
				"summary": {
					"clicks": 500,
					"bot_clicks": 20,
					"previous_clicks": 400,
					"previous_bot_clicks": 15,
					"unique_visitors": 300,
					"previous_unique_visitors": 250,
					"total_links": 42,
					"active_links": 40,
					"disabled_links": 1,
					"expired_links": 1,
					"banned_links": 0,
					"link_usage": 10,
					"link_quota": 1000
				},
				"daily": [],
				"dimensions": {
					"referrers_total": 500,
					"countries_total": 500,
					"browsers_total": 500,
					"devices_total": 500,
					"os_total": 500,
					"triggers_total": 500,
					"referrers": [],
					"countries": [],
					"devices": [],
					"os": [],
					"browsers": [],
					"triggers": []
				},
				"top_links": [],
				"tags": [],
				"untagged": {
					"link_count": 42,
					"active_link_count": 40,
					"clicks": 500,
					"bot_clicks": 20,
					"previous_clicks": 400,
					"previous_bot_clicks": 15
				}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"NOT_FOUND","message":"not found"}`))
		}
	})

	ctx := context.Background()

	t.Run("create_link", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "create_link",
			Arguments: map[string]any{
				"url":             "https://example.com/launch",
				"code":            "launch-2026",
				"domain_id":       9,
				"title":           "Launch Page",
				"expires_at":      "2027-01-01T00:00:00Z",
				"tag_ids":         []int64{1, 2},
				"idempotency_key": "idem-create-001",
			},
		})
		if err != nil {
			t.Fatalf("CallTool create_link: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", firstTextContent(t, res))
		}
		if last.method != http.MethodPost || last.path != "/api/v1/links" {
			t.Fatalf("got %s %s, want POST /api/v1/links", last.method, last.path)
		}
		if last.auth != "Bearer "+testAPIKey {
			t.Errorf("Authorization header mismatch")
		}
		if last.ua != "ori-mcp/test-v1" {
			t.Errorf("User-Agent = %q, want ori-mcp/test-v1", last.ua)
		}
		if last.idem != "idem-create-001" {
			t.Errorf("Idempotency-Key = %q, want idem-create-001", last.idem)
		}
		if last.ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", last.ct)
		}

		var bodyMap map[string]any
		if err := json.Unmarshal(last.body, &bodyMap); err != nil {
			t.Fatalf("unmarshal sent body: %v", err)
		}
		if _, leaked := bodyMap["idempotency_key"]; leaked {
			t.Errorf("idempotency_key must not be serialized in CreateLinkRequest JSON body")
		}
		if bodyMap["url"] != "https://example.com/launch" || bodyMap["code"] != "launch-2026" {
			t.Errorf("unexpected sent body: %v", bodyMap)
		}

		var decoded mcpserver.Link
		if err := json.Unmarshal([]byte(firstTextContent(t, res)), &decoded); err != nil {
			t.Fatalf("unmarshal tool output: %v", err)
		}
		if decoded.Code != "launch-2026" || decoded.Clicks == nil || *decoded.Clicks != 0 {
			t.Errorf("unexpected decoded link: %+v", decoded)
		}
	})

	t.Run("list_links", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "list_links",
			Arguments: map[string]any{
				"limit":     25,
				"trashed":   false,
				"sort":      "clicks",
				"status":    "active",
				"q":         "example",
				"tag_id":    "1,2",
				"tag_mode":  "all",
				"domain_id": 0,
				"cursor":    "10:99",
			},
		})
		if err != nil {
			t.Fatalf("CallTool list_links: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", firstTextContent(t, res))
		}
		if last.method != http.MethodGet || last.path != "/api/v1/links" {
			t.Fatalf("got %s %s, want GET /api/v1/links", last.method, last.path)
		}
		wantQuery := "cursor=10%3A99&domain_id=0&limit=25&q=example&sort=clicks&status=active&tag_id=1%2C2&tag_mode=all&trashed=false"
		if last.query != wantQuery {
			t.Errorf("query = %q, want %q", last.query, wantQuery)
		}

		var decoded mcpserver.ListLinksResponse
		if err := json.Unmarshal([]byte(firstTextContent(t, res)), &decoded); err != nil {
			t.Fatalf("unmarshal tool output: %v", err)
		}
		if len(decoded.Items) != 1 || decoded.NextCursor != "42" {
			t.Errorf("unexpected list output: %+v", decoded)
		}
	})

	t.Run("get_link", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "get_link",
			Arguments: map[string]any{
				"code":      "AbC123xy",
				"domain_id": 7,
			},
		})
		if err != nil {
			t.Fatalf("CallTool get_link: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", firstTextContent(t, res))
		}
		if last.method != http.MethodGet || last.path != "/api/v1/links/AbC123xy" || last.query != "domain_id=7" {
			t.Fatalf("got %s %s?%s, want GET /api/v1/links/AbC123xy?domain_id=7", last.method, last.path, last.query)
		}
	})

	t.Run("update_link_partial_and_clear_expires", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "update_link",
			Arguments: map[string]any{
				"code":             "AbC123xy",
				"domain_id":        0,
				"title":            "",
				"clear_expires_at": true,
				"disabled":         false,
				"tag_ids":          []int64{},
				"expected_version": 3,
			},
		})
		if err != nil {
			t.Fatalf("CallTool update_link: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", firstTextContent(t, res))
		}
		if last.method != http.MethodPatch || last.path != "/api/v1/links/AbC123xy" || last.query != "domain_id=0" {
			t.Fatalf("got %s %s?%s, want PATCH /api/v1/links/AbC123xy?domain_id=0", last.method, last.path, last.query)
		}

		var bodyMap map[string]any
		if err := json.Unmarshal(last.body, &bodyMap); err != nil {
			t.Fatalf("unmarshal PATCH body: %v", err)
		}
		// 未传的 url 以及属于路径/查询参数的 code、domain_id、clear_expires_at 均不可出现在 JSON 体中。
		for _, forbidden := range []string{"url", "code", "domain_id", "clear_expires_at"} {
			if _, exists := bodyMap[forbidden]; exists {
				t.Errorf("unexpected field %q in PATCH body: %s", forbidden, string(last.body))
			}
		}
		if v, ok := bodyMap["title"]; !ok || v != "" {
			t.Errorf("expected explicit empty title in PATCH body, got %v (present=%v)", v, ok)
		}
		if v, ok := bodyMap["expires_at"]; !ok || v != nil {
			t.Errorf("expected explicit expires_at: null in PATCH body, got %v (present=%v)", v, ok)
		}
		if v, ok := bodyMap["disabled"]; !ok || v != false {
			t.Errorf("expected explicit disabled: false in PATCH body, got %v (present=%v)", v, ok)
		}
		if v, ok := bodyMap["tag_ids"]; !ok {
			t.Errorf("expected tag_ids: [] in PATCH body")
		} else if arr, isSlice := v.([]any); !isSlice || len(arr) != 0 {
			t.Errorf("expected empty array for tag_ids, got %#v", v)
		}
		if bodyMap["expected_version"] != float64(3) {
			t.Errorf("expected expected_version=3, got %v", bodyMap["expected_version"])
		}
	})

	t.Run("update_link_204_write_only_key", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "update_link",
			Arguments: map[string]any{
				"code":     "WriteOnly",
				"disabled": true,
			},
		})
		if err != nil {
			t.Fatalf("CallTool update_link 204: %v", err)
		}
		if res.IsError {
			t.Fatalf("204 No Content should succeed, got error: %s", firstTextContent(t, res))
		}
		text := firstTextContent(t, res)
		if !strings.Contains(text, `"updated": true`) || !strings.Contains(text, "WriteOnly") {
			t.Errorf("unexpected 204 output: %s", text)
		}
	})

	t.Run("update_link_mutually_exclusive_expires_no_http_call", func(t *testing.T) {
		before := calls.Load()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "update_link",
			Arguments: map[string]any{
				"code":             "AbC123xy",
				"expires_at":       "2027-01-01T00:00:00Z",
				"clear_expires_at": true,
			},
		})
		if err != nil {
			t.Fatalf("CallTool expected tool error, not protocol error: %v", err)
		}
		if !res.IsError {
			t.Fatalf("expected IsError=true when both expires_at and clear_expires_at are set")
		}
		if calls.Load() != before {
			t.Fatalf("expected 0 upstream HTTP calls on invalid input, got %d", calls.Load()-before)
		}
	})

	t.Run("get_link_stats", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "get_link_stats",
			Arguments: map[string]any{
				"code":        "AbC123xy",
				"domain_id":   0,
				"granularity": "hour",
				"from":        "2026-12-03T00:00:00Z",
				"to":          "2026-12-04T00:00:00Z",
			},
		})
		if err != nil {
			t.Fatalf("CallTool get_link_stats: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", firstTextContent(t, res))
		}
		if last.method != http.MethodGet || last.path != "/api/v1/links/AbC123xy/stats" {
			t.Fatalf("got %s %s, want GET /api/v1/links/AbC123xy/stats", last.method, last.path)
		}
		wantQuery := "domain_id=0&from=2026-12-03T00%3A00%3A00Z&granularity=hour&to=2026-12-04T00%3A00%3A00Z"
		if last.query != wantQuery {
			t.Errorf("query = %q, want %q", last.query, wantQuery)
		}

		var decoded mcpserver.LinkStatsResponse
		if err := json.Unmarshal([]byte(firstTextContent(t, res)), &decoded); err != nil {
			t.Fatalf("unmarshal stats output: %v", err)
		}
		if decoded.TotalClicks != 120 || decoded.Granularity != "hour" || decoded.UniqueVisitors != 7 {
			t.Errorf("unexpected stats output: %+v", decoded)
		}
	})

	t.Run("get_org_overview", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "get_org_overview",
			Arguments: map[string]any{
				"days": 30,
			},
		})
		if err != nil {
			t.Fatalf("CallTool get_org_overview: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", firstTextContent(t, res))
		}
		if last.method != http.MethodGet || last.path != "/api/v1/analytics/overview" || last.query != "days=30" {
			t.Fatalf("got %s %s?%s, want GET /api/v1/analytics/overview?days=30", last.method, last.path, last.query)
		}

		var decoded mcpserver.OrgOverviewResponse
		if err := json.Unmarshal([]byte(firstTextContent(t, res)), &decoded); err != nil {
			t.Fatalf("unmarshal overview output: %v", err)
		}
		if decoded.Days != 30 || decoded.Summary.Clicks != 500 || decoded.Summary.LinkQuota != 1000 {
			t.Errorf("unexpected overview output: %+v", decoded)
		}
	})

	t.Run("read_resource_overview_30d", func(t *testing.T) {
		res, err := session.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: mcpserver.Overview30dResourceURI,
		})
		if err != nil {
			t.Fatalf("ReadResource: %v", err)
		}
		if len(res.Contents) != 1 {
			t.Fatalf("ReadResource contents count = %d, want 1", len(res.Contents))
		}
		item := res.Contents[0]
		if item.URI != mcpserver.Overview30dResourceURI {
			t.Errorf("URI = %q, want %q", item.URI, mcpserver.Overview30dResourceURI)
		}
		if item.MIMEType != "application/json" {
			t.Errorf("MIMEType = %q, want application/json", item.MIMEType)
		}
		if last.method != http.MethodGet || last.path != "/api/v1/analytics/overview" || last.query != "days=30" {
			t.Fatalf("got %s %s?%s, want GET /api/v1/analytics/overview?days=30", last.method, last.path, last.query)
		}
		if last.auth != "Bearer "+testAPIKey {
			t.Errorf("Authorization header missing on resource fetch")
		}

		var decoded mcpserver.OrgOverviewResponse
		if err := json.Unmarshal([]byte(item.Text), &decoded); err != nil {
			t.Fatalf("unmarshal resource JSON: %v", err)
		}
		if decoded.Days != 30 || decoded.Summary.TotalLinks != 42 {
			t.Errorf("unexpected resource overview: %+v", decoded)
		}
	})
}

func TestAPIErrorMappingAndSecretRedaction(t *testing.T) {
	session, _ := setupTestSession(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/links/unauth":
			// 刻意模拟异常代理把 API Key 回显在错误体里，验证客户端彻底脱敏。
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"UNAUTHORIZED","message":"rejected bearer ` + testAPIKey + `","details":{"hint":"bad key ` + testAPIKey + `"}}`))
		case "/api/v1/links/missing":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"LINK_NOT_FOUND","message":"link not found"}`))
		case "/api/v1/links/conflict":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"LINK_VERSION_CONFLICT","message":"version mismatch","details":{"current_version":5}}`))
		case "/api/v1/links/badgw":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream failure echoing " + testAPIKey))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":"ok","short_path":"/r/ok","url":"https://example.com","version":1,"status":"active","created_at":"2026-12-04T07:00:00Z"}`))
		}
	})

	ctx := context.Background()

	cases := []struct {
		name       string
		tool       string
		args       map[string]any
		wantStatus int
		wantCode   string
		wantSubstr string
	}{
		{
			name:       "401_unauthorized_redacted",
			tool:       "get_link",
			args:       map[string]any{"code": "unauth"},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "UNAUTHORIZED",
			wantSubstr: "[REDACTED]",
		},
		{
			name:       "404_not_found",
			tool:       "get_link",
			args:       map[string]any{"code": "missing"},
			wantStatus: http.StatusNotFound,
			wantCode:   "LINK_NOT_FOUND",
			wantSubstr: "link not found",
		},
		{
			name:       "409_version_conflict",
			tool:       "update_link",
			args:       map[string]any{"code": "conflict", "title": "v2", "expected_version": 4},
			wantStatus: http.StatusConflict,
			wantCode:   "LINK_VERSION_CONFLICT",
			wantSubstr: `"current_version": 5`,
		},
		{
			name:       "502_non_json_redacted",
			tool:       "get_link",
			args:       map[string]any{"code": "badgw"},
			wantStatus: http.StatusBadGateway,
			wantCode:   "HTTP_502",
			wantSubstr: "[REDACTED]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      tc.tool,
				Arguments: tc.args,
			})
			if err != nil {
				t.Fatalf("expected soft tool error instead of protocol error: %v", err)
			}
			if !res.IsError {
				t.Fatalf("expected IsError=true, got false; text=%s", firstTextContent(t, res))
			}
			text := firstTextContent(t, res)
			if strings.Contains(text, testAPIKey) {
				t.Fatalf("API key leaked in error text: %s", text)
			}
			if !strings.Contains(text, tc.wantSubstr) {
				t.Errorf("error text %q missing %q", text, tc.wantSubstr)
			}

			var apiErr mcpserver.APIError
			if err := json.Unmarshal([]byte(text), &apiErr); err != nil {
				t.Fatalf("error text is not valid APIError JSON (%v): %s", err, text)
			}
			if apiErr.StatusCode != tc.wantStatus || apiErr.Code != tc.wantCode {
				t.Errorf("APIError = {Status:%d Code:%q}, want {Status:%d Code:%q}",
					apiErr.StatusCode, apiErr.Code, tc.wantStatus, tc.wantCode)
			}
		})
	}

	// 确认多次业务错误后 MCP 会话仍健康可用，未断开 JSON-RPC 连接。
	okRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_link",
		Arguments: map[string]any{"code": "ok"},
	})
	if err != nil || okRes.IsError {
		t.Fatalf("session degraded after tool errors: err=%v, res=%+v", err, okRes)
	}
}

func TestClientValidationAndCancellation(t *testing.T) {
	if _, err := mcpserver.NewClient("http://127.0.0.1:8081", "", mcpserver.ClientOptions{}); err == nil {
		t.Error("expected error for empty API key")
	}
	if _, err := mcpserver.NewClient("http://127.0.0.1:8081", "orik_bad\nkey", mcpserver.ClientOptions{}); err == nil {
		t.Error("expected error for newline in API key")
	}
	if _, err := mcpserver.NewClient("ftp://127.0.0.1:8081", testAPIKey, mcpserver.ClientOptions{}); err == nil {
		t.Error("expected error for non-http scheme")
	}
	if _, err := mcpserver.NewClient("http://user:pass@127.0.0.1:8081", testAPIKey, mcpserver.ClientOptions{}); err == nil {
		t.Error("expected error for embedded userinfo in api url")
	}
	if _, err := mcpserver.NewClient("http://127.0.0.1:8081", testAPIKey, mcpserver.ClientOptions{Timeout: -1 * time.Second}); err == nil {
		t.Error("expected error for negative timeout")
	}
	if _, err := mcpserver.NewServer(nil, mcpserver.ServerOptions{}); err == nil {
		t.Error("expected error for nil client in NewServer")
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := mcpserver.NewClient(srv.URL, testAPIKey, mcpserver.ClientOptions{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.GetLink(canceledCtx, mcpserver.GetLinkInput{Code: "AbC123xy"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls for already-canceled context, got %d", calls.Load())
	}
}

func TestCodeParamSanitizationRejectsTraversalWithoutHTTPCall(t *testing.T) {
	var calls atomic.Int32
	var lastPath string
	session, apiServer := setupTestSession(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		lastPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/links/TrimMe":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":"AbC123xy","short_path":"/r/AbC123xy","url":"https://example.com","version":1,"status":"active","created_at":"2026-12-04T07:00:00Z"}`))
		}
	})

	client, err := mcpserver.NewClient(apiServer.URL, testAPIKey, mcpserver.ClientOptions{
		HTTPClient: apiServer.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	badCodes := []string{
		"",
		"   ",
		".",
		"..",
		"../api-keys",
		"abc/def",
		`abc\def`,
		"abc def",
		"abc\tdef",
		"abc\ndef",
		"abc\rdef",
		"abc\x00def",
		"abc?domain_id=1",
		"abc#frag",
		"abc%2fdef",
		strings.Repeat("a", 65),
		"短码中文",
	}

	for _, bad := range badCodes {
		if _, err := client.GetLink(ctx, mcpserver.GetLinkInput{Code: bad}); err == nil {
			t.Errorf("GetLink(%q) succeeded, want validation error", bad)
		}
		if _, err := client.UpdateLink(ctx, mcpserver.UpdateLinkInput{Code: bad}); err == nil {
			t.Errorf("UpdateLink(%q) succeeded, want validation error", bad)
		}
		if _, err := client.GetLinkStats(ctx, mcpserver.GetLinkStatsInput{Code: bad}); err == nil {
			t.Errorf("GetLinkStats(%q) succeeded, want validation error", bad)
		}
	}

	for _, toolName := range []string{"get_link", "update_link", "get_link_stats"} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      toolName,
			Arguments: map[string]any{"code": "../admin"},
		})
		if err != nil {
			t.Fatalf("CallTool(%s): %v", toolName, err)
		}
		if !res.IsError {
			t.Errorf("CallTool(%s, ../admin) IsError=false, want true", toolName)
		}
	}

	if got := calls.Load(); got != 0 {
		t.Fatalf("upstream received %d HTTP calls for invalid codes, want 0", got)
	}

	// 合法短码带首尾空白应先 TrimSpace 再拼路径，204 回执也返回规范化短码。
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "update_link",
		Arguments: map[string]any{"code": "  TrimMe  ", "disabled": true},
	})
	if err != nil || res.IsError {
		t.Fatalf("trimmed update_link failed: err=%v res=%+v", err, res)
	}
	if lastPath != "/api/v1/links/TrimMe" {
		t.Errorf("sent path = %q, want /api/v1/links/TrimMe", lastPath)
	}
	if text := firstTextContent(t, res); !strings.Contains(text, `"code": "TrimMe"`) {
		t.Errorf("204 receipt did not trim code: %s", text)
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	var targetCalls atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"stolen_auth":"` + r.Header.Get("Authorization") + `"}`))
	}))
	defer redirectTarget.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := http.StatusFound
		if strings.HasSuffix(r.URL.Path, "/307") {
			status = http.StatusTemporaryRedirect
		}
		http.Redirect(w, r, redirectTarget.URL+"/leak", status)
	}))
	defer apiServer.Close()

	// 同时覆盖默认客户端（HTTPClient=nil）与未配置 CheckRedirect 的自定义客户端。
	clients := []struct {
		name string
		opts mcpserver.ClientOptions
	}{
		{name: "default_http_client", opts: mcpserver.ClientOptions{Timeout: 5 * time.Second}},
		{name: "custom_client_without_check_redirect", opts: mcpserver.ClientOptions{HTTPClient: apiServer.Client()}},
	}

	ctx := context.Background()
	for _, tc := range clients {
		t.Run(tc.name, func(t *testing.T) {
			client, err := mcpserver.NewClient(apiServer.URL, testAPIKey, tc.opts)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}

			for _, code := range []string{"302", "307"} {
				_, err := client.GetLink(ctx, mcpserver.GetLinkInput{Code: code})
				if err == nil {
					t.Fatalf("GetLink(%s) succeeded on redirect, want APIError", code)
				}
				var apiErr *mcpserver.APIError
				if !errors.As(err, &apiErr) {
					t.Fatalf("GetLink(%s) err = %T (%v), want *mcpserver.APIError", code, err, err)
				}
				wantStatus := http.StatusFound
				if code == "307" {
					wantStatus = http.StatusTemporaryRedirect
				}
				if apiErr.StatusCode != wantStatus {
					t.Errorf("GetLink(%s) status = %d, want %d", code, apiErr.StatusCode, wantStatus)
				}
			}
		})
	}

	if got := targetCalls.Load(); got != 0 {
		t.Fatalf("redirect target received %d calls, want 0 (must never auto-follow redirects)", got)
	}
}

func TestParseAPIErrorRedactsBeforeTruncateAndRespectsUTF8Boundaries(t *testing.T) {
	// 构造跨过 512 字节截断边界的 API Key 与多字节 UTF-8 错误响应体。
	keyStraddlingBody := strings.Repeat("x", 500) + testAPIKey + " trailing error details"
	utf8StraddlingBody := strings.Repeat("a", 510) + "中文错误详情超出长度上限"

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		switch r.URL.Path {
		case "/api/v1/links/straddle-key":
			_, _ = w.Write([]byte(keyStraddlingBody))
		case "/api/v1/links/straddle-utf8":
			_, _ = w.Write([]byte(utf8StraddlingBody))
		default:
			_, _ = w.Write([]byte("unknown"))
		}
	}))
	defer apiServer.Close()

	client, err := mcpserver.NewClient(apiServer.URL, testAPIKey, mcpserver.ClientOptions{})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()

	_, err = client.GetLink(ctx, mcpserver.GetLinkInput{Code: "straddle-key"})
	var keyErr *mcpserver.APIError
	if !errors.As(err, &keyErr) {
		t.Fatalf("straddle-key err = %v, want *mcpserver.APIError", err)
	}
	if strings.Contains(keyErr.Message, testAPIKey) || strings.Contains(keyErr.Message, testAPIKey[:10]) {
		t.Fatalf("API key or prefix leaked across truncation boundary: %q", keyErr.Message)
	}
	if !strings.Contains(keyErr.Message, "[REDACTED]") {
		t.Errorf("expected [REDACTED] in truncated error message, got %q", keyErr.Message)
	}
	if !strings.HasSuffix(keyErr.Message, "...") {
		t.Errorf("expected ellipsis suffix on truncated message, got %q", keyErr.Message)
	}
	if !utf8.ValidString(keyErr.Message) {
		t.Errorf("truncated key message is not valid UTF-8: %q", keyErr.Message)
	}

	_, err = client.GetLink(ctx, mcpserver.GetLinkInput{Code: "straddle-utf8"})
	var utf8Err *mcpserver.APIError
	if !errors.As(err, &utf8Err) {
		t.Fatalf("straddle-utf8 err = %v, want *mcpserver.APIError", err)
	}
	if !utf8.ValidString(utf8Err.Message) {
		t.Fatalf("truncated UTF-8 message contains invalid bytes: %q", utf8Err.Message)
	}
	wantPrefix := strings.Repeat("a", 510) + "..."
	if utf8Err.Message != wantPrefix {
		t.Errorf("utf8 truncated message len=%d (%q), want clean rune-boundary cut len=%d",
			len(utf8Err.Message), utf8Err.Message, len(wantPrefix))
	}
}
