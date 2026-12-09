/*
Package clickkafka 提供轻量级 Kafka 点击事件生产者与编解码契约。

本包仅依赖 internal/analytics/click、franz-go、Prometheus 与标准库，
零 PostgreSQL / ClickHouse / console 依赖，确保 cmd/redirector 保持极轻依赖边界。
*/
package clickkafka

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"

	"ori/internal/analytics/click"
)

const (
	producedMetricName = "ori_olap_kafka_produced_total"
	resultSuccess      = "success"
	resultError        = "error"
)

/*
ClickEvent 是写入 Kafka 与消费端解码共用的紧凑 JSON 载荷（单一事实来源）。
时间戳以 UTC 毫秒整数编码，访客哈希以 32 字符小写十六进制编码，避免 base64 与 RFC3339 体积膨胀。
*/
type ClickEvent struct {
	TenantID       int64  `json:"tenant_id"`
	LinkID         int64  `json:"link_id"`
	AtUnixMs       int64  `json:"at_unix_ms"`
	IsBot          bool   `json:"is_bot,omitempty"`
	Referrer       string `json:"referrer,omitempty"`
	Device         string `json:"device,omitempty"`
	OS             string `json:"os,omitempty"`
	Browser        string `json:"browser,omitempty"`
	Country        string `json:"country,omitempty"`
	Trigger        string `json:"trigger,omitempty"`
	VisitorHashHex string `json:"visitor_hash_hex,omitempty"`
}

// EncodeClick 将一次 click.Click 编码为紧凑 JSON 字节流。
func EncodeClick(c click.Click) ([]byte, error) {
	if c.TenantID <= 0 {
		return nil, errors.New("encode click: tenant_id must be positive")
	}
	if c.LinkID <= 0 {
		return nil, errors.New("encode click: link_id must be positive")
	}
	at := c.At.UTC()
	if at.IsZero() {
		at = time.Now().UTC()
	}

	ev := ClickEvent{
		TenantID: c.TenantID,
		LinkID:   c.LinkID,
		AtUnixMs: at.UnixMilli(),
		IsBot:    c.IsBot,
	}
	if c.IsBot {
		ev.Device = click.DeviceBot
	} else {
		ev.Referrer = c.Referrer
		ev.Device = c.Device
		ev.OS = c.OS
		ev.Browser = c.Browser
		ev.Country = c.Country
		ev.Trigger = c.Trigger
		if len(c.VisitorHash) != 0 {
			if len(c.VisitorHash) != click.VisitorHashBytes {
				return nil, fmt.Errorf("encode click: invalid visitor_hash length %d", len(c.VisitorHash))
			}
			ev.VisitorHashHex = hex.EncodeToString(c.VisitorHash)
		}
	}
	return json.Marshal(ev)
}

// DecodeClick 将 Kafka 消息载荷反序列化并校验为 click.Click；畸形载荷返回错误供消费端隔离跳过。
func DecodeClick(data []byte) (click.Click, error) {
	if len(data) == 0 {
		return click.Click{}, errors.New("decode click: empty payload")
	}
	var ev ClickEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return click.Click{}, fmt.Errorf("decode click: %w", err)
	}
	if ev.TenantID <= 0 {
		return click.Click{}, errors.New("decode click: tenant_id must be positive")
	}
	if ev.LinkID <= 0 {
		return click.Click{}, errors.New("decode click: link_id must be positive")
	}
	if ev.AtUnixMs <= 0 {
		return click.Click{}, errors.New("decode click: at_unix_ms must be positive")
	}

	c := click.Click{
		TenantID: ev.TenantID,
		LinkID:   ev.LinkID,
		At:       time.UnixMilli(ev.AtUnixMs).UTC(),
		IsBot:    ev.IsBot,
	}
	if ev.IsBot {
		// Bot 流量仅保留 device=bot，丢弃可能携带的人类维度与访客哈希，维持与 click.NewClick 一致的口径。
		c.Device = click.DeviceBot
		return c, nil
	}

	c.Referrer = ev.Referrer
	c.Device = ev.Device
	c.OS = ev.OS
	c.Browser = ev.Browser
	c.Country = ev.Country
	c.Trigger = ev.Trigger
	if ev.VisitorHashHex != "" {
		raw, err := hex.DecodeString(ev.VisitorHashHex)
		if err != nil {
			return click.Click{}, fmt.Errorf("decode click: invalid visitor_hash_hex: %w", err)
		}
		if len(raw) != click.VisitorHashBytes {
			return click.Click{}, fmt.Errorf("decode click: visitor_hash_hex decoded %d bytes, want %d", len(raw), click.VisitorHashBytes)
		}
		c.VisitorHash = raw
	}
	return c, nil
}

type kafkaClient interface {
	ProduceSync(ctx context.Context, rs ...*kgo.Record) kgo.ProduceResults
	Ping(ctx context.Context) error
	Close()
}

// ProducerOptions 配置 Kafka 点击生产者。
type ProducerOptions struct {
	Brokers         []string
	Topic           string
	DeliveryTimeout time.Duration // 单批 Kafka 写入超时；<= 0 时默认与 click.DefaultWriteTimeout 对齐
	Logger          *slog.Logger
	Registry        prometheus.Registerer
}

/*
Producer 实现 click.Store，将点击批次同步落盘至标准 Kafka 协议 Broker。

click.Recorder 本身已是分片异步后台协程，这里故意使用 ProduceSync 等待 Broker 确认：
这样 ori_clicks_written_total 与 ori_olap_kafka_produced_total 真实反映 Kafka 写入成败，
且停机排空阶段不会在未确认时提前关闭连接。
*/
type Producer struct {
	client    kafkaClient
	topic     string
	logger    *slog.Logger
	produced  *prometheus.CounterVec
	closeOnce sync.Once
}

func producerClientOpts(opts ProducerOptions) []kgo.Opt {
	deliveryTimeout := opts.DeliveryTimeout
	if deliveryTimeout <= 0 {
		deliveryTimeout = click.DefaultWriteTimeout
	}
	return []kgo.Opt{
		kgo.SeedBrokers(opts.Brokers...),
		kgo.DefaultProduceTopic(opts.Topic),
		kgo.AllowAutoTopicCreation(),
		kgo.ProducerBatchCompression(kgo.Lz4Compression(), kgo.NoCompression()),
		// 点击分析链路按 At-Least-Once 投递设计；关闭幂等写并设 RecordDeliveryTimeout，
		// 否则 franz-go 默认 allowIdempotentProduceCancellation=false 会忽略 ProduceSync 的 ctx 取消，
		// 在 Broker 抖动或停机排空期间永久卡死 click.Recorder.Close()（先于 Producer.Close() 执行）。
		kgo.DisableIdempotentWrite(),
		kgo.RecordDeliveryTimeout(deliveryTimeout),
	}
}

// NewProducer 建立 Kafka 客户端连接、执行启动期 fail-fast Ping 并注册指标。
func NewProducer(ctx context.Context, opts ProducerOptions) (*Producer, error) {
	if len(opts.Brokers) == 0 {
		return nil, errors.New("clickkafka: brokers must not be empty")
	}
	if opts.Topic == "" {
		return nil, errors.New("clickkafka: topic must not be empty")
	}
	cl, err := kgo.NewClient(producerClientOpts(opts)...)
	if err != nil {
		return nil, fmt.Errorf("clickkafka: init client: %w", err)
	}
	if err := cl.Ping(ctx); err != nil {
		cl.Close()
		return nil, fmt.Errorf("clickkafka: ping broker: %w", err)
	}
	return newProducerWithClient(cl, opts.Topic, opts.Logger, opts.Registry), nil
}

func newProducerWithClient(client kafkaClient, topic string, logger *slog.Logger, registry prometheus.Registerer) *Producer {
	produced := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: producedMetricName,
		Help: "Click events produced to Kafka by result.",
	}, []string{"result"})
	produced.WithLabelValues(resultSuccess)
	produced.WithLabelValues(resultError)
	if registry != nil {
		registry.MustRegister(produced)
	}
	return &Producer{
		client:   client,
		topic:    topic,
		logger:   logger,
		produced: produced,
	}
}

// Ping 检查与 Kafka Broker 的连通性。
func (p *Producer) Ping(ctx context.Context) error {
	return p.client.Ping(ctx)
}

// Close 优雅关闭底层 Kafka 客户端连接（幂等安全）。
func (p *Producer) Close() {
	p.closeOnce.Do(func() {
		p.client.Close()
	})
}

/*
RecordClicks 实现 click.Store 接口：以 link_id 字符串作为 Record Key 保证同一短链有序路由到同一分区，
经 ProduceSync 同步确认整批落盘。
*/
func (p *Producer) RecordClicks(ctx context.Context, clicks []click.Click) error {
	if len(clicks) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		p.produced.WithLabelValues(resultError).Add(float64(len(clicks)))
		return fmt.Errorf("clickkafka: produce clicks: %w", err)
	}

	records := make([]*kgo.Record, 0, len(clicks))
	var keyBuf [24]byte
	for _, c := range clicks {
		payload, err := EncodeClick(c)
		if err != nil {
			p.produced.WithLabelValues(resultError).Add(float64(len(clicks)))
			return fmt.Errorf("clickkafka: %w", err)
		}
		keyBytes := strconv.AppendInt(keyBuf[:0], c.LinkID, 10)
		key := make([]byte, len(keyBytes))
		copy(key, keyBytes)
		records = append(records, &kgo.Record{
			Topic: p.topic,
			Key:   key,
			Value: payload,
		})
	}

	results := p.client.ProduceSync(ctx, records...)
	var okCount, errCount int
	var firstErr error
	for _, r := range results {
		if r.Err != nil {
			errCount++
			if firstErr == nil {
				firstErr = r.Err
			}
			continue
		}
		okCount++
	}
	if okCount > 0 {
		p.produced.WithLabelValues(resultSuccess).Add(float64(okCount))
	}
	if errCount > 0 {
		p.produced.WithLabelValues(resultError).Add(float64(errCount))
	}
	if firstErr != nil {
		return fmt.Errorf("clickkafka: produce clicks: %w", firstErr)
	}
	return nil
}

// 编译期断言 Producer 实现 click.Store。
var _ click.Store = (*Producer)(nil)
