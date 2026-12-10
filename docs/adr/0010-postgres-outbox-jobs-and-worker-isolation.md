# 0010. PostgreSQL Outbox 可靠后台任务、按 Kind 抢占与死信分流

- 状态：Accepted
- 日期：2026-11-23（2026-11-24 补 Fencing Token；2026-11-27 补按 `kind` 白名单抢占与外部不可达 `job.Skip` 分流）
- 相关：`0001`, `0006`, `0008`, `0011`；7 类任务与风控/Webhook 细节见 [jobs-integrations.md](../domains/jobs-integrations.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 事务内 Outbox 载体 | 采用 **PostgreSQL `jobs` 表 + `FOR UPDATE SKIP LOCKED`**（`internal/platform/job`）；业务写经 `pgtx.TxHook` 在同一数据库事务原子入队（附 `traceparent`），由独立 `cmd/console worker` 消费 |
| 按 `kind` 白名单隔离抢占 | `job.ClaimParams.Kinds` 沿 `kind` 前导部分索引仅抢占当前 worker 已注册类型；未知类型直接跳过，**防止滚动发布期间旧版 worker 把新版任务误判打入 `dead`** |
| 两段式租约与防 ABA | 抢占短事务立即提交释放 DB 连接（外部 HTTP/SMTP 绝不持连接池锁）；回写强制核对单调递增 **`jobs.lock_version` Fencing Token** 消除超租约恢复后的 ABA 覆盖 |
| 公平上限与死信错误分流 | 按 `tenant_id` 递归松散索引扫描限制单租户并发软上限（配合槽位释放即时唤醒）；仅载荷损坏或永久内部契约错误入 `dead`，外部不可信目标不可达/SSRF 拦截（如 `link.risk_scan`）记业务指标后走 `job.Skip` 收尾 |

## 背景与备选方案

1. **为什么不用 Redis 队列（Streams / List / asynq）或提前引入 Kafka / RabbitMQ**：业务主表写入与任务入队必须在同一 PG 事务原子提交（防“建链成功但漏风控/漏发 Webhook”），且须守住 [ADR 0008](0008-redis-cache-ratelimit-and-pubsub.md)“Redis 可丢失”边界；当前百级/秒后台吞吐远未触及独立 MQ 拐点，且即便未来接入 Kafka，事务 Outbox 表仍是必要前置，只需在 `job.Queue` 接口后加 relay 即可平滑演进。
2. **为什么严格区分 `dead` 死信与 `job.Skip` 外部跳过**：租户提交的短链目标常包含私网地址、停机域名或慢速死站，若重试耗尽一律打入 `dead` 会持续误触 `OriJobsDead` 生产告警并掩盖真正的内部代码故障；同样，风控抓取坚持 `safehttp` 净文本脱壳 + 轻量 HTTP 防腐层，不把不可信外网重负引入 worker。

## 关键不变量

- `ClaimParams.Kinds` 为空时零查询直接返回；已显式关闭的内置特性（如 `FEATURE_RISK_SCAN=false`）由 `disabledSkipHandler` 注册 `job.Skip` 排空存量任务，与滚动发布“未知新 `kind`”职责正交。
- Lease Reaper 限批回收超时租约；终态敏感临时字段（如邀请邮件 `token`）在完成/死信时原子剥离；`done` 与 `dead` 按保留期周期分批清理。

## 不做什么

1. **不引入独立消息队列中间件（Kafka / RabbitMQ / NATS），也不把可靠任务放进 Redis**。
2. **不为不同 `kind` 拆分多张队列表或建表分区**（靠 `kind` 前导部分索引 + 周期批删维持轻量表体积）。
3. **不在抢占事务内执行任何外部网络 I/O，不在 `cmd/redirector` 引入任何任务包，也不在 worker 中引入无头浏览器或重型 AI 编排框架**。

## 后果

- **收益**：零额外基础设施下同时实现强一致事务入队、多副本无锁争抢、滚动升级零丢单、租约自愈与精准死信告警。
- **代价**：`jobs` 表状态更新频繁，依赖 `worker` 定时清理终态行与 PostgreSQL `autovacuum` 维持页紧凑度。
