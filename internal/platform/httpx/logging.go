package httpx

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"ori/internal/platform/logx"
)

const (
	// statusClientClosedRequest 是 nginx 约定的“客户端提前断开”；只用于日志和指标，不发给客户端。
	statusClientClosedRequest = 499
	// DefaultSlowRequestThreshold 是访问日志标记 slow=true 并升为 Warn 的默认耗时门槛。
	DefaultSlowRequestThreshold = 200 * time.Millisecond
)

// AccessLogOptions 控制 HTTP 访问日志（Canonical Log Line）的分级、采样与慢请求门槛。
type AccessLogOptions struct {
	// SampleRate 取值 [0, 1]：仅作用于非慢、非追踪采样、正常 INFO 流量；5xx、4xx Warn、慢请求与已采样 Trace 全量保留。
	SampleRate    float64
	SlowThreshold time.Duration
	// Treat404AsInfo 为 true 时（redirector 数据面），未超时的 404 保持 Info，避免公网扫库刷告警。
	Treat404AsInfo bool
}

func normalizeAccessLogOptions(opts AccessLogOptions) AccessLogOptions {
	if opts.SampleRate < 0 {
		opts.SampleRate = 0
	}
	if opts.SampleRate > 1 {
		opts.SampleRate = 1
	}
	if opts.SlowThreshold <= 0 {
		opts.SlowThreshold = DefaultSlowRequestThreshold
	}
	return opts
}

type accessLogger struct {
	logger *slog.Logger
	opts   AccessLogOptions
}

func newAccessLogger(logger *slog.Logger, opts AccessLogOptions) accessLogger {
	return accessLogger{
		logger: logger,
		opts:   normalizeAccessLogOptions(opts),
	}
}

// prepare 在对 RequestEvent 做完整快照之前判定本条请求是否需要写出访问日志，
// 让高吞吐采样丢弃路径零成本跳过 ev.Snapshot() 的切片拷贝与字符串拼接。
func (a accessLogger) prepare(
	ctx context.Context,
	status int,
	dur time.Duration,
	probe bool,
	stream bool,
	ev *logx.RequestEvent,
) (level slog.Level, slow bool, emittedSampleRate float64, ok bool) {
	slow = !probe && !stream && dur >= a.opts.SlowThreshold
	panicLogged := ev.PanicLogged()
	expectedClientErr := status >= http.StatusBadRequest && status < http.StatusInternalServerError &&
		status != statusClientClosedRequest && ev.ExpectedClientError()
	level = a.classifyLevel(probe, status, slow, panicLogged, expectedClientErr)

	if !probe && level == slog.LevelInfo && !slow && status < http.StatusInternalServerError {
		// 已采样的 OTel Trace 始终保留对应访问日志，确保 Trace -> Log 跳转零断链。
		if !trace.SpanFromContext(ctx).SpanContext().IsSampled() {
			if a.opts.SampleRate <= 0 {
				return 0, false, 0, false
			}
			if a.opts.SampleRate < 1 {
				if rand.Float64() >= a.opts.SampleRate {
					return 0, false, 0, false
				}
				emittedSampleRate = a.opts.SampleRate
			}
		}
	}

	if !a.logger.Enabled(ctx, level) {
		return 0, false, 0, false
	}
	return level, slow, emittedSampleRate, true
}

func (a accessLogger) emit(
	ctx context.Context,
	r *http.Request,
	route string,
	ip string,
	status int,
	bytesWritten int,
	dur time.Duration,
	snap logx.RequestEventSnapshot,
	level slog.Level,
	slow bool,
	emittedSampleRate float64,
) {
	var attrsBuf [26]slog.Attr
	attrs := attrsBuf[:0]
	attrs = append(attrs, slog.String("method", r.Method))
	if route != "" {
		attrs = append(attrs, slog.String("route", route))
	}
	attrs = append(attrs,
		slog.String("path", r.URL.Path),
		slog.Int("status", status),
		slog.Float64("duration_ms", durationMillis(dur)),
		slog.Int("bytes", bytesWritten),
	)
	if ip != "" {
		attrs = append(attrs, slog.String("ip", ip))
	}
	if snap.TenantID > 0 && logx.TenantIDFrom(ctx) == 0 {
		attrs = append(attrs, slog.Int64("tenant_id", snap.TenantID))
	}
	if actor := logx.FormatActor(snap.ActorKind, snap.ActorID); actor != "" && logx.ActorFrom(ctx) == "" {
		attrs = append(attrs, slog.String("actor", actor))
	}
	if snap.Action != "" {
		attrs = append(attrs, slog.String("action", snap.Action))
	}
	if snap.Resource != "" {
		attrs = append(attrs, slog.String("resource", snap.Resource))
	}
	if snap.Cache != "" {
		attrs = append(attrs, slog.String("cache", snap.Cache))
	}
	if snap.RateLimited {
		attrs = append(attrs, slog.Int("retry_after", snap.RetryAfter))
	}
	if snap.Op != "" {
		attrs = append(attrs, slog.String("op", snap.Op))
	}
	if snap.ErrorCode != "" {
		attrs = append(attrs, slog.String("err_code", snap.ErrorCode))
	}
	if snap.ErrorCause != nil {
		attrs = append(attrs, slog.Any("err", snap.ErrorCause))
	}
	if snap.PanicLogged {
		attrs = append(attrs, slog.Bool("panic", true))
	}
	if slow {
		attrs = append(attrs, slog.Bool("slow", true))
	}
	if emittedSampleRate > 0 {
		attrs = append(attrs, slog.Float64("sample_rate", emittedSampleRate))
	}
	for _, attr := range snap.Attrs {
		if !isReservedAccessLogKey(attr.Key) {
			attrs = append(attrs, attr)
		}
	}

	a.logger.LogAttrs(ctx, level, "request", attrs...)
}

func isReservedAccessLogKey(key string) bool {
	switch key {
	case "", "method", "route", "path", "status", "duration_ms", "bytes", "ip",
		"tenant_id", "actor", "action", "resource", "cache", "retry_after",
		"op", "err_code", "err", "panic", "slow", "sample_rate":
		return true
	default:
		return false
	}
}

func (a accessLogger) classifyLevel(probe bool, status int, slow, panicLogged, expectedClientErr bool) slog.Level {
	if probe {
		if status >= http.StatusOK && status < http.StatusMultipleChoices {
			return slog.LevelDebug
		}
		// 非 2xx 探针保留 Info：真实依赖故障已由 handleReadyz 记 Warn，draining/canceled 探针不误报 Warn。
		return slog.LevelInfo
	}
	if panicLogged {
		// recoverer 已单独记录带堆栈的 ERROR 日志；无论响应头是否已提交（如流式半截 panic 时 status=200）还是 500，
		// 外层均以 Warn 保留完整请求摘要，避免单次 panic 误计成两条 ERROR 或被降为 Info 采样丢弃。
		return slog.LevelWarn
	}
	switch {
	case status >= http.StatusInternalServerError:
		return slog.LevelError
	case status == statusClientClosedRequest:
		if slow {
			return slog.LevelWarn
		}
		return slog.LevelInfo
	case status >= http.StatusBadRequest && expectedClientErr:
		if slow {
			return slog.LevelWarn
		}
		return slog.LevelDebug
	case status == http.StatusNotFound && a.opts.Treat404AsInfo:
		if slow {
			return slog.LevelWarn
		}
		return slog.LevelInfo
	case status >= http.StatusBadRequest:
		return slog.LevelWarn
	case slow:
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}

func durationMillis(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}

/*
statusWriter 记住第一个写出的状态码并累计响应字节数。
后面再调用 WriteHeader 不再覆盖：net/http 也只认第一次，日志和指标要和客户端实际看到的一致。
生命周期严格限于单次 ServeHTTP 同步调用，回收前清零 ResponseWriter 指针防止钉住连接对象。
*/
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
	wrote  bool
}

var statusWriterPool = sync.Pool{
	New: func() any { return &statusWriter{} },
}

func acquireStatusWriter(w http.ResponseWriter) *statusWriter {
	sw := statusWriterPool.Get().(*statusWriter)
	sw.ResponseWriter = w
	sw.status = 0
	sw.bytes = 0
	sw.wrote = false
	return sw
}

func releaseStatusWriter(sw *statusWriter) {
	sw.ResponseWriter = nil
	statusWriterPool.Put(sw)
}

func (w *statusWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	w.status = code
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	// 只写 body、不写状态码时，net/http 按 200 处理。这里先记下来，否则日志里的状态会留在 0。
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

// HeaderCommitted 报告响应头是否已提交给底层 ResponseWriter，供 recoverer 避免污染半截 200 响应体。
func (w *statusWriter) HeaderCommitted() bool {
	return w.wrote
}

// Unwrap 把内层 ResponseWriter 暴露给 http.ResponseController，否则外层中间件会挡住 Flush、SetWriteDeadline 等能力。
func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// responseStatus 补全 statusWriter 记录的状态码：没写响应按 200，客户端断开按 499。
func responseStatus(w *statusWriter, r *http.Request) int {
	if w.status != 0 {
		return w.status
	}
	if errors.Is(r.Context().Err(), context.Canceled) {
		return statusClientClosedRequest
	}
	return http.StatusOK
}
