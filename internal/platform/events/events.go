/*
Package events 提供管理台跨副本异步事件通知总线：

核心定位是轻量 Notify-then-Fetch 信号通道，不持久化事件流，数据库业务表仍是唯一事实来源。
本包保持零内部包依赖（仅依赖标准库、go-redis 与 Prometheus），避免数据面（redirector）误引入。
*/
package events

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	channelPrefix         = "tenant:"
	channelSuffix         = ":events"
	defaultPublishTimeout = 1 * time.Second
)

// EventType 定义闭环推送支持的事件类型。
type EventType string

const (
	EventDomainVerified           EventType = "domain.verified"
	EventDomainVerifyFailed       EventType = "domain.verify_failed"
	EventLinkRiskBanned           EventType = "link.risk_scan.banned"
	EventLinkRiskPassed           EventType = "link.risk_scan.passed"
	EventLinkBulkImportProgress   EventType = "link.bulk_import.progress"
	EventLinkBulkImportCompleted  EventType = "link.bulk_import.completed"
	EventLinkBulkImportFailed     EventType = "link.bulk_import.failed"
	EventWebhookDeliverySucceeded EventType = "webhook.delivery.succeeded"
	EventWebhookDeliveryFailed    EventType = "webhook.delivery.failed"
	EventWebhookAutoDisabled      EventType = "webhook.auto_disabled"
)

// AllEventTypes 返回全部合法事件类型（固定升序，供 OpenAPI 契约测试双向校验）。
func AllEventTypes() []EventType {
	return []EventType{
		EventDomainVerified,
		EventDomainVerifyFailed,
		EventLinkBulkImportCompleted,
		EventLinkBulkImportFailed,
		EventLinkBulkImportProgress,
		EventLinkRiskBanned,
		EventLinkRiskPassed,
		EventWebhookAutoDisabled,
		EventWebhookDeliveryFailed,
		EventWebhookDeliverySucceeded,
	}
}

// ResourceType 定义事件关联的资源类型。
type ResourceType string

const (
	ResourceDomain    ResourceType = "domain"
	ResourceLink      ResourceType = "link"
	ResourceImportJob ResourceType = "import_job"
	ResourceWebhook   ResourceType = "webhook"
)

// AllResourceTypes 返回全部合法资源类型（固定升序，供 OpenAPI 契约测试双向校验）。
func AllResourceTypes() []ResourceType {
	return []ResourceType{
		ResourceDomain,
		ResourceImportJob,
		ResourceLink,
		ResourceWebhook,
	}
}

// 订阅关闭原因常量，供 SSE 断连分类与可观测性指标使用。
const (
	ReasonClosed          = "closed"
	ReasonSlowConsumer    = "slow_consumer"
	ReasonBrokerClosed    = "broker_closed"
	ReasonBrokerReconnect = "broker_reconnect"
)

// ErrBrokerClosed 表示事件总线已经关闭，不再接受新订阅。
var ErrBrokerClosed = errors.New("events: broker closed")

// Event 描述一条跨副本通知事件；TenantID 只用于路由分桶，不序列化进客户端载荷。
type Event struct {
	ID           string         `json:"id"`
	Type         EventType      `json:"type"`
	TenantID     int64          `json:"-"`
	ResourceType ResourceType   `json:"resource_type"`
	ResourceID   string         `json:"resource_id"`
	Summary      string         `json:"summary"`
	OccurredAt   time.Time      `json:"occurred_at"`
	Data         map[string]any `json:"data,omitempty"`
}

// Channel 返回租户在 Redis Pub/Sub 中的唯一通道名：tenant:<id>:events。
func Channel(tenantID int64) string {
	return channelPrefix + strconv.FormatInt(tenantID, 10) + channelSuffix
}

func parseTenantChannel(ch string) (int64, bool) {
	if !strings.HasPrefix(ch, channelPrefix) || !strings.HasSuffix(ch, channelSuffix) {
		return 0, false
	}
	rawID := strings.TrimSuffix(strings.TrimPrefix(ch, channelPrefix), channelSuffix)
	if rawID == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func prepareEvent(ev Event) (Event, error) {
	if ev.TenantID <= 0 {
		return Event{}, errors.New("events: tenant_id must be positive")
	}
	if ev.Type == "" {
		return Event{}, errors.New("events: type is required")
	}
	if ev.ResourceType == "" {
		return Event{}, errors.New("events: resource_type is required")
	}
	if ev.ResourceID == "" {
		return Event{}, errors.New("events: resource_id is required")
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now().UTC()
	} else {
		ev.OccurredAt = ev.OccurredAt.UTC()
	}
	if ev.ID == "" {
		ev.ID = newEventID(ev.OccurredAt)
	}
	if ev.Data != nil {
		ev.Data = maps.Clone(ev.Data)
	}
	return ev, nil
}

func newEventID(ts time.Time) string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%d-0", ts.UnixMilli())
	}
	return fmt.Sprintf("%d-%s", ts.UnixMilli(), hex.EncodeToString(buf[:]))
}

// Publisher 向指定租户推送一条轻量实时事件。
type Publisher interface {
	Publish(ctx context.Context, ev Event) error
}

// Subscription 表示单个租户的实时事件消费句柄；调用方消费完毕必须调用 Close 释放资源。
type Subscription interface {
	Events() <-chan Event
	Done() <-chan struct{}
	CloseReason() string
	Close()
}

// Subscriber 为管理进程长连接提供按租户订阅实时事件的能力。
type Subscriber interface {
	Subscribe(ctx context.Context, tenantID int64) (Subscription, error)
}

// NoopPublisher 在极简无 Redis 模式或未装配事件总线时安全吞掉发布请求。
type NoopPublisher struct{}

// Publish 实现 Publisher，空实现直接返回 nil。
func (NoopPublisher) Publish(context.Context, Event) error {
	return nil
}

/*
PublishBestEffort 在核心数据库状态落库后以独立短超时尽最大努力发布通知事件：
Redis 异常或不可用只记录 Warn 日志，绝不回传错误阻断后台任务或主请求。
*/
func PublishBestEffort(ctx context.Context, pub Publisher, logger *slog.Logger, ev Event) {
	if pub == nil {
		return
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	pubCtx, cancel := context.WithTimeout(baseCtx, defaultPublishTimeout)
	defer cancel()

	if err := pub.Publish(pubCtx, ev); err != nil && logger != nil {
		logger.WarnContext(baseCtx, "publish tenant event failed",
			"event_type", ev.Type,
			"resource_type", ev.ResourceType,
			"resource_id", ev.ResourceID,
			"err", err,
		)
	}
}

// Metrics 暴露事件总线的发布与丢弃观测指标（仅使用低基数标签，严禁引入 tenant_id）。
type Metrics struct {
	publishedTotal  *prometheus.CounterVec
	publishDuration *prometheus.HistogramVec
	droppedTotal    *prometheus.CounterVec
}

// NewMetrics 构造事件总线 Prometheus 指标；registry 非 nil 时自动注册。
func NewMetrics(registry *prometheus.Registry) *Metrics {
	m := &Metrics{
		publishedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ori_events_published_total",
			Help: "Total number of tenant notification events published by event_type and result.",
		}, []string{"event_type", "result"}),
		publishDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "ori_events_publish_duration_seconds",
			Help:    "Duration of publishing a tenant event to the broker.",
			Buckets: prometheus.ExponentialBuckets(0.0005, 2, 12),
		}, []string{"event_type"}),
		droppedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "ori_events_dropped_total",
			Help: "Total number of tenant events dropped by event_type and reason.",
		}, []string{"event_type", "reason"}),
	}
	for _, evType := range AllEventTypes() {
		m.droppedTotal.WithLabelValues(string(evType), ReasonSlowConsumer)
	}
	m.droppedTotal.WithLabelValues("unknown", "invalid_channel")
	m.droppedTotal.WithLabelValues("unknown", "decode_error")
	if registry != nil {
		registry.MustRegister(m.publishedTotal, m.publishDuration, m.droppedTotal)
	}
	return m
}

func (m *Metrics) recordPublish(eventType EventType, ok bool, dur time.Duration) {
	if m == nil {
		return
	}
	evLabel := string(eventType)
	if evLabel == "" {
		evLabel = "unknown"
	}
	result := "ok"
	if !ok {
		result = "error"
	}
	m.publishedTotal.WithLabelValues(evLabel, result).Inc()
	m.publishDuration.WithLabelValues(evLabel).Observe(dur.Seconds())
}

func (m *Metrics) recordDrop(eventType EventType, reason string) {
	if m == nil {
		return
	}
	evLabel := string(eventType)
	if evLabel == "" {
		evLabel = "unknown"
	}
	if reason == "" {
		reason = "unknown"
	}
	m.droppedTotal.WithLabelValues(evLabel, reason).Inc()
}
