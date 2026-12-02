# 0007. 异步批量记录点击与按链分片并行落库

- 状态：Accepted
- 日期：2026-11-12（2026-11-19 剖析复核；2026-12-01 落地千条批聚合；2026-12-02 升级按 `LinkID` 分片并行与事务级异步提交）
- 相关：`0006`, `0010`, `0026`, `0038`；功能与剖析实证见 [analytics.md](../domains/analytics.md)、[早期压测剖析复盘](../postmortems/2026-11-23-early-benchmarks-and-profiling.md)、[v1.0 标杆压测报告](../postmortems/2026-11-30-v1-release-boundary-and-load-benchmark.md) 与 [分片落库与预聚合调优实证](../postmortems/2026-12-02-sharded-click-recorder-and-analytics-schema-optimization.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 采集与分片缓冲 | `click.Recorder`（`internal/analytics/click`）将有界总缓冲（默认 `8192`，生产模板 `16384`，可经 `redirector.clicks.buffer` 配置）按 `Shards`（默认 `4`，`redirector.clicks.shards`）均分为独立通道，按 `uint64(LinkID) % Shards` 路由；分片满直接丢弃并累加 `ori_clicks_dropped_total`，绝不阻塞 302 |
| 写入与事务持久性 | 每个分片独立运行 1 个后台写入协程，按 `1000` 条或 `1s`（`batch_size` / `flush_interval`）聚合成批（运行期写超时 `5s`）；`redirect.Store` 默认在点击事务内执行 `SET LOCAL synchronous_commit = off`（`redirector.clicks.async_commit`），在单事务内先按 `link_id ASC` 锁 `links` 取活跃 `tenant_id`，写单链汇总/主表后在事务末尾按升序写 `tenant_dimension_daily` |
| 失败语义与关停排空 | 运行期写库失败整批丢弃并记 `ori_clicks_written_total{result="error"}`，不做队列重试；收到 `SIGINT`/`SIGTERM` 待 `DRAIN_DELAY` 与 `http.Server.Shutdown` 结束后，`Recorder.Close` 并发排空全部分片后再关闭 DB |

## 背景与实证权衡

1. **为什么按 `LinkID % Shards` 分片并行优于单写入者与无序多消费者**：单一协程在 PG 更新多表 B-Tree 的 `40~150ms` 内完全串行，而无序多消费者抢同一 channel 会撞上同链 `links FOR UPDATE` 行锁并稀释单批折叠率。按 `LinkID` 哈希分片让**同一短链恒进同一分片**，各分片在单链统计表与 `links` 主表上主键严格正交、零行锁等待，且单分片 `1000` 条仅覆盖 `1/K` 短链空间，长尾维度碰撞折叠率显著提升。真实 PG 17 `BenchmarkRecordClicksShardsAndAsyncCommit`（80/20 混流含新增 `tenant_dimension_daily`）实测由单分片同步 `15,601 clicks/s` 升至 4 分片异步提交 **`59,744 clicks/s`**（**`3.83x`**，单轮堆分配下降 `-32.5%`）；30% 新访客压测下 50 热链达 **`86,836 clicks/s`**（`3.71x`）、500 长尾达 **`45,898 clicks/s`**（`8.29x`）。
2. **为什么用事务级 `SET LOCAL synchronous_commit = off`**：PG 原生支持事务作用域关闭同步刷盘等待（控制面建链/配额/审计仍保持 100% 强同步刷盘），省去每批提交等待磁盘 `fsync` 的开销，且即使整机断电也绝不损坏数据库页（最多损失 `~0.5s` 后台 WAL 刷盘窗统计）。

## 关键不变量

- **锁序防死锁**：`RecordClicks` 先按 `link_id ASC` 执行 `SELECT id, tenant_id FROM links ... FOR UPDATE`；跨短链共享租户键的 `tenant_dimension_daily` 排在事务最后一步，并严格按 `(tenant_id, day, dimension, value)` 升序写入，将跨分片同租户锁窗口压至提交前亚毫秒且杜绝死锁。
- **停机可观测**：任一分片协程 `defer recover()` 捕获 panic 后立即关闭全部分片通道并将 `ori_clicks_recorder_stopped` 置 `1` 触发紧急告警。
- **保留 `links` 排序部分索引换取管理面单表分页**：因 `idx_links_tenant_clicks` 与 `idx_links_tenant_uv_id` 索引了计数列，`links` 点击更新不走 HOT Update（实测 `0%`）；保留现状以维持管理列表 `0.3ms` 单表 Keyset 分页，同时禁止再给 `last_clicked_at` 建额外索引。

## 不做什么

1. **不引入共用 Redis（Streams / List）充当点击消息队列**：实测瓶颈在下游 PG B-Tree 更新而非内存缓冲；共用 Redis 队列无法提升稳态落库上限，反会在下游抖动积压时撑爆内存拖死 `/r/{code}` 读缓存、破坏“无 Redis 可跑 / Redis 宕机零影响”边界，且 PEL 崩溃重放在增量累加 SQL 下会导致计数翻倍。
2. **不做常驻 `2–5s` 内存时间窗双缓冲，也不在单 PG 落原始点击明细表**：4 分片 + 千条批写单机已承载日均数十亿点击；若未来真实商业流量持续触发 `ori_clicks_dropped_total > 0` 或进入 CPC 计费零丢失场景，保持 `redirector.ClickRecorder` 接口不变，一步演进至 OLTP/OLAP 彻底分离（本地顺序日志/Kafka + ClickHouse/Doris）。

## 后果

- 零新增中间件下点击落库吞吐提升 `3.7x ~ 8.3x`，跳转 P99 与可用性完全解耦于 PostgreSQL 写延迟；进程崩溃、`SIGKILL`、极端突发溢出或整机断电会损失亚秒级统计（通过 `OriClicksLost` / `OriClickRecorderStopped` 告警暴露）。
