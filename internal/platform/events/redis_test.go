package events

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

func newTestRedisClient(t *testing.T) *redis.Client {
	t.Helper()
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse TEST_REDIS_URL: %v", err)
	}
	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = 200 * time.Millisecond
	opts.WriteTimeout = 200 * time.Millisecond
	rdb := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		t.Fatalf("ping redis: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func uniqueTenantID() int64 {
	return time.Now().UnixNano()%1_000_000_000 + 10_000_000
}

func TestRedisBrokerCrossReplicaPubSubAndRefCount(t *testing.T) {
	pubClient := newTestRedisClient(t)
	subClient := newTestRedisClient(t)

	regPub := prometheus.NewRegistry()
	pub := NewRedisPublisher(pubClient, regPub)

	broker := NewRedisBroker(subClient, RedisBrokerOptions{
		Registry: prometheus.NewRegistry(),
	})
	defer func() { _ = broker.Close() }()

	tenantA := uniqueTenantID()
	tenantB := tenantA + 1

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	subA1, err := broker.Subscribe(ctx, tenantA)
	if err != nil {
		t.Fatalf("Subscribe A1: %v", err)
	}
	subA2, err := broker.Subscribe(ctx, tenantA)
	if err != nil {
		t.Fatalf("Subscribe A2: %v", err)
	}
	subB, err := broker.Subscribe(ctx, tenantB)
	if err != nil {
		t.Fatalf("Subscribe B: %v", err)
	}
	defer subB.Close()

	// 验证同租户多个 SSE 连接只占用 Redis 上 1 个通道订阅。
	numSub, err := pubClient.PubSubNumSub(ctx, Channel(tenantA), Channel(tenantB)).Result()
	if err != nil {
		t.Fatalf("PubSubNumSub: %v", err)
	}
	if numSub[Channel(tenantA)] != 1 {
		t.Fatalf("NUMSUB(%s) = %d, want 1", Channel(tenantA), numSub[Channel(tenantA)])
	}
	if numSub[Channel(tenantB)] != 1 {
		t.Fatalf("NUMSUB(%s) = %d, want 1", Channel(tenantB), numSub[Channel(tenantB)])
	}

	if err := pub.Publish(ctx, Event{
		Type:         EventLinkRiskBanned,
		TenantID:     tenantA,
		ResourceType: ResourceLink,
		ResourceID:   "redis01",
		Summary:      "banned via worker",
		Data:         map[string]any{"code": "redis01", "ban_reason": "phishing"},
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	for name, ch := range map[string]<-chan Event{"A1": subA1.Events(), "A2": subA2.Events()} {
		select {
		case got := <-ch:
			if got.ResourceID != "redis01" || got.Type != EventLinkRiskBanned {
				t.Fatalf("%s got unexpected event: %+v", name, got)
			}
			if got.Data["ban_reason"] != "phishing" {
				t.Fatalf("%s data = %v, want ban_reason=phishing", name, got.Data)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s timed out waiting for Redis pubsub event", name)
		}
	}
	select {
	case unexpected := <-subB.Events():
		t.Fatalf("tenantB received tenantA event: %+v", unexpected)
	case <-time.After(50 * time.Millisecond):
	}

	// 关闭第一个订阅者，通道仍保留订阅；关闭最后一个订阅者后，Redis 立即退订归零。
	subA1.Close()
	numSub, err = pubClient.PubSubNumSub(ctx, Channel(tenantA)).Result()
	if err != nil {
		t.Fatalf("PubSubNumSub after A1 close: %v", err)
	}
	if numSub[Channel(tenantA)] != 1 {
		t.Fatalf("NUMSUB after closing 1 of 2 subscribers = %d, want 1", numSub[Channel(tenantA)])
	}

	subA2.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		numSub, err = pubClient.PubSubNumSub(ctx, Channel(tenantA)).Result()
		if err != nil {
			t.Fatalf("PubSubNumSub after A2 close: %v", err)
		}
		if numSub[Channel(tenantA)] == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("channel %s did not unsubscribe after last subscriber closed: NUMSUB=%d", Channel(tenantA), numSub[Channel(tenantA)])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRedisBrokerSlowConsumerEvictsAndUnsubscribes(t *testing.T) {
	pubClient := newTestRedisClient(t)
	subClient := newTestRedisClient(t)

	pub := NewRedisPublisher(pubClient, nil)
	broker := NewRedisBroker(subClient, RedisBrokerOptions{
		BufferSize: 2,
	})
	defer func() { _ = broker.Close() }()

	tenantID := uniqueTenantID()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	sub, err := broker.Subscribe(ctx, tenantID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()

	// 不消费 sub.Events()，连续推 3 条触发满缓冲驱逐并自动向 Redis UNSUBSCRIBE。
	for i := range 3 {
		if err := pub.Publish(ctx, Event{
			Type:         EventLinkRiskPassed,
			TenantID:     tenantID,
			ResourceType: ResourceLink,
			ResourceID:   string(rune('k' + i)),
			Summary:      "passed",
		}); err != nil {
			t.Fatalf("Publish %d: %v", i, err)
		}
	}

	select {
	case <-sub.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("slow redis subscriber was not evicted")
	}
	if got := sub.CloseReason(); got != ReasonSlowConsumer {
		t.Fatalf("CloseReason = %q, want %q", got, ReasonSlowConsumer)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		numSub, err := pubClient.PubSubNumSub(ctx, Channel(tenantID)).Result()
		if err != nil {
			t.Fatalf("PubSubNumSub: %v", err)
		}
		if numSub[Channel(tenantID)] == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("NUMSUB = %d after last subscriber evicted, want 0", numSub[Channel(tenantID)])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRedisBrokerCloseCleanlyStopsActiveSession(t *testing.T) {
	subClient := newTestRedisClient(t)
	broker := NewRedisBroker(subClient, RedisBrokerOptions{})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	sub, err := broker.Subscribe(ctx, uniqueTenantID())
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- broker.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RedisBroker.Close hung with active subscription")
	}
	select {
	case <-sub.Done():
	case <-time.After(time.Second):
		t.Fatal("subscription did not close when broker closed")
	}
	if got := sub.CloseReason(); got != ReasonBrokerClosed {
		t.Fatalf("CloseReason = %q, want %q", got, ReasonBrokerClosed)
	}
}

func TestRedisBrokerConcurrentSubscribeCancelAndWaiterCleanup(t *testing.T) {
	pubClient := newTestRedisClient(t)
	subClient := newTestRedisClient(t)

	// 场景 A：真实 Redis 下已有活跃 Pub/Sub 连接时，同租户并发 Subscribe 不受其他调用方快取消影响，且无 waiter 残留。
	broker := NewRedisBroker(subClient, RedisBrokerOptions{})
	defer func() { _ = broker.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	seedSub, err := broker.Subscribe(ctx, uniqueTenantID())
	if err != nil {
		t.Fatalf("Subscribe seed tenant: %v", err)
	}
	defer seedSub.Close()

	tenantA := uniqueTenantID()
	const healthyCount = 6
	var (
		wg          sync.WaitGroup
		subsMu      sync.Mutex
		healthySubs []Subscription
	)
	wg.Add(healthyCount + 2)

	for i := range 2 {
		go func(idx int) {
			defer wg.Done()
			tightCtx, tightCancel := context.WithTimeout(context.Background(), time.Duration(idx+1)*time.Millisecond)
			defer tightCancel()
			if s, err := broker.Subscribe(tightCtx, tenantA); err == nil {
				s.Close()
			}
		}(i)
	}
	for range healthyCount {
		go func() {
			defer wg.Done()
			s, err := broker.Subscribe(ctx, tenantA)
			if err != nil {
				t.Errorf("healthy concurrent Subscribe failed: %v", err)
				return
			}
			subsMu.Lock()
			healthySubs = append(healthySubs, s)
			subsMu.Unlock()
		}()
	}
	wg.Wait()

	defer func() {
		for _, s := range healthySubs {
			s.Close()
		}
	}()
	if len(healthySubs) != healthyCount {
		t.Fatalf("healthy subscriber count = %d, want %d", len(healthySubs), healthyCount)
	}

	// 等待并发订阅/取消可能触发的 Redis SUBSCRIBE/UNSUBSCRIBE 自愈序列彻底收敛。
	deadline := time.Now().Add(2 * time.Second)
	for {
		numSub, err := pubClient.PubSubNumSub(ctx, Channel(tenantA)).Result()
		if err != nil {
			t.Fatalf("PubSubNumSub: %v", err)
		}
		if numSub[Channel(tenantA)] == 1 {
			broker.subMu.Lock()
			settled := broker.confirmed[Channel(tenantA)] && len(broker.waiters) == 0
			broker.subMu.Unlock()
			if settled {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("channel %s did not settle to NUMSUB=1; got %d", Channel(tenantA), numSub[Channel(tenantA)])
		}
		time.Sleep(10 * time.Millisecond)
	}

	pub := NewRedisPublisher(pubClient, nil)
	if err := pub.Publish(ctx, Event{
		Type:         EventLinkRiskPassed,
		TenantID:     tenantA,
		ResourceType: ResourceLink,
		ResourceID:   "conc01",
		Summary:      "passed",
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	for i, s := range healthySubs {
		select {
		case got := <-s.Events():
			if got.ResourceID != "conc01" {
				t.Fatalf("subscriber %d got %+v, want conc01", i, got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("subscriber %d timed out waiting for event", i)
		}
	}

	broker.subMu.Lock()
	remainingWaiters := len(broker.waiters)
	broker.subMu.Unlock()
	if remainingWaiters != 0 {
		t.Fatalf("remaining waiters after concurrent subscribe = %d, want 0", remainingWaiters)
	}

	// 场景 B：当同租户尚有另一订阅者停留在 hub 时若 ps.Subscribe 失败，必须立即清理 b.waiters[ch]，防止后续订阅者复用失效 waiter。
	rootCtx, rootCancel := context.WithCancel(context.Background())
	defer rootCancel()
	closedPS := subClient.Subscribe(ctx)
	_ = closedPS.Close()

	wbBroker := &RedisBroker{
		rdb:        subClient,
		publisher:  newRedisPublisherWithMetrics(subClient, NewMetrics(nil)),
		hub:        newTenantHub(8, nil),
		metrics:    NewMetrics(nil),
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
		wakeCh:     make(chan struct{}, 1),
		ps:         closedPS,
		desired:    make(map[string]bool),
		confirmed:  make(map[string]bool),
		waiters:    make(map[string]*pendingSub),
	}

	tenantB := uniqueTenantID()
	existingSub, _, err := wbBroker.hub.add(tenantB, wbBroker.onTenantEmpty)
	if err != nil {
		t.Fatalf("hub.add existing: %v", err)
	}
	defer existingSub.Close()

	if _, err := wbBroker.Subscribe(ctx, tenantB); err == nil {
		t.Fatal("expected Subscribe against closed ps to fail")
	}

	wbBroker.subMu.Lock()
	leakedWaiter := wbBroker.waiters[Channel(tenantB)]
	wbBroker.subMu.Unlock()
	if leakedWaiter != nil {
		t.Fatalf("expected failed waiter for %s to be deleted even when hub retains sibling subscriber", Channel(tenantB))
	}
}

func startFakeRESPBlackholeServer(t *testing.T) (addr string, pings *atomic.Int32) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake redis: %v", err)
	}
	pings = &atomic.Int32{}

	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})

	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			go serveFakeRESPConn(c, done, pings)
		}
	}()

	return ln.Addr().String(), pings
}

func serveFakeRESPConn(c net.Conn, done <-chan struct{}, pings *atomic.Int32) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	subCount := 0
	for {
		args, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "HELLO":
			_, _ = io.WriteString(c, "-ERR unknown command 'HELLO'\r\n")
		case "CLIENT", "AUTH":
			_, _ = io.WriteString(c, "+OK\r\n")
		case "SUBSCRIBE":
			for _, ch := range args[1:] {
				subCount++
				_, _ = fmt.Fprintf(c, "*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, subCount)
			}
		case "UNSUBSCRIBE":
			for _, ch := range args[1:] {
				if subCount > 0 {
					subCount--
				}
				_, _ = fmt.Fprintf(c, "*3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, subCount)
			}
		case "PING":
			if pings.Add(1) == 1 {
				// Reply only to the initial dial PING so Subscribe completes; blackhole subsequent watchdog PINGs.
				_, _ = io.WriteString(c, "*2\r\n$4\r\npong\r\n$0\r\n\r\n")
				continue
			}
			<-done
			return
		default:
			_, _ = io.WriteString(c, "+OK\r\n")
		}
	}
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("invalid resp array length %q", line)
	}
	args := make([]string, 0, n)
	for range n {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimSuffix(strings.TrimSuffix(hdr, "\n"), "\r")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("expected bulk string, got %q", hdr)
		}
		sz, err := strconv.Atoi(hdr[1:])
		if err != nil || sz < 0 {
			return nil, fmt.Errorf("invalid bulk length %q", hdr)
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:sz]))
	}
	return args, nil
}

func TestRedisBrokerWatchdogDetectsBlackholedPubSubAndReconnects(t *testing.T) {
	addr, pings := startFakeRESPBlackholeServer(t)
	rdb := redis.NewClient(&redis.Options{
		Addr:            addr,
		Protocol:        2,
		DisableIdentity: true,
		DialTimeout:     500 * time.Millisecond,
		ReadTimeout:     500 * time.Millisecond,
		WriteTimeout:    500 * time.Millisecond,
	})
	defer func() { _ = rdb.Close() }()

	broker := NewRedisBroker(rdb, RedisBrokerOptions{
		Registry:         prometheus.NewRegistry(),
		IdlePingInterval: 60 * time.Millisecond,
		PongTimeout:      60 * time.Millisecond,
	})
	defer func() { _ = broker.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sub, err := broker.Subscribe(ctx, 4242)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()

	select {
	case <-sub.Done():
		if reason := sub.CloseReason(); reason != ReasonBrokerReconnect {
			t.Fatalf("CloseReason = %q, want %q", reason, ReasonBrokerReconnect)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("watchdog did not reset blackholed pubsub connection (pings=%d)", pings.Load())
	}
	if pings.Load() < 2 {
		t.Fatalf("expected initial + watchdog ping >= 2, got %d", pings.Load())
	}
}

func TestRedisBrokerResetSessionRaceWithSubscribe(t *testing.T) {
	addr, _ := startFakeRESPBlackholeServer(t)
	rdb := redis.NewClient(&redis.Options{
		Addr:            addr,
		Protocol:        2,
		DisableIdentity: true,
		DialTimeout:     500 * time.Millisecond,
		ReadTimeout:     500 * time.Millisecond,
		WriteTimeout:    500 * time.Millisecond,
	})
	defer func() { _ = rdb.Close() }()

	broker := NewRedisBroker(rdb, RedisBrokerOptions{
		Registry: prometheus.NewRegistry(),
	})
	defer func() { _ = broker.Close() }()

	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			for j := range 5 {
				c, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				sub, err := broker.Subscribe(c, int64(100+i))
				cancel()
				if err == nil {
					if j%2 == 0 {
						broker.resetSession(nil, context.DeadlineExceeded)
					}
					sub.Close()
				}
			}
		})
	}
	wg.Wait()
}
