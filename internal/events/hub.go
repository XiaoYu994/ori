package events

import (
	"maps"
	"sync"
)

const defaultSubscriberBufferSize = 32

type hubSubscription struct {
	hub      *tenantHub
	tenantID int64
	ch       chan Event
	done     chan struct{}

	closeOnce sync.Once
	reasonMu  sync.Mutex
	reason    string

	onClose func(tenantID int64)
}

func (s *hubSubscription) Events() <-chan Event {
	return s.ch
}

func (s *hubSubscription) Done() <-chan struct{} {
	return s.done
}

func (s *hubSubscription) CloseReason() string {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	return s.reason
}

func (s *hubSubscription) finish(reason string) bool {
	var finished bool
	s.closeOnce.Do(func() {
		s.reasonMu.Lock()
		s.reason = reason
		s.reasonMu.Unlock()
		close(s.done)
		finished = true
	})
	return finished
}

func (s *hubSubscription) Close() {
	if s.hub == nil {
		s.finish(ReasonClosed)
		return
	}
	lastForTenant := s.hub.remove(s, ReasonClosed)
	if lastForTenant && s.onClose != nil {
		s.onClose(s.tenantID)
	}
}

/*
tenantHub 管理单个进程内按租户隔离的本地订阅者集合，并在广播时用非阻塞发送保护慢消费者，
避免单个挂起的 HTTP 连接反压整个 Redis 读取协程或拖垮同租户健康连接。
*/
type tenantHub struct {
	bufSize int
	metrics *Metrics

	mu      sync.Mutex
	closed  bool
	tenants map[int64]map[*hubSubscription]struct{}
}

func newTenantHub(bufSize int, metrics *Metrics) *tenantHub {
	if bufSize <= 0 {
		bufSize = defaultSubscriberBufferSize
	}
	return &tenantHub{
		bufSize: bufSize,
		metrics: metrics,
		tenants: make(map[int64]map[*hubSubscription]struct{}),
	}
}

func (h *tenantHub) add(tenantID int64, onClose func(int64)) (*hubSubscription, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, false, ErrBrokerClosed
	}
	subs := h.tenants[tenantID]
	first := len(subs) == 0
	if subs == nil {
		subs = make(map[*hubSubscription]struct{})
		h.tenants[tenantID] = subs
	}
	sub := &hubSubscription{
		hub:      h,
		tenantID: tenantID,
		ch:       make(chan Event, h.bufSize),
		done:     make(chan struct{}),
		onClose:  onClose,
	}
	subs[sub] = struct{}{}
	return sub, first, nil
}

func (h *tenantHub) remove(sub *hubSubscription, reason string) (lastForTenant bool) {
	h.mu.Lock()
	subs := h.tenants[sub.tenantID]
	if subs != nil {
		if _, ok := subs[sub]; ok {
			delete(subs, sub)
			if len(subs) == 0 {
				delete(h.tenants, sub.tenantID)
				lastForTenant = true
			}
		}
	}
	h.mu.Unlock()

	sub.finish(reason)
	return lastForTenant
}

func (h *tenantHub) dispatch(tenantID int64, ev Event) (evictedLast bool) {
	var slow []*hubSubscription

	h.mu.Lock()
	subs := h.tenants[tenantID]
	for sub := range subs {
		select {
		case sub.ch <- ev:
		default:
			delete(subs, sub)
			slow = append(slow, sub)
		}
	}
	if subs != nil && len(subs) == 0 {
		delete(h.tenants, tenantID)
		evictedLast = true
	}
	h.mu.Unlock()

	for _, sub := range slow {
		if sub.finish(ReasonSlowConsumer) {
			h.metrics.recordDrop(ev.Type, ReasonSlowConsumer)
		}
	}
	return evictedLast
}

func (h *tenantHub) count(tenantID int64) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.tenants[tenantID])
}

func (h *tenantHub) closeAll(reason string, markClosed bool) {
	h.mu.Lock()
	if markClosed {
		h.closed = true
	}
	snapshot := make(map[int64]map[*hubSubscription]struct{}, len(h.tenants))
	maps.Copy(snapshot, h.tenants)
	clear(h.tenants)
	h.mu.Unlock()

	for _, subs := range snapshot {
		for sub := range subs {
			sub.finish(reason)
		}
	}
}
