package job

import (
	"context"
	"encoding/json"
	"fmt"
)

// Middleware 在任务处理器执行前后插入横切逻辑，签名与 httpx 中间件链对称。
type Middleware func(Handler) Handler

/*
Chain 把中间件按外层到内层的顺序套到 h 外面，并忽略 nil 中间件。
h 为 nil 时返回 nil，保持零值安全。
*/
func Chain(h Handler, mws ...Middleware) Handler {
	if h == nil {
		return nil
	}
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			h = mws[i](h)
		}
	}
	return h
}

/*
JSONHandler 把 Job.Payload 反序列化成强类型载荷 P 后交给 fn；
解码失败直接包装为 Permanent 错误进入 dead 队列，避免损坏载荷无意义退避重试。
*/
func JSONHandler[P any](fn func(ctx context.Context, j Job, payload P) error) Handler {
	return func(ctx context.Context, j Job) error {
		var payload P
		if err := json.Unmarshal(j.Payload, &payload); err != nil {
			kind := j.Kind
			if kind == "" {
				kind = "job"
			}
			return Permanent(fmt.Errorf("decode %s payload: %w", kind, err))
		}
		return fn(ctx, j, payload)
	}
}
