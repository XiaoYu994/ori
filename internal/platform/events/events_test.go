package events

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestChannelAndParseTenantChannel(t *testing.T) {
	if got := Channel(42); got != "tenant:42:events" {
		t.Fatalf("Channel(42) = %q, want tenant:42:events", got)
	}
	id, ok := parseTenantChannel("tenant:42:events")
	if !ok || id != 42 {
		t.Fatalf("parseTenantChannel valid = (%d, %v), want (42, true)", id, ok)
	}
	for _, bad := range []string{"", "tenant:0:events", "tenant:-1:events", "tenant:abc:events", "other:1:events", "tenant:1:logs"} {
		if id, ok := parseTenantChannel(bad); ok {
			t.Fatalf("parseTenantChannel(%q) = (%d, true), want false", bad, id)
		}
	}
}

func TestMemoryBrokerIsolationAndFanout(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	b := NewMemoryBrokerWithOptions(MemoryOptions{Metrics: m})
	defer func() { _ = b.Close() }()

	sub1A, err := b.Subscribe(context.Background(), 10)
	if err != nil {
		t.Fatalf("Subscribe tenant 10 A: %v", err)
	}
	defer sub1A.Close()

	sub1B, err := b.Subscribe(context.Background(), 10)
	if err != nil {
		t.Fatalf("Subscribe tenant 10 B: %v", err)
	}
	defer sub1B.Close()

	sub2, err := b.Subscribe(context.Background(), 20)
	if err != nil {
		t.Fatalf("Subscribe tenant 20: %v", err)
	}
	defer sub2.Close()

	err = b.Publish(context.Background(), Event{
		Type:         EventLinkRiskBanned,
		TenantID:     10,
		ResourceType: ResourceLink,
		ResourceID:   "abc123",
		Summary:      "link banned",
		Data:         map[string]any{"code": "abc123"},
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}

	for name, ch := range map[string]<-chan Event{"sub1A": sub1A.Events(), "sub1B": sub1B.Events()} {
		select {
		case got := <-ch:
			if got.ID == "" {
				t.Errorf("%s expected non-empty generated event ID", name)
			}
			if got.Type != EventLinkRiskBanned || got.ResourceID != "abc123" || got.OccurredAt.IsZero() {
				t.Errorf("%s got unexpected event: %+v", name, got)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s timed out waiting for event", name)
		}
	}

	select {
	case unexpected := <-sub2.Events():
		t.Fatalf("tenant 20 received tenant 10 event: %+v", unexpected)
	default:
	}

	if got := testutil.ToFloat64(m.publishedTotal.WithLabelValues(string(EventLinkRiskBanned), "ok")); got != 1 {
		t.Fatalf("published metric = %v, want 1", got)
	}
}

func TestMemoryBrokerSlowConsumerEviction(t *testing.T) {
	m := NewMetrics(nil)
	b := NewMemoryBrokerWithOptions(MemoryOptions{BufferSize: 2, Metrics: m})
	defer func() { _ = b.Close() }()

	slow, err := b.Subscribe(context.Background(), 7)
	if err != nil {
		t.Fatalf("Subscribe slow: %v", err)
	}
	defer slow.Close()

	healthy, err := b.Subscribe(context.Background(), 7)
	if err != nil {
		t.Fatalf("Subscribe healthy: %v", err)
	}
	defer healthy.Close()

	for i := range 3 {
		err := b.Publish(context.Background(), Event{
			ID:           string(rune('a' + i)),
			Type:         EventLinkRiskPassed,
			TenantID:     7,
			ResourceType: ResourceLink,
			ResourceID:   "fast1",
			Summary:      "ok",
		})
		if err != nil {
			t.Fatalf("Publish %d: %v", i, err)
		}
		// 让健康订阅者消费，慢订阅者不消费直到溢出驱逐。
		select {
		case <-healthy.Events():
		case <-time.After(time.Second):
			t.Fatalf("healthy subscriber blocked at %d", i)
		}
	}

	select {
	case <-slow.Done():
	case <-time.After(time.Second):
		t.Fatal("slow consumer was not evicted")
	}
	if got := slow.CloseReason(); got != ReasonSlowConsumer {
		t.Fatalf("slow CloseReason = %q, want %q", got, ReasonSlowConsumer)
	}
	if got := testutil.ToFloat64(m.droppedTotal.WithLabelValues(string(EventLinkRiskPassed), ReasonSlowConsumer)); got != 1 {
		t.Fatalf("dropped metric = %v, want 1", got)
	}

	// 健康订阅者不受慢消费者被驱逐的影响，能继续接收后续事件。
	if err := b.Publish(context.Background(), Event{
		Type:         EventWebhookDeliverySucceeded,
		TenantID:     7,
		ResourceType: ResourceWebhook,
		ResourceID:   "99",
		Summary:      "delivered",
	}); err != nil {
		t.Fatalf("Publish after eviction: %v", err)
	}
	select {
	case got := <-healthy.Events():
		if got.Type != EventWebhookDeliverySucceeded {
			t.Fatalf("healthy got %q, want %q", got.Type, EventWebhookDeliverySucceeded)
		}
	case <-time.After(time.Second):
		t.Fatal("healthy subscriber missing event after slow eviction")
	}
}

func TestMemoryBrokerCloseRejectsNewSubscriptions(t *testing.T) {
	b := NewMemoryBroker()
	sub, err := b.Subscribe(context.Background(), 1)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-sub.Done():
	case <-time.After(time.Second):
		t.Fatal("existing subscription not closed on broker close")
	}
	if got := sub.CloseReason(); got != ReasonBrokerClosed {
		t.Fatalf("CloseReason = %q, want %q", got, ReasonBrokerClosed)
	}
	if _, err := b.Subscribe(context.Background(), 1); !errors.Is(err, ErrBrokerClosed) {
		t.Fatalf("Subscribe after Close err = %v, want ErrBrokerClosed", err)
	}
}

type failingPublisher struct {
	err error
}

func (f failingPublisher) Publish(context.Context, Event) error {
	return f.err
}

func TestPublishBestEffortCanceledParentAndFailure(t *testing.T) {
	b := NewMemoryBroker()
	defer func() { _ = b.Close() }()

	sub, err := b.Subscribe(context.Background(), 3)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()

	// 父 ctx 已取消但业务主库已提交，PublishBestEffort 不继承取消，保证通知尽可能送出。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	PublishBestEffort(canceledCtx, b, nil, Event{
		Type:         EventLinkRiskBanned,
		TenantID:     3,
		ResourceType: ResourceLink,
		ResourceID:   "x1",
		Summary:      "banned",
	})
	select {
	case got := <-sub.Events():
		if got.ResourceID != "x1" {
			t.Fatalf("got ResourceID = %q, want x1", got.ResourceID)
		}
	case <-time.After(time.Second):
		t.Fatal("PublishBestEffort did not deliver event when parent ctx was canceled")
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	PublishBestEffort(context.Background(), failingPublisher{err: errors.New("redis down")}, logger, Event{
		Type:         EventWebhookAutoDisabled,
		TenantID:     3,
		ResourceType: ResourceWebhook,
		ResourceID:   "8",
		Summary:      "disabled",
	})
	if !strings.Contains(buf.String(), "publish tenant event failed") {
		t.Fatalf("expected warn log on publish failure, got %q", buf.String())
	}
	if strings.Contains(buf.String(), "tenant_id=") {
		t.Fatalf("publish failure log should rely on contextHandler instead of duplicate tenant_id attr: %q", buf.String())
	}

	// nil 与 NoopPublisher 均安全返回，不 panic。
	PublishBestEffort(context.Background(), nil, logger, Event{})
	PublishBestEffort(context.Background(), NoopPublisher{}, logger, Event{})
}

type ctxReadingHandler struct {
	called bool
	nilCtx bool
}

func (h *ctxReadingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *ctxReadingHandler) Handle(ctx context.Context, _ slog.Record) error {
	h.called = true
	if ctx == nil {
		h.nilCtx = true
		return errors.New("nil context")
	}
	_ = ctx.Value(struct{}{})
	return nil
}
func (h *ctxReadingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *ctxReadingHandler) WithGroup(string) slog.Handler      { return h }

func TestPublishBestEffortNilContextDoesNotPanic(t *testing.T) {
	handler := &ctxReadingHandler{}
	logger := slog.New(handler)

	//nolint:staticcheck // SA1012: explicitly verifies nil ctx safety when callers omit context
	PublishBestEffort(nil, failingPublisher{err: errors.New("redis down")}, logger, Event{
		Type:         EventLinkRiskBanned,
		TenantID:     9,
		ResourceType: ResourceLink,
		ResourceID:   "nilctx1",
		Summary:      "banned",
	})

	if !handler.called {
		t.Fatal("expected WarnContext to invoke logger handler")
	}
	if handler.nilCtx {
		t.Fatal("expected WarnContext to receive non-nil fallback context")
	}
}

func TestReconnectBackoffAndIntervalThrottle(t *testing.T) {
	wantBackoffs := []time.Duration{
		200 * time.Millisecond,
		400 * time.Millisecond,
		800 * time.Millisecond,
		1600 * time.Millisecond,
		3200 * time.Millisecond,
		5 * time.Second,
		5 * time.Second,
	}
	var cur time.Duration
	for i, want := range wantBackoffs {
		cur = nextReconnectBackoff(cur)
		if cur != want {
			t.Fatalf("step %d: backoff = %s, want %s", i, cur, want)
		}
	}

	tr := intervalThrottle{interval: 10 * time.Second}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if allow, sup := tr.allow(t0); !allow || sup != 0 {
		t.Fatalf("first allow = (%v, %d), want (true, 0)", allow, sup)
	}
	for i := 1; i <= 3; i++ {
		if allow, sup := tr.allow(t0.Add(time.Duration(i) * time.Second)); allow || sup != 0 {
			t.Fatalf("within window %d = (%v, %d), want (false, 0)", i, allow, sup)
		}
	}
	if allow, sup := tr.allow(t0.Add(10 * time.Second)); !allow || sup != 3 {
		t.Fatalf("after window = (%v, %d), want (true, 3)", allow, sup)
	}
}
