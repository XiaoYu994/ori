package risk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ori/internal/audit"
	"ori/internal/link"
	"ori/internal/link/linkcache"
	"ori/internal/platform/events"
	"ori/internal/platform/job"
	"ori/internal/platform/logx"
	"ori/internal/platform/safehttp"
)

const (
	riskTracerName  = "ori/risk"
	scansMetricName = "ori_risk_scans_total"
)

// Metrics 统计风控扫描各阶段（cache / local_* / gsb / fetch / body_keyword / llm）与裁决结果的分布计数。
type Metrics struct {
	scans *prometheus.CounterVec
}

// NewMetrics 构造风控指标并注册 ori_risk_scans_total{stage,outcome}。
func NewMetrics(registry *prometheus.Registry) *Metrics {
	m := &Metrics{
		scans: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: scansMetricName,
			Help: "Total number of risk scan evaluations by pipeline stage and outcome.",
		}, []string{"stage", "outcome"}),
	}
	// 预置上游风控降级/限流/内容审核序列，防止告警规则在首次故障前缺少时间序列。
	for _, pair := range [][2]string{
		{StageGSB, OutcomeError},
		{StageGSB, OutcomeRateLimited},
		{StageLLM, OutcomeError},
		{StageLLM, OutcomeRateLimited},
		{StageLLM, OutcomeFiltered},
		{StageLLM, OutcomeBudgetLimited},
	} {
		m.scans.WithLabelValues(pair[0], pair[1])
	}
	if registry != nil {
		registry.MustRegister(m.scans)
	}
	return m
}

// Record 累加指定阶段与结果的扫描计数；m 或标签为空时安全忽略。
func (m *Metrics) Record(stage, outcome string) {
	if m == nil || m.scans == nil || stage == "" || outcome == "" {
		return
	}
	m.scans.WithLabelValues(stage, outcome).Inc()
}

// LinkBanner 是风控处理器需要的最小封禁能力，由 linkcache.Store 实现。
type LinkBanner interface {
	BanIfURL(ctx context.Context, linkID int64, expectedURL string, reason link.BanReason, source link.BanSource) (*link.Link, error)
}

// ScanPayload 是 link.risk_scan 任务的 JSON 载荷，和 ScanHook 入队载荷字段一致。
type ScanPayload struct {
	LinkID int64  `json:"link_id"`
	Code   string `json:"code"`
	URL    string `json:"url"`
}

// HandlerOptions 组装风控处理器需要的依赖。
type HandlerOptions struct {
	Scanner Scanner
	Banner  LinkBanner
	Cache   *VerdictCache
	Events  events.Publisher
	Metrics *Metrics
	Logger  *slog.Logger
}

/*
NewHandler 返回处理 link.risk_scan 任务的 job.Handler：
1. 解析载荷，损坏时标为 Permanent 直接进入 dead；
2. 查 Redis 结果缓存（fail-open），命中时免出站抓取；
3. 调用 Scanner 扫描（按 host 限速已沉降到抓取前，L0 本地规则免受限速拖累）：
  - HostLimiter 限流或 LLM 本地预算耗尽 -> job.Defer（不扣尝试次数）；
  - LLM 429 限流 -> 末次尝试前按 RetryAfter 重排，末次尝试 fail-open；
  - SSRF / 非法端口 / 非法协议 / 超最大跳转 -> 记专项指标后返回 job.Skip，不污染 dead 告警；
  - 外部站点超时/5xx -> 重试耗尽前交由队列指数退避，耗尽后记 unreachable 并 job.Skip；

4. 违规时调用 BanIfURL(code, expectedURL, reason, risk)：
  - link.ErrNotFound / link.ErrURLChanged 标为 job.Skip（链接已删或已改成新 URL）；
  - linkcache.ErrNotUpdated 记 Warn 日志返回 nil：数据库封禁已提交，不重抓外网 URL。
*/
func NewHandler(opts HandlerOptions) job.Handler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return job.JSONHandler(func(ctx context.Context, j job.Job, p ScanPayload) error {
		if p.LinkID <= 0 || p.Code == "" || p.URL == "" {
			return job.Permanent(errors.New("risk payload missing link_id, code, or url"))
		}
		logx.AddJobAttrs(ctx,
			slog.String("code", p.Code),
			slog.String("dest_host", logx.URLHost(p.URL)),
		)

		verdict, hit := opts.Cache.Get(ctx, p.URL)
		if hit {
			outcome := OutcomeSafe
			if verdict.Unsafe {
				outcome = OutcomeUnsafe
			}
			opts.Metrics.Record(StageCache, outcome)
			logx.AddJobAttrs(ctx,
				slog.Bool("cache_hit", true),
				slog.String("verdict_stage", StageCache),
				slog.String("verdict_outcome", outcome),
			)
			trace.SpanFromContext(ctx).SetAttributes(
				attribute.Bool("risk.linkcache.hit", true),
				attribute.String("risk.stage", StageCache),
				attribute.String("risk.outcome", outcome),
			)
		} else {
			scanCtx, span := otel.Tracer(riskTracerName).Start(ctx, "risk.scan",
				trace.WithSpanKind(trace.SpanKindClient),
				trace.WithAttributes(attribute.Bool("risk.linkcache.hit", false)),
			)
			var err error
			verdict, err = opts.Scanner.Scan(scanCtx, p.URL)
			if rle, ok := errors.AsType[rateLimitError](err); ok {
				outcome := rle.outcome
				if outcome == "" {
					outcome = OutcomeRateLimited
				}
				span.RecordError(rle)
				span.SetStatus(codes.Error, rle.Error())
				span.SetAttributes(
					attribute.String("risk.stage", rle.stage),
					attribute.String("risk.outcome", outcome),
				)
				span.End()
				logx.AddJobAttrs(ctx,
					slog.Bool("cache_hit", false),
					slog.String("verdict_stage", rle.stage),
					slog.String("verdict_outcome", outcome),
				)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				opts.Metrics.Record(rle.stage, outcome)
				if rle.deferOnly {
					return job.Defer(rle.retryAfter, rle.Error())
				}
				if ctx.Err() == nil && j.MaxAttempts > 0 && j.Attempts >= j.MaxAttempts {
					logger.WarnContext(ctx, "risk scan upstream rate limited after max attempts; failing open",
						"code", p.Code, "stage", rle.stage, "err", rle)
					return nil
				}
				return job.RetryAfter(rle.retryAfter, rle.err)
			}
			if skipOutcome, reason, ok := classifyUnscannableError(err); ok {
				span.RecordError(err)
				span.SetStatus(codes.Error, reason)
				span.SetAttributes(
					attribute.String("risk.stage", StageFetch),
					attribute.String("risk.outcome", skipOutcome),
				)
				span.End()
				opts.Metrics.Record(StageFetch, skipOutcome)
				logx.AddJobAttrs(ctx,
					slog.Bool("cache_hit", false),
					slog.String("verdict_stage", StageFetch),
					slog.String("verdict_outcome", skipOutcome),
				)
				logger.InfoContext(ctx, "risk scan skipped unscannable target url",
					"code", p.Code, "outcome", skipOutcome, "err", err)
				return job.Skip(reason)
			}
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				if ctx.Err() == nil && j.MaxAttempts > 0 && j.Attempts >= j.MaxAttempts {
					span.SetAttributes(
						attribute.String("risk.stage", StageFetch),
						attribute.String("risk.outcome", OutcomeUnreachable),
					)
					span.End()
					opts.Metrics.Record(StageFetch, OutcomeUnreachable)
					logx.AddJobAttrs(ctx,
						slog.Bool("cache_hit", false),
						slog.String("verdict_stage", StageFetch),
						slog.String("verdict_outcome", OutcomeUnreachable),
					)
					logger.WarnContext(ctx, "risk scan skipped unreachable target after retries",
						"code", p.Code, "attempts", j.Attempts, "err", err)
					return job.Skip("target unreachable after retries")
				}
				span.SetAttributes(
					attribute.String("risk.stage", StageFetch),
					attribute.String("risk.outcome", OutcomeError),
				)
				span.End()
				logx.AddJobAttrs(ctx,
					slog.Bool("cache_hit", false),
					slog.String("verdict_stage", StageFetch),
					slog.String("verdict_outcome", OutcomeError),
				)
				if ctx.Err() != nil {
					return err
				}
				opts.Metrics.Record(StageFetch, OutcomeError)
				return err
			}

			stage, outcome := defaultVerdictLabels(verdict)
			opts.Metrics.Record(stage, outcome)
			logx.AddJobAttrs(ctx,
				slog.Bool("cache_hit", false),
				slog.String("verdict_stage", stage),
				slog.String("verdict_outcome", outcome),
			)
			span.SetAttributes(
				attribute.Bool("risk.verdict.unsafe", verdict.Unsafe),
				attribute.String("risk.stage", stage),
				attribute.String("risk.outcome", outcome),
			)
			if verdict.Reason != "" {
				span.SetAttributes(attribute.String("risk.verdict.reason", string(verdict.Reason)))
			}
			span.End()
			if !verdict.Uncacheable {
				opts.Cache.Set(ctx, p.URL, verdict)
			}
		}

		if !verdict.Unsafe {
			switch verdict.Outcome {
			case OutcomeShadowUnsafe:
				logger.WarnContext(ctx, "risk scan shadow verdict",
					"code", p.Code, "reason", verdict.Reason, "detail", verdict.Detail)
			case OutcomeLowConfidence:
				logger.InfoContext(ctx, "risk scan low-confidence verdict",
					"code", p.Code, "reason", verdict.Reason, "detail", verdict.Detail)
			}
			if j.TenantID != nil && *j.TenantID > 0 {
				_, outcome := defaultVerdictLabels(verdict)
				events.PublishBestEffort(ctx, opts.Events, logger, events.Event{
					Type:         events.EventLinkRiskPassed,
					TenantID:     *j.TenantID,
					ResourceType: events.ResourceLink,
					ResourceID:   p.Code,
					Summary:      riskPassedSummary(p.Code, outcome),
					Data: map[string]any{
						"code":    p.Code,
						"outcome": outcome,
					},
				})
			}
			return nil
		}

		if verdict.Reason != "" {
			logx.AddJobAttrs(ctx, slog.String("ban_reason", string(verdict.Reason)))
		}

		banCtx := audit.EnsureMeta(ctx, audit.SystemMeta(fmt.Sprintf("job:%d", j.ID)))
		banned, err := opts.Banner.BanIfURL(banCtx, p.LinkID, p.URL, verdict.Reason, link.BanSourceRisk)
		if err == nil || errors.Is(err, linkcache.ErrNotUpdated) {
			if errors.Is(err, linkcache.ErrNotUpdated) {
				logger.WarnContext(ctx, "risk ban committed; cache write failed and will expire within ttl",
					"code", p.Code, "reason", verdict.Reason, "err", err)
			} else {
				logger.InfoContext(ctx, "risk scan banned link",
					"code", p.Code, "reason", verdict.Reason, "detail", verdict.Detail)
			}
			var tenantID int64
			switch {
			case banned != nil && banned.TenantID > 0:
				tenantID = banned.TenantID
			case j.TenantID != nil && *j.TenantID > 0:
				tenantID = *j.TenantID
			}
			if tenantID > 0 {
				var domainID int64
				data := map[string]any{
					"code":       p.Code,
					"domain_id":  domainID,
					"ban_reason": string(verdict.Reason),
					"source":     string(link.BanSourceRisk),
				}
				if banned != nil && banned.DomainID != nil {
					domainID = *banned.DomainID
					data["domain_id"] = domainID
					if banned.DomainHost != "" {
						data["domain_host"] = banned.DomainHost
					}
				}
				events.PublishBestEffort(ctx, opts.Events, logger, events.Event{
					Type:         events.EventLinkRiskBanned,
					TenantID:     tenantID,
					ResourceType: events.ResourceLink,
					ResourceID:   p.Code,
					Summary:      fmt.Sprintf("短链 %s 因 %s 被风控封禁", p.Code, verdict.Reason),
					Data:         data,
				})
			}
			return nil
		}
		if errors.Is(err, link.ErrNotFound) {
			return job.Skip("link deleted before ban")
		}
		if errors.Is(err, link.ErrURLChanged) {
			return job.Skip("link url changed before ban")
		}
		return err
	})
}

func classifyUnscannableError(err error) (outcome, reason string, ok bool) {
	switch {
	case err == nil:
		return "", "", false
	case errors.Is(err, safehttp.ErrBlockedAddress):
		return OutcomeBlockedAddress, "target address blocked by ssrf guard", true
	case errors.Is(err, safehttp.ErrBlockedPort):
		return OutcomeBlockedPort, "target port blocked by egress allowlist", true
	case errors.Is(err, safehttp.ErrInvalidScheme), errors.Is(err, safehttp.ErrInvalidURL):
		return OutcomeInvalidScheme, "target scheme, url, or host invalid", true
	case errors.Is(err, safehttp.ErrTooManyRedirects):
		return OutcomeTooManyRedirects, "target exceeded max redirects", true
	default:
		return "", "", false
	}
}

func defaultVerdictLabels(v Verdict) (stage, outcome string) {
	stage = v.Stage
	if stage == "" {
		stage = StageFetch
	}
	outcome = v.Outcome
	if outcome == "" {
		if v.Unsafe {
			outcome = OutcomeUnsafe
		} else {
			outcome = OutcomeSafe
		}
	}
	return stage, outcome
}

func riskPassedSummary(code, outcome string) string {
	switch outcome {
	case OutcomeSafe, OutcomeBinarySkipped:
		return fmt.Sprintf("短链 %s 风控扫描通过", code)
	default:
		return fmt.Sprintf("短链 %s 风控扫描完成（未封禁）", code)
	}
}
