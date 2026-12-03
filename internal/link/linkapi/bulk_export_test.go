package linkapi

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/link/linkmem"
)

func TestHandleBulkAction(t *testing.T) {
	t.Run("partial_success_maps_domain_errors_and_empty_slices", func(t *testing.T) {
		var gotTenantID int64
		var gotReq link.BulkActionRequest
		admin := &stubAdmin{
			bulkFn: func(_ context.Context, tenantID int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
				gotTenantID = tenantID
				gotReq = req
				return &link.BulkActionResult{
					Action:    req.Action,
					Requested: 3,
					Succeeded: []link.Link{{Code: "ok1"}},
					Failed: []link.BulkActionFailure{
						{Code: "missing1", Err: link.ErrNotFound},
						{Code: "banned1", Err: link.ErrBanned},
					},
				}, nil
			},
		}
		srv := newAdminTestServer(admin)
		rec := doAdminRequest(t, srv.Routes(), http.MethodPost, console.APIV1Prefix+"/links/bulk", `{"action":"disable","codes":["ok1","missing1","banned1"]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if gotTenantID != 1 || gotReq.Action != link.BulkActionDisable || len(gotReq.Codes) != 3 {
			t.Fatalf("unexpected store args: tenant=%d req=%+v", gotTenantID, gotReq)
		}

		var body bulkActionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if body.Action != "disable" || body.Requested != 3 || body.SucceededCount != 1 || body.FailedCount != 2 {
			t.Fatalf("unexpected summary: %+v", body)
		}
		if len(body.SucceededCodes) != 1 || body.SucceededCodes[0] != "ok1" {
			t.Fatalf("unexpected succeeded_codes: %+v", body.SucceededCodes)
		}
		if len(body.Failed) != 2 || body.Failed[0].ErrorCode != console.CodeLinkNotFound || body.Failed[1].ErrorCode != console.CodeLinkBanned {
			t.Fatalf("unexpected failed items: %+v", body.Failed)
		}
	})

	t.Run("all_failed_returns_empty_json_array_for_succeeded_codes", func(t *testing.T) {
		admin := &stubAdmin{
			bulkFn: func(_ context.Context, _ int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
				return &link.BulkActionResult{
					Action:    req.Action,
					Requested: 1,
					Failed:    []link.BulkActionFailure{{Code: "nope", Err: link.ErrNotFound}},
				}, nil
			},
		}
		srv := newAdminTestServer(admin)
		rec := doAdminRequest(t, srv.Routes(), http.MethodPost, console.APIV1Prefix+"/links/bulk", `{"action":"enable","codes":["nope"]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"succeeded_codes":[]`) {
			t.Fatalf("expected non-null empty succeeded_codes array, got %s", rec.Body.String())
		}
	})

	t.Run("rejects_unknown_field_and_domain_validation_errors", func(t *testing.T) {
		called := false
		admin := &stubAdmin{
			bulkFn: func(_ context.Context, _ int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
				called = true
				_, _, err := link.NormalizeBulkRequest(req)
				return nil, err
			},
		}
		srv := newAdminTestServer(admin)

		recUnknown := doAdminRequest(t, srv.Routes(), http.MethodPost, console.APIV1Prefix+"/links/bulk", `{"action":"enable","codes":["a"],"extra":1}`)
		if recUnknown.Code != http.StatusBadRequest || called {
			t.Fatalf("unknown field: status=%d called=%v", recUnknown.Code, called)
		}

		recBadAction := doAdminRequest(t, srv.Routes(), http.MethodPost, console.APIV1Prefix+"/links/bulk", `{"action":"bogus","codes":["a"]}`)
		if recBadAction.Code != http.StatusBadRequest {
			t.Fatalf("bad action status = %d, want 400; body=%s", recBadAction.Code, recBadAction.Body.String())
		}
		var errResp struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(recBadAction.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("decode error: %v", err)
		}
		if errResp.Code != console.CodeInvalidRequest {
			t.Fatalf("code = %q, want %q", errResp.Code, console.CodeInvalidRequest)
		}
	})
}

func TestHandleExport(t *testing.T) {
	t.Run("multipage_keyset_sanitizes_formula_and_joins_tags", func(t *testing.T) {
		now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
		expires := now.Add(24 * time.Hour)
		var cursors []*link.ListCursor
		admin := &stubAdmin{
			listFn: func(_ context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
				cursors = append(cursors, opts.Cursor)
				if opts.Limit != linkExportBatchSize+1 {
					return nil, fmt.Errorf("unexpected limit %d", opts.Limit)
				}
				if opts.Cursor == nil {
					batch := make([]link.AdminLink, 0, linkExportBatchSize+1)
					for i := range linkExportBatchSize + 1 {
						id := int64(2000 - i)
						batch = append(batch, link.AdminLink{
							Link: link.Link{
								ID:        id,
								Code:      fmt.Sprintf("c%04d", id),
								URL:       "https://example.com/" + fmt.Sprintf("%d", id),
								Title:     "=cmd|' /C calc'!A0",
								ExpiresAt: &expires,
								CreatedAt: now,
								Tags: []link.TagSummary{
									{ID: 1, Name: "+promo", Color: "amber"},
									{ID: 2, Name: "vip", Color: "slate"},
								},
							},
							Clicks:         42,
							ClicksToday:    7,
							UniqueVisitors: 19,
						})
					}
					return batch, nil
				}
				return []link.AdminLink{
					{
						Link: link.Link{
							ID:        1499,
							Code:      "c1499",
							URL:       "https://example.com/last",
							Title:     "@SUM(1+1)",
							CreatedAt: now,
						},
						Clicks:         1,
						ClicksToday:    0,
						UniqueVisitors: 1,
					},
				}, nil
			},
		}

		srv := newAdminTestServer(admin)
		rec := doAdminRequest(t, srv.Routes(), http.MethodGet, console.APIV1Prefix+"/links/export?status=active&q=example&tag_id=1,2&tag_mode=all", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
			t.Fatalf("Content-Type = %q", ct)
		}
		if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="links.csv"` {
			t.Fatalf("Content-Disposition = %q", cd)
		}
		if len(cursors) != 2 || cursors[0] != nil || cursors[1] == nil || cursors[1].ID != int64(2000-(linkExportBatchSize-1)) {
			t.Fatalf("unexpected pagination cursors: %+v", cursors)
		}

		records, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
		if err != nil {
			t.Fatalf("parse csv: %v", err)
		}
		if len(records) != linkExportBatchSize+2 {
			t.Fatalf("record count = %d, want %d", len(records), linkExportBatchSize+2)
		}
		wantHeader := []string{"code", "domain_host", "url", "title", "status", "expires_at", "disabled_at", "created_at", "deleted_at", "tags", "clicks", "clicks_today", "unique_visitors"}
		if strings.Join(records[0], ",") != strings.Join(wantHeader, ",") {
			t.Fatalf("header = %v, want %v", records[0], wantHeader)
		}
		firstRow := records[1]
		if firstRow[3] != "'=cmd|' /C calc'!A0" {
			t.Fatalf("title not formula-sanitized: %q", firstRow[3])
		}
		if firstRow[9] != "'+promo;vip" {
			t.Fatalf("tags not sanitized/joined: %q", firstRow[9])
		}
		if firstRow[10] != "42" || firstRow[11] != "7" || firstRow[12] != "19" {
			t.Fatalf("analytics columns = %q, %q, %q", firstRow[10], firstRow[11], firstRow[12])
		}
		lastRow := records[len(records)-1]
		if lastRow[0] != "c1499" || lastRow[3] != "'@SUM(1+1)" {
			t.Fatalf("last row = %v", lastRow)
		}
	})

	t.Run("analytics_disabled_omits_click_columns", func(t *testing.T) {
		now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
		admin := &stubAdmin{
			listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) {
				return []link.AdminLink{{
					Link: link.Link{ID: 1, Code: "abc", URL: "https://example.com", Title: "Home", CreatedAt: now},
				}}, nil
			},
		}
		srv := console.New(discardLogger(), 5*time.Second, newTestRegistry(), console.Options{
			Keys:       allowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules:    []console.Module{NewLinksModule(newCombinedStore(linkmem.New(), admin))},
		})
		rec := doAdminRequest(t, srv.Routes(), http.MethodGet, console.APIV1Prefix+"/links/export", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		records, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
		if err != nil {
			t.Fatalf("parse csv: %v", err)
		}
		if len(records) != 2 || len(records[0]) != 10 || len(records[1]) != 10 {
			t.Fatalf("expected 10 columns without analytics, got %v", records)
		}
	})

	t.Run("invalid_filter_or_initial_store_error_returns_json_error", func(t *testing.T) {
		admin := &stubAdmin{
			listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) {
				return nil, errors.New("db down")
			},
		}
		srv := newAdminTestServer(admin)

		recBadQuery := doAdminRequest(t, srv.Routes(), http.MethodGet, console.APIV1Prefix+"/links/export?trashed=maybe", "")
		if recBadQuery.Code != http.StatusBadRequest {
			t.Fatalf("bad query status = %d, want 400", recBadQuery.Code)
		}
		if ct := recBadQuery.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("expected JSON content type, got %q", ct)
		}

		recStoreErr := doAdminRequest(t, srv.Routes(), http.MethodGet, console.APIV1Prefix+"/links/export", "")
		if recStoreErr.Code != http.StatusInternalServerError {
			t.Fatalf("store error status = %d, want 500", recStoreErr.Code)
		}
		if ct := recStoreErr.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("expected JSON content type on store err, got %q", ct)
		}
	})

	t.Run("client_disconnect_stops_paging_and_exempts_short_timeout", func(t *testing.T) {
		mod := NewLinksModule(newCombinedStore(linkmem.New(), &stubAdmin{}))
		sr, ok := mod.(console.StreamRouteProvider)
		if !ok {
			t.Fatal("links module does not implement StreamRouteProvider")
		}
		if routes := sr.StreamRoutes(); len(routes) != 1 || routes[0] != "GET "+console.APIV1Prefix+"/links/export" {
			t.Fatalf("StreamRoutes = %v", routes)
		}

		var (
			mu    sync.Mutex
			calls int
		)
		pageTwoCanceled := make(chan struct{})
		now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
		admin := &stubAdmin{
			listFn: func(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
				mu.Lock()
				calls++
				callNum := calls
				mu.Unlock()
				if callNum == 1 {
					// Short sleep longer than console requestTimeout (40ms) verifies StreamRouteProvider timeout exemption.
					time.Sleep(60 * time.Millisecond)
					batch := make([]link.AdminLink, 0, linkExportBatchSize+1)
					for i := range linkExportBatchSize + 1 {
						id := int64(5000 - i)
						batch = append(batch, link.AdminLink{
							Link: link.Link{ID: id, Code: fmt.Sprintf("x%04d", id), URL: "https://example.com/" + strings.Repeat("a", 80), CreatedAt: now},
						})
					}
					return batch, nil
				}
				<-ctx.Done()
				close(pageTwoCanceled)
				return nil, ctx.Err()
			},
		}
		srv := console.New(discardLogger(), 40*time.Millisecond, newTestRegistry(), console.Options{
			Keys:       allowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules:    []console.Module{NewLinksModule(newCombinedStore(linkmem.New(), admin))},
		})
		ts := httptest.NewServer(srv.Routes())
		defer ts.Close()

		req, err := http.NewRequest(http.MethodGet, ts.URL+console.APIV1Prefix+"/links/export", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		authorize(req)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("do request: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		buf := make([]byte, 128)
		if _, err := resp.Body.Read(buf); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("read first chunk: %v", err)
		}
		_ = resp.Body.Close()

		select {
		case <-pageTwoCanceled:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for page 2 context cancellation after client disconnect")
		}
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 2 {
			t.Fatalf("List calls = %d, want 2 (no extra paging after cancel)", gotCalls)
		}
	})
}
