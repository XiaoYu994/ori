package linkapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"ori/internal/link"
)

func TestListLinksSortUniqueVisitors(t *testing.T) {
	var gotOpts link.ListOptions
	created := time.Now().UTC().Truncate(time.Second)
	admin := &stubAdmin{listFn: func(_ context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
		gotOpts = opts
		return []link.AdminLink{
			{Link: link.Link{ID: 8, Code: "UvLink01", URL: "https://example.com/uv1", CreatedAt: created}, Clicks: 20, ClicksToday: 3, UniqueVisitors: 15},
			{Link: link.Link{ID: 4, Code: "UvLink02", URL: "https://example.com/uv2", CreatedAt: created}, Clicks: 30, ClicksToday: 1, UniqueVisitors: 11},
			{Link: link.Link{ID: 2, Code: "UvLink03", URL: "https://example.com/uv3", CreatedAt: created}, Clicks: 5, ClicksToday: 0, UniqueVisitors: 4},
		}, nil
	}}
	handler := newAdminTestServer(admin).Routes()

	rec := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links?limit=2&sort=unique_visitors&cursor=16:9", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", rec.Code, rec.Body.String())
	}
	if gotOpts.Sort != link.SortUniqueVisitors {
		t.Fatalf("sort = %q, want %q", gotOpts.Sort, link.SortUniqueVisitors)
	}
	if gotOpts.Cursor == nil || gotOpts.Cursor.UniqueVisitors != 16 || gotOpts.Cursor.ID != 9 {
		t.Fatalf("cursor = %+v, want uv=16 id=9", gotOpts.Cursor)
	}

	var resp listLinksResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(resp.Items))
	}
	if resp.Items[0].UniqueVisitors == nil || *resp.Items[0].UniqueVisitors != 15 {
		t.Fatalf("first item unique_visitors = %v, want 15", resp.Items[0].UniqueVisitors)
	}
	if resp.NextCursor != "11:4" {
		t.Fatalf("next_cursor = %q, want %q", resp.NextCursor, "11:4")
	}

	for _, bad := range []string{
		"?sort=unique_visitors&cursor=5",
		"?sort=unique_visitors&cursor=-1:5",
		"?sort=unique_visitors&cursor=5:0",
		"?trashed=1&sort=unique_visitors",
	} {
		badRec := doAdminRequest(t, handler, http.MethodGet, "/api/v1/links"+bad, "")
		if badRec.Code != http.StatusBadRequest {
			t.Errorf("GET /links%s = %d, want 400 (%s)", bad, badRec.Code, badRec.Body.String())
		}
	}
}
