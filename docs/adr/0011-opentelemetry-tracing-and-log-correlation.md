# 0011. OpenTelemetry 分布式追踪与日志关联

- 状态：Accepted
- 日期：2026-11-27
- 相关：`0001`, `0002`, `0008`, `0010`；三支柱观测实现见 [platform.md](../domains/platform.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| SDK 依赖隔离 | 零内部业务依赖的 `internal/platform/tracex` 独占 `otel/sdk` 与 OTLP/HTTP 导出器；其余包仅依赖轻量 OTel API，纯领域叶子包保持零 OTel 依赖（`make arch-check` 守门） |
| 零开销关闭与停机顺序 | 未配置 `OTEL_EXPORTER_OTLP_ENDPOINT` 时显式安装无锁 `noop.TracerProvider` 与空传播器（热路径凭 `span.IsRecording()` 零分配短路）；进程停机由最外层 LIFO `defer` 在排空请求/点击/任务后最后刷盘 |
| 日志与异步链路串联 | `httpx.observe` 统一创建入口 Span（边缘网关剥离公网伪造 `traceparent`）；`logx.contextHandler` 自动注入顶层 `trace_id`/`span_id`/`trace_sampled` 并支持追踪对齐采样；`singleflight` 等待者与异步 `jobs`（`SpanKindConsumer`）均通过 `Span Link` 关联源头，`pgx.QueryTracer` 仅记脱敏 SQL 绝不记参数值 |

## 背景与备选方案

1. **为什么不用第三方全自动插桩库（`otelhttp` / `otelpgx` / `redisotel`）**：自动插桩库传递依赖重，且难以精细控制路由低基数命名、未开启时彻底避开全局占位锁开销及 `singleflight` Span Link；手写极薄 OTel API 封装代码更短且完全受控。
2. **为什么后台 `jobs` 用独立根 `SpanKindConsumer` + `Span Link` 而非同步父子 Span**：异步风控与 Webhook 退避重试跨度达数秒至数十分钟，若挂为创建请求的直接子 Span 会严重扭曲同步 API 的火焰图与耗时分布。

## 关键不变量

- 凡采样命中的 Trace，对应的 Canonical Access Log 强制保留不丢弃，保证从慢追踪反查结构化日志 100% 闭环。

## 不做什么

1. **不以 Tracing 替代 Prometheus `/metrics` 指标与直方图告警**（Jaeger 仅作为按需开启的诊断链路手段）。
2. **不为后台空轮询（200ms `Claim`、清理定时器）及 `/healthz`、`/readyz`、`/metrics` 探针生成根 Span**。
3. **绝不向外部不可信目标（`risk` 网页抓取、`webmeta`、`webhook` 出站）透传内部 `traceparent` 头**。

## 后果

- **收益**：HTTP 请求、缓存回源合并、PG 脱敏查询与跨进程异步 Outbox 任务形成完整 Logs / Metrics / Traces 互跳闭环，关闭追踪时热路径零分配损耗。
- **代价**：维护少量显式 Span 埋点代码与 `jobs.traceparent` 字段。
