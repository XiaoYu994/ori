# 架构决策记录（ADR）

ADR（Architecture Decision Record）只记录**跨模块、高逆转成本的架构权衡与明确“不做什么”**，避免日后只看代码不知道为什么当初拒绝了备选方案 B。

## 与其他文档的分工

- **业务功能、状态机、扩展点与日常约束**：直接维护在对应的 [领域活文档](../domains/links.md)（随迭代 **Upsert 覆盖更新**，不在每次做普通需求时新开 ADR）。
- **HTTP 字段与错误码**：以 [api/openapi.yaml](../../api/openapi.yaml) 为唯一事实源；数据库表结构以 [migrations/](../../migrations) 为唯一事实源。
- **压测、剖析与故障实证**：记录在 [问题复盘库](../postmortems/README.md)。

## 状态与编号约定

- 状态：`Proposed`（提议中）、`Accepted`（已采纳）、`Superseded by ADR NNNN`（已被取代）、`Deprecated`（不再推荐）。
- 命名：`NNNN-短标题.md`，按架构主题正交收敛并保持连续四位编号；源码与配置文件注释只写就地 Why，不绑定 ADR 编号（由 `make doc-check` 守门）。

## 核心 ADR 索引（12 篇）

### 1. 顶层架构、配置与 HTTP 契约底座

| 编号 | 标题 | 状态 |
| --- | --- | --- |
| [0001](0001-modular-monolith-and-package-boundaries.md) | 模块化单体、三进程隔离与垂直模块分包 | Accepted |
| [0002](0002-layered-config-and-secret-separation.md) | 分层配置架构（YAML + 密钥走 Env）与不可变启动配置 | Accepted |
| [0003](0003-http-api-contract-error-model-and-idempotency.md) | HTTP 路由命名空间、统一错误模型、OpenAPI 契约与写幂等 | Accepted |

### 2. 数据建模、分片边界与租户安全

| 编号 | 标题 | 状态 |
| --- | --- | --- |
| [0004](0004-random-short-codes.md) | 加密随机 Base62 短码与碰撞重试 | Accepted |
| [0005](0005-app-level-referential-integrity.md) | 应用层引用完整性与无数据库外键 | Accepted |
| [0006](0006-postgres-rls-tenant-isolation.md) | PostgreSQL 行级安全（RLS）作为租户隔离第二道防线 | Accepted |
| [0007](0007-timeseries-partitioning-and-retention.md) | 时序统计表与审计日志的按月范围分区及保留期治理 | Accepted |

### 3. 缓存韧性、点击统计、异步任务与可观测性

| 编号 | 标题 | 状态 |
| --- | --- | --- |
| [0008](0008-redis-cache-ratelimit-and-pubsub.md) | 可选 Redis 边界：短 TTL 读缓存、分布式限流与跨副本事件通知 | Accepted |
| [0009](0009-click-recording-and-analytics-storage.md) | 异步分片记录点击与 OLTP 统计存储边界 | Accepted |
| [0010](0010-postgres-outbox-jobs-and-worker-isolation.md) | PostgreSQL Outbox 可靠后台任务、按 Kind 抢占与死信分流 | Accepted |
| [0011](0011-opentelemetry-tracing-and-log-correlation.md) | OpenTelemetry 分布式追踪与日志关联 | Accepted |
| [0012](0012-optional-kafka-clickhouse-olap-pipeline.md) | 可选 Kafka + ClickHouse OLAP 点击分析扩展管线 | Accepted |

## 模板与准入门槛

见 [template.md](template.md)。只有满足以下任一条件时才新开 ADR（控制篇幅 `<= 100` 行，一篇一事；若与存量主题同源，优先就地更新对应 ADR）：

1. 改变核心基础设施、存储模型、公共协议或安全边界；
2. 存在至少 2 个合理架构方案且逆转成本高，需要记录取舍依据；
3. 明确决定**不做什么**，且该选项极易被后续协作者或 AI 反复提议加码。
