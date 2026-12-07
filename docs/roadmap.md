# 路线图与 SaaS 演进规划

本文件是项目**唯一的进度与规划事实源**：上半部分记录后续演进方向、暂缓项归档、上线前自检清单与 SQL 能力索引；下半部分为已完成里程碑总览（功能细节见 [领域活文档](domains/links.md)，架构取舍见 [ADR](adr/README.md)，压测实证见 [postmortems](postmortems/README.md)）。

---

## 一、里程碑收官状态、后续演进边界与暂缓项归档

后续新增扩展线或功能迭代开工前，仍需打通：**入口与能力降级 → `api/openapi.yaml` 契约（如涉 HTTP） → 事务与 RLS/审计/缓存 → 异步清理 → 并发/异常/实证测试**，收尾运行 `make selfcheck`（改动前端时同步运行 `make web-check`）并 Upsert 对应域文档。

### 路线图收官状态与超大规模演进边界

- **核心 SaaS 闭环（A1–D1）与双扩展线均已收官**：核心多租户闭环（17 表 RLS、RBAC、多方式认证、流式批量导入导出、自定义品牌域名与 L1+L2 两级跳转缓存）以及原定两大优先扩展线——**可选 Kafka + ClickHouse 亿级 OLAP 管线**（[ADR 0012](adr/0012-optional-kafka-clickhouse-olap-pipeline.md)、[analytics.md](domains/analytics.md)）与 **AI Agent 接入（`cmd/ori-mcp`，[mcp.md](mcp.md)）**——均已在 `main` 完成落地与全仓安全加固收口。
- **后续按需演进边界（五千万~亿级短链阶段再触发）**：当前默认单 PG + 可丢失 Redis 稳健覆盖千万级短链甜点区，单租户百万日行 / 数百万 UV 行拐点可零改代码切换 OLAP 管线；仅当全库短链突破五千万~亿级或单租户超数十万链宽泛词检索触顶时，再按 [1 亿行 ClickHouse vs PG 17 容量复盘](postmortems/2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md) 第五节推进全文检索外置与 `links` 分片演进。

### 闭环 D2：套餐订阅、额度包账本与平台级租户治理（已暂缓 / 放弃）

- **状态**：已暂缓 / 放弃（2026-12-04 战略收官归档）。
- **原因**：当前核心多租户 SaaS 闭环（17 表 RLS、RBAC、多方式认证、批量导入导出、自定义品牌域名）与高并发/容灾/可观测能力已完备，D2 偏重商业计费 CRUD，投入产出比低；后续演进优先聚焦上述可选 Kafka + ClickHouse OLAP 扩展线与 AI Agent（cmd/ori-mcp）接入。
- **保留技术参考线索**（日后如确需商业计费再按需查阅）：
  - `plans`、`subscriptions`（利用 **`EXCLUDE USING gist` + `tstzrange(starts_at, ends_at)`** 从数据库底层杜绝同租户时间重叠有效订阅）、`billing_events` 幂等事件去重与乱序版本号处理、本地 `fakebilling` 模拟网关；
  - `quota_ledger` Append-Only 不可变流水表（发放/消费/过期/冲红）+ 余额快照对账 SQL；
  - `tenants.suspended_at` 平台级冻结、动态 `risk_rules` 热刷新；前端权益页、**`Cmd+K` 全局命令面板**与**无首屏闪烁深色模式**。

---

## 二、全阶段上线前 6 问核对清单与 SQL 能力索引

每个闭环合并前逐项核对：
1. **入口与降级闭环**：控制台交互、空态与能力开关/权限降级（[ADR 0001](adr/0001-modular-monolith-and-package-boundaries.md)）是否一致？
2. **数据与安全闭环**：新租户表是否授权 `ori_tenant`、`ENABLE ROW LEVEL SECURITY`（不加 `FORCE`）并配零 `OR` fail-closed 策略？写操作是否必写审计且不阻塞跳转？缓存失效/覆盖是否处理？
3. **并发闭环**：是否存在双人编辑覆盖（乐观锁）、弱网重试（`Idempotency-Key`）或跨表锁序死锁？
4. **异常与幂等闭环**：外呼超时、回调乱序、Redis 抖动或慢延迟是否会留下脏数据？
5. **生命周期闭环**：每张新表一年后有多少行？谁按什么索引分批清理或按月 `DROP TABLE`？
6. **实证与同步闭环**：新 SQL 是否跑过 `EXPLAIN (ANALYZE, BUFFERS)`？是否跑通 `make selfcheck` / `make web-check`，并同步 `api/openapi.yaml`、`docs/domains/` 与（仅必要时）`docs/adr/`？

| 想专项实战的 SQL / 建模技能 | 对应阶段或闭环 |
| --- | --- |
| 窗口函数、7 日均线、`GROUPING SETS` + `FILTER`、`generate_series` | 闭环 C1（已实现，见 [analytics.md](domains/analytics.md)） |
| 批量写入吞吐（`unnest` vs `COPY`）与 Keyset 流式分页 | 闭环 C3（已实现，见 [links.md](domains/links.md) 与 [C3 复盘](postmortems/2026-11-29-c3-bulk-import-unnest-vs-copy-and-streaming-export.md)） |
| Expand-Contract 零停机迁移、`CONCURRENTLY`、`NOT VALID` / `VALIDATE` | 闭环 D1（已实现，见 [links.md](domains/links.md)） |
| `EXCLUDE USING gist` 时间区间排他约束与 Append-Only 账本流水 | 闭环 D2（已暂缓 / 放弃，保留技术线索见上文） |

---

## 三、已完成里程碑总览（阶段 1–16、SaaS 闭环 A1–D1 与扩展线）

### 核心工程阶段（阶段 1–16）

- [x] 阶段 1–4：随机 8 位 Base62 短码（[ADR 0004](adr/0004-random-short-codes.md)）、HTTP 路由命名空间（[ADR 0003](adr/0003-http-api-contract-error-model-and-idempotency.md)）、PostgreSQL 存储与 `golang-migrate` 迁移、优雅退出与中间件底座
- [x] 阶段 5：Prometheus 自建 Registry、Redis 写穿读缓存、冷缓存 `singleflight` + 双路舱壁保护与异步 `ClickRecorder`（[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](adr/0009-click-recording-and-analytics-storage.md)、[早期压测复盘](postmortems/2026-11-23-early-benchmarks-and-profiling.md)）
- [x] 阶段 6–8：拆分 `cmd/redirector` 与 `cmd/console`（[ADR 0001](adr/0001-modular-monolith-and-package-boundaries.md)）、短链 CRUD 与点击日聚合、回环 `pprof` 剖析与单写入者保留取舍（[ADR 0009](adr/0009-click-recording-and-analytics-storage.md)）
- [x] 阶段 9–10：租户限流、UTC 自然月创建配额（删除不返还）、`active/expired/disabled/banned` 独立状态与下架（[links.md](domains/links.md)）
- [x] 阶段 11–13：用户/组织/RBAC（OIDC + GitHub）、`jobs` Outbox + 异步防 SSRF 风控、租户自助闭环与 `web/` 前端控制台（[ADR 0010](adr/0010-postgres-outbox-jobs-and-worker-isolation.md)、[auth-tenancy.md](domains/auth-tenancy.md)）
- [x] 阶段 14–16：不可变审计日志、Webhook 投递与异步邀请邮件、12 表 PostgreSQL RLS（[ADR 0006](adr/0006-postgres-rls-tenant-isolation.md)）、OpenTelemetry 追踪与 `logx` 宽访问日志（[ADR 0011](adr/0011-opentelemetry-tracing-and-log-correlation.md)）
- [x] 架构审查加固 & 模块化插件演进：四批系统加固（`arch-check`、运维端口、可信代理、按月分区与 `DROP TABLE`）、`TxHook`/`AuthMethod`/`Module`/`WorkerModule` 插件架构、5 分钟短 TTL 减法、分层 YAML+Env 配置与分层 URL 风控漏斗（[ADR 0001](adr/0001-modular-monolith-and-package-boundaries.md)、[ADR 0002](adr/0002-layered-config-and-secret-separation.md)、[ADR 0007](adr/0007-timeseries-partitioning-and-retention.md)、[jobs-integrations.md](domains/jobs-integrations.md)）
- [ ] （可选练习）将 `Authorizer` 替换为 Casbin 实现验证策略模式边界

### SaaS 闭环演进（A1–D1 与扩展线）

- [x] **闭环 A1 + 多通道 OTP**：全登录方式通用的直兑邀请链接（`orii_` 令牌 `token_hash`、终态剥离邮件载荷令牌）、Phone OTP 与 Email OTP 及统一 `otp_challenges` 模型（[auth-tenancy.md](domains/auth-tenancy.md)）
- [x] **点击分析 V2**：Bot 去噪、6 维体系（淘汰 `client`）、零 I/O GeoIP、24h 小时分区表、扫码归因 `?qr=1` 与 PG UV 边界锁定（[ADR 0009](adr/0009-click-recording-and-analytics-storage.md)、[analytics.md](domains/analytics.md)）
- [x] **闭环 A2**：个人账号设置、多身份绑定/防并户/防锁死解绑、`Link CSRF` 防护与多设备会话 HOT Update 治理（[auth-tenancy.md](domains/auth-tenancy.md)）
- [x] **闭环 A3**：RLS 全覆盖兜底、短链协作（`title`/`created_by`/乐观锁 `version`/30 天回收站）、多对多标签（`FOR SHARE` 防孤儿行）与前端 `React.lazy` 拆包自愈（[links.md](domains/links.md)、[web/README.md](../web/README.md)）
- [x] **闭环 B1**：统一扁平错误模型（不做 2xx 信封）、OpenAPI 3.1 单一契约源双向校验、`Idempotency-Key` 写幂等与前端 Zod/RHF 表单升级（[ADR 0003](adr/0003-http-api-contract-error-model-and-idempotency.md)、[platform.md](domains/platform.md)）
- [x] **闭环 B2**：短链 8 位精确探针 + `pg_trgm` GIN 与 `audit_logs` 分区裁剪、复合游标、受控 JSONB 探针及 10 万行 `EXPLAIN` 实证（[B2 调优复盘](postmortems/2026-11-28-link-search-trgm-and-audit-partition-tuning.md)）
- [x] **闭环 B3**：`internal/platform/ratelimit/redisrl` 分布式 Lua GCRA 限流与平滑降级、多副本缓存击穿实测取舍、`internal/platform/chaos` 混沌演练、PG 线上诊断 SOP 与前端 429 倒计时（[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)、[B3 复盘](postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md)）
- [x] **闭环 C1**：组织级宏观数据看板（`GET /api/v1/analytics/overview`，零迁移 `REPEATABLE READ` + 5 条分析 SQL + 10 万级跨分区实证 + `features/overview/` 手绘风 SVG 图表，[analytics.md](domains/analytics.md)）
- [x] **闭环 C2**：SSE 跨副本实时事件推送（`worker -> Redis Pub/Sub -> console serve (GET /api/v1/events) -> web` 零迁移 Notify-then-Fetch、流式路由短超时豁免、单连接复用 Pub/Sub、停机广播与 `useEventSource` 缓存联动，[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)、[platform.md](domains/platform.md)）
- [x] **垂直模块与底座分层重构**：抽离 `internal/pgtx` 并瘦身 `internal/console` 为纯控制面 HTTP 外壳，退役旧 `postgres` 包，按垂直域拆分 `webhook`/`analytics`/`risk`/`sse`/`audit`/`identity`/`link` 并将 14 个零业务依赖底座包统一归位至 `internal/platform/`（含 `pgdb`/`redisdb`），由 `make arch-check` 锁定单向 DAG 依赖（[ADR 0001](adr/0001-modular-monolith-and-package-boundaries.md)、[architecture.md](architecture.md)）
- [x] **闭环 C3**：CSV 批量导入与流式导出报表闭环（`internal/platform/csvx` `io.Pipe` + 公式注入防御、`GET /api/v1/{links,audit-logs}/export` Keyset 流式导出、`POST /api/v1/links/bulk` 部分成功批量操作、`/api/v1/link-imports*` + `link.bulk_import` 断点分块与 `unnest` 批量落库、14 表 RLS 扩展、前端 `@tanstack/react-virtual` 虚拟列表与 `BulkImportDialog`，[links.md](domains/links.md)、[jobs-integrations.md](domains/jobs-integrations.md)、[platform.md](domains/platform.md)、[C3 复盘](postmortems/2026-11-29-c3-bulk-import-unnest-vs-copy-and-streaming-export.md)）
- [x] **体验与治理完善 + 一键演示环境**：短链自动抓取标题（`internal/platform/webmeta` + `POST /api/v1/links/fetch-title`）与 `unique_visitors` 原子维护及排序（迁移 `030`）、组织重命名/退出/软删解散与 `tenant.purge` 异步回收（迁移 `031`）、`audit_logs` `actor_kind`/`actor_id` 过滤与 Webhook `link.restored` / `429 Retry-After` 完善（迁移 `032`），以及 `console demo seed [--reset]` + `DemoAuthMethod`（`DEMO_MODE`）+ `make demo` 一键演示栈（[links.md](domains/links.md)、[analytics.md](domains/analytics.md)、[auth-tenancy.md](domains/auth-tenancy.md)、[jobs-integrations.md](domains/jobs-integrations.md)、[platform.md](domains/platform.md)）
- [x] **点击分片并行落库与分析表结构深度调优**：`click.Recorder` 按 `LinkID` 分片并行写入 + 点击事务级 `synchronous_commit = off`（实测写吞吐提升 `3.7x ~ 8.3x`）、迁移 `033` 引入按月分区与 RLS 保护的 `tenant_dimension_daily` 租户维度预聚合表（16 表 RLS，组织看板维度聚合提速 `180.5x`）、重建 `idx_links_tenant_expiring` 覆盖 `expires_at` 消除 `status=expired` 全表扫描、单链统计单遍窗口查询与零访客表扫描，以及 `linkcache.DeleteCodes` 缓存键事实源收口（[ADR 0009](adr/0009-click-recording-and-analytics-storage.md)、[analytics.md](domains/analytics.md)、[links.md](domains/links.md)、[分片与预聚合调优复盘](postmortems/2026-12-02-sharded-click-recorder-and-analytics-schema-optimization.md)）
- [x] **跳转读路径 L1 近端缓存与跨副本 Pub/Sub 失效**：基于 `otter/v2` 在 `redirector` 落地有界进程内 L1 缓存（默认 `32768` 条、正 `30s`/负 `10s`）+ Pipeline 零额外 RTT 广播失效（`ori:link:inv`）+ 64 分片无锁 `invSeq` 双检防脏回填 + 断连清空自动旁路；真实 Redis 7 对拍缓存并发提速 `663x`（`0 allocs/op`）、全栈 64 并发 HTTP 302 提速 `2.42x+`（`72.0k req/s`）且 Redis 读命令直降 `-99.999%`（[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)、[links.md](domains/links.md)、[L1 近端缓存实证](postmortems/2026-12-02-l1-local-cache-and-pubsub-invalidation.md)）
- [x] **闭环 D1：自定义品牌域名与自定义短码（Expand-Contract 零停机演进）**：通过迁移 `034..037` 完成零停机 Expand-Contract（第 17 张 RLS 表 `domains`、`links.domain_id`、`CONCURRENTLY` 组合唯一索引 `(COALESCE(domain_id, 0), code)`、`VALIDATE CONSTRAINT` 与旧约束收缩）；`redirector` 支持默认域 `/r/*` 与已验证品牌域 `/{slug}`（`/internal/tls-ask` 对接生产 `Caddyfile` 按需 ACME TLS）、`ori:v2:link:<host>:<code>` 升维两级缓存及 `InvalidateDomain` 驱逐；`console` 与 `worker` 落地 `/api/v1/domains*`、自定义短码 `3..64` 位与保留路径黑名单、`?domain_id=` 歧义消除、`domain.verify` DNS TXT 异步核验与 SSE 推送，以及前端品牌域名管理页与多域名交互（[links.md](domains/links.md)、[auth-tenancy.md](domains/auth-tenancy.md)、[jobs-integrations.md](domains/jobs-integrations.md)、[platform.md](domains/platform.md)）
- [x] **可选 Kafka + ClickHouse 亿级 OLAP 扩展管线**：基于 `4 vCPU / 2 GiB` 容器 1 亿行实测标定单 PG 拐点，沿 `click.Store` / `OverviewReader` 边界落地 `internal/analytics/clickkafka` 与 `internal/analytics/olap` 按需双轨切换、物化视图 `uniqCombined` 毫秒级聚合及 `links.clicks` 零写放大隔离（[ADR 0012](adr/0012-optional-kafka-clickhouse-olap-pipeline.md)、[analytics.md](domains/analytics.md)、[1 亿行 ClickHouse vs PG 17 容量复盘](postmortems/2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md)）
- [x] **独立纯 Go MCP 服务（`cmd/ori-mcp`）与全仓安全加固**：构建零数据库/Redis 直连依赖的 stdio MCP Server，经标准 REST API + 最小权限 API Key 暴露短链管理与统计工具；完成迁移 `038` `(tenant_id, code)` 在线索引与跨租户缓存/认证/并发锁序系统性收口（[mcp.md](mcp.md)、[links.md](domains/links.md)、[auth-tenancy.md](domains/auth-tenancy.md)）
