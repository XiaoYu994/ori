package logx

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strconv"

	"go.opentelemetry.io/otel/trace"
)

// fieldsContextKey 用空结构体做 context key，避免与其他包产生键冲突。
type fieldsContextKey struct{}

/*
Fields 保存要自动注入到每一条带 context 日志的关联字段。
各层通过 WithRequestID、WithTenantID、WithActor、WithJob 增量追加，由根 logger 的 contextHandler 统一提取。
*/
type Fields struct {
	RequestID       string
	ClientRequestID string
	TenantID        int64
	Actor           string
	JobID           int64
	JobKind         string
}

// FormatActor 将执行者类型与 ID 格式化为统一的日志标识（如 "user:7"、"api_key:12"）；kind 为空返回空串。
func FormatActor(kind string, id int64) string {
	if kind == "" {
		return ""
	}
	if id > 0 {
		return kind + ":" + strconv.FormatInt(id, 10)
	}
	return kind
}

// FieldsFrom 返回 ctx 中挂载的日志关联字段；ctx 为 nil 或未设置时返回零值。
func FieldsFrom(ctx context.Context) Fields {
	if ctx == nil {
		return Fields{}
	}
	f, _ := ctx.Value(fieldsContextKey{}).(Fields)
	return f
}

// WithRequestID 将请求编号写入 ctx，保留已有的其他日志字段。
func WithRequestID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	f := FieldsFrom(ctx)
	f.RequestID = id
	return context.WithValue(ctx, fieldsContextKey{}, f)
}

// RequestIDFrom 从 ctx 读取请求编号；不存在时返回空字符串。
func RequestIDFrom(ctx context.Context) string {
	return FieldsFrom(ctx).RequestID
}

// WithClientRequestID 将调用方传入且通过字符校验的 X-Request-ID 记录到 client_request_id（不覆盖服务端签发编号）。
func WithClientRequestID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	f := FieldsFrom(ctx)
	f.ClientRequestID = id
	return context.WithValue(ctx, fieldsContextKey{}, f)
}

// ClientRequestIDFrom 从 ctx 读取调用方传入的 client_request_id；未传入或非法时返回空字符串。
func ClientRequestIDFrom(ctx context.Context) string {
	return FieldsFrom(ctx).ClientRequestID
}

// WithTenantID 将租户编号写入 ctx，保留已有的其他日志字段。
func WithTenantID(ctx context.Context, tenantID int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	f := FieldsFrom(ctx)
	f.TenantID = tenantID
	return context.WithValue(ctx, fieldsContextKey{}, f)
}

// TenantIDFrom 从 ctx 读取租户编号；未设置时返回 0。
func TenantIDFrom(ctx context.Context) int64 {
	return FieldsFrom(ctx).TenantID
}

// WithActor 将当前执行者标识（如 "user:7" 或 "api_key:12"）写入 ctx，使内层 Warn/Error 日志自动携带顶层 actor 字段。
func WithActor(ctx context.Context, kind string, id int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	actor := FormatActor(kind, id)
	if actor == "" {
		return ctx
	}
	f := FieldsFrom(ctx)
	f.Actor = actor
	return context.WithValue(ctx, fieldsContextKey{}, f)
}

// ActorFrom 从 ctx 读取执行者标识；未设置时返回空字符串。
func ActorFrom(ctx context.Context) string {
	return FieldsFrom(ctx).Actor
}

// WithJob 将后台任务 ID、类型和所属租户写入 ctx，保留已有的其他日志字段。
func WithJob(ctx context.Context, jobID int64, kind string, tenantID int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	f := FieldsFrom(ctx)
	f.JobID = jobID
	f.JobKind = kind
	if tenantID > 0 {
		f.TenantID = tenantID
	}
	return context.WithValue(ctx, fieldsContextKey{}, f)
}

/*
WrapContext 为 slog.Handler 套上统一的 context 字段提取层。
幂等设计：若 h 已经是 contextHandler 则原样返回，避免根 logger 与 httpx/job 重复包裹导致 JSON 字段重复输出。
*/
func WrapContext(h slog.Handler) slog.Handler {
	if h == nil {
		h = slog.NewTextHandler(io.Discard, nil)
	}
	if ch, ok := h.(contextHandler); ok {
		return ch
	}
	return contextHandler{
		root: h,
		fast: h,
	}
}

type ctxKeyMask uint16

const (
	ctxKeyRequestID ctxKeyMask = 1 << iota
	ctxKeyClientRequestID
	ctxKeyTenantID
	ctxKeyActor
	ctxKeyJobID
	ctxKeyJobKind
	ctxKeyTraceID
	ctxKeySpanID
	ctxKeyTraceSampled
)

func ctxKeyBit(key string) ctxKeyMask {
	switch key {
	case "request_id":
		return ctxKeyRequestID
	case "client_request_id":
		return ctxKeyClientRequestID
	case "tenant_id":
		return ctxKeyTenantID
	case "actor":
		return ctxKeyActor
	case "job_id":
		return ctxKeyJobID
	case "job_kind":
		return ctxKeyJobKind
	case "trace_id":
		return ctxKeyTraceID
	case "span_id":
		return ctxKeySpanID
	case "trace_sampled":
		return ctxKeyTraceSampled
	default:
		return 0
	}
}

type handlerOp struct {
	attrs []slog.Attr
	group string
}

/*
contextHandler 在 Handle 阶段从 ctx 提取 request_id、client_request_id、tenant_id、actor、
job_id、job_kind 及 OTel trace_id/span_id/trace_sampled 写入记录，并按顶层键去重避免重复 JSON 键。

当调用方使用 WithGroup 时，通过 root + ops 回放保证关联 ID 始终落在顶层，不会下沉到子组内；
未开组时直接走 fast 路径，零额外 handler 构造开销。
*/
type contextHandler struct {
	root        slog.Handler
	fast        slog.Handler
	ops         []handlerOp
	hasGroup    bool
	presentKeys ctxKeyMask
}

func (h contextHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.fast.Enabled(ctx, level)
}

func (h contextHandler) Handle(ctx context.Context, rec slog.Record) error {
	present := h.presentKeys
	if !h.hasGroup && rec.NumAttrs() > 0 {
		rec.Attrs(func(a slog.Attr) bool {
			present |= ctxKeyBit(a.Key)
			return true
		})
	}

	var buf [9]slog.Attr
	ctxAttrs := appendContextAttrs(buf[:0], FieldsFrom(ctx), present)
	if ctx != nil {
		if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
			if present&ctxKeyTraceID == 0 {
				ctxAttrs = append(ctxAttrs, slog.String("trace_id", sc.TraceID().String()))
			}
			if present&ctxKeySpanID == 0 {
				ctxAttrs = append(ctxAttrs, slog.String("span_id", sc.SpanID().String()))
			}
			if present&ctxKeyTraceSampled == 0 {
				ctxAttrs = append(ctxAttrs, slog.Bool("trace_sampled", sc.IsSampled()))
			}
		}
	}
	if len(ctxAttrs) == 0 {
		return h.fast.Handle(ctx, rec)
	}
	if !h.hasGroup {
		rec = rec.Clone()
		rec.AddAttrs(ctxAttrs...)
		return h.fast.Handle(ctx, rec)
	}

	target := h.root.WithAttrs(ctxAttrs)
	for _, op := range h.ops {
		if op.group != "" {
			target = target.WithGroup(op.group)
		} else {
			target = target.WithAttrs(op.attrs)
		}
	}
	return target.Handle(ctx, rec)
}

func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	ops := make([]handlerOp, len(h.ops)+1)
	copy(ops, h.ops)
	ops[len(h.ops)] = handlerOp{attrs: slices.Clone(attrs)}
	present := h.presentKeys
	if !h.hasGroup {
		for _, a := range attrs {
			present |= ctxKeyBit(a.Key)
		}
	}
	return contextHandler{
		root:        h.root,
		fast:        h.fast.WithAttrs(attrs),
		ops:         ops,
		hasGroup:    h.hasGroup,
		presentKeys: present,
	}
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	ops := make([]handlerOp, len(h.ops)+1)
	copy(ops, h.ops)
	ops[len(h.ops)] = handlerOp{group: name}
	return contextHandler{
		root:        h.root,
		fast:        h.fast.WithGroup(name),
		ops:         ops,
		hasGroup:    true,
		presentKeys: h.presentKeys,
	}
}

func appendContextAttrs(dst []slog.Attr, f Fields, present ctxKeyMask) []slog.Attr {
	if f.RequestID != "" && present&ctxKeyRequestID == 0 {
		dst = append(dst, slog.String("request_id", f.RequestID))
	}
	if f.ClientRequestID != "" && present&ctxKeyClientRequestID == 0 {
		dst = append(dst, slog.String("client_request_id", f.ClientRequestID))
	}
	if f.TenantID > 0 && present&ctxKeyTenantID == 0 {
		dst = append(dst, slog.Int64("tenant_id", f.TenantID))
	}
	if f.Actor != "" && present&ctxKeyActor == 0 {
		dst = append(dst, slog.String("actor", f.Actor))
	}
	if f.JobID > 0 && present&ctxKeyJobID == 0 {
		dst = append(dst, slog.Int64("job_id", f.JobID))
	}
	if f.JobKind != "" && present&ctxKeyJobKind == 0 {
		dst = append(dst, slog.String("job_kind", f.JobKind))
	}
	return dst
}
