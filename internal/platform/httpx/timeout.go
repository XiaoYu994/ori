package httpx

import (
	"context"
	"net/http"
	"time"
)

/*
timeout 给每个请求的 context 加上处理时限。到点后 handler 里的数据库调用会收到
DeadlineExceeded，pgx 随即取消正在执行的查询，handler 把错误映射成 504。

http.Server 的 ReadTimeout、WriteTimeout 管的是连接上的读写，不会取消 handler 的 context：
慢查询照样跑完、照样占着连接池里的连接，访问日志还会把它记成成功。真正的处理时限只能靠它。

timeout 挂在 recoverer 里层（离 handler 最近）：外层中间件负责写日志、兜 panic，
它们的收尾不该被时限打断；被约束的只有 handler 本身。
*/
func timeout(d time.Duration) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

type routeTimeoutContextKey struct{}

func withRouteTimeout(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, routeTimeoutContextKey{}, d)
}

func routeTimeoutFrom(ctx context.Context) (time.Duration, bool) {
	if ctx == nil {
		return 0, false
	}
	d, ok := ctx.Value(routeTimeoutContextKey{}).(time.Duration)
	return d, ok && d > 0
}

// timeoutExceptStream 对普通路由强制执行 requestTimeout；对已标记为长连接流式路由的请求透传，
// 由流式 handler 自行控制鉴权短超时与长连接生命周期；对声明了独立路由超时的路由（如 OAuth 回调）
// 按路由级时限施加 context 超时，并在超出默认时限时同步放宽底层连接 WriteDeadline。
func timeoutExceptStream(d time.Duration) middleware {
	shortTimeout := timeout(d)
	return func(next http.Handler) http.Handler {
		wrapped := shortTimeout(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isStreamRouteCtx(r.Context()) {
				next.ServeHTTP(w, r)
				return
			}
			if rt, ok := routeTimeoutFrom(r.Context()); ok {
				if rt > d {
					// http.Server.WriteTimeout 在 serve.go 中固定设为 RequestTimeout + readWriteMargin；
					// 单路由超时更长时必须同步抬高本次请求的写截止时间，否则连接会在 handler 超时或写出响应前被切断。
					_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(rt + readWriteMargin))
				}
				ctx, cancel := context.WithTimeout(r.Context(), rt)
				defer cancel()
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			wrapped.ServeHTTP(w, r)
		})
	}
}
