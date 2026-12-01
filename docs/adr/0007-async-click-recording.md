# 0007. 异步批量记录点击与保留单写入者

- 状态：Accepted
- 日期：2026-11-12（2026-11-19 剖析复核；2026-12-01 v1.0 混流压测复核）
- 相关：`0006`, `0010`, `0026`, `0038`；功能与剖析实证见 [analytics.md](../domains/analytics.md)、[早期压测剖析复盘](../postmortems/2026-11-23-early-benchmarks-and-profiling.md) 与 [v1.0 标杆压测报告](../postmortems/2026-11-30-v1-release-boundary-and-load-benchmark.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 采集方式 | `internal/click.Recorder` 使用有界内存 channel（`1024`）接收点击事件，缓冲满直接丢弃并累加 `ori_clicks_dropped_total`，绝不阻塞 302 |
| 写入模型 | **保留单一后台写入协程（单写入者）**：按 `100` 条或 `1s` 聚合成批，在单 PostgreSQL 事务内先按 `link_id ASC` 锁 `links` 行再写汇总表与 `links.clicks` |
| 失败语义 | 运行期写库失败整批丢弃并记 `ori_clicks_written_total{result="error"}`，不做队列重试；`HEAD`、404 与客户端已断开不计点击 |
| 关停排空 | 收到 `SIGINT`/`SIGTERM` 后，待 `DRAIN_DELAY` 与 `http.Server.Shutdown` 结束再 `Recorder.Close`（独占 `SHUTDOWN_TIMEOUT`），写完缓冲后关 DB |

## 背景与实证权衡

1. **为什么不同步写库或写 Redis 再落盘**：跳转路径大部分命中 Redis 缓存，若每次 302 同步更新数据库会重新打满连接池并锁热点行；v1.0 真实混流压测（11,700 req/s）下，每 100 条触发 1 次 9 往返多表事务、`links` 行锁与 `link_dimension_daily` upsert 把多长尾单写入者上限锁在 **`1,668` clicks/s**（约日均 **1.3 亿次点击**；单热链同键合并写库达 `6,022–6,378` clicks/s），且精确满足 `302 = 写出 + dropped`；在 PG + Redis 轻量自托管定位下，常态（`≤ 1,500` clicks/s、非计费）`dropped` 恒为 `0`。
2. **为什么暂不过度设计、同时显式承认抗脉冲短板**：多写入者受同一批 `links` 行锁排队收益有限（3 副本仅 1.36x）且打乱 `Close` 排空模型；`synchronous_commit=off` 仅省 1.5ms 却牺牲崩溃持久性。但需明确已知短板：`Buffer=1024` 在万级突发下仅能兜住约 `0.1s`，且商业高并发/广告计费场景不能容忍内存丢数。

## 关键不变量

- **锁序防死锁**：`RecordClicks` 按 `link_id ASC` 执行 `SELECT ... FOR UPDATE`，与删链清理保持严格同一锁序；批次失败整批回滚。
- **停机可观测**：写入协程内部 `defer recover()` 捕获 panic 后将 `ori_clicks_recorder_stopped` 置 `1` 触发紧急告警，防止后续点击静默全丢。
- **不给高频统计列加索引降写放大**：由于 `idx_links_tenant_clicks` 索引了 `links.clicks`，故意保持 `links` 默认 `fillfactor` 不作无益调整；`links.last_clicked_at` 严禁建索引。

## 不做什么

1. **阶段 1（现行 · 轻量单库异步批写，常态 `≤ 1,500 clicks/s` ≈ 1.3 亿/日、非计费）**：不做失败重试、消息队列或落原始单次点击流水表。
2. **未触及重评估拐点前不提前升级，触及后严格按瓶颈驱动的三阶段路线演进**：
   - **重评估拐点**：真实非压测流量持续出现 `ori_clicks_dropped_total > 0`（或业务遭遇活动脉冲丢数不可接受）、持续流量超过 `1,500` clicks/s，或点击用于计费结算；
   - **阶段 2 · 零新中间件的内存时间窗预聚合（`1,500 ~ 20,000 clicks/s` 或短时脉冲，仍非计费）**：保持 `redirector.ClickRecorder` 接口不变，将“每 `100` 条即刻刷库”升级为配置化大缓冲（如 `16384`）+ `2–5s` 内存时间窗预聚合后再单次大批量 `UNNEST` 刷 PG；破局点是将 PG 事务频次与热点行锁竞争压降 1–2 个数量级，代价是报表延迟增至数秒且进程崩溃丢窗口内数据；
   - **阶段 3 · OLTP/OLAP 彻底分离（持续 `> 20,000 clicks/s`、自由多维下钻或 CPC 计费零丢失）**：替换 `ClickRecorder` 旁路实现（或由应用/边缘写本地高速顺序磁盘日志 + Alloy/Vector 采集，避免宕机/MQ 抖动丢数）→ Kafka 磁盘队列削峰填谷 → 流式窗口聚合回写看板 + 原始点击明细批量落 ClickHouse/Doris；计费场景追加唯一 `click_id` 幂等去重与 T+1 离线对账，代价是引入 MQ 与 OLAP 集群运维成本。

## 后果

- 跳转 P99 与可用性完全解耦于 PostgreSQL 写延迟；进程崩溃、`SIGKILL` 或极端突发溢出会损失统计（通过 `OriClicksLost` / `OriClickRecorderStopped` 告警暴露）。
