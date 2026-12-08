# 路线图与 SaaS 演进规划

本文件是项目**唯一的进度与规划事实源**：上半部分记录当前收官状态、后续演进触发条件与上线前自检清单；下半部分归档已交付里程碑（具体设计细节见 [业务域活文档](domains/links.md)，架构取舍见 [ADR](adr/README.md)，压测实证见 [postmortems](postmortems/README.md)）。

---

## 一、收官状态、超大规模演进边界与暂缓项

后续新增功能迭代仍遵循统一闭环：**入口与能力降级 → `api/openapi.yaml` 契约（如涉 HTTP） → 事务与 RLS/审计/缓存 → 异步清理 → 并发/异常/实证测试**，收尾运行 `make selfcheck`（涉前端加跑 `make web-check`）并更新对应域文档。

### 当前收官状态与下一阶段触发门槛

- **核心 SaaS 闭环（A1–D1）与双扩展线已全部收官**：17 表 RLS 多租户隔离、RBAC、多方式登录、流式批量导入导出、自定义品牌域名、L1+L2 两级跳转缓存，以及 **可选 Kafka + ClickHouse 亿级 OLAP 管线**（[ADR 0012](adr/0012-optional-kafka-clickhouse-olap-pipeline.md)）和 **双模 MCP Server 接入**（[mcp.md](mcp.md)）均已在主干落地。
- **五千万~亿级短链演进触发条件**：默认单 PG + 可选 Redis 稳健覆盖千万级短链区间，单租户百万日行统计拐点可零改代码开启 ClickHouse 管线；仅当全库短链突破五千万~亿级、或单租户数十万链宽泛词检索触顶时，再按 [1 亿行容量复盘](postmortems/2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md) 推进全文检索外置与 `links` 水平分片。

### 闭环 D2：商业计费订阅与额度账本（已暂缓归档）

- **状态与原因**：已于 2026-12-04 战略暂缓。核心多租户工程闭环与高并发/容灾/可观测底座已完备，商业计费 CRUD 对 Go 架构学习的边际收益较低。
- **保留建模参考线索**（日后如需商业化再启用）：
  - `subscriptions` 利用 PostgreSQL **`EXCLUDE USING gist` + `tstzrange(starts_at, ends_at)`** 从底层杜绝同租户有效订阅时间重叠，配合 `billing_events` 幂等去重与乱序版本保护；
  - `quota_ledger` Append-Only 不可变额度流水表（发放/消费/过期/冲红）+ 余额快照对账 SQL；
  - `tenants.suspended_at` 平台级冻结、动态 `risk_rules` 热刷新，以及前端 `Cmd+K` 命令面板与深色模式。

---

## 二、上线前 6 问核对清单与 SQL 实战索引

每个功能闭环合并前逐项核对：
1. **入口与降级**：控制台交互、空态提示是否与 `/api/v1/capabilities` 能力开关及权限降级一致？
2. **数据与安全**：新租户表是否授权 `ori_tenant`、开启零 `OR` fail-closed RLS（不加 `FORCE`）？写操作是否同事务写审计且不阻塞跳转？缓存覆盖与失效是否闭合？
3. **并发控制**：是否存在双人编辑覆盖（乐观锁）、弱网重提交（`Idempotency-Key`）或多表加锁顺序不一致引发的死锁？
4. **异常与容灾**：外呼超时、回调乱序、Redis 抖动或慢查询是否会留下半截脏数据？
5. **数据生命周期**：每张新表一年后增长多少行？由哪个后台任务按什么索引分批清理或按月 `DROP TABLE`？
6. **实证与契约同步**：新 SQL 是否跑过 `EXPLAIN (ANALYZE, BUFFERS)`？是否跑通 `make selfcheck` / `make web-check`，并同步 `api/openapi.yaml` 与 `docs/domains/`？

| 专项实战的 PostgreSQL / 建模技法 | 落地位置参考 |
| --- | --- |
| 窗口函数、7 日均线、`GROUPING SETS` + `FILTER`、`generate_series` 补零 | 闭环 C1（[analytics.md](domains/analytics.md)） |
| RLS 下 `unnest` 批量写入吞吐 vs `COPY` 限制、Keyset 流式分页 | 闭环 C3（[links.md](domains/links.md)、[C3 复盘](postmortems/2026-11-29-c3-bulk-import-unnest-vs-copy-and-streaming-export.md)） |
| Expand-Contract 零停机迁移、`CREATE INDEX CONCURRENTLY`、`NOT VALID` 约束 | 闭环 D1（[links.md](domains/links.md)） |
| `EXCLUDE USING gist` 时间区间排他约束与 Append-Only 账本流水 | 闭环 D2（已暂缓，线索见上文） |

---

## 三、已完成里程碑归档

### 基础工程演进（阶段 1–16）

- [x] **阶段 1–4：核心底座起手** — 8 位 Base62 随机短码（[ADR 0004](adr/0004-random-short-codes.md)）、HTTP 路由命名空间（[ADR 0003](adr/0003-http-api-contract-error-model-and-idempotency.md)）、PostgreSQL 双向迁移、中间件链与优雅停机。
- [x] **阶段 5：缓存、并发保护与异步采集** — 自建 Prometheus Registry、Redis 写穿读缓存、`singleflight` + 双路并发舱壁与异步 `ClickRecorder`（[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](adr/0009-click-recording-and-analytics-storage.md)、[早期压测复盘](postmortems/2026-11-23-early-benchmarks-and-profiling.md)）。
- [x] **阶段 6–8：读写进程拆分与剖析** — 拆分为 `cmd/redirector` 与 `cmd/console`（[ADR 0001](adr/0001-modular-monolith-and-package-boundaries.md)），落地短链 CRUD、点击日聚合与回环 `pprof` 剖析。
- [x] **阶段 9–10：配额与状态机** — 租户限流、UTC 自然月创建配额（删除不返还）以及 `banned > disabled > expired > active` 四态管理（[links.md](domains/links.md)）。
- [x] **阶段 11–13：多租户身份、风控与前端控制台** — 组织 RBAC（OIDC + GitHub）、`jobs` Outbox + 防 SSRF 异步风控，以及 React 前端工作台（[ADR 0010](adr/0010-postgres-outbox-jobs-and-worker-isolation.md)、[auth-tenancy.md](domains/auth-tenancy.md)）。
- [x] **阶段 14–16：合规审计、RLS 与全链路追踪** — 不可变审计日志、Webhook 与邀请邮件、PostgreSQL RLS 租户隔离（[ADR 0006](adr/0006-postgres-rls-tenant-isolation.md)）、OpenTelemetry 与 `logx` 宽日志（[ADR 0011](adr/0011-opentelemetry-tracing-and-log-correlation.md)）。
- [x] **系统架构加固与插件化** — 落地 `arch-check` 静态门禁、独立运维端口、月分区自动淘汰（[ADR 0007](adr/0007-timeseries-partitioning-and-retention.md)）、`TxHook`/`AuthMethod`/`Module`/`WorkerModule` 扩展点、分层配置（[ADR 0002](adr/0002-layered-config-and-secret-separation.md)）与四层 URL 风控漏斗（[jobs-integrations.md](domains/jobs-integrations.md)）。
- [ ] （可选练习）将 `Authorizer` 替换为 Casbin 实现以对照策略引擎边界。

### SaaS 闭环与高性能扩展（A1–D1 及双扩展线）

- [x] **闭环 A1：全登录方式邀请直兑与多通道 OTP** — 支持无邮箱/指定邮箱 `orii_` 直兑邀请链接，落地统一 `otp_challenges` 状态机驱动的手机与邮箱验证码登录（[auth-tenancy.md](domains/auth-tenancy.md)）。
- [x] **点击分析 V2** — 引入爬虫双口径隔离、6 维画像、离线 GeoIP、24h 小时分区表与二维码 `?qr=1` 归因（[ADR 0009](adr/0009-click-recording-and-analytics-storage.md)、[analytics.md](domains/analytics.md)）。
- [x] **闭环 A2：账号多身份治理与多设备会话** — 支持多身份绑定/防并户/防锁死解绑、OAuth Link CSRF 防护与多设备会话管理（[auth-tenancy.md](domains/auth-tenancy.md)）。
- [x] **闭环 A3：团队短链协作、回收站与多对多标签** — 落地乐观锁 `version`、30 天软删回收站、无外键 `FOR SHARE` 安全标签绑定及前端路由按需拆包（[links.md](domains/links.md)、[web/README.md](../web/README.md)）。
- [x] **闭环 B1：契约驱动与写接口幂等** — 统一扁平错误模型、OpenAPI 3.1 双向契约校验与前端类型生成，落地 `Idempotency-Key` 写幂等（[ADR 0003](adr/0003-http-api-contract-error-model-and-idempotency.md)、[platform.md](domains/platform.md)）。
- [x] **闭环 B2：三列模糊检索与审计分区调优** — 落地 `pg_trgm` GIN 搜索与 RLS `SECURITY DEFINER` 探针、`audit_logs` 分区裁剪与 10 万行 `EXPLAIN` 实证（[B2 调优复盘](postmortems/2026-11-28-link-search-trgm-and-audit-partition-tuning.md)）。
- [x] **闭环 B3：分布式限流与混沌容灾演练** — 实现 `redisrl` Lua GCRA 分布式限流与自动本地回落，完成多副本击穿对比与慢依赖混沌测试（[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)、[B3 复盘](postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md)）。
- [x] **闭环 C1 & C2：组织级数据看板与跨副本 SSE 推送** — 上线多维趋势对比看板与单连接复用 Redis Pub/Sub 的 Notify-then-Fetch 实时事件流（[analytics.md](domains/analytics.md)、[platform.md](domains/platform.md)）。
- [x] **垂直模块与 `internal/platform` 分层重构** — 抽离 `pgtx`、瘦身 `console` 为纯 HTTP 壳层，将 15 个零业务依赖底座归入 `internal/platform/` 并由 `arch-check` 锁定单向 DAG（[architecture.md](architecture.md)）。
- [x] **闭环 C3：流式 CSV 报表导出与异步批量导入** — 基于 `io.Pipe` 实现低内存流式导出与公式转义，基于分块 `unnest` 突破 RLS `COPY` 限制实现高速导入及前端虚拟列表（[links.md](domains/links.md)、[C3 复盘](postmortems/2026-11-29-c3-bulk-import-unnest-vs-copy-and-streaming-export.md)）。
- [x] **体验治理与一键演示环境** — 补齐网页标题自动抓取、UV 排序、组织重命名/退出/软删解散闭环，并提供 `make demo` 免密角色切换演示栈（[links.md](domains/links.md)、[auth-tenancy.md](domains/auth-tenancy.md)、[platform.md](domains/platform.md)）。
- [x] **点击分片并行写入与租户维度预聚合** — 按 `LinkID` 分片批写 + 事务级异步提交提速写吞吐 `3.7x~8.3x`，新增 `tenant_dimension_daily` 将组织看板维度聚合提速 `180.5x`（[analytics.md](domains/analytics.md)、[分片与预聚合复盘](postmortems/2026-12-02-sharded-click-recorder-and-analytics-schema-optimization.md)）。
- [x] **跳转读路径 L1 近端缓存** — 基于 `otter/v2` + Pipeline Pub/Sub 毫秒级失效与 `invSeq` 双检落地进程内缓存，64 并发 HTTP 302 达 `72.0k req/s`、Redis 读负载降 `-99.999%`（[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)、[L1 缓存实证](postmortems/2026-12-02-l1-local-cache-and-pubsub-invalidation.md)）。
- [x] **闭环 D1：自定义品牌域名与自定义短码** — 经 Expand-Contract 零停机迁移支持多域名绑定、DNS TXT 异步核验、Caddy 按需 TLS 与多域名两级缓存升维（[links.md](domains/links.md)）。
- [x] **扩展线 1：可选 Kafka + ClickHouse 亿级 OLAP 管线** — 完成 1 亿行容量实测标定单 PG 拐点，支持按环境变量无感切换 Kafka 采集与 ClickHouse 物化视图毫秒级看板聚合（[ADR 0012](adr/0012-optional-kafka-clickhouse-olap-pipeline.md)、[1 亿行 OLAP 复盘](postmortems/2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md)）。
- [x] **扩展线 2：双模 MCP Server 与全仓安全收口** — 提供远程无状态 Streamable HTTP（`POST /api/v1/mcp`）与本地 `ori-mcp` 二进制接入 AI Agent，并收口 RLS 租户点查索引与跨表并发锁序（[mcp.md](mcp.md)、[links.md](domains/links.md)）。
