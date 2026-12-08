# 问题复盘与调优记录（Postmortems）

本目录记录“向后看的真相”——深度排查、架构复审、性能压测基线、剖析对比与混沌演练：出了什么问题、怎么用数据复现、根因是什么、修前修后对比，以及沉淀了什么防再犯护栏。

与 [ADR](../adr/README.md) 及 [领域活文档](../domains/links.md) 的分工：

- `docs/adr/` 记录**向前看的架构取舍与“不做什么”**（为什么选方案 A 而不是方案 B）。
- `docs/domains/` 记录**当前各业务域的实现全貌与日常约束**。
- `docs/postmortems/` 记录**向后看的问题排查、压测基线与验证证据**（现象、复现、`EXPLAIN`/`pprof` 数据、根因与护栏）。
- 不涉及架构变更或深层排障的普通小 bug，只写清晰的 Git Commit 正文和回归测试，不单独建文档。

## 命名

`YYYY-MM-DD-短标题.md`，例如 `2026-11-24-postgres-schema-and-query-audit.md`。

## 索引

| 日期 | 标题 | 来源 | 关联 |
| --- | --- | --- | --- |
| 2026-11-23 | [早期基准压测、多副本故障演练与点击剖析汇总（11-12 ~ 11-23）](2026-11-23-early-benchmarks-and-profiling.md) | 阶段 5–12 压测与剖析 | [ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)、[ADR 0010](../adr/0010-postgres-outbox-jobs-and-worker-isolation.md) |
| 2026-11-24 | [PostgreSQL 索引失效、队列积压雪崩与租约 ABA 覆盖审查](2026-11-24-postgres-schema-and-query-audit.md) | 架构审查 | [jobs-integrations.md](../domains/jobs-integrations.md)、[ADR 0010](../adr/0010-postgres-outbox-jobs-and-worker-isolation.md) |
| 2026-11-24 | [日志体系与可观测性架构审查](2026-11-24-logging-system-audit.md) | 架构审查 | [platform.md](../domains/platform.md)、[ADR 0011](../adr/0011-opentelemetry-tracing-and-log-correlation.md) |
| 2026-11-24 | [全量架构深度审查与四批次系统加固复盘](2026-11-24-full-architecture-audit.md) | 架构审查 | [ADR 0001](../adr/0001-modular-monolith-and-package-boundaries.md)、[ADR 0007](../adr/0007-timeseries-partitioning-and-retention.md) |
| 2026-11-28 | [10 万行合成数据验证短链 pg_trgm 检索、RLS 下推阻断与审计分区裁剪](2026-11-28-link-search-trgm-and-audit-partition-tuning.md) | 闭环 B2 | [links.md](../domains/links.md)、[jobs-integrations.md](../domains/jobs-integrations.md)、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md) |
| 2026-11-28 | [分布式 Redis Lua 限流、多副本缓存击穿对比、慢依赖混沌演练与 PG 诊断复盘](2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md) | 闭环 B3 演练与压测 | [ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[platform.md](../domains/platform.md) |
| 2026-11-29 | [PostgreSQL RLS 禁用直接 COPY 实证、unnest 批量导入吞吐基线与流式 CSV 并发边界复盘](2026-11-29-c3-bulk-import-unnest-vs-copy-and-streaming-export.md) | 闭环 C3 压测与验证 | [links.md](../domains/links.md)、[platform.md](../domains/platform.md)、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md) |
| 2026-11-30 | [Ori v1.0 封版前全量质量验收与标杆压测报告](2026-11-30-v1-release-boundary-and-load-benchmark.md) | v1.0 封版压测与对抗演练 | [早期基准压测汇总](2026-11-23-early-benchmarks-and-profiling.md)、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md) |
| 2026-11-30 | [Go 运行时剖析、逃逸分析与跳转热路径低分配优化实证](2026-11-30-go-runtime-escape-analysis-and-hotpath-optimization.md) | Go 性能与运行时专题 | [v1.0 标杆压测报告](2026-11-30-v1-release-boundary-and-load-benchmark.md)、[ADR 0011](../adr/0011-opentelemetry-tracing-and-log-correlation.md)、[platform.md](../domains/platform.md) |
| 2026-12-02 | [点击按链分片并行落库、PostgreSQL HOT 盲区与租户维度预聚合调优实证](2026-12-02-sharded-click-recorder-and-analytics-schema-optimization.md) | 架构审查与压测实证 | [ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)、[ADR 0007](../adr/0007-timeseries-partitioning-and-retention.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)、[analytics.md](../domains/analytics.md) |
| 2026-12-02 | [跳转读路径 L1 近端缓存、Pub/Sub 毫秒级失效与并发防脏回填实证](2026-12-02-l1-local-cache-and-pubsub-invalidation.md) | 百倍性能推演与压测实证 | [ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)、[links.md](../domains/links.md) |
| 2026-12-04 | [容量边界全景评估、24 表设计审查、亿级演进推演与 1 亿行 ClickHouse vs PostgreSQL 17 实测对比](2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md) | 容量规划与 OLAP 实证压测 | [ADR 0004](../adr/0004-random-short-codes.md)、[ADR 0005](../adr/0005-app-level-referential-integrity.md)、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)、[ADR 0010](../adr/0010-postgres-outbox-jobs-and-worker-isolation.md)、[analytics.md](../domains/analytics.md) |
| 2026-12-08 | [Ori v1.2.2 生产真机极限压测、安全防护与故障演练报告](2026-12-08-prod-staging-limit-load-and-chaos-drill.md) | 生产真机极限压测与混沌演练 | [ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)、[v1.0 标杆压测报告](2026-11-30-v1-release-boundary-and-load-benchmark.md) |

## 模板

见 [template.md](template.md)。
