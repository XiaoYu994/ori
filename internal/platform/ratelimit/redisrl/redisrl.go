/*
Package redisrl 提供基于 Redis Lua GCRA 脚本的分布式限流器，并在 Redis 故障或超时时平滑降级到进程内 ratelimit.Limiter。

设计要点：
  - 使用 Redis 服务端 TIME 与固定 epoch 偏移保证多副本时钟一致与微秒精度（避免 Lua 5.1 科学计数法失真）；
  - 单键存储 "<rps>:<burst>|<tat_us>"，速率或突发参数变更立即重置满桶，超限拒收不写 Redis、不透支未来令牌；
  - 调用前及报错后严格区分调用方 ctx 结束（Canceled/DeadlineExceeded）与 Redis 自身故障：
    父 ctx 结束时立即短路返回，不触碰本地兜底桶、不计入降级；
    仅当父 ctx 仍存活且 Redis 报错或超时（OpTimeout）时，记录降级观测并切回进程内 Limiter。
*/
package redisrl

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/redis/go-redis/v9"

	"ori/internal/platform/ratelimit"
)

const (
	// DefaultOpTimeout 是单次 Redis 限流脚本调用的默认超时上限。
	// 超时后会平滑降级到本地限流器，避免 Redis 卡顿拖死请求链路。
	DefaultOpTimeout = 200 * time.Millisecond

	defaultPrefix = "ori:rl:"
)

// Scripter 抽象 Redis Lua 脚本执行能力，*redis.Client 原生实现，便于单测注入假实现。
type Scripter = redis.Scripter

// AllowResult 描述单次限流判定的观测结果。
type AllowResult string

const (
	ResultLocal    AllowResult = "local"
	ResultAllowed  AllowResult = "allowed"
	ResultRejected AllowResult = "rejected"
	ResultFallback AllowResult = "fallback"
	ResultCanceled AllowResult = "canceled"
)

// Options 配置分布式限流器与降级策略。
type Options[K comparable] struct {
	// Prefix 是 Redis 键前缀；为空时使用默认 "ori:rl:"。
	Prefix string
	// FormatKey 将泛型 Key 编码为 Redis 键后缀；为空时回退到 fmt.Sprint。
	FormatKey func(K) string
	// Local 配置纯本地模式或 Redis 降级时使用的进程内令牌桶参数。
	Local ratelimit.Options
	// OpTimeout 是单次 Redis 限流调用超时；<=0 时使用 DefaultOpTimeout。
	OpTimeout time.Duration
	// OnObserve 在每次 Allow 结束时回调（不含 rps <= 0 的快速放行），供上层记录指标与日志。
	OnObserve func(result AllowResult, duration time.Duration, err error)
}

/*
Limiter 持有可选 Redis 脚本执行器与进程内兜底限流器。
结构体可在多协程下并发安全使用，必须按指针传递。
*/
type Limiter[K comparable] struct {
	rdb       Scripter
	prefix    string
	formatKey func(K) string
	local     *ratelimit.Limiter[K]
	opTimeout time.Duration
	onObserve func(AllowResult, time.Duration, error)
}

// gcraScript 使用 Redis TIME 与 epoch 偏移实现原子 GCRA（虚拟调度理论到达时间 TAT）：
// 1. 以 1700000000 秒作为 epoch 偏移，保证微秒值处于约 1e14 量级，落在 Lua 5.1 53-bit double 精确整数区间内；
// 2. 使用 string.format('%.0f', new_tat) 防止 Lua tostring 输出科学计数法丢失低位微秒；
// 3. 键值为 "<rps>:<burst>|<tat_us>"，参数变更或坏数据时立即按满桶重新起步；
// 4. NTP 时钟回跳时将 tat 夹逼至 now_us + burst_offset，防止等待时间异常膨胀；
// 5. 超限拒收时不写 Redis，放行时按回满时长 + 1s 设置 PX 自动清理冷键。
var gcraScript = redis.NewScript(`
local rps = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
if not rps or rps <= 0 then
	return {1, 0}
end
if not burst or burst <= 0 then
	burst = rps
end

local t = redis.call('TIME')
local now_us = (tonumber(t[1]) - 1700000000) * 1000000 + tonumber(t[2])

local emission = 1000000.0 / rps
local burst_offset = burst * emission
local cfg = tostring(rps) .. ':' .. tostring(burst)

local tat = now_us
local raw = redis.call('GET', KEYS[1])
if raw then
	local sep = string.find(raw, '|', 1, true)
	if sep then
		local stored_cfg = string.sub(raw, 1, sep - 1)
		local stored_tat = tonumber(string.sub(raw, sep + 1))
		if stored_cfg == cfg and stored_tat then
			tat = stored_tat
			if tat > now_us + burst_offset then
				tat = now_us + burst_offset
			end
		end
	end
end

local base = tat
if now_us > base then
	base = now_us
end
local new_tat = base + emission
local allow_at = new_tat - burst_offset

if now_us < allow_at then
	local wait_us = math.ceil(allow_at - now_us)
	if wait_us < 1 then
		wait_us = 1
	end
	return {0, wait_us}
end

local ttl_ms = math.ceil((new_tat - now_us) / 1000.0) + 1000
if ttl_ms < 1000 then
	ttl_ms = 1000
end
redis.call('SET', KEYS[1], cfg .. '|' .. string.format('%.0f', new_tat), 'PX', ttl_ms)
return {1, 0}
`)

// New 构造按 Key 隔离的分布式/本地自适应限流器。rdb 为 nil 时退化为纯本地模式。
func New[K comparable](rdb Scripter, opts Options[K]) *Limiter[K] {
	if isNilScripter(rdb) {
		rdb = nil
	}
	prefix := opts.Prefix
	if prefix == "" {
		prefix = defaultPrefix
	}
	formatKey := opts.FormatKey
	if formatKey == nil {
		formatKey = func(k K) string { return fmt.Sprint(k) }
	}
	opTimeout := opts.OpTimeout
	if opTimeout <= 0 {
		opTimeout = DefaultOpTimeout
	}
	return &Limiter[K]{
		rdb:       rdb,
		prefix:    prefix,
		formatKey: formatKey,
		local:     ratelimit.New[K](opts.Local),
		opTimeout: opTimeout,
		onObserve: opts.OnObserve,
	}
}

// Mode 返回限流器当前装配模式（"redis" 或 "local"）。
func (l *Limiter[K]) Mode() string {
	if l == nil || l.rdb == nil {
		return "local"
	}
	return "redis"
}

// LocalLen 返回当前驻留在进程内兜底限流器中的活跃桶数量。
func (l *Limiter[K]) LocalLen() int {
	if l == nil {
		return 0
	}
	return l.local.Len()
}

/*
Allow 判断 key 对应的请求能否在给定速率（rps）与突发容量（burst）下放行。
rps <= 0 表示不限制，直接放行且不访问 Redis 或本地桶；burst <= 0 时默认等于 rps。
当调用方 ctx 已取消或超时时立即短路返回 (0, false)，不降级、不消费本地桶。
*/
func (l *Limiter[K]) Allow(ctx context.Context, key K, rps, burst int) (retryAfter time.Duration, allowed bool) {
	if l == nil || rps <= 0 {
		return 0, true
	}
	if burst <= 0 {
		burst = rps
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		l.observe(ResultCanceled, 0, err)
		return 0, false
	}

	if l.rdb == nil {
		retryAfter, ok := l.local.Allow(key, rps, burst)
		l.observe(ResultLocal, 0, nil)
		return retryAfter, ok
	}

	rlCtx, cancel := context.WithTimeout(ctx, l.opTimeout)
	defer cancel()

	start := time.Now()
	vals, err := gcraScript.Run(rlCtx, l.rdb, []string{l.prefix + l.formatKey(key)}, rps, burst).Int64Slice()
	elapsed := time.Since(start)

	if err != nil {
		if ctx.Err() != nil {
			l.observe(ResultCanceled, elapsed, ctx.Err())
			return 0, false
		}
		l.observe(ResultFallback, elapsed, err)
		return l.local.Allow(key, rps, burst)
	}
	if len(vals) != 2 {
		if ctx.Err() != nil {
			l.observe(ResultCanceled, elapsed, ctx.Err())
			return 0, false
		}
		l.observe(ResultFallback, elapsed, fmt.Errorf("unexpected gcra script result length %d", len(vals)))
		return l.local.Allow(key, rps, burst)
	}
	if vals[0] == 1 {
		l.observe(ResultAllowed, elapsed, nil)
		return 0, true
	}
	retryUs := max(vals[1], 1)
	l.observe(ResultRejected, elapsed, nil)
	return time.Duration(retryUs) * time.Microsecond, false
}

func (l *Limiter[K]) observe(result AllowResult, duration time.Duration, err error) {
	if l.onObserve != nil {
		l.onObserve(result, duration, err)
	}
}

// isNilScripter 在装配期识别接口包裹的 nil 指针（如 (*redis.Client)(nil)），避免运行时空指针解引用。
func isNilScripter(s Scripter) bool {
	if s == nil {
		return true
	}
	v := reflect.ValueOf(s)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}
