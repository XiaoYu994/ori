# 架构决策记录（ADR）

ADR（Architecture Decision Record）只记录**跨模块、高逆转成本的架构权衡与明确“不做什么”**，避免日后只看代码不知道为什么当初没有选方案 B。

## 与其他文档的分工

- **业务功能、状态机、扩展点与日常约束**：直接维护在对应的 [领域活文档](../domains/)（随迭代 **Upsert 覆盖更新**，不在每次做新需求时新开一篇 ADR）。
- **HTTP 字段与错误码**：以 [api/openapi.yaml](../../api/openapi.yaml) 为唯一事实源；数据库表结构以 [migrations/](../../migrations) 为唯一事实源。
- **压测、剖析与故障实证**：记录在 [问题复盘库](../postmortems/README.md)。

## 状态与编号约定

- 状态：`Proposed`（提议中）、`Accepted`（已采纳）、`Superseded by ADR XXXX`（已被取代）、`Deprecated`（不再推荐）。
- 命名：`NNNN-短标题.md`，编号递增不复用；历史重构整理或合流后允许保留原编号**跳号**，避免打断既有代码与提交关联。

## 核心 ADR 索引（20 篇）

### 1. 架构边界、进程划分与配置

| 编号 | 标题 | 状态 |
| --- | --- | --- |
| [0001](0001-api-versioning-and-route-namespace.md) | API 版本和路由命名空间 | Accepted |
| [0009](0009-process-split-and-credentials.md) | 两个进程、一种租户身份 | Accepted |
| [0024](0024-process-boundary-and-ops-isolation.md) | 进程边界净化、运维端口隔离、可信代理链与鉴权前限流 | Accepted |
| [0029](0029-modular-feature-plugins.md) | 模块化特性插件架构与垂直特性装配 | Accepted |
| [0035](0035-layered-config-and-secret-separation.md) | 分层配置架构（YAML + 密钥走 Env）与配置精简 | Accepted |
| [0048](0048-vertical-module-package-layout.md) | 底座层与垂直业务模块分包规范 | Accepted |

### 2. 数据存储、分片边界与租户隔离

| 编号 | 标题 | 状态 |
| --- | --- | --- |
| [0002](0002-random-short-codes.md) | 随机短码 | Accepted |
| [0010](0010-app-level-referential-integrity.md) | 引用完整性放在应用层，不使用数据库外键 | Accepted |
| [0026](0026-timeseries-partitioning-and-retention.md) | 时序统计表与审计日志的按月范围分区及保留期治理 | Accepted |
| [0028](0028-postgres-rls-tenant-isolation.md) | PostgreSQL 行级安全（RLS）作为租户隔离第二道防线 | Accepted |

### 3. 缓存、异步任务与风控

| 编号 | 标题 | 状态 |
| --- | --- | --- |
| [0006](0006-redis-cache-design.md) | Redis 读缓存设计、冷缓存保护与短 TTL 减法 | Accepted |
| [0007](0007-async-click-recording.md) | 异步批量记录点击与按链分片并行落库 | Accepted |
| [0020](0020-background-jobs-and-async-risk-scan.md) | PostgreSQL Outbox 可靠后台任务与按 Kind 隔离抢占 | Accepted |
| [0034](0034-layered-risk-scan-and-ai-judge.md) | 分层 URL 风控漏斗（规则 + 威胁情报 + 净文本 + AI 研判）与死信治理 | Accepted |

### 4. API 契约、幂等与分布式韧性

| 编号 | 标题 | 状态 |
| --- | --- | --- |
| [0042](0042-api-error-model-and-envelope-policy.md) | 统一 API 错误模型、响应信封策略与 HTTP 横切边界 | Accepted |
| [0043](0043-openapi-contract-and-idempotency-keys.md) | OpenAPI 3.1 单一契约源与 `Idempotency-Key` 写幂等 | Accepted |
| [0045](0045-distributed-redis-ratelimit-and-slow-dependency-resilience.md) | 分布式 Redis Lua 限流与多副本缓存击穿对比实证 | Accepted |
| [0047](0047-sse-realtime-events.md) | SSE 跨副本实时事件推送与 Notify-then-Fetch 边界（闭环 C2） | Accepted |

### 5. 点击分析存储边界与可观测性

| 编号 | 标题 | 状态 |
| --- | --- | --- |
| [0032](0032-opentelemetry-tracing-and-log-correlation.md) | OpenTelemetry 分布式追踪与日志关联 | Accepted |
| [0038](0038-click-analytics-v2-dimensions-hourly-and-bot-filtering.md) | 点击分析存储边界：UV 唯一事实源、Bot 去噪与零 I/O GeoIP | Accepted |

## 模板与准入门槛

见 [template.md](template.md)。只有满足以下任一条件时才新开 ADR（控制篇幅 `<= 100` 行，一篇一事）：

1. 改变核心基础设施、存储模型、公共协议或安全边界；
2. 存在至少 2 个合理架构方案且逆转成本高，需要记录取舍依据；
3. 明确决定**不做什么**，且该选项极易被后续协作者或 AI 反复提议加码。
