# 0007. 异步批量记录点击与保留单写入者

- 状态：Accepted
- 日期：2026-11-12（2026-11-19 剖析复核暂不拆单写入者）
- 相关：`0006`, `0010`, `0026`, `0038`；功能与剖析实证见 [analytics.md](../domains/analytics.md) 与 [早期压测剖析复盘](../postmortems/2026-11-23-early-benchmarks-and-profiling.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 采集方式 | `internal/click.Recorder` 使用有界内存 channel（`1024`）接收点击事件，缓冲满直接丢弃并累加 `ori_clicks_dropped_total`，绝不阻塞 302 |
| 写入模型 | **保留单一后台写入协程（单写入者）**：按 `100` 条或 `1s` 聚合成批，在单 PostgreSQL 事务内先按 `link_id ASC` 锁 `links` 行再写汇总表与 `links.clicks` |
| 失败语义 | 运行期写库失败整批丢弃并记 `ori_clicks_written_total{result="error"}`，不做队列重试；`HEAD`、404 与客户端已断开不计点击 |
| 关停排空 | 收到 `SIGINT`/`SIGTERM` 后，待 `DRAIN_DELAY` 与 `http.Server.Shutdown` 结束再 `Recorder.Close`（独占 `SHUTDOWN_TIMEOUT`），写完缓冲后关 DB |

## 背景与实证权衡

1. **为什么不同步写库或写 Redis 再落盘**：跳转路径大部分命中 Redis 缓存，若每次 302 同步更新数据库会重新打满连接池并锁热点行；基于剖析实测（每批 100 条耗时约 `12ms`，其中 93% 在等 PostgreSQL 往返、维度表 upsert 占服务端耗时 38%、Go 聚合仅 `0.05ms`），单副本写入上限约 `4,700–5,700` clicks/s（3 副本并发受 `links` 行锁竞争合计约 `6,300` clicks/s），已超过持续目标（`1,500` clicks/s）3 倍以上。
2. **为什么不急于改成多写入者 / 调大批次 / 落 Kafka**：多写入者受同一批 `links` 行锁排队收益有限（3 副本仅 1.36x）且打乱 `Close` 排空模型；`synchronous_commit=off` 仅省 1.5ms 却牺牲崩溃持久性；只要统计不用于计费且非压测下 `ori_clicks_dropped_total` 为 0，保留单写入者性价比最高。

## 关键不变量

- **锁序防死锁**：`RecordClicks` 按 `link_id ASC` 执行 `SELECT ... FOR UPDATE`，与删链清理保持严格同一锁序；批次失败整批回滚。
- **停机可观测**：写入协程内部 `defer recover()` 捕获 panic 后将 `ori_clicks_recorder_stopped` 置 `1` 触发紧急告警，防止后续点击静默全丢。
- **不给高频统计列加索引降写放大**：由于 `idx_links_tenant_clicks` 索引了 `links.clicks`，故意保持 `links` 默认 `fillfactor` 不作无益调整；`links.last_clicked_at` 严禁建索引。

## 不做什么

1. **不做失败重试、消息队列或落原始单次点击流水表**。
2. **在未触及以下任一重评估条件前，不改成多写入者或调大批次**：
   - 真实非压测流量持续出现 `ori_clicks_dropped_total` 增长；
   - 预期持续流量超过 `1,500` clicks/s 或需正式承诺突发指标；
   - 点击数开始直接用于计费结算（不能容忍内存缓冲丢失）。
   （届时按「补长尾基准 → 加大缓冲/批次 → 合并往返 → 多写入者」顺序逐项实测推进。）

## 后果

- 跳转 P99 与可用性完全解耦于 PostgreSQL 写延迟；进程崩溃、`SIGKILL` 或极端突发溢出会损失统计（通过 `OriClicksLost` / `OriClickRecorderStopped` 告警暴露）。
