package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

const (
	defaultSubscribeDialTimeout   = 2 * time.Second
	defaultUnsubscribeTimeout     = 1 * time.Second
	defaultPubSubIdlePingInterval = 30 * time.Second
	defaultPubSubPongTimeout      = 5 * time.Second
	reconnectInitialBackoff       = 200 * time.Millisecond
	reconnectMaxBackoff           = 5 * time.Second
	pubsubWarnThrottleInterval    = 10 * time.Second
)

// events 保持零内部包依赖以符合数据面隔离边界，此处内联单协程时间窗节流器，避免 Redis 故障时刷屏。
type intervalThrottle struct {
	interval   time.Duration
	last       time.Time
	suppressed int64
}

func (t *intervalThrottle) allow(now time.Time) (bool, int64) {
	if t.interval <= 0 || t.last.IsZero() || now.Sub(t.last) >= t.interval {
		sup := t.suppressed
		t.suppressed = 0
		t.last = now
		return true, sup
	}
	t.suppressed++
	return false, 0
}

func nextReconnectBackoff(cur time.Duration) time.Duration {
	if cur <= 0 {
		return reconnectInitialBackoff
	}
	return min(cur*2, reconnectMaxBackoff)
}

/*
RedisPublisher 向 Redis Pub/Sub 通道（tenant:<id>:events）发布轻量通知事件，供 console worker 使用。
自身不维护长连接或后台协程，调用方关闭底层 *redis.Client 即可。
*/
type RedisPublisher struct {
	rdb     redis.UniversalClient
	metrics *Metrics
}

// NewRedisPublisher 构造 Redis 事件发布器；registry 非 nil 时注册发布观测指标。
func NewRedisPublisher(rdb redis.UniversalClient, registry *prometheus.Registry) *RedisPublisher {
	return newRedisPublisherWithMetrics(rdb, NewMetrics(registry))
}

func newRedisPublisherWithMetrics(rdb redis.UniversalClient, metrics *Metrics) *RedisPublisher {
	if metrics == nil {
		metrics = NewMetrics(nil)
	}
	return &RedisPublisher{
		rdb:     rdb,
		metrics: metrics,
	}
}

// Publish 序列化事件并发送至租户对应的 Redis Pub/Sub 通道。
func (p *RedisPublisher) Publish(ctx context.Context, ev Event) error {
	start := time.Now()
	if p == nil || p.rdb == nil {
		return errors.New("events: redis publisher client is nil")
	}
	prepared, err := prepareEvent(ev)
	if err != nil {
		p.metrics.recordPublish(ev.Type, false, time.Since(start))
		return err
	}
	payload, err := json.Marshal(prepared)
	if err != nil {
		p.metrics.recordPublish(prepared.Type, false, time.Since(start))
		return fmt.Errorf("marshal event: %w", err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := p.rdb.Publish(ctx, Channel(prepared.TenantID), payload).Err(); err != nil {
		p.metrics.recordPublish(prepared.Type, false, time.Since(start))
		return fmt.Errorf("redis publish %s: %w", Channel(prepared.TenantID), err)
	}
	p.metrics.recordPublish(prepared.Type, true, time.Since(start))
	return nil
}

// RedisBrokerOptions 配置跨副本 Redis 事件总线。
type RedisBrokerOptions struct {
	BufferSize       int
	Logger           *slog.Logger
	Registry         *prometheus.Registry
	IdlePingInterval time.Duration
	PongTimeout      time.Duration
}

type pendingSub struct {
	once  sync.Once
	ready chan struct{}
	err   error
}

func newPendingSub() *pendingSub {
	return &pendingSub{ready: make(chan struct{})}
}

func (p *pendingSub) resolve(err error) {
	p.once.Do(func() {
		p.err = err
		close(p.ready)
	})
}

/*
RedisBroker 在单个进程内复用唯一一条 *redis.PubSub 连接承接全部 SSE 租户订阅：
  - 仅在存在活跃订阅者时按需建连，按租户引用计数发 SUBSCRIBE / UNSUBSCRIBE；
  - 单个后台读循环非阻塞扇出至本地 tenantHub，慢消费者满缓冲立即驱逐，绝不反压全局 Pub/Sub；
  - Redis 读循环异常断连时主动关闭现存本地订阅（ReasonBrokerReconnect），迫使 SSE 客户端携带 Last-Event-ID 重连触发 resync。
*/
type RedisBroker struct {
	rdb              *redis.Client
	publisher        *RedisPublisher
	hub              *tenantHub
	metrics          *Metrics
	logger           *slog.Logger
	idlePingInterval time.Duration
	pongTimeout      time.Duration

	rootCtx    context.Context
	rootCancel context.CancelFunc
	wakeCh     chan struct{}
	wg         sync.WaitGroup

	subMu     sync.Mutex
	closed    bool
	ps        *redis.PubSub
	desired   map[string]bool
	confirmed map[string]bool
	waiters   map[string]*pendingSub
}

// NewRedisBroker 构造并启动单副本共享 Pub/Sub 监听循环；进程退出时必须调用 Close。
func NewRedisBroker(rdb *redis.Client, opts RedisBrokerOptions) *RedisBroker {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	idlePing := opts.IdlePingInterval
	if idlePing <= 0 {
		idlePing = defaultPubSubIdlePingInterval
	}
	pongTimeout := opts.PongTimeout
	if pongTimeout <= 0 {
		pongTimeout = defaultPubSubPongTimeout
	}
	m := NewMetrics(opts.Registry)
	rootCtx, rootCancel := context.WithCancel(context.Background())
	b := &RedisBroker{
		rdb:              rdb,
		publisher:        newRedisPublisherWithMetrics(rdb, m),
		hub:              newTenantHub(opts.BufferSize, m),
		metrics:          m,
		logger:           logger,
		idlePingInterval: idlePing,
		pongTimeout:      pongTimeout,
		rootCtx:          rootCtx,
		rootCancel:       rootCancel,
		wakeCh:           make(chan struct{}, 1),
		desired:          make(map[string]bool),
		confirmed:        make(map[string]bool),
		waiters:          make(map[string]*pendingSub),
	}
	b.wg.Add(1)
	go b.runLoop()
	return b
}

// Publish 满足 Publisher 接口，委托内部的 RedisPublisher 发布事件。
func (b *RedisBroker) Publish(ctx context.Context, ev Event) error {
	if b == nil || b.publisher == nil {
		return errors.New("events: redis broker is nil")
	}
	return b.publisher.Publish(ctx, ev)
}

/*
Subscribe 注册租户实时订阅，并阻塞等待 Redis 返回对应通道的 SUBSCRIBE 确认（或等待 ctx 超时/取消）。
若同租户已有本地订阅确认，立即挂载新订阅者并跳过重复的 Redis SUBSCRIBE 命令。
*/
func (b *RedisBroker) Subscribe(ctx context.Context, tenantID int64) (Subscription, error) {
	if b == nil || b.rdb == nil {
		return nil, errors.New("events: redis broker is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ch := Channel(tenantID)
	var (
		sub     *hubSubscription
		waiter  *pendingSub
		sendCmd bool
		ps      *redis.PubSub
	)

	b.subMu.Lock()
	if b.closed {
		b.subMu.Unlock()
		return nil, ErrBrokerClosed
	}
	var err error
	sub, _, err = b.hub.add(tenantID, b.onTenantEmpty)
	if err != nil {
		b.subMu.Unlock()
		return nil, err
	}
	b.desired[ch] = true
	if !b.confirmed[ch] {
		waiter = b.waiters[ch]
		if waiter == nil {
			waiter = newPendingSub()
			b.waiters[ch] = waiter
			ps = b.ps
			if ps != nil {
				sendCmd = true
			}
		}
	}
	b.subMu.Unlock()

	b.notifyWake()

	if waiter == nil {
		return sub, nil
	}

	if sendCmd {
		subCmdCtx, cancel := context.WithTimeout(b.rootCtx, defaultSubscribeDialTimeout)
		err := ps.Subscribe(subCmdCtx, ch)
		cancel()
		if err != nil {
			b.subMu.Lock()
			if b.waiters[ch] == waiter {
				delete(b.waiters, ch)
			}
			b.subMu.Unlock()
			waiter.resolve(err)
			sub.Close()
			return nil, err
		}
	}

	select {
	case <-waiter.ready:
		if waiter.err != nil {
			sub.Close()
			return nil, waiter.err
		}
		return sub, nil
	case <-ctx.Done():
		sub.Close()
		return nil, ctx.Err()
	case <-b.rootCtx.Done():
		sub.Close()
		return nil, ErrBrokerClosed
	}
}

func (b *RedisBroker) notifyWake() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *RedisBroker) onTenantEmpty(tenantID int64) {
	ch := Channel(tenantID)

	b.subMu.Lock()
	// 加锁后二次复核，消除 hub.remove 与并发 Subscribe 之间的退订竞态。
	if b.closed || b.hub.count(tenantID) > 0 {
		b.subMu.Unlock()
		return
	}
	delete(b.desired, ch)
	delete(b.confirmed, ch)
	if w := b.waiters[ch]; w != nil {
		delete(b.waiters, ch)
		w.resolve(context.Canceled)
	}
	ps := b.ps
	b.subMu.Unlock()

	if ps != nil {
		unsubCtx, cancel := context.WithTimeout(b.rootCtx, defaultUnsubscribeTimeout)
		_ = ps.Unsubscribe(unsubCtx, ch)
		cancel()
	}
}

func (b *RedisBroker) runLoop() {
	defer b.wg.Done()

	var (
		backoff      time.Duration
		warnThrottle = intervalThrottle{interval: pubsubWarnThrottleInterval}
	)

	waitBackoff := func(msg string, err error) bool {
		backoff = nextReconnectBackoff(backoff)
		if allowed, suppressed := warnThrottle.allow(time.Now()); allowed {
			attrs := []any{"err", err, "backoff", backoff}
			if suppressed > 0 {
				attrs = append(attrs, "suppressed", suppressed)
			}
			b.logger.Warn(msg, attrs...)
		}
		timer := time.NewTimer(backoff)
		defer timer.Stop()
		select {
		case <-b.rootCtx.Done():
			return false
		case <-timer.C:
			return true
		}
	}

	awaitingPong := false
	for {
		ps, dialOp, ok, dialErr := b.ensurePubSub()
		if !ok {
			return
		}
		if dialErr != nil {
			awaitingPong = false
			if !waitBackoff(dialOp, dialErr) {
				return
			}
			continue
		}
		if ps == nil {
			awaitingPong = false
			select {
			case <-b.rootCtx.Done():
				return
			case <-b.wakeCh:
				continue
			}
		}

		waitTimeout := b.idlePingInterval
		if awaitingPong {
			waitTimeout = b.pongTimeout
		}
		// 用 ReceiveTimeout 代替 context.WithTimeout：go-redis 遇到 DeadlineExceeded 会直接把连接标坏销毁，
		// 而 ReceiveTimeout 会在网络超时后保持连接可读，便于发起主动 PING/PONG 探活半开死连接。
		msg, err := ps.ReceiveTimeout(b.rootCtx, waitTimeout)
		if err != nil {
			if b.rootCtx.Err() != nil {
				return
			}
			if isNetTimeout(err) {
				if awaitingPong {
					awaitingPong = false
					pongErr := fmt.Errorf("redis pubsub pong timeout after %s", b.pongTimeout)
					b.resetSession(ps, pongErr)
					if !waitBackoff("redis pubsub pong timeout; closing active sse streams for resync", pongErr) {
						return
					}
					continue
				}
				pingCtx, pingCancel := context.WithTimeout(b.rootCtx, b.pongTimeout)
				pingErr := ps.Ping(pingCtx)
				pingCancel()
				if pingErr != nil {
					if b.rootCtx.Err() != nil {
						return
					}
					b.resetSession(ps, pingErr)
					if !waitBackoff("redis pubsub ping failed; closing active sse streams for resync", pingErr) {
						return
					}
					continue
				}
				awaitingPong = true
				continue
			}
			awaitingPong = false
			b.resetSession(ps, err)
			if !waitBackoff("redis pubsub receive failed; closing active sse streams for resync", err) {
				return
			}
			continue
		}
		backoff = 0
		awaitingPong = false

		switch v := msg.(type) {
		case *redis.Subscription:
			if subErr := b.handleSubscriptionMsg(ps, v); subErr != nil {
				if b.rootCtx.Err() != nil {
					return
				}
				b.resetSession(ps, subErr)
				if !waitBackoff("redis pubsub subscription sync failed; closing active sse streams for resync", subErr) {
					return
				}
			}
		case *redis.Message:
			b.handleDataMsg(v)
		case *redis.Pong:
			// PING 探活收到 PONG，awaitingPong 已在上方复位。
		}
	}
}

func isNetTimeout(err error) bool {
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

func (b *RedisBroker) ensurePubSub() (*redis.PubSub, string, bool, error) {
	b.subMu.Lock()
	if b.closed {
		b.subMu.Unlock()
		return nil, "", false, nil
	}
	if b.ps != nil {
		ps := b.ps
		b.subMu.Unlock()
		return ps, "", true, nil
	}
	channels := make([]string, 0, len(b.desired))
	for ch, want := range b.desired {
		if want {
			channels = append(channels, ch)
		}
	}
	b.subMu.Unlock()

	if len(channels) == 0 {
		return nil, "", true, nil
	}

	dialCtx, cancel := context.WithTimeout(b.rootCtx, defaultSubscribeDialTimeout)
	ps := b.rdb.Subscribe(dialCtx, channels...)
	// 读超时/鉴权异常会在首次 Receive 或 Ping 上暴露；先用 Ping 确保连接建联或及时 fail-fast。
	err := ps.Ping(dialCtx)
	cancel()
	if err != nil {
		_ = ps.Close()
		if rootErr := b.rootCtx.Err(); rootErr != nil {
			return nil, "", false, rootErr
		}
		b.resetSession(nil, err)
		return nil, "redis pubsub dial failed", true, err
	}

	b.subMu.Lock()
	if b.closed {
		b.subMu.Unlock()
		_ = ps.Close()
		return nil, "", false, nil
	}
	b.ps = ps
	var extra []string
	initial := make(map[string]struct{}, len(channels))
	for _, ch := range channels {
		initial[ch] = struct{}{}
	}
	for ch, want := range b.desired {
		if want {
			if _, seen := initial[ch]; !seen {
				extra = append(extra, ch)
			}
		}
	}
	b.subMu.Unlock()

	if len(extra) > 0 {
		subCtx, subCancel := context.WithTimeout(b.rootCtx, defaultSubscribeDialTimeout)
		err := ps.Subscribe(subCtx, extra...)
		subCancel()
		if err != nil {
			if rootErr := b.rootCtx.Err(); rootErr != nil {
				return nil, "", false, rootErr
			}
			b.resetSession(ps, err)
			return nil, "redis pubsub subscribe extra channels failed", true, err
		}
	}
	return ps, "", true, nil
}

func (b *RedisBroker) handleSubscriptionMsg(ps *redis.PubSub, msg *redis.Subscription) error {
	switch msg.Kind {
	case "subscribe":
		var needUnsub bool
		b.subMu.Lock()
		if b.ps == ps {
			if b.desired[msg.Channel] {
				b.confirmed[msg.Channel] = true
				if w := b.waiters[msg.Channel]; w != nil {
					delete(b.waiters, msg.Channel)
					w.resolve(nil)
				}
			} else {
				needUnsub = true
			}
		}
		b.subMu.Unlock()

		if needUnsub {
			unsubCtx, cancel := context.WithTimeout(b.rootCtx, defaultUnsubscribeTimeout)
			err := ps.Unsubscribe(unsubCtx, msg.Channel)
			cancel()
			if err != nil {
				return fmt.Errorf("redis pubsub unsubscribe %s: %w", msg.Channel, err)
			}
		}
	case "unsubscribe":
		var needResub bool
		b.subMu.Lock()
		if b.ps == ps {
			delete(b.confirmed, msg.Channel)
			if b.desired[msg.Channel] {
				needResub = true
			}
		}
		b.subMu.Unlock()

		if needResub {
			subCtx, cancel := context.WithTimeout(b.rootCtx, defaultSubscribeDialTimeout)
			err := ps.Subscribe(subCtx, msg.Channel)
			cancel()
			if err != nil {
				return fmt.Errorf("redis pubsub resubscribe %s: %w", msg.Channel, err)
			}
		}
	}
	return nil
}

func (b *RedisBroker) handleDataMsg(msg *redis.Message) {
	tenantID, ok := parseTenantChannel(msg.Channel)
	if !ok {
		b.metrics.recordDrop("unknown", "invalid_channel")
		return
	}
	var ev Event
	if err := json.Unmarshal([]byte(msg.Payload), &ev); err != nil {
		b.metrics.recordDrop("unknown", "decode_error")
		b.logger.Warn("decode tenant pubsub event failed", "channel", msg.Channel, "err", err)
		return
	}
	ev.TenantID = tenantID
	if b.hub.dispatch(tenantID, ev) {
		b.onTenantEmpty(tenantID)
	}
}

func (b *RedisBroker) resetSession(expected *redis.PubSub, cause error) {
	var toClose *redis.PubSub

	b.subMu.Lock()
	if expected != nil && b.ps != expected {
		b.subMu.Unlock()
		return
	}
	toClose = b.ps
	b.ps = nil
	clear(b.desired)
	clear(b.confirmed)
	waiters := make(map[string]*pendingSub, len(b.waiters))
	maps.Copy(waiters, b.waiters)
	clear(b.waiters)
	// 在 subMu 锁内关闭全部本地订阅，与 Close() 同序，防止解锁窗口期新进的 Subscribe 被误杀。
	b.hub.closeAll(ReasonBrokerReconnect, false)
	b.subMu.Unlock()

	if toClose != nil {
		_ = toClose.Close()
	}
	for _, w := range waiters {
		w.resolve(cause)
	}
}

// Close 关闭 Redis Pub/Sub 连接并终止所有本地活跃订阅者。
func (b *RedisBroker) Close() error {
	if b == nil {
		return nil
	}

	b.subMu.Lock()
	if b.closed {
		b.subMu.Unlock()
		return nil
	}
	b.closed = true
	b.rootCancel()
	ps := b.ps
	b.ps = nil
	clear(b.desired)
	clear(b.confirmed)
	waiters := make(map[string]*pendingSub, len(b.waiters))
	maps.Copy(waiters, b.waiters)
	clear(b.waiters)
	b.hub.closeAll(ReasonBrokerClosed, true)
	b.subMu.Unlock()

	if ps != nil {
		_ = ps.Close()
	}
	for _, w := range waiters {
		w.resolve(ErrBrokerClosed)
	}
	b.wg.Wait()
	return nil
}
