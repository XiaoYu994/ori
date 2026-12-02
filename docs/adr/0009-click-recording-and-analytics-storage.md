# 0009. 异步分片记录点击与 OLTP 统计存储边界

- 状态：Accepted
- 日期：2026-11-12（2026-11-27 确立 UV 存储与 Bot/GeoIP 边界；2026-12-01 千条批聚合；2026-12-02 升级按 `LinkID` 分片并行与事务级异步提交）
- 相关：`0001`, `0006`, `0007`, `0008`；完整实现见 [analytics.md](../domains/analytics.md)，实证见 [早期压测汇总](../postmortems/2026-11-23-early-benchmarks-and-profiling.md)、[v1.0 标杆压测报告](../postmortems/2026-11-30-v1-release-boundary-and-load-benchmark.md) 与 [分片与预聚合调优复盘](../postmortems/2026-12-02-sharded-click-recorder-and-analytics-schema-optimization.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 按链分片异步缓冲 | `click.Recorder`（`internal/analytics/click`）将有界总缓冲（默认 `8192`，生产模板 `16384`）按 `Shards`（默认 `4`）均分为独立通道，按 `uint64(LinkID) % Shards` 确定性路由；分片满直接丢弃并计 `ori_clicks_dropped_total`，绝不阻塞 `302` |
| 批写、异步提交与锁序 | 每分片独立协程按 `1000` 条或 `1s` 聚合成批（写超时 `5s`）；`link/redirect` 默认设置点击事务级 `SET LOCAL synchronous_commit = off`，先按 `link_id ASC` 锁 `links FOR UPDATE` 取活跃 `tenant_id`，更新单链日/小时/维度/访客与主表计数后，在事务末尾按升序写 `tenant_dimension_daily`；失败整批丢弃不重试，停机 `Shutdown` 后并发排空 |
| UV 事实源与无流水表 | 以 **PostgreSQL `link_visitors_daily`（按天盐 16B HMAC）作 UV 唯一事实源**（同步原子累加日表与 `links.unique_visitors`），不用 Redis HyperLogLog；不建单次点击明细表，小时表 `link_clicks_hourly` 仅记总点击与 Bot 点击 |
| Bot 去噪与零 I/O GeoIP | `bot` 照常计 `links.clicks`（保 `302 = clicks + dropped + write_error` 对账）、`bot_clicks` 与 `device='bot'`，**不入 UV 与人类 5 维**；地域解析仅走可信代理国家头（强绑 `trusted_proxies` 非空）或本地只读 mmap MMDB（启动 fail-fast） |

## 背景与实证权衡

1. **为什么按 `LinkID % Shards` 分片 + 事务级异步提交**：单写入协程受限于 PG 多表 B-Tree 更新串行耗时，无序多消费者又会争抢同链 `links FOR UPDATE` 行锁并稀释折叠率。按 `LinkID` 分片使同一短链恒归单分片（单链统计与主表主键严格正交零锁等待、维度折叠率提升），配合事务作用域免等磁盘 `fsync`（控制面仍保持 100% 强同步刷盘且断电不损页），PG 17 混流基准从 `15,601` 跃升至 **`59,744 clicks/s`**（`3.83x`，堆分配 `-32.5%`），30% 新访客压测下 50 热链达 **`86,836 clicks/s`**（`3.71x`）、500 长尾达 **`45,898 clicks/s`**（`8.29x`）。
2. **为什么不用 Redis HLL 存 UV，也不在 PG 落原始点击事件表**：Redis 定位为可丢失缓存且支持无 Redis 极简模式（[ADR 0008](0008-redis-cache-ratelimit-and-pubsub.md)），按天盐哈希出于隐私本就跨天不可关联；而单次点击流水表与小时维度表在万级 QPS 下会产生数十倍写放大迅速击穿单 OLTP 库。

## 关键不变量

- **跨分片防死锁与停机告警**：跨短链共享租户键的 `tenant_dimension_daily` 固定排在事务最后一步按主键升序写入（锁窗亚毫秒）；任一分片协程捕获 panic 立即关闭通道并将 `ori_clicks_recorder_stopped` 置 `1` 告警。
- **保留计数部分索引换单表游标翻页**：因 `idx_links_tenant_clicks` 与 `idx_links_tenant_uv_id` 索引了计数列，`links` 点击更新不走 HOT Update（实测 `0%`），以此换取管理列表 `0.3ms` 单表分页；**严禁再对 `links.last_clicked_at` 建索引**，也不给 `browser` 列加库级枚举约束。

## 不做什么

1. **不引入共用 Redis（Streams / List）充当点击消息队列**：瓶颈在下游 PG 落库而非内存缓冲；共用 Redis 队列积压会撑爆内存拖死跳转读缓存，且 PEL 崩溃重放在增量累加 SQL 下会导致计数翻倍。
2. **不做常驻 `2–5s` 内存时间窗双缓冲，不在单 PG 建原始点击明细表或小时维度/访客表，也不用 Redis HLL 或 PG `BYTEA` HLL 替代 `link_visitors_daily`**（PG 无扩展下每次批写读写 16KB TOAST 写放大严重、破坏跨天不可关联隐私口径且删链无法扣减）；未来若进入计费零丢失或十亿级跨天去重 UV 拐点，保持 `ClickRecorder` 接口一步演进至 OLTP/OLAP 分离（本地顺序日志/Kafka + ClickHouse `uniqCombined`/Doris）。

## 后果

- **收益**：零新增中间件下点击落库吞吐达数万级/秒，跳转延迟与可用性完全解耦于 PG 写抖动，爬虫零污染 UV 与渠道。
- **代价**：进程崩溃、`SIGKILL`、极端突发溢出或整机断电会损失亚秒级统计（由 `OriClicksLost` / `OriClickRecorderStopped` 告警暴露）。
