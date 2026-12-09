package risk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
)

// PipelineOptions 组装按代价递增分层的 URL 风控责任链。
type PipelineOptions struct {
	Rules   *RuleScanner
	Feeds   *FeedStore
	GSB     *GSBClient
	LLM     *LLMJudge
	Metrics *Metrics
	Logger  *slog.Logger
}

/*
Pipeline 按 L0（本地黑白名单/URL 关键词）-> L1（本地威胁情报快照 + 可选 Safe Browsing）-> L2（安全抓取 + HTML 净文本与表单/脚本信号 + 规则）
-> L3（可选 LLM 语义研判）分层串联风控检测并实现 Scanner 接口。
任意可降级外部情报层（GSB、LLM 非 429 错误）出错时 fail-open 继续或收尾，且把未命中的安全结果标为 Uncacheable。
*/
type Pipeline struct {
	rules   *RuleScanner
	feeds   *FeedStore
	gsb     *GSBClient
	llm     *LLMJudge
	metrics *Metrics
	logger  *slog.Logger
}

// NewPipeline 构造分层风控责任链。Rules 不可为 nil。
func NewPipeline(opts PipelineOptions) (*Pipeline, error) {
	if opts.Rules == nil {
		return nil, errors.New("risk pipeline rules scanner is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Pipeline{
		rules:   opts.Rules,
		feeds:   opts.Feeds,
		gsb:     opts.GSB,
		llm:     opts.LLM,
		metrics: opts.Metrics,
		logger:  logger,
	}, nil
}

// Scan 依次经过 L0/L1/L2/L3 检测单条目标 URL。
func (p *Pipeline) Scan(ctx context.Context, targetURL string) (Verdict, error) {
	if err := ctx.Err(); err != nil {
		return Verdict{}, err
	}

	// L0: 本地黑/白名单与 URL 关键词短路，绝不产生任何外部请求或令牌消耗。
	u, trimmed, localVerdict, done, err := p.rules.CheckLocal(targetURL)
	if err != nil {
		return Verdict{}, err
	}
	if done {
		return localVerdict, nil
	}

	// L1a: 本地定期同步的只读威胁情报快照（零外网 I/O、零 LLM 预算消耗；置于 L0 白名单之后，允许运维用 allowed_hosts 兜底纠偏）。
	if p.feeds != nil {
		if fv, matched := p.feeds.CheckURL(trimmed); matched {
			return fv, nil
		}
	}

	// 若已启用 L3 LLM 且本地预算已耗尽，提前退让队列延迟执行，避免先白跑 L1 GSB 与 L2 外网抓取。
	if p.llm != nil {
		if delay := p.llm.BudgetDelay(); delay > 0 {
			return Verdict{}, rateLimitError{
				stage:      StageLLM,
				outcome:    OutcomeBudgetLimited,
				retryAfter: delay,
				deferOnly:  true,
				err:        fmt.Errorf("llm budget limited, retry after %s", delay),
			}
		}
	}

	degraded := false

	// L1: 可选 Google Safe Browsing 查验入口 URL；失败时 fail-open 降级继续走 L2。
	if p.gsb != nil {
		gv, gerr := p.gsb.Check(ctx, trimmed)
		if gerr != nil {
			if ctx.Err() != nil {
				return Verdict{}, ctx.Err()
			}
			p.recordGSBFallback(ctx, gerr)
			degraded = true
		} else if gv.Unsafe {
			return gv, nil
		}
	}

	// L2: 安全抓取（含重定向黑名单、每跳限速、HTML 净文本及跳转/跨域表单提取）与规则匹配。
	fv, page, err := p.rules.FetchAndInspect(ctx, u, trimmed)
	if err != nil {
		return Verdict{}, err
	}
	if fv.Unsafe {
		return fv, nil
	}

	// 若目标站发生了 3xx 重定向（含多跳中间地址）或 HTML 内嵌 meta refresh / 跨域 form action，统一在 L1 批量复核（先零 I/O 情报库，再 GSB）。
	if p.feeds != nil || p.gsb != nil {
		seenPost := map[string]struct{}{trimmed: {}}
		var postTargets []string
		addPostTarget := func(target string) {
			if target == "" {
				return
			}
			if _, dup := seenPost[target]; dup {
				return
			}
			seenPost[target] = struct{}{}
			postTargets = append(postTargets, target)
		}
		for _, hop := range page.RedirectURLs {
			addPostTarget(hop)
		}
		addPostTarget(page.FinalURL)
		for _, target := range page.EmbeddedTargets() {
			addPostTarget(target)
		}
		if len(postTargets) > 0 {
			if p.feeds != nil {
				if fv, matched := p.feeds.CheckBatch(postTargets); matched {
					return fv, nil
				}
			}
			if p.gsb != nil {
				gv, gerr := p.gsb.CheckBatch(ctx, postTargets)
				if gerr != nil {
					if ctx.Err() != nil {
						return Verdict{}, ctx.Err()
					}
					p.recordGSBFallback(ctx, gerr)
					degraded = true
				} else if gv.Unsafe {
					return gv, nil
				}
			}
		}
	}

	if fv.Outcome == OutcomeHTTP4xx || fv.Outcome == OutcomeBinarySkipped || fv.Outcome == OutcomeScriptOnly {
		if degraded {
			fv.Uncacheable = true
		}
		return fv, nil
	}

	// L3: 可选 LLM 语义研判。对提取出的净文本或页面内嵌跳转/跨域表单信号运行。
	if p.llm != nil && page.HasSignals() {
		lv, lerr := p.llm.Judge(ctx, trimmed, page)
		if lerr != nil {
			if ctx.Err() != nil {
				return Verdict{}, ctx.Err()
			}
			// 上游 429（RetryAfter）与本地预算耗尽（Defer）均交由 handler 重排任务。
			if _, ok := errors.AsType[rateLimitError](lerr); ok {
				return Verdict{}, lerr
			}
			p.logger.WarnContext(ctx, "risk llm failed, degraded to rule verdict", "err", lerr)
			return Verdict{
				Unsafe:      false,
				Uncacheable: true,
				Stage:       StageLLM,
				Outcome:     OutcomeError,
			}, nil
		}
		if degraded && !lv.Unsafe {
			lv.Uncacheable = true
		}
		return lv, nil
	}

	if degraded {
		fv.Uncacheable = true
	}
	return fv, nil
}

func (p *Pipeline) recordGSBFallback(ctx context.Context, err error) {
	outcome := OutcomeError
	if _, ok := errors.AsType[rateLimitError](err); ok {
		outcome = OutcomeRateLimited
	}
	p.metrics.Record(StageGSB, outcome)
	p.logger.WarnContext(ctx, "risk gsb lookup failed, continuing with fetch", "outcome", outcome, "err", err)
}
