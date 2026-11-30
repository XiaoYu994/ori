// Package redisdb 提供统一超时与重试参数的 Redis 客户端构造与探活，供缓存、限流与事件总线复用。
package redisdb

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

type slogRedisLogger struct {
	logger *slog.Logger
}

func (l slogRedisLogger) Printf(ctx context.Context, format string, v ...any) {
	if ctx == nil {
		ctx = context.Background()
	}
	msg := strings.TrimSpace(fmt.Sprintf(format, v...))
	if msg == "" {
		return
	}
	l.logger.WarnContext(ctx, msg, "component", "go-redis")
}

// SetLogger 将 go-redis 内部日志统一桥接到 slog，避免驱动原始文本直接写往标准错误。
func SetLogger(logger *slog.Logger) {
	if logger == nil {
		return
	}
	redis.SetLogger(slogRedisLogger{logger: logger})
}

/*
Open 建立客户端并 Ping。NewClient 不连网络；Ping 失败时关掉客户端，避免留下连接池。

超时和重试比 go-redis 默认值短。默认读超时 5 秒、命令重试 3 次、拨号重试 5 次，
Redis 挂掉时一次 GET 会超过 REQUEST_TIMEOUT，请求还没回源就超时了。
*/
func Open(ctx context.Context, redisURL string) (*redis.Client, error) {
	client, err := NewClient(redisURL)
	if err != nil {
		return nil, err
	}
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	return client, nil
}

/*
NewClient 按 URL 建立客户端，不连接网络。超时和重试参数和 Open 共用同一份。

console 的 link 命令用它：Redis 不可用时封禁也要先落库，
连接失败应该留到第一次 SET 上，而不是在打开存储时就拦住命令。
*/
func NewClient(redisURL string) (*redis.Client, error) {
	opts, err := newOptions(redisURL)
	if err != nil {
		return nil, err
	}
	return redis.NewClient(opts), nil
}

/*
newOptions 把 Redis URL 转成 go-redis 的 Options。
密码、TLS、DB 编号都由 redis.ParseURL 解析，再统一覆盖超时和重试。
*/
func newOptions(redisURL string) (*redis.Options, error) {
	if redisURL == "" {
		return nil, fmt.Errorf("redis URL is empty")
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse REDIS_URL: %w", err)
	}

	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = 200 * time.Millisecond
	opts.WriteTimeout = 200 * time.Millisecond
	// 启用 ContextTimeoutEnabled 后，cn.deadline 取 min(ctx.Deadline(), now+ReadTimeout)：
	// 既保留常规请求的 200ms 读超时封顶，又让 <200ms 的 redisrl.OpTimeout 与快过期父 ctx 立即生效，
	// 避免超时后继续阻塞或重试非幂等 EVALSHA。
	opts.ContextTimeoutEnabled = true
	opts.MaxRetries = 1 // 0 表示使用默认的 3 次重试；-1 表示不重试
	/*
		DialerRetries 小于等于 0 会被 go-redis 改回默认的 5 次。读超时管不到拨号：
		5 次拨号每次最多 DialTimeout，再加这一次命令重试，Redis 不可达时
		一次命令要到 6 秒。1 表示只拨一次；命令重试仍会再拨一次，
		两次合计留在 REQUEST_TIMEOUT 里，失败后还能回源。
	*/
	opts.DialerRetries = 1
	return opts, nil
}
