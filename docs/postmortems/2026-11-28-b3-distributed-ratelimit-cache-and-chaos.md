# 闭环 B3：分布式 Redis 限流、多副本缓存回源对比、慢依赖混沌演练与 PostgreSQL 诊断复盘

- 日期：2026-11-28
- 来源：架构演进压测与故障混沌演练（闭环 B3）
- 关联：[ADR 0045](../adr/0045-distributed-redis-ratelimit-and-slow-dependency-resilience.md)、[ADR 0008](../adr/0008-cold-cache-read-path.md)、[ADR 0014](../adr/0014-per-tenant-rate-limit-and-quota.md)、[ADR 0031](../adr/0031-cache-and-worker-assembly-simplification.md)

## 实验与验证环境

- 硬件与内核：AMD Ryzen 7 5700U（8 核 16 线程）、Linux 6.18.65-1-lts x86_64、Go `1.27`
- 中间件：PostgreSQL `17.12`（Docker `postgres:17-alpine`，隔离测试库 `ori_b3_test` 与独立临时 `pg_stat_statements` 容器）、Redis `7.4.12`（Docker `redis:7-alpine`，测试库 `/3`）

---

## 一、分布式 Redis Lua GCRA 限流与 500ms 卡顿降级验证

### 1. 现象与目标

原 `console` 租户限流与鉴权前 IP 限流均为进程内令牌桶，`N` 个副本部署时有效突发容量与速率会放大 `N` 倍。引入 `internal/ratelimit/redisrl` 后，需验证跨副本精确聚合配额以及 Redis 发生 500ms 卡顿时的快速降级与自愈能力。

### 2. 复现与实测结果

```bash
set -a && . ./.env && set +a
go test -v -race -count=1 ./internal/ratelimit/...
go test -v -race -count=1 ./internal/console -run 'TestDistributed|TestRateLimitRedisFallback'
go test -v -race -count=1 ./internal/chaos -run TestChaosRedisSlowRateLimitFallback
```

- **多副本一致性**：3 个独立 `redisrl.Limiter[int64]` 共享同一个 Redis 键并发发出 30 个请求（`rps=1, burst=5`），全集群精确放行 **5 次**、拒绝 **25 次**；两个独立 `console.Server` 共享 `RateLimit: 3` 交替请求，第 4 次在任意副本立即返回 `429` + `Retry-After`；鉴权前 IP 限流跨副本严格将伪造 Token 穿透次数控制在 `burst=2`。
- **500ms Redis 响应卡顿注入**（`chaos.DelayProxy` 不断连延迟回包 `500ms`，`RateLimitTimeout=120ms`，且共享客户端开启 `ContextTimeoutEnabled = true` 使子超时对 socket 读生效）：
  - 首请求（经过 IP + 租户两级限流）耗时 **`243.55ms`**（贴合 `2×120ms` 快速收敛，远低于 `2×200ms ReadTimeout` 与 5s `REQUEST_TIMEOUT`），触发 `ori_ratelimit_fallback_total{scope="ip"}=2`、`ori_ratelimit_fallback_total{scope="tenant"}=2`、`ori_ratelimit_redis_duration_seconds{scope="tenant",result="fallback"}` 记录 2 个样本，并无缝切换至进程内 `ratelimit.Limiter` 放行首请求 `201`、拒绝超限次请求 `429`；
  - 恢复代理延迟至 `0ms` 后，后续请求立即自动切回 Redis 模式，`ori_ratelimit_fallback_total` 停止增长。
- **取消/超时边界保护**：当调用方 `ctx` 已取消或触发 `REQUEST_TIMEOUT`（`DeadlineExceeded`）时，`redisrl.Allow` 直接返回 `ResultCanceled`，不碰本地兜底桶、不记 `fallback` 也不误记 `429`（`DeadlineExceeded` 映射为 `504`）。

---

## 二、多副本缓存击穿对比实测（`SET NX PX` 锁 vs 短 TTL + `singleflight`）

### 1. 复现命令与预热控制

在 `internal/cache/stampede_bench_test.go` 中对照实现 `lockedReader`（进程内 `singleflight` + Redis `SET NX PX` 互斥回源锁 + Lua 属主校验释放 + 5ms 轮询等待）与现行生产 `Reader`（5 分钟短 TTL + 10% 抖动 + 进程内 `singleflight` + `MissConcurrency` 舱壁），并在每轮前对 Redis 连接池执行并发 `Ping` 预热消除冷建连偏差：

```bash
set -a && . ./.env && set +a
go test -v -count=1 ./internal/cache -run TestCompareMultiReplicaStampede -bench BenchmarkMultiReplicaColdMiss -benchmem -benchtime 1s
```

### 2. 实测对比数据

| 场景 | 方案 | 成功/总请求 | DB 回源次数 | Redis 命令数 | p50 | p99 | 最大延迟 | 总耗时 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 4 副本热键过期（200 并发，5ms DB） | `singleflight`（现行） | 200 / 200 | 8 | 724 | 37.97ms | 44.48ms | 44.48ms | 44.97ms |
| 4 副本热键过期（200 并发，5ms DB） | `SET NX PX` 锁 | 200 / 200 | 1 | 214 | 11.24ms | 11.80ms | 11.84ms | 12.04ms |
| **8 副本热键过期（400 并发，30ms DB）** | `singleflight`（现行） | 400 / 400 | 8 | 924 | **32.42ms** | **33.74ms** | 33.75ms | **34.32ms** |
| **8 副本热键过期（400 并发，30ms DB）** | `SET NX PX` 锁 | 400 / 400 | 1 | 496 | **46.95ms** | **48.05ms** | 48.12ms | **48.65ms** |
| **持锁慢查询超时（4 副本 80 并发，80ms DB / 50ms 锁）** | `singleflight`（现行） | 80 / 80 | 4 | 248 | 80.91ms | **81.52ms** | 81.52ms | 81.68ms |
| **持锁慢查询超时（4 副本 80 并发，80ms DB / 50ms 锁）** | `SET NX PX` 锁 | 80 / 80 | 2（锁过期重入） | 166 | 91.21ms | **144.48ms** | 144.48ms | 144.62ms |
| **长尾冷键（4 副本 200 个独立键，5ms DB）** | `singleflight`（现行） | 200 / 200 | 200 | **404** | **7.21ms** | **8.59ms** | 8.86ms | **49.82ms** |
| **长尾冷键（4 副本 200 个独立键，5ms DB）** | `SET NX PX` 锁 | 200 / 200 | 200 | **1200（+197%）** | **9.48ms** | **12.04ms** | 12.39ms | **66.21ms** |

并行基准 `BenchmarkMultiReplicaColdMiss`（4 副本冷键 `GetByCode`）：

| 实现 | 耗时/op | 内存/op | 分配次数/op |
| --- | --- | --- | --- |
| `singleflight_only` | **49,769 ns/op** | 3,882 B/op | 78 allocs/op |
| `redis_setnx_lock` | **147,495 ns/op（慢 2.96x）** | 4,195 B/op | 133 allocs/op |

### 3. 根因分析与取舍结论

1. 除“极低 DB 延迟（5ms）+ 高并发波次调度”把少量已错过首轮写入的请求叠成第 2 波次外，在真实 30ms DB 场景下现行方案已经把 8 副本 400 并发稳稳收口到 **8 次** DB 查询，且因为**无跨进程自旋轮询等待**，`p99` 比 `SET NX PX` 锁快 **29.8%**（33.74ms vs 48.05ms）。
2. 一旦持锁副本偶发慢查超过 `lockTTL`（80ms > 50ms），分布式锁不仅退化为 2 次回源，还让所有等待副本叠加整段锁超时 + 轮询延迟，**`p99` 劣化 +77.2%**（144.48ms vs 81.52ms）。
3. 短链平台存在大量一次性或长尾冷短码，`SET NX PX` 锁让每次冷未命中多出 **3 倍 Redis 命令往返**（`GET` + `SET NX` + `GET` + `SET NX` + `Lua DEL`），基准吞吐下降至 **1/3**。
4. **结论**：**保持现有主路径（5 分钟短 TTL 10% 抖动 + 进程内 `singleflight` + `MissConcurrency` 舱壁），不合入阻塞式 `SET NX PX` 回源锁**；仅在未来 `redirector` 扩至 **≥ 32 副本**且回源 SQL 演进为 **> 100ms 重型聚合**时，再评估逻辑过期 + 概率提前刷新（不采用阻塞互斥锁）。

---

## 三、慢依赖混沌演练实测与边界发现

```bash
set -a && . ./.env && set +a
go test -v -race -count=1 ./internal/chaos/...
```

1. **Redis 500ms 卡顿 → 跳转缓存降级与舱壁限流（`TestChaosRedisSlowCacheFallbackAndShedding`）**：
   - `cache.NewClient` 设定 `ReadTimeout=200ms` + `MaxRetries=1`；500ms 卡顿触发 14 个并发请求全部进入 `ori_cache_gets_total{result="fallback"}=14`；
   - `fallbackConcurrency=8` 精确将回源峰值限制在 `8`（成功 9 次），其余 `5` 次溢出请求立刻被舱壁快速拒收（`ori_cache_shed_total{path="fallback"}=5` -> HTTP `503`），防止打穿 PostgreSQL 连接池；延迟恢复 `0ms` 后立即恢复缓存命中。
2. **PostgreSQL 慢查询 → 连接池排队与超时取消（`TestChaosPostgresSlowQueryPoolQueueAndCancel`）**：
   - `MaxOpenConns=2` 面对 6 个并发 `pg_sleep(0.4)` 慢查询（其中 4 个带 `150ms` ctx 超时）：观测到 `WaitCount=4`、`WaitDuration=602.09ms`，4 个超限请求在 150ms 按 `context.DeadlineExceeded` 快速中止并经 `pgx` 取消后端查询。
3. **Webhook 慢响应头 → 连续失败自动熔断（`TestChaosWebhookSlowTrickleCircuitBreaker`）**：
   - 构造超过 `150ms` 客户端超时的 `400ms` 慢响应头端，连续 3 次投递均计为终态失败并触发 `ori_webhook_auto_disabled_total=1`，第 4 次投递返回 `job.Skip` 且下游服务端请求数保持 `3`（零额外出站调用）。
   - **实测细节备忘**：演练同时确认了 `webhook.classifyOutcome` 的既有边界语义——当目标端已发回 `HTTP 200` 响应头但随后读响应体超时时，仍视为投递成功（避免已受理的 Webhook 因响应体读断而被重试造成业务重复通知）；仅当响应头本身超时或返回 408/429/5xx 时才计入失败与熔断。

---

## 四、PostgreSQL 诊断实战证据（`pg_locks` / `pg_stat_statements` / `pgx` Plan Cache）

### 1. `idle in transaction` 阻塞 DDL（`TestPostgresLocksIdleInTransactionBlocksDDL`）

Session A 开启事务执行 `SELECT count(*) FROM links` 后挂起（不提交也不回滚），Session B 模拟 DDL 执行 `LOCK TABLE links IN ACCESS EXCLUSIVE MODE`。诊断查询精准捕获如下现场：

- `blocked_pid=6598`、`wait_event_type=Lock`、`wait_event=relation`、`pg_blocking_pids=[6597]`；
- `blocker_pid=6597`、`state="idle in transaction"`、`query="SELECT pg_backend_pid(), (SELECT count(*) FROM links)"`；
- `pg_locks` 显示 `pid=6597` 持有 `links` 及其 9 个索引的 `AccessShareLock (granted=true)`，而 `pid=6598` 申请 `links` 的 `AccessExclusiveLock (granted=false)` 被阻塞；回滚 Session A 后 Session B 立即完成。

### 2. `pgx` Prepared Statement：`Generic Plan` vs `Custom Plan`（`TestPostgresPgxGenericVsCustomPlan`）

在 20,000 行严重偏斜临时表（`tenant_id=1` 占 19,800 行 / 99%，`tenant_id=2` 占 200 行 / 1%，建索引并 `ANALYZE`）上使用 `pgdb.Open`（`pgx/v5/stdlib` 默认 `QueryExecModeCacheStatement`）：

- **均匀主键点查** `SELECT code FROM tmp_skew_links WHERE id = $1` 连续执行 8 次后，`pg_prepared_statements` 报告 **`custom_plans=5, generic_plans=3`** —— PostgreSQL 在第 6 次执行时准确切换为通用计划复用。
- **偏斜租户查询** `SELECT count(*) FROM tmp_skew_links WHERE tenant_id = $1`：
  - 默认 `plan_cache_mode=auto` 执行 8 次后保持 **`custom_plans=8, generic_plans=0`**（因大/小租户成本差异巨大，优化器拒绝切入 Generic Plan）；
  - 通过 `EXPLAIN (ANALYZE, BUFFERS)` 对比可见：`force_custom_plan(tenant=1)` 选 **`Seq Scan`**（128 local buffers、**45.42ms**），`force_custom_plan(tenant=2)` 选 **`Index Only Scan`**（4 buffers、**0.62ms**）；若强行 `force_generic_plan(tenant=1)`，优化器按平均选择率估算 `rows=10000` 并误选 **`Index Only Scan`**（实际回扫 19,800 次、Heap Fetches=19,800、144 local buffers、**48.71ms**），证实了“对偏斜租户表禁止盲目开启 `force_generic_plan`”的经验边界。

### 3. 独立隔离容器 `pg_stat_statements` Top SQL 采样

在临时 `postgres:17-alpine` 容器（`-c shared_preload_libraries=pg_stat_statements -c pg_stat_statements.track=all`）运行迁移与存储测试后的 Top SQL 实采结果（容器用毕已销毁）：

| `calls` | `total_ms` | `mean_ms` | `rows` | `shared_blks_hit` | `shared_blks_read` | SQL 摘要 |
| ---: | ---: | ---: | ---: | ---: | ---: | --- |
| 18 | 1701.53 | 94.53 | 0 | 257334 | 0 | `TRUNCATE links, tags, link_tags, ...`（测试清理） |
| 25 | 509.00 | 20.36 | 7 | 396 | 0 | `UPDATE tenants SET link_usage = (CASE WHEN link_usage_month < ...` |
| 44 | 89.31 | 2.03 | 17 | 204 | 0 | `UPDATE user_identities SET email = ...` |
| 8 | 41.27 | 5.16 | 8 | 24 | 0 | `SELECT id FROM users WHERE id = $1 FOR UPDATE` |
| 38 | 11.33 | 0.30 | 38 | 1374 | 36 | `INSERT INTO sessions (user_id, token_hash, ...)` |

---

## 防再犯护栏

1. `Makefile` `arch-check` 持续守卫 `internal/ratelimit` 零 Redis 依赖、`internal/ratelimit/redisrl` 零 PG/Prometheus/OTel 依赖，以及 `cmd/*` 禁止引入 `internal/chaos`。
2. `deploy/alerts.yml` 新增 `OriRateLimitFallback`（`ori_ratelimit_fallback_total[5m] > 0` for 1m）；[runbook.md](../runbook.md) 固化混沌演练命令、`pg_stat_statements` / `pg_locks` 止血 SOP 与 `pgx` 计划诊断步骤。
3. 前端 `<ErrorAlert>` 与 `<RateLimitBanner>` 统一承接 `429` + `Retry-After` 实时倒计时与禁用重试按钮，并纳入 Vitest 回归测试。
