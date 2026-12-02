# 早期基准压测、多副本故障演练与点击剖析汇总（2026-11-12 ~ 2026-11-23）

- 日期：2026-11-12 ~ 2026-11-23
- 来源：原 `docs/runbook.md` 归档的早期多轮压测、3 副本故障演练、点击写入剖析及后台风控基准测试
- 关联：[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)、[ADR 0010](../adr/0010-postgres-outbox-jobs-and-worker-isolation.md)、[analytics.md](../domains/analytics.md)、[links.md](../domains/links.md)

---

## 一、无缓存基线与热 Key 缓存对比（2026-11-12）

- **环境**：Intel Core i5-14400（WSL2 16 vCPU / 7.6 GiB）、Go 1.27.3、PostgreSQL 16.15（`DB_MAX_OPEN_CONNS=10`、`DB_MAX_IDLE_CONNS=5`）、`hey v0.1.5 -disable-redirects -z 30s -c 50`（单热短码，10s 预热）。

| 指标 | 无缓存基线 | 开启 Redis 读缓存 | 变化 |
| --- | --- | --- | --- |
| 客户端 RPS | 10,105 req/s | 19,077 req/s | +89% |
| 客户端 p50 / p99 | 3.9 / 17.1 ms | 2.5 / 5.7 ms | -36% / -67% |
| HTTP 跳转 p50 / p99 | 3.2 / 21.5 ms | 1.4 / 4.7 ms | -57% / -78% |
| 存储 `GetByCode` p50 / p99 | 3.2 / 21.4 ms | 无样本（全命中） | — |
| `go_sql_in_use_connections` 峰值 | 10（打满） | 0 | — |
| `go_sql_wait_count_total` / `wait_duration` | ~9.9k/s / ~32.2 s/s | 0 / 0 | — |

- **结论**：无缓存时 50 并发瓶颈在连接池排队；引入 Redis 读缓存并创建写穿后，热 Key 读流量脱离数据库。

---

## 二、多 Key 冷缓存读路径保护压测（2026-11-14）

- **目标**：量化确定 [ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md) 的 `redirector.cache_miss_concurrency`（默认值）与 `cache.fetch_timeout`（`1s`）。
- **环境**：AMD Ryzen 7 5700U（8C16T / 14 GiB）、PostgreSQL 17.12（`max_connections=100`、`DB_MAX_OPEN_CONNS=10`）、Redis 7.4.12、`vegeta -redirects=-1` 对 50 万库内短链及 50 万不存在短码发 `HEAD /r/{code}`（每轮 20s，不写点击）。

| 场景 | 请求数 | 302 / 404 | 503 | 客户端成功吞吐 | 服务端 HTTP p50/p99 | 连接池峰值 / 等待数 | goroutine 峰值 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 全部命中（1 万热 Key，20k/s） | 400,000 | 400,000（302） | 0 | 19,999/s | 0.33 / 5.15 ms | 0 / 0 | 305 |
| 全部 miss，并发 8（12k/s） | 239,999 | 97,221（302） | 142,778 | 4,859/s | 1.46 / 15.21 ms | 8 / 0 | 211 |
| 大量不存在，并发 8（12k/s） | 240,001 | 98,208（404） | 141,793 | — | 1.48 / 15.64 ms | 8 / 0 | 364 |
| 全部 miss，并发 16（12k/s） | 240,001 | 117,895（302） | 122,106 | 5,894/s | 2.48 / 18.78 ms | 10 / 94,007（80.39 s） | 480 |

- **结论**：选择 `cache_miss_concurrency = 8`（保留 2 个连接给写路径、等待为 0、p99 15ms 内快速 `503` 降级）与 `fetch_timeout = 1s`（4 轮均零 504）。多副本部署时按副本数合并核算数据库连接预算。

---

## 三、日聚合点击写入压测（2026-11-15）

- **环境与流量**：本机 16 vCPU、`DB_MAX_OPEN_CONNS=10`、`vegeta -redirects=0` 对单个热 Key（命中缓存）发送 `GET /r/{code}`，预热 `5s x 1000/s` + 测量 `20s x 3000/s`（共 `65,000` 次，携带固定 `Referer` 与 Chrome UA）。
- **结果**：客户端 p50 `0.35ms` / p99 `0.83ms` / max `2.73ms`；`ori_clicks_written_total{result="success"} = 65,000`、`dropped = 0`、`write error = 0`；连接池峰值仅 `1`、等待 `0`。证明异步批写日聚合对跳转延迟与连接池几乎零负担。

---

## 四、3 副本故障演练与点击对账（2026-11-16）

- **拓扑**：Docker Compose 内 `3` 个 `redirector` + `1` 个 `console` + `nginx` + PG 17.11 + Redis 7.4.12（`DB_MAX_OPEN_CONNS=10`、`CACHE_MISS_CONCURRENCY=8`）。

### 1. 点击写入上限与对账

| 场景 | 302 总数 | 写出成功 | 写出失败 | `dropped` | `links.clicks` 增量 | 死锁 |
| --- | --- | --- | --- | --- | --- | --- |
| 3 副本，6,000 req/s，20s | 119,999 | 119,999 | 0 | 0 | 119,999 | 0 |
| 3 副本，10,000 req/s，14.9s | 148,988 | 94,234（6,320/s） | 0 | 54,813 | 94,234 | 0 |
| 1 副本，实际 6,998 req/s，15s | 104,964 | 69,905（4,660/s） | 0 | 35,059 | 69,905 | 0 |

- 所有轮次严格满足 `302 = 写出成功 + dropped`、`links.clicks` 增量 = `写出成功`、死锁为 `0`。3 副本合计 `6,320/s`（约单副本 `1.36x`），因各批次按同批热 `links` 行加锁排队，故加副本不能线性提升点击写入上限。

### 2. Redis 故障（3,000 req/s，第 8s 注入故障 → 第 24s 恢复）

- **调优前**（默认 `go-redis` 5 次拨号重试）：断联/暂停触发 7~10 秒停顿窗口，请求延迟落在 ~3s / ~6s 两档。
- **调优后（`DialerRetries=1`、`DialTimeout=500ms`、`ReadTimeout=200ms`、`MaxRetries=1`）**：
  - 容器停止：302 `119,975`、503 `25`、**无停顿空窗**（最大延迟 `176ms`）、`dropped = 0`；
  - 进程暂停：302 `119,933`、503 `67`、空窗从 `10s` 缩至约 `2s`（最大延迟 `2.0s`）、`dropped = 0`。

### 3. PostgreSQL 故障与冷缓存（3,000 req/s 热链 + 50 req/s 冷链，停库 16s）

- 热链接 `120,001` 次 **100% 302**（p99 `2.1ms` 不受停库影响）；冷链接 `800` 次中 `422` 次在 100ms 内 `503`、`370` 次在 1s `504`；停库期间约 16s 点击按 [ADR 0009](../adr/0009-click-recording-and-analytics-storage.md) 语义直接丢弃，恢复即自愈。
- 冷缓存 3 副本 vs 1 副本：3 副本允许同时 `3 x 8 = 24` 个回源，成功吞吐从 `3,469/s` 升至 `4,379/s`（`+26%`），因此多副本务必按副本数预算连接池。

### 4. 滚动重启

- 依次重启 3 副本（`DRAIN_DELAY=5s`），每个副本从 `SIGTERM` 到退出耗时 `6.0~6.9s`（`/readyz` 先返回 `503` 约 `5s`，`/healthz` 保持 `200`）；开启 nginx 默认重试时 `210,001` 次请求 **100% 302 零失败**，但需注意开源版 nginx 不主动探 `/readyz`，停止监听后关闭 `proxy_next_upstream` 会出现 `241` 次 `502`。

---

## 五、点击写入 CPU/Trace 剖析（2026-11-17）

- **样本与方法**：`go test ./internal/postgres -bench 'AggregateClicks|RecordClicks'`、进程回环 `pprof` 与 `log_min_duration_statement=0`（每批 `100` 点击、`50` 热链接）。
- **核心数值**：
  - Go 侧 `BenchmarkAggregateClicks` 仅 **`0.053 ms`**（`242 allocs`）；`BenchmarkRecordClicks` 每批 **`11.9~12.5 ms`**（开 `synchronous_commit=off` 为 `10.4 ms`）。
  - Trace 显示写入协程 `Recorder.loop` **93%** 时间在等 PostgreSQL 网络应答，仅 `6%` 在 CPU 上。
  - PostgreSQL 侧 300 批均值：`BEGIN` `0.02ms` + 锁 `links` `0.09ms` + `link_clicks_daily` `1.10ms` + `link_dimension_daily` **`3.55ms`（占服务端时间 38%）** + `link_visitors_daily` `1.48ms` + `links.clicks` `0.57ms` + `COMMIT` `2.25ms` ≈ `9.1ms`（含 bind 约 `9.3ms`），其余 `~2.6ms` 为 7 次往返开销。
- **决策沉淀**：单写入者上限已远超 `1,500/s` 持续基线，暂不做复杂优化，重评估触发条件与演进顺序记入 [ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)。

---

## 六、后台任务与异步风控基准测试（2026-11-23）

- **环境**：Intel Core i5-14400（16 vCPU）、Go 1.27.3、PG 16（`DB_MAX_OPEN_CONNS=10`）、Redis 7.4。

| 基准项 | 结果 | 说明 |
| --- | --- | --- |
| `BenchmarkEnqueueInCreate/with_enqueue` | `1.97 ms/op`，`1366 B/op`，`24 allocs` | 配额 + 插 `links` + 入队 `jobs` 单语句提交，0 额外往返 |
| `BenchmarkEnqueueInCreate/link_only_baseline` | `2.65 ms/op`，`1168 B/op`，`24 allocs` | 延迟由 fsync 主导，同语句入队额外开销落入噪声内 |
| `BenchmarkJobClaimSkipLocked/workers_8` | `637.2 jobs/s`（`1.57 ms/op`） | 空 handler、单条抢占、`DB_MAX_OPEN_CONNS=10` 峰值 |
| `BenchmarkJobClaimSkipLocked/workers_32` | `499.1 jobs/s`（`2.00 ms/op`） | 超出连接池上限后连接等待拉低吞吐 |
| `BenchmarkJobClaimSkipLocked/workers_64` | `399.4 jobs/s`（`2.50 ms/op`） | 连接池排队进一步放大 |
| `BenchmarkRiskScanEndToEnd/no_cache` | `437.8 jobs/s`（16 worker，25ms 抓取延迟） | 受出站抓取耗时支配 |
| `BenchmarkRiskScanEndToEnd/with_redis_cache` | `668.9 jobs/s`（**`+52.8%`**） | 同 URL 命中 Redis 缓存跳过抓取，吞吐回归 PG 队列上限 |

- **结论**：同语句事务入队几乎零成本；`worker.concurrency` 默认 `8` 匹配 `max_open_conns=10`；fail-open 结果缓存可显著提高重复域名吞吐（另 [ADR 0009](../adr/0009-click-recording-and-analytics-storage.md) 上线小时表与 6 维后复测 `BenchmarkRecordClicksLongTail` 为 **`3,772` clicks/s**，仍达持续基线 `2.5x` 以上）。
