package events

import (
	"context"
	"time"
)

// MemoryOptions 配置进程内事件总线（用于单测和 OpenAPI 合约验证）。
type MemoryOptions struct {
	BufferSize int
	Metrics    *Metrics
}

/*
MemoryBroker 是基于内存广播的事件总线实现，同时满足 Publisher 与 Subscriber。
行为与 RedisBroker 对齐：按租户隔离通道、对慢消费者满缓冲自动驱逐、Close 后拒绝新订阅。
*/
type MemoryBroker struct {
	hub     *tenantHub
	metrics *Metrics
}

// NewMemoryBroker 构造默认配置的内存事件总线。
func NewMemoryBroker() *MemoryBroker {
	return NewMemoryBrokerWithOptions(MemoryOptions{})
}

// NewMemoryBrokerWithOptions 构造带自定义缓冲与指标的内存事件总线。
func NewMemoryBrokerWithOptions(opts MemoryOptions) *MemoryBroker {
	m := opts.Metrics
	if m == nil {
		m = NewMetrics(nil)
	}
	return &MemoryBroker{
		hub:     newTenantHub(opts.BufferSize, m),
		metrics: m,
	}
}

// Publish 校验事件并将副本投递到对应租户全部活跃订阅者。
func (b *MemoryBroker) Publish(ctx context.Context, ev Event) error {
	start := time.Now()
	prepared, err := prepareEvent(ev)
	if err != nil {
		b.metrics.recordPublish(ev.Type, false, time.Since(start))
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		b.metrics.recordPublish(prepared.Type, false, time.Since(start))
		return ctx.Err()
	}
	b.hub.dispatch(prepared.TenantID, prepared)
	b.metrics.recordPublish(prepared.Type, true, time.Since(start))
	return nil
}

// Subscribe 订阅指定租户的实时事件；总线已关闭时返回 ErrBrokerClosed。
func (b *MemoryBroker) Subscribe(ctx context.Context, tenantID int64) (Subscription, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	sub, _, err := b.hub.add(tenantID, nil)
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// Close 关闭全部活跃订阅并阻止后续新订阅。
func (b *MemoryBroker) Close() error {
	b.hub.closeAll(ReasonBrokerClosed, true)
	return nil
}
