# 0020. PostgreSQL Outbox 可靠后台任务与按 Kind 隔离抢占

- 状态：Accepted
- 日期：2026-11-23（2026-11-24 加固 Fencing Token；2026-11-27 补按 `kind` 白名单抢占）
- 相关：`0006`, `0009`, `0010`, `0029`, `0032`, `0034`；任务消费细节见 [jobs-integrations.md](../domains/jobs-integrations.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 队列载体 | 采用 **PostgreSQL 事务内 Outbox（`jobs` 表）+ `FOR UPDATE SKIP LOCKED`**；由独立进程 `cmd/console worker` 消费，暂不引入 Kafka / RabbitMQ / Redis 持久队列 |
| 按 `kind` 隔离抢占 | `job.ClaimParams.Kinds` 仅抢占当前 worker 已注册的 `kind` 白名单，沿 `kind` 前导部分索引扫描；未知类型直接跳过，**禁止旧版本 worker 在滚动发布期间把新类型误杀进 `dead`** |
| 租约与并发防 ABA | 两段式短事务抢占（外部 I/O 不持 DB 连接）；使用单调递增 **`jobs.lock_version` Fencing Token** 校验回写，彻底消除同 `WorkerID` 下的 ABA 覆盖 |
| 公平调度与清理 | 可选按 `tenant_id` 软上限递归松散索引扫描 + `LATERAL`（`ordered_candidates AS MATERIALIZED`）；Lease Reaper 限批回收过期租约；`done`/`dead` 周期分批清理 |

## 背景与备选方案

1. **为什么不用 Redis Streams / List / asynq**：业务写与任务入队必须在同一 PostgreSQL 事务提交（防“写成功但漏审/漏发 Webhook”），且必须守住 [ADR 0006](0006-redis-cache-design.md)“Redis 可丢失、挂了可降级”的边界。
2. **为什么不直接引入 Kafka / RabbitMQ**：当前吞吐量（单核可轻易处理百级/秒）与同库部署形态远未到引入外部 Broker 的拐点；且即使将来引入 Kafka，Outbox 表依然是保障原子入队的必要前置组件，届时只需加轻量 relay 即可平滑演进，`internal/job.Queue` 接口已解耦底层实现。
3. **为什么要加 `Kinds` 白名单与 `lock_version`**：滚动发布时新老 worker 混跑，若老 worker 抢到新 `kind` 并按“未注册任务”打入 `dead` 会导致不可逆丢单；单靠 `locked_by` 标识无法防止同一进程内旧协程超租约恢复后覆盖新协程，必须使用单调代次 `lock_version`。

## 关键不变量

- `ClaimParams.Kinds` 过滤为空时零查询直接返回；未注册 `kind` 若意外返回改走可重试退避而非 `Permanent`。
- 已明确关闭的内置特性（如 `FEATURE_RISK_SCAN=false`）仍由 `HandleDisabled` 注册 `job.Skip` 收尾存量任务，与滚动发布“未知新 `kind`”职责分明。
- `Create`/`Update` 等核心入队点均通过 `postgres.TxHook`（[ADR 0029](0029-modular-feature-plugins.md)）在核心写事务内同步插入，失败同事务回滚不留孤儿任务；并附带 `traceparent` 供 OTel Consumer Span Link 关联（[ADR 0032](0032-opentelemetry-tracing-and-log-correlation.md)）。

## 不做什么

1. **不引入独立 MQ 中间件（Kafka / RabbitMQ / NATS）**，也不把任务队列放进 Redis。
2. **不为不同 `kind` 拆分多张队列表或建表分区**：用 3 个 `kind` 前导部分索引加周期清理 `done`/`dead` 即可。
3. **不在抢占事务内运行任何外部 HTTP / SMTP 请求**；也不在 `cmd/redirector` 引入任何任务队列依赖。

## 后果

- 在零新增基础设施组件前提下获得强一致事务入队、多副本无冲突抢占、滚动升级安全与租约崩溃自愈；`jobs` 表高频写入依赖 `worker` 按时清理 `done`/`dead` 与 PostgreSQL autovacuum 保持健康。
