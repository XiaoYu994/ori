package risk

import (
	"context"
	"strings"
	"testing"

	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
)

func TestScanHookRoutingAndFiltering(t *testing.T) {
	hook := ScanHook()
	ctx := context.Background()

	// 非法/非触发事件在 nil tx 下必须直接跳过，绝不触及 EnqueueJob。
	ignored := []pgtx.TxEvent{
		link.UpdatedEvent{Link: link.Link{ID: 1, TenantID: 1, Code: "AbC12345", URL: "https://example.com"}, URLChanged: false},
		link.DeletedEvent{TenantID: 1, LinkID: 1, Code: "AbC12345", URL: "https://example.com"},
		link.BannedEvent{NewlyBanned: true, Link: link.Link{ID: 1, TenantID: 1, Code: "AbC12345"}},
		link.PurgedEvent{TenantID: 1, LinkID: 1, Code: "AbC12345"},
	}
	for _, ev := range ignored {
		if err := hook(ctx, nil, ev); err != nil {
			t.Fatalf("ScanHook(%s) = %v, want nil skip", ev.TxEventName(), err)
		}
	}

	// 触发事件应尝试入队 link.risk_scan（nil tx 时由 pgtx.EnqueueJob Fail-Closed 拦截而非被静默跳过）。
	sampleLink := link.Link{ID: 7, TenantID: 2, Code: "Risk1234", URL: "https://example.com/risk"}
	triggered := []pgtx.TxEvent{
		link.CreatedEvent{Link: sampleLink},
		link.BulkCreatedEvent{TenantID: 2, Links: []link.Link{sampleLink}},
		link.UpdatedEvent{Link: sampleLink, URLChanged: true},
		link.RestoredEvent{Link: sampleLink},
	}
	if err := hook(ctx, nil, link.BulkCreatedEvent{TenantID: 2}); err != nil {
		t.Fatalf("ScanHook(empty BulkCreatedEvent) = %v, want nil skip", err)
	}
	for _, ev := range triggered {
		err := hook(ctx, nil, ev)
		if err == nil || !strings.Contains(err.Error(), job.KindLinkRiskScan) {
			t.Fatalf("ScanHook(%s) err = %v, want enqueue error naming %q", ev.TxEventName(), err, job.KindLinkRiskScan)
		}
	}
}
