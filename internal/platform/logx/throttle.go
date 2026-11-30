package logx

import (
	"sync"
	"time"
)

/*
Throttler 限制高频故障循环的日志刷屏速率：在 interval 窗口内最多放行一次，
并累计期间被抑制的次数，待下次放行时随日志一并上报，避免日志风暴同时保留故障规模感知。
*/
type Throttler struct {
	interval   time.Duration
	mu         sync.Mutex
	last       time.Time
	suppressed int64
}

// NewThrottler 构造按固定间隔放行的日志节流器；interval <= 0 时永不抑制。
func NewThrottler(interval time.Duration) *Throttler {
	return &Throttler{interval: interval}
}

/*
Allow 判断本次事件是否允许打印日志，并返回自上次放行以来累计被抑制的次数。
线程安全；调用方可在 allowed=true 且 suppressed>0 时附带 "suppressed", suppressed。
*/
func (t *Throttler) Allow() (allowed bool, suppressed int64) {
	if t == nil || t.interval <= 0 {
		return true, 0
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.last.IsZero() && now.Sub(t.last) < t.interval {
		t.suppressed++
		return false, 0
	}
	prev := t.suppressed
	t.suppressed = 0
	t.last = now
	return true, prev
}
