package logx

import (
	"context"
	"log/slog"
	"slices"
	"sync"
)

const (
	// maxRequestEventAttrs 限制单条 HTTP 宽事件挂载的业务扩展属性上限，防止高基数或滥用撑大单行日志。
	maxRequestEventAttrs = 8
	// inlineRequestEventAttrs 为高频 1–2 属性路径（如 redirector 的 link_id + dest_host）保留内联槽位，
	// 避免把 8 个 slog.Attr（320B）整块内联进 RequestEvent 造成每次请求的 512B 档位结构体膨胀。
	inlineRequestEventAttrs = 2
	// maxJobEventAttrs 限制单条后台任务完成日志挂载的业务扩展属性上限。
	maxJobEventAttrs = 12
)

type (
	requestEventContextKey struct{}
	jobEventContextKey     struct{}
)

// RequestEventSnapshot 是请求结束时对 RequestEvent 的只读快照，供访问日志与入口 Span 统一写出。
type RequestEventSnapshot struct {
	TenantID    int64
	ActorKind   string
	ActorID     int64
	Cache       string
	Op          string
	Action      string
	Resource    string
	ErrorCode   string
	ErrorCause  error
	RetryAfter  int
	RateLimited bool
	PanicLogged bool
	Attrs       []slog.Attr
}

/*
RequestEvent 是挂在请求 context 上的轻量可变收集槽（对应 Java MDC 的请求摘要能力）。
外层观察中间件在入口挂载一次，内层鉴权、限流、缓存、业务 handler 和错误处理顺手填入维度，
请求结束时由外层汇总成唯一一条 Canonical Log Line。

属性采用 Small-Vector 布局（2 槽内联数组 + 溢出切片），resource 延迟到 Snapshot 阶段再拼接：
既让高频跳转（仅 2 个扩展属性）零切片分配，又把结构体体积收敛在 288B 档位避免 512B 堆膨胀。
*/
type RequestEvent struct {
	mu                sync.Mutex
	tenantID          int64
	actorID           int64
	retryAfter        int
	actorKind         string
	cache             string
	op                string
	action            string
	resourceKind      string
	resourceID        string
	errorCode         string
	errorCause        error
	inlineAttrs       [inlineRequestEventAttrs]slog.Attr
	extraAttrs        []slog.Attr
	inlineLen         uint8
	rateLimited       bool
	panicLogged       bool
	expectedClientErr bool
}

// WithRequestEvent 在 ctx 上挂载一个新的 RequestEvent，并返回派生 context 与事件指针。
func WithRequestEvent(ctx context.Context) (context.Context, *RequestEvent) {
	if ctx == nil {
		ctx = context.Background()
	}
	ev := &RequestEvent{}
	return context.WithValue(ctx, requestEventContextKey{}, ev), ev
}

// RequestEventFrom 取出 ctx 中的 RequestEvent；未挂载时返回 nil。
func RequestEventFrom(ctx context.Context) *RequestEvent {
	if ctx == nil {
		return nil
	}
	ev, _ := ctx.Value(requestEventContextKey{}).(*RequestEvent)
	return ev
}

// PanicLogged 线程安全地报告该请求是否已由 recoverer 记录过带堆栈的 panic 日志。
func (e *RequestEvent) PanicLogged() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	v := e.panicLogged
	e.mu.Unlock()
	return v
}

// ExpectedClientError 线程安全地报告该请求是否被标记为预期防御性 4xx（如 tls-ask 拒签或 SPA 扫描探测 404）。
func (e *RequestEvent) ExpectedClientError() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	v := e.expectedClientErr
	e.mu.Unlock()
	return v
}

// Snapshot 线程安全地复制当前收集到的请求字段。
func (e *RequestEvent) Snapshot() RequestEventSnapshot {
	if e == nil {
		return RequestEventSnapshot{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var attrs []slog.Attr
	total := int(e.inlineLen) + len(e.extraAttrs)
	if total > 0 {
		attrs = make([]slog.Attr, total)
		copy(attrs, e.inlineAttrs[:e.inlineLen])
		copy(attrs[e.inlineLen:], e.extraAttrs)
	}
	resource := e.resourceKind
	if e.resourceID != "" {
		resource = e.resourceKind + ":" + e.resourceID
	}
	return RequestEventSnapshot{
		TenantID:    e.tenantID,
		ActorKind:   e.actorKind,
		ActorID:     e.actorID,
		Cache:       e.cache,
		Op:          e.op,
		Action:      e.action,
		Resource:    resource,
		ErrorCode:   e.errorCode,
		ErrorCause:  e.errorCause,
		RetryAfter:  e.retryAfter,
		RateLimited: e.rateLimited,
		PanicLogged: e.panicLogged,
		Attrs:       attrs,
	}
}

// SetTenantID 记录请求关联的租户 ID（用于匿名数据面如跳转解析出链接所属租户）；未挂载时为空操作。
func SetTenantID(ctx context.Context, tenantID int64) {
	if tenantID <= 0 {
		return
	}
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.tenantID = tenantID
	ev.mu.Unlock()
}

// SetActor 记录鉴权通过的租户与执行者身份；ctx 未挂载 RequestEvent 时空操作。
func SetActor(ctx context.Context, tenantID int64, actorKind string, actorID int64) {
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	if tenantID > 0 {
		ev.tenantID = tenantID
	}
	if actorKind != "" {
		ev.actorKind = actorKind
	}
	if actorID > 0 {
		ev.actorID = actorID
	}
	ev.mu.Unlock()
}

// SetCacheResult 记录跳转读路径的缓存结论（hit / neg_hit / miss / fallback）。
func SetCacheResult(ctx context.Context, result string) {
	if result == "" {
		return
	}
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.cache = result
	ev.mu.Unlock()
}

// SetOp 记录出错时的内部操作名（如 "create link"、"get link"）；未挂载时为空操作。
func SetOp(ctx context.Context, op string) {
	if op == "" {
		return
	}
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.op = op
	ev.mu.Unlock()
}

// SetAction 记录语义化业务动作（如 "link.redirect"、"link.create"、"webhook.create"）；未挂载时为空操作。
func SetAction(ctx context.Context, action string) {
	if action == "" {
		return
	}
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.action = action
	ev.mu.Unlock()
}

// SetResource 记录操作的主资源标识（如 "link:AbC123xy"、"webhook:12"、"import_job:5"）；未挂载时为空操作。
func SetResource(ctx context.Context, kind, id string) {
	if kind == "" {
		return
	}
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.resourceKind = kind
	ev.resourceID = id
	ev.mu.Unlock()
}

// SetErrorCode 记录机器可读错误码（输出为 "err_code"）；未挂载时为空操作。
func SetErrorCode(ctx context.Context, code string) {
	if code == "" {
		return
	}
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.errorCode = code
	ev.mu.Unlock()
}

// SetErrorCause 记录内部根因错误（输出为 "err"，经全局脱敏防线处理）；未挂载时为空操作。
func SetErrorCause(ctx context.Context, err error) {
	if err == nil {
		return
	}
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.errorCause = err
	ev.mu.Unlock()
}

// MarkPanicLogged 标记 recoverer 已单独记录包含堆栈的 ERROR 日志，避免外层访问日志重复计为第二条 ERROR。
func MarkPanicLogged(ctx context.Context) {
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.panicLogged = true
	ev.mu.Unlock()
}

// MarkExpectedClientError 标记本次 4xx 属于预期防御/扫描拒绝（如 tls-ask 拒签或 SPA 缺失文件 404），
// 外层访问日志在非慢请求且非 5xx 时降级为 DEBUG，避免公网常态探测刷屏 WARN；慢请求与 5xx 仍照常告警。
func MarkExpectedClientError(ctx context.Context) {
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.expectedClientErr = true
	ev.mu.Unlock()
}

// SetRateLimited 记录限流拒绝与 Retry-After 秒数；ctx 未挂载 RequestEvent 时空操作。
func SetRateLimited(ctx context.Context, retryAfterSeconds int) {
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.rateLimited = true
	ev.retryAfter = retryAfterSeconds
	ev.mu.Unlock()
}

/*
AddAttrs 向请求宽事件追加最多 8 个低基数业务扩展属性（如 dest_host、rows、bulk_action、range_days）。
同名键原地覆写以避免输出重复 JSON 键；未挂载 RequestEvent 时零分配空操作。
*/
func AddAttrs(ctx context.Context, attrs ...slog.Attr) {
	if len(attrs) == 0 {
		return
	}
	ev := RequestEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.upsertAttrsLocked(attrs)
	ev.mu.Unlock()
}

/*
JobEvent 是挂在后台任务 context 上的轻量收集槽，供风控、Webhook、批量导入与邀请邮件等处理器
回填业务摘要维度，由 job.Runner 在任务结束时汇总输出唯一一条 Canonical Job Completion Log。
*/
type JobEvent struct {
	mu    sync.Mutex
	attrs []slog.Attr
}

// WithJobEvent 在 ctx 上挂载一个新的 JobEvent，并返回派生 context 与事件指针。
func WithJobEvent(ctx context.Context) (context.Context, *JobEvent) {
	if ctx == nil {
		ctx = context.Background()
	}
	ev := &JobEvent{}
	return context.WithValue(ctx, jobEventContextKey{}, ev), ev
}

// JobEventFrom 取出 ctx 中的 JobEvent；未挂载时返回 nil。
func JobEventFrom(ctx context.Context) *JobEvent {
	if ctx == nil {
		return nil
	}
	ev, _ := ctx.Value(jobEventContextKey{}).(*JobEvent)
	return ev
}

// AddJobAttrs 向后台任务宽事件追加有界业务摘要属性（同名键原地覆写）；未挂载时零分配空操作。
func AddJobAttrs(ctx context.Context, attrs ...slog.Attr) {
	if len(attrs) == 0 {
		return
	}
	ev := JobEventFrom(ctx)
	if ev == nil {
		return
	}
	ev.mu.Lock()
	ev.attrs = upsertBoundedAttrs(ev.attrs, attrs, maxJobEventAttrs)
	ev.mu.Unlock()
}

// Attrs 线程安全地返回已收集的任务业务属性快照；为空时返回 nil。
func (e *JobEvent) Attrs() []slog.Attr {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.attrs) == 0 {
		return nil
	}
	return slices.Clone(e.attrs)
}

func (e *RequestEvent) upsertAttrsLocked(incoming []slog.Attr) {
	for _, a := range incoming {
		if a.Key == "" {
			continue
		}
		replaced := false
		for i := range int(e.inlineLen) {
			if e.inlineAttrs[i].Key == a.Key {
				e.inlineAttrs[i] = a
				replaced = true
				break
			}
		}
		if replaced {
			continue
		}
		for i := range e.extraAttrs {
			if e.extraAttrs[i].Key == a.Key {
				e.extraAttrs[i] = a
				replaced = true
				break
			}
		}
		if replaced {
			continue
		}
		if int(e.inlineLen)+len(e.extraAttrs) >= maxRequestEventAttrs {
			break
		}
		if int(e.inlineLen) < inlineRequestEventAttrs {
			e.inlineAttrs[e.inlineLen] = a
			e.inlineLen++
			continue
		}
		e.extraAttrs = append(e.extraAttrs, a)
	}
}

func upsertBoundedAttrs(dst, incoming []slog.Attr, limit int) []slog.Attr {
	for _, a := range incoming {
		if a.Key == "" {
			continue
		}
		replaced := false
		for i := range dst {
			if dst[i].Key == a.Key {
				dst[i] = a
				replaced = true
				break
			}
		}
		if replaced {
			continue
		}
		if len(dst) >= limit {
			break
		}
		dst = append(dst, a)
	}
	return dst
}
