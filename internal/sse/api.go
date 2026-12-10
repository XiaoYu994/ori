// Package sse 提供跨副本 SSE 实时事件流推送 HTTP 模块与每连接并发治理。
package sse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/events"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

const (
	eventsPath = console.APIV1Prefix + "/events"

	defaultSSEHeartbeatInterval  = 25 * time.Second
	defaultSSEMaxLifetime        = 15 * time.Minute
	defaultSSEWriteTimeout       = 5 * time.Second
	defaultSSESubscribeTimeout   = 2 * time.Second
	defaultSSEMaxConnsPerSubject = 5

	sseRetryMillis        = 3000
	sseRetryAfterSeconds  = 5
	sseRetryAfterHeader   = "5"
	sseResyncEventType    = "resync"
	sseResyncFramePayload = "event: resync\ndata: {\"reason\":\"reconnect\"}\n\n"
	sseHeartbeatFrame     = ": ping\n\n"
)

// Options 配置 SSE 实时事件流端点的心跳、连接寿命、写超时与并发上限。
type Options struct {
	HeartbeatInterval  time.Duration
	MaxLifetime        time.Duration
	WriteTimeout       time.Duration
	SubscribeTimeout   time.Duration
	MaxConnsPerSubject int
	Registry           *prometheus.Registry
}

func normalizeOptions(opts Options) Options {
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = defaultSSEHeartbeatInterval
	}
	if opts.MaxLifetime <= 0 {
		opts.MaxLifetime = defaultSSEMaxLifetime
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = defaultSSEWriteTimeout
	}
	if opts.SubscribeTimeout <= 0 {
		opts.SubscribeTimeout = defaultSSESubscribeTimeout
	}
	if opts.MaxConnsPerSubject <= 0 {
		opts.MaxConnsPerSubject = defaultSSEMaxConnsPerSubject
	}
	return opts
}

type sseMetrics struct {
	activeConnections prometheus.Gauge
	connectionsTotal  *prometheus.CounterVec
	eventsDelivered   *prometheus.CounterVec
}

func newSSEMetrics(registry *prometheus.Registry) *sseMetrics {
	m := &sseMetrics{
		activeConnections: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "ori_sse_active_connections",
			Help: "Number of currently active SSE event stream connections.",
		}),
		connectionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ori_sse_connections_total",
			Help: "Total number of SSE connection lifecycle transitions by result.",
		}, []string{"result"}),
		eventsDelivered: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ori_sse_events_delivered_total",
			Help: "Total number of SSE events delivered to clients by event_type.",
		}, []string{"event_type"}),
	}
	if registry != nil {
		registry.MustRegister(m.activeConnections, m.connectionsTotal, m.eventsDelivered)
	}
	return m
}

type sseConnTracker struct {
	limit  int
	mu     sync.Mutex
	counts map[string]int
}

func newSSEConnTracker(limit int) *sseConnTracker {
	return &sseConnTracker{
		limit:  limit,
		counts: make(map[string]int),
	}
}

func (t *sseConnTracker) acquire(subject string) (release func(), ok bool) {
	t.mu.Lock()
	if t.counts[subject] >= t.limit {
		t.mu.Unlock()
		return nil, false
	}
	t.counts[subject]++
	t.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if cur := t.counts[subject]; cur <= 1 {
				delete(t.counts, subject)
			} else {
				t.counts[subject] = cur - 1
			}
			t.mu.Unlock()
		})
	}, true
}

type eventsModule struct {
	sub     events.Subscriber
	opts    Options
	metrics *sseMetrics
	tracker *sseConnTracker
}

// NewConsoleModule 构造跨副本 SSE 实时事件流模块（GET /api/v1/events）。
// 当事件总线为 nil（如极简单 PG 模式）时返回 nil，使 /api/v1/capabilities.events=false 且路由返回 404。
func NewConsoleModule(sub events.Subscriber, opts Options) console.Module {
	if sub == nil {
		return nil
	}
	normalized := normalizeOptions(opts)
	return &eventsModule{
		sub:     sub,
		opts:    normalized,
		metrics: newSSEMetrics(normalized.Registry),
		tracker: newSSEConnTracker(normalized.MaxConnsPerSubject),
	}
}

func (m *eventsModule) Name() string { return console.ModuleEvents }

func (m *eventsModule) StreamRoutes() []string {
	return []string{http.MethodGet + " " + eventsPath}
}

func (m *eventsModule) RegisterRoutes(r console.RouteRegistrar) {
	h := &eventsHandler{
		logger:     r.Logger,
		sub:        m.sub,
		authz:      r.Authorizer,
		shutdownCh: r.ShutdownCh,
		opts:       m.opts,
		metrics:    m.metrics,
		tracker:    m.tracker,
	}
	r.Mux.Handle("GET "+console.APIV1Prefix+"/events", r.StreamConsole(identity.PermLinksRead, h.handleEvents))
}

type eventsHandler struct {
	logger     *slog.Logger
	sub        events.Subscriber
	authz      console.Authorizer
	shutdownCh <-chan struct{}
	opts       Options
	metrics    *sseMetrics
	tracker    *sseConnTracker
}

func (h *eventsHandler) isDraining() bool {
	if h.shutdownCh == nil {
		return false
	}
	select {
	case <-h.shutdownCh:
		return true
	default:
		return false
	}
}

func (h *eventsHandler) rejectIfDraining(w http.ResponseWriter, r *http.Request) bool {
	if !h.isDraining() {
		return false
	}
	h.metrics.connectionsTotal.WithLabelValues("rejected_draining").Inc()
	w.Header().Set("Retry-After", sseRetryAfterHeader)
	httpx.WriteError(h.logger, r.Context(), w, http.StatusServiceUnavailable, console.CodeServiceOverloaded, "server shutting down")
	return true
}

func (h *eventsHandler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "events.stream")
	if h.rejectIfDraining(w, r) {
		return
	}

	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	subjectKey := fmt.Sprintf("%s:%d", p.ActorKind, p.ActorID)
	release, allowed := h.tracker.acquire(subjectKey)
	if !allowed {
		h.metrics.connectionsTotal.WithLabelValues("rejected_limit").Inc()
		logx.SetRateLimited(r.Context(), sseRetryAfterSeconds)
		w.Header().Set("Retry-After", sseRetryAfterHeader)
		httpx.WriteError(h.logger, r.Context(), w, http.StatusTooManyRequests, console.CodeRateLimitExceeded, "too many concurrent event streams")
		return
	}
	defer release()

	subCtx, subCancel := context.WithTimeout(r.Context(), h.opts.SubscribeTimeout)
	sub, err := h.sub.Subscribe(subCtx, p.Tenant.ID)
	subCancel()
	if err != nil {
		if httpx.IsClientGone(h.logger, r) || errors.Is(r.Context().Err(), context.Canceled) {
			return
		}
		h.metrics.connectionsTotal.WithLabelValues("rejected_broker").Inc()
		w.Header().Set("Retry-After", sseRetryAfterHeader)
		console.WriteMappedError(h.logger, w, r, "subscribe tenant events",
			httpx.NewAPIError(http.StatusServiceUnavailable, console.CodeServiceOverloaded, "event stream temporarily unavailable").WithCause(err))
		return
	}
	defer sub.Close()

	if h.rejectIfDraining(w, r) {
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if r.Method == http.MethodHead {
		return
	}

	h.metrics.connectionsTotal.WithLabelValues("connected").Inc()
	h.metrics.activeConnections.Inc()
	defer h.metrics.activeConnections.Dec()

	closeReason := "closed_client"
	var eventsDelivered int64
	defer func() {
		h.metrics.connectionsTotal.WithLabelValues(closeReason).Inc()
		logx.AddAttrs(r.Context(),
			slog.String("close_reason", closeReason),
			slog.Int64("events_delivered", eventsDelivered),
		)
	}()

	rc := http.NewResponseController(w)
	handshake := fmt.Appendf(nil, "retry: %d\n: connected\n\n", sseRetryMillis)
	if err := writeSSEFrame(rc, w, h.opts.WriteTimeout, handshake); err != nil {
		closeReason = classifySSEWriteError(err)
		return
	}

	if strings.TrimSpace(r.Header.Get("Last-Event-ID")) != "" {
		if err := writeSSEFrame(rc, w, h.opts.WriteTimeout, []byte(sseResyncFramePayload)); err != nil {
			closeReason = classifySSEWriteError(err)
			return
		}
		h.metrics.eventsDelivered.WithLabelValues(sseResyncEventType).Inc()
		eventsDelivered++
	}

	heartbeat := time.NewTicker(h.opts.HeartbeatInterval)
	defer heartbeat.Stop()
	lifetime := time.NewTimer(h.opts.MaxLifetime)
	defer lifetime.Stop()

	for {
		// 优先响应连接退出与慢消费者驱逐，防止通道缓冲中尚有积压时继续调度下发。
		select {
		case <-r.Context().Done():
			closeReason = "closed_client"
			return
		case <-h.shutdownCh:
			closeReason = "closed_shutdown"
			return
		case <-sub.Done():
			closeReason = mapSubCloseReason(sub.CloseReason())
			return
		default:
		}

		select {
		case <-r.Context().Done():
			closeReason = "closed_client"
			return
		case <-h.shutdownCh:
			closeReason = "closed_shutdown"
			return
		case <-sub.Done():
			closeReason = mapSubCloseReason(sub.CloseReason())
			return
		case <-lifetime.C:
			closeReason = "closed_lifetime"
			return
		case <-heartbeat.C:
			if err := writeSSEFrame(rc, w, h.opts.WriteTimeout, []byte(sseHeartbeatFrame)); err != nil {
				closeReason = classifySSEWriteError(err)
				return
			}
		case ev, ok := <-sub.Events():
			if !ok {
				closeReason = mapSubCloseReason(sub.CloseReason())
				return
			}
			if !canReceiveEvent(h.authz, p, ev.Type) {
				continue
			}
			payload, err := json.Marshal(ev)
			if err != nil {
				h.logger.WarnContext(r.Context(), "marshal sse event failed", "event_type", ev.Type, "err", err)
				continue
			}
			frame := formatSSEEventFrame(ev, payload)
			if err := writeSSEFrame(rc, w, h.opts.WriteTimeout, frame); err != nil {
				closeReason = classifySSEWriteError(err)
				return
			}
			h.metrics.eventsDelivered.WithLabelValues(string(ev.Type)).Inc()
			eventsDelivered++
		}
	}
}

func canReceiveEvent(authz console.Authorizer, p identity.Principal, eventType events.EventType) bool {
	switch eventType {
	case events.EventDomainVerified,
		events.EventDomainVerifyFailed,
		events.EventLinkRiskBanned,
		events.EventLinkRiskPassed,
		events.EventLinkBulkImportProgress,
		events.EventLinkBulkImportCompleted,
		events.EventLinkBulkImportFailed:
		return true
	case events.EventWebhookDeliverySucceeded, events.EventWebhookDeliveryFailed, events.EventWebhookAutoDisabled:
		return p.ActorKind == identity.ActorUser && authz != nil && authz.Can(p, identity.PermWebhooksRead)
	default:
		return false
	}
}

func writeSSEFrame(rc *http.ResponseController, w http.ResponseWriter, writeTimeout time.Duration, payload []byte) error {
	if writeTimeout > 0 {
		if err := rc.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
	}
	if _, err := w.Write(payload); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	if writeTimeout > 0 {
		if err := rc.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
	}
	return nil
}

func formatSSEEventFrame(ev events.Event, payload []byte) []byte {
	var b strings.Builder
	if id := sanitizeSSEField(ev.ID); id != "" {
		b.WriteString("id: ")
		b.WriteString(id)
		b.WriteByte('\n')
	}
	b.WriteString("event: ")
	b.WriteString(sanitizeSSEField(string(ev.Type)))
	b.WriteByte('\n')
	b.WriteString("data: ")
	b.Write(payload)
	b.WriteString("\n\n")
	return []byte(b.String())
}

var sseFieldSanitizer = strings.NewReplacer("\r", "", "\n", "")

func sanitizeSSEField(raw string) string {
	return sseFieldSanitizer.Replace(raw)
}

func classifySSEWriteError(err error) string {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "closed_write_timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "closed_write_timeout"
	}
	return "closed_client"
}

func mapSubCloseReason(reason string) string {
	if reason == events.ReasonSlowConsumer {
		return "closed_slow_consumer"
	}
	return "closed_broker"
}
