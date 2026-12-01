# 0007. 异步批量记录点击与保留单写入者

- 状态：Accepted
- 日期：2026-11-12（2026-11-19 剖析复核；2026-12-01 落地可配置大缓冲与千条批聚合实测）
- 相关：`0006`, `0010`, `0026`, `0038`；功能与剖析实证见 [analytics.md](../domains/analytics.md)、[早期压测剖析复盘](../postmortems/2026-11-23-early-benchmarks-and-profiling.md) 与 [v1.0 标杆压测报告](../postmortems/2026-11-30-v1-release-boundary-and-load-benchmark.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 采集方式 | `click.Recorder`（`internal/analytics/click`）使用有界内存 channel（默认 `8192`，生产模板 `16384`，可经 `redirector.clicks.buffer` 配置）接收点击事件，缓冲满直接丢弃并累加 `ori_clicks_dropped_total`，绝不阻塞 302 |
| 写入模型 | **保留单一后台写入协程（单写入者）**：默认按 `1000` 条或 `1s`（`redirector.clicks.batch_size` / `flush_interval`）聚合成批，运行期单批写超时 `5s`，复用 `RecordClicks` 既有 Go 侧 5-map 内存去重与单次 `UNNEST`，在单 PostgreSQL 事务内先按 `link_id ASC` 锁 `links` 行再写汇总表与 `links.clicks` |
| 失败语义 | 运行期写库失败整批丢弃并记 `ori_clicks_written_total{result="error"}`，不做队列重试；`HEAD`、404 与客户端已断开不计点击 |
| 关停排空 | 收到 `SIGINT`/`SIGTERM` 后，待 `DRAIN_DELAY` 与 `http.Server.Shutdown` 结束再 `Recorder.Close`（独占 `SHUTDOWN_TIMEOUT`），写完缓冲后关 DB |

## 背景与实证权衡

1. **为什么复用 `RecordClicks` 既有聚合 + 放大批量，而不在 `Recorder` 重写 5-map 状态机**：`RecordClicks` 本就在 Go 侧完成了日/小时/6 维/访客 5-map 去重聚合再单次 `UNNEST` 写 5 张表（Go 聚合占 `< 1%`），真正锁死旧基线（`batch=100`）的是每 100 条就开启 1 次含 9 往返与 fsync 的多表 PG 事务。真实 PostgreSQL `BenchmarkRecordClicksBatchSizes`（`count=3`）实测证明，`batch=100 → 1000` 后：50 条热链由 `18.71 ms/op`（`5,345 clicks/s`）升至 **`27,292 clicks/s`**（`36.64 ms/op`，**5.1x**）；80/20 混流（50 热链 + 450 长尾）由 `23.24 ms/op`（`4,303 clicks/s`）升至 **`12,290 clicks/s`**（`81.37 ms/op`，**2.86x**）；500 条纯长尾由 `27.95 ms/op`（`3,578 clicks/s`）升至 **`6,701 clicks/s`**（`149.23 ms/op`，**1.87x**）。
2. **为什么选 `batch=1000` + `buffer=8192`（生产 `16384`）而不设更大**：`batch=2000` 在混流仅再微升至 `14.4k clicks/s` 但单次持锁拉长到 `139–187ms`；`1000` 条配合 `16384` 缓冲（约 `2.6 MiB`）可兜住万级短时脉冲约 `1.6s` 且单批持锁保持在 `37–149ms`（远低于 `5s` 写超时）。同时显式保留边界：若发生商业级持续 `> 20,000 clicks/s` 洪峰或按点击计费，内存缓冲仍不防 `SIGKILL` 丢失。

## 关键不变量

- **锁序防死锁**：`RecordClicks` 按 `link_id ASC` 执行 `SELECT ... FOR UPDATE`，与删链清理保持严格同一锁序；批次失败整批回滚。
- **停机可观测**：写入协程内部 `defer recover()` 捕获 panic 后将 `ori_clicks_recorder_stopped` 置 `1` 触发紧急告警，防止后续点击静默全丢。
- **不给高频统计列加索引降写放大**：由于 `idx_links_tenant_clicks` 索引了 `links.clicks`，故意保持 `links` 默认 `fillfactor` 不作无益调整；`links.last_clicked_at` 严禁建索引。

## 不做什么

1. **当前（阶段 1.5 · 可配置大缓冲 + 千条聚合批写）不做失败重试、消息队列或落原始单次点击流水表**。
2. **明确不做常驻 `2–5s` 5-map 双缓冲时间窗（原纸面“阶段 2”），常规超限直接跨越至阶段 3**：
   - **否决依据**：`batch=1000` 复用 `RecordClicks` 既有 5-map 聚合后，写库吞吐（混流 `12.3k` / 热链 `27.3k clicks/s`）已超生产 1 vCPU 单容器（`3k–5k req/s`）及 8 vCPU 混流上限（`11.7k req/s`）；而唯一 `visitor_hash` 与长尾 `link_id` 无法靠拉长窗口折叠，`batch=1000 → 2000` 混流仅增 `+17%` 却将持锁拉长近一倍（`81ms → 139ms`），强攒 `2–5s` 万级长尾反会放大 `FOR UPDATE` 锁冲突阻塞控制面编辑/删链、打穿 `analytics/click` 与 `link/redirect` 边界（破坏事务内 `SELECT now()` 时钟收敛）并将崩溃丢数窗放大至 `2–5s`。仅当出现“持续 `50k+ req/s` 打向极少数单热链且严禁引入 MQ”的极窄场景时，才例外重评估前置热链窗口聚合。
   - **阶段 3 拐点 · OLTP/OLAP 彻底分离**：当真实非压测流量持续出现 `ori_clicks_dropped_total > 0`、长期逼近单库写上限，或涉及自由多维下钻 / CPC 计费零丢失时，保持 `redirector.ClickRecorder` 接口不变，一步替换旁路实现（写本地高速顺序磁盘日志 + Alloy/Vector 采集，或批量发 Kafka 削峰）→ 流式窗口聚合回写看板 + 原始点击明细批量落 ClickHouse/Doris；计费场景追加唯一 `click_id` 幂等去重与 T+1 离线对账。

## 后果

- 跳转 P99 与可用性完全解耦于 PostgreSQL 写延迟；进程崩溃、`SIGKILL` 或极端突发溢出会损失统计（通过 `OriClicksLost` / `OriClickRecorderStopped` 告警暴露）。
