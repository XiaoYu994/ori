package linkpg

import (
	"context"
	"errors"
	"strings"
	"testing"

	"ori/internal/link"
)

func TestBuildListLinksQueryUniqueVisitors(t *testing.T) {
	q1, args1, err := buildListLinksQuery(link.SortUniqueVisitors, nil, 7, 21, "", nil, "", nil, false, nil, "", true)
	if err != nil {
		t.Fatalf("buildListLinksQuery first page: %v", err)
	}
	if !strings.Contains(q1, "l.unique_visitors") || !strings.Contains(q1, "ORDER BY l.unique_visitors DESC, l.id DESC") {
		t.Fatalf("unexpected SQL for SortUniqueVisitors: %s", q1)
	}
	if len(args1) != 2 || args1[0] != int64(7) || args1[1] != 21 {
		t.Fatalf("args1 = %+v, want [7, 21]", args1)
	}

	q2, args2, err := buildListLinksQuery(link.SortUniqueVisitors, &link.ListCursor{ID: 99, UniqueVisitors: 12}, 7, 21, "", nil, "", nil, false, nil, "", true)
	if err != nil {
		t.Fatalf("buildListLinksQuery cursor page: %v", err)
	}
	if !strings.Contains(q2, "(l.unique_visitors, l.id) < ($2, $3)") {
		t.Fatalf("missing keyset predicate in SQL: %s", q2)
	}
	if len(args2) != 4 || args2[1] != int64(12) || args2[2] != int64(99) || args2[3] != 21 {
		t.Fatalf("args2 = %+v, want [7, 12, 99, 21]", args2)
	}
}

func TestListUniqueVisitorsDisabledWithoutDB(t *testing.T) {
	store := NewStore(nil, WithAnalytics(false))
	_, err := store.List(context.Background(), link.ListOptions{
		TenantID: 1,
		Limit:    10,
		Sort:     link.SortUniqueVisitors,
	})
	if !errors.Is(err, link.ErrAnalyticsDisabled) {
		t.Fatalf("List(SortUniqueVisitors) with analytics disabled = %v, want ErrAnalyticsDisabled", err)
	}
}
