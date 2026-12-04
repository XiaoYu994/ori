# 0012. 可选 Kafka + ClickHouse OLAP 点击分析扩展管线

- 状态：Accepted
- 日期：2026-12-04
- 相关：`0001`, `0002`, `0006`, `0007`, `0009`；完整实证见 [1 亿行 ClickHouse vs PG 17 容量拐点实测](../postmortems/2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md)，域实现见 [analytics.md](../domains/analytics.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 默认极简与按需开关 | 维持**单 PostgreSQL 为默认唯一有状态存储**；仅通过可选环境变量 `KAFKA_BROKERS` 与 `CLICKHOUSE_URL`（[olap.go](../../internal/platform/config/olap.go)）按需启用 OLAP 管线，留空时 100% 沿用既有 PG 统计读写路径 |
| 端到端数据流 | `redirector`（`internal/analytics/clickkafka` 经 `franz-go` 按 `link_id` 键写入标准 Kafka 协议）→ `console worker`（`internal/analytics/olap` 攒批列式写入 ClickHouse `ori_clicks` 触发 `AggregatingMergeTree`/`SummingMergeTree` 物化视图）→ `console serve`（`olap.Reader` 混合事实源查询） |
| 协议中立与本地栈 | 代码仅依赖标准 Kafka 线协议，不绑定特定 Broker 实现；本地可选 `docker compose --profile olap` 采用官方 `apache/kafka` KRaft 单节点（`-Xmx256m`）与 `clickhouse/clickhouse-server:24.8-alpine` |
| 攒批与防积压策略 | `worker` 消费组禁用自动提交，按 `OLAP_BATCH_SIZE`（默认 `5000`）或 `OLAP_FLUSH_INTERVAL`（默认 `2s`）攒批单次 `PrepareBatch` 写入 ClickHouse，防 `Too many parts`；写库成功后才提交位点（At-Least-Once） |
| 租户隔离与删链一致性 | `olap.Reader` 采用**混合事实源**：租户存在性、RLS 权限校验、配额/4 态统计、TopLinks 元数据与标签仍走 PG `REPEATABLE READ` RLS 只读事务，重型聚合查 ClickHouse；彻底删链在 `link.purge_stats` 中触发 ClickHouse 轻量删除（`mutations_sync = 0`），结合 PG 活跃元数据二次过滤确保隔离与删链即刻生效 |

## 背景与备选方案

2026-12-04 隔离实测（4 vCPU / 2 GiB）表明：千万级以下单 PG + 预聚合完全游刃有余；但单租户 90 天数据达到 `115 万`日统计行与 `515 万` UV 行时，组织看板 `OV_2` 在 PG 17 触发 `156 MB` 外排耗时 `6.2s~6.4s` 击穿 `5s` 超时，且高频 `UPDATE links.clicks` 导致 `0%` HOT Update。同规格 ClickHouse 写入 1 亿原始行达 `122 万行/s`、落盘仅 `2.41 GiB`，叠加 `AggregatingMergeTree` 物化视图后 90 天趋势 + `uniqCombined` UV 查询仅 `36 ms`（快 `177x`）。

备选方案评估：
1. **在 `redirector` 内直连 ClickHouse 批量写入**：拒绝。将重型 OLAP 驱动、schema 治理与背压重试拖入公开跳转热进程，违背 `cmd/redirector` 轻依赖边界，且 ClickHouse 维护抖动时缺少持久化缓冲。
2. **用 ClickHouse Kafka Engine 直接拉取**：拒绝。表引擎与消费组生命周期隐式耦合在 ClickHouse 内部，缺乏 Go 侧毒丸隔离、统一指标/日志可观测性与多环境可测性。
3. **强制切换全仓至 Kafka + ClickHouse**：拒绝。大幅抬高单机与中小规模运维门槛，违背“千万级以内守住单 PG 极简架构”的纪律。
4. **选定方案**：沿 `click.Store`、`analytics.StatsReader` 与 `analytics.OverviewReader` 既有接口做纯可选装配，由独立轻包 `internal/analytics/clickkafka` 供 `redirector` 写 Kafka，重型 `internal/analytics/olap` 仅由 `cmd/console` 引入。

## 不做什么

1. **不在默认模式引入 Kafka 或 ClickHouse 强依赖**：未配置对应环境变量时不建连、不改变 `make verify` / `smoke` 与现有 PG 行为。
2. **不在 OLAP 模式下把每次点击回写 PG `links.clicks`**：正是为了彻底消除亿级场景下 `links` 主表 `0%` HOT Update 写放大；单链与 TopLinks 累计展示在查询侧取 ClickHouse 与 PG 较大值。
3. **不在 ClickHouse 使用 `uniqExact` 替代 `uniqCombined`**：2 GiB 内存下 5,000 万行精确去重直接 OOM，采用 `< 0.6%` 误差的 `uniqCombinedStateIf` 换取数十倍内存节省。
4. **不为删链去同步改写租户级物化视图历史汇总**：租户级 `Summary`/`Daily`/`Dimensions` 沿用“反映保留期内真实历史流量”口径，删链仅异步清理 `ori_clicks`（轻量删除）与 `ori_link_hourly_agg`，由 PG 活跃过滤保证已删短链立即从单链详情与 `TopLinks`/`Tags` 消失。
5. **不引入 Flink / 分布式流计算或事务型 Exactly-Once**：At-Least-Once + 攒批写入足以匹配点击统计容忍口径，避免重型运维复杂度。

## 后果

- **收益**：单 PG 默认极简部署零负担；触及百万日行/千万 UV 拐点时无需改业务代码，通过环境变量平滑切换至 Kafka + ClickHouse 支撑亿级原始点击与毫秒级大盘；`cmd/redirector` 保持零 PG 分析 / ClickHouse 依赖。
- **代价**：启用 OLAP 扩展后新增 Kafka 与 ClickHouse 两个有状态运维面；消费端重启或再均衡期间存在极小概率重复计数（At-Least-Once），且租户级 UV 采用近似算法 `uniqCombined`（实测误差 `< 0.6%`）；OLAP 模式下 `links.clicks` 列不再随每次点击实时递增，管理列表按点击排序仍反映 PG 既有值。
