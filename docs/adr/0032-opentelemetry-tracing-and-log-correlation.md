# 0032. OpenTelemetry 分布式追踪与日志关联

- 状态：Accepted
- 日期：2026-11-27（接棒早期「先做指标、追踪延后」阶段）
- 相关：`0006`, `0009`, `0020`, `0024`, `0029`; 观测协同见 [platform.md](../domains/platform.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| SDK 隔离边界 | 新建零 `internal/*` 依赖的 `internal/tracex` 持有 `otel/sdk` 与 OTLP/HTTP 导出器；业务/中间件层仅引入轻量 OTel API；纯叶子包传递零 OTel 依赖，由 `make arch-check` 强制守门 |
| 零开销开关与关停顺序 | 未配置 `OTEL_EXPORTER_OTLP_ENDPOINT` 时返回 Noop（零后台协程与开销）；进程停机时由最外层 LIFO `defer shutdownTracing` 在排空所有请求/点击/任务后最后刷盘 |
| HTTP 与日志关联 | 融入 `httpx.observe`（跳过 `/metrics` 与探针，未匹配路由用低基数方法名）；`logx.contextHandler` 自动向顶层注入 `trace_id` / `span_id`，串联 `audit_logs.request_id`、结构化日志与链路 |
| 异步与合并语义 | `singleflight` 等待者通过 `span.AddLink` 关联领头请求 `cache.origin_fetch`；`jobs` 表持久化 `traceparent`，`worker` 以 `SpanKindConsumer` + `Link` 开启独立根 Span；`pgx.QueryTracer` 仅脱敏 SQL、绝不记录参数值 |

## 背景与备选方案

1. **为什么不用第三方全自动插桩库（`otelhttp` / `otelpgx` / `redisotel`）**：自动插桩库依赖重且难以精细控制路由低基数命名、`singleflight` Span Link 与未采样零开销短路；手写极薄 OTel API 埋点反而简洁可控且守住 `make arch-check`。
2. **为什么 `jobs` 用独立 `SpanKindConsumer` + `Span Link` 而不是直接做成同步请求的子 Span**：异步风控、Webhook 重试跨越数秒到数分钟，若作父子 Span 会严重扭曲创建接口的同步火焰图。

## 不做什么

1. **不替代 Prometheus `/metrics` 指标**：高频聚合指标、直方图与告警继续由自建 Prometheus Registry 承担；Jaeger 仅放在可选 `tracing` compose profile。
2. **不为后台空轮询（200ms `Claim`、清理定时器）与 `/healthz`/`/readyz`/`/metrics` 生成根 Span**。
3. **不向外部不可信网站注入 `traceparent`**：`risk` 抓取与 `webhook` 出站严禁透传内部追踪头；公网入站 `traceparent` 由边缘网关负责清洗。

## 后果

- 三进程与异步队列形成完整的 Logs / Metrics / Traces 协同；代价是增加少量 `go.opentelemetry.io/otel` API 依赖与 `jobs.traceparent` 列。
