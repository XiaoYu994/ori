# 0045. 分布式 Redis Lua 限流、缓存击穿实证与慢依赖混沌演练（闭环 B3）

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0006`, `0008`, `0014`, `0024`, `0027`, `0031`, `0035`, `0042`, `0043`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 分布式限流包边界 | 保留 `internal/ratelimit` 零 Redis/Prometheus/OTel 依赖（`make arch-check` 守门）；新增子包 `internal/ratelimit/redisrl` 封装 Redis Lua 原子 GCRA 限流与本地桶自动降级 |
| 限流算法与时钟 | 采用基于 Redis 服务端 `TIME`（微秒精度 + epoch 偏移）的 Lua GCRA 原子状态机，单键保存 `<rps>:<burst>|<tat_us>` 并在变更速率时重置满桶、拒收零写入、NTP 回跳夹逼及按回满时间自动 `PX` 过期 |
| 启用条件与降级策略 | 复用 `REDIS_URL` 单一事实来源：非空时 `console` 租户限流与鉴权前 IP 限流自动走 `redisrl`（单次 Redis 调用受 `200ms` 超时保护）；Redis 故障或超时（且父请求 `ctx` 未结束）记录指标 `ori_ratelimit_fallback_total{scope}` 与节流 `WARN` 日志并平滑切回进程内 `ratelimit.Limiter`；父 `ctx` 已取消/超时直接短路，不计降级也不误计 429 |
| 多副本缓存击穿对比 | 在 `internal/cache/stampede_bench_test.go` 实测对比现有“5 分钟短 TTL（10% 抖动）+ 进程内 `singleflight` + `MissConcurrency` 舱壁”与“Redis `SET NX PX` 互斥锁 + Lua 释放 + 轮询等待”，依据实测数据决定**不合入主路径**（`SET NX PX` 在 8 副本 30ms DB 下 `p99` 劣化 42.4%、慢查询超时劣化 77.2%、冷键基准慢 2.96 倍，详见 [B3 复盘](../postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md)） |
| 慢依赖混沌与 PG 诊断 | 新增测试专用可控延迟代理 `internal/chaos`（禁止 `cmd/*` 引入），自动化验证 Redis 500ms 卡顿、PG 慢查询/连接池排队/取消级联与 Webhook 慢滴流自动熔断，并实操沉淀 `pg_stat_statements`、`pg_locks` 阻塞定位与 `pgx` Generic vs Custom Plan 诊断规程到 [runbook.md](../runbook.md) |
| 前端 429 倒计时引导 | 不改 `api/openapi.yaml` 契约；在 `web/src/lib/rate-limit.ts` 维护全局限流窗口状态，升级 `<ErrorAlert>`（429 温和琥珀风格 + 倒计时禁用重试防雪崩）并在 `ConsoleLayout` 顶部挂载全局 `<RateLimitBanner>` |

---

## 背景

随系统在 [ADR 0014](0014-per-tenant-rate-limit-and-quota.md)、[ADR 0024](0024-process-boundary-and-ops-isolation.md) 与 [ADR 0031](0031-cache-and-worker-assembly-simplification.md) 演进，仍存在四项工程韧性缺口（对应 `docs/saas-evolution-plan.md` 闭环 B3 与 [roadmap.md](../roadmap.md#L59)）：

1. **多副本限流放大 N 倍**：`console` 的按租户限流与鉴权前按源 IP 限流均为进程内令牌桶，`N` 个副本下实际放行总量可达 `N * rate_limit`，多副本扩缩容时无法提供一致的跨副本限流边界。
2. **多副本缓存回源对比缺实证**：[roadmap.md](../roadmap.md#L59) 预留了多副本下分布式 `SET NX PX` 回源锁与现有短 TTL + `singleflight` 方案的量化对比课题，需以真实 Redis 与并发压测数据定取舍。
3. **缺少“依赖变慢而非断连”的故障验证与 PG 诊断 SOP**：既有演练覆盖了 Redis/PG 容器停止，但线上更常见的是“TCP 仍通但响应卡顿 500ms”或“长事务 `idle in transaction` 锁死 DDL / `pgx` 偏斜计划退化”。
4. **前端缺少 429 实时倒计时与温和提示**：目前 `APIError` 仅在抛出瞬间拼接一次静态文案“约 N 秒后可重试”，未在 UI 展示实时递减倒计时或禁用重试按钮，用户连续点击易加重限流。

---

## 决策

### 1. 分布式 Redis Lua GCRA 限流器（`internal/ratelimit/redisrl`）

1. **包边界隔离**：
   - `internal/ratelimit` 继续保持仅依赖 Go 标准库与 `golang.org/x/time/rate`（供 `safehttp`、`sms` 与本地兜底复用，不破坏 `make arch-check`）。
   - 新增 `internal/ratelimit/redisrl`，仅允许依赖标准库、`ori/internal/ratelimit` 与 `github.com/redis/go-redis/v9`（不依赖 `prometheus`、`pgx`、`otel`），同样纳入 `make arch-check` 门禁。
2. **Redis Lua GCRA 原子算法**：
   - 使用单个 Lua 脚本（`EVALSHA`/`EVAL` via `redis.NewScript`）原子完成读-算-写，并通过 `redis.call('TIME')` 统一时间源，消除多副本机器时钟偏差；
   - 以固定 epoch 偏移（`1700000000` 秒）计算微秒时间戳，写回时用 `string.format('%.0f', new_tat)` 避免 Lua 5.1 浮点数科学计数法精度丢失；
   - 单键存储 `<rps>:<burst>|<tat_us>`：当租户或 IP 的 `rps` / `burst` 变更时自动失配并重置为满桶，保持与进程内 `ratelimit.Limiter` 一致的“改值下一次请求立即生效”语义；
   - 发生超限拒绝时**不修改也不写入**键状态，避免恶意重试透支未来配额；对过期回弹、NTP 时钟回跳做 `tat <= now_us + burst_offset` 夹逼保护；放行时按 `(new_tat - now_us) + 1s` 设置 `PX` 毫秒自动过期，杜绝冷键长期滞留 Redis 内存。
3. **快速失败超时与平滑降级**：
   - 复用环境变量 `REDIS_URL` 作为单一事实来源：未配置 `REDIS_URL` 时保持零网络纯本地模式（`Mode() == "local"`）；配置时租户限流（前缀 `ori:rl:tenant:`）与鉴权前 IP 限流（前缀 `ori:rl:ip:`，本地兜底保持 `DefaultMaxBuckets` LRU 上界）自动启用 `redisrl`（`Mode() == "redis"`）；
   - 单次 Redis 限流调用施加 `DefaultOpTimeout = 200ms` 子超时。若 Redis 报错或超过 `200ms`（且外层请求 `ctx` 仍存活），通过 `OnObserve` 回调累加 `ori_ratelimit_fallback_total{scope}`、记录 `ori_ratelimit_redis_duration_seconds{scope,result="fallback"}` 并输出节流 `WARN` 日志（同一 `scope` 每 10 秒至多 1 条），同时无缝切回进程内 `ratelimit.Limiter` 判定（管理面可用性优先）；
   - **严守上下文取消边界**：若外层请求 `ctx` 已取消或到达 `REQUEST_TIMEOUT`（`DeadlineExceeded`），立即短路返回，**绝不触碰本地桶、不计 fallback、也不误计 `429`**（`Canceled` 静默结束，`DeadlineExceeded` 返回 `504`）。
4. **Prometheus 指标与告警**：
   - 新增 `ori_ratelimit_fallback_total{scope="tenant|ip"}` 与 `ori_ratelimit_redis_duration_seconds{scope,result="allowed|rejected|fallback"}`；
   - 在 `deploy/alerts.yml` 新增 `OriRateLimitFallback` 告警（持续 1 分钟出现降级触发 `warning`）。

### 2. 多副本缓存击穿对比实证（实测保持现有主路径）

- 在 `internal/cache/stampede_bench_test.go` 搭建多副本对比基准：对照组为“各副本进程内 `singleflight` + `SET NX PX` 分布式互斥回源锁 + Lua token 校验释放 + 短退避轮询”，实验组为现有主路径“5 分钟短 TTL（10% 抖动）+ 进程内 `singleflight` + `MissConcurrency` 舱壁（[ADR 0008](0008-cold-cache-read-path.md)、[ADR 0031](0031-cache-and-worker-assembly-simplification.md)）”。
- 真实 Redis `7.4.12` 实测结果（完整数据见 [2026-11-28 B3 复盘](../postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md)）：
  - **8 副本 400 并发（30ms DB）**：`singleflight` 仅触发 `8` 次 DB 查询、`p50=32.42ms` / `p99=33.74ms`；`SET NX PX` 锁虽将 DB 压到 `1` 次，但跨副本轮询使 `p50=46.95ms` / `p99=48.05ms`（尾延迟反增 **+42.4%**）。
  - **持锁慢查超 `lockTTL`（80ms DB vs 50ms 锁）**：锁提前过期导致 `2` 次回源，且 `p99` 从 `81.52ms` 飙升至 **`144.48ms`**（**+77.2%**）。
  - **200 个长尾冷键 & 并发 Benchmark**：`SET NX PX` 锁让 Redis 命令数从 `404` 膨胀至 `1200`（**+197%**）；`BenchmarkMultiReplicaColdMiss` 从 `49,769 ns/op` 慢至 `147,495 ns/op`（**2.96 倍**，内存分配从 `78` 增至 `133 allocs/op`）。
- **结论**：不将阻塞式 `SET NX PX` 回源锁合入 `internal/cache` 生产路径，维持现行短 TTL + `singleflight` + `MissConcurrency` 设计。

### 3. 慢依赖混沌演练与 PostgreSQL 诊断实战

- 新增 `internal/chaos`（纯测试与演练工具包），提供基于标准库的轻量 TCP 延迟代理 `DelayProxy`，支持运行期无断连动态切换延迟与模拟半开丢包。
- 自动化覆盖四类慢依赖故障路径：
  1. **Redis 500ms 卡顿 → 分布式限流**：验证在 ~200ms 快速降级本地桶并触发 `ori_ratelimit_fallback_total`，不拖垮管理接口；
  2. **Redis 500ms 卡顿 → 跳转读缓存**：验证 `cache.Reader` 200ms `ReadTimeout` 触发 `fallback`、受 `fallbackConcurrency=8` 舱壁保护并对溢出流量快速返回 `503`（`ori_cache_shed_total{path="fallback"}`）；
  3. **PostgreSQL 慢查询 → 连接池排队与超时取消**：验证 `MaxOpenConns` 排队（`WaitCount`/`WaitDuration`）与 `FetchTimeout`/`pgx` 查询级取消收敛；
  4. **Webhook 慢滴流 → 超时重试与自动熔断**：验证慢响应按超时截断、达到连续失败阈值后触发 `ori_webhook_auto_disabled_total`，熔断后不再发起外部请求。
- PostgreSQL 诊断实战验证并沉淀至 [runbook.md](../runbook.md)：
  1. `pg_stat_statements` Top SQL 抓取与 I/O 分析；
  2. `pg_locks` + `pg_stat_activity` + `pg_blocking_pids()` 定位 `idle in transaction` 阻塞 `ACCESS EXCLUSIVE`（DDL 级别）锁；
  3. `pgx` Prepared Statement（`QueryExecModeCacheStatement`）第 6 次执行切换 Generic Plan vs Custom Plan 的实测分析与偏斜租户排查策略。

### 4. 前端 `429` + `Retry-After` 倒计时与温和提示

- **不改 OpenAPI 契约**：继续沿用现有 `429 RATE_LIMIT_EXCEEDED` + `Retry-After`（及 `details.retry_after` 回退读取）。
- 在 `web/src/lib/rate-limit.ts` 维护全局限流冷却窗口与剩余秒数计算（排除已自带按钮冷却的 `OTP_COOLDOWN`）。
- 升级 `<ErrorAlert>`：识别 `429 APIError` 后切换温和琥珀提示色与时钟图标，动态每秒递减剩余等待秒数，倒计时期间禁用 `重试` 按钮并展示 `稍候重试 (Ns)`，防止用户连续点击放大限流；倒计时结束自动解锁重试。
- 新增 `<RateLimitBanner>` 挂载于 `ConsoleLayout` 内容区顶部，为无独立内联错误条的场景（如 toast 报错或列表加载被限流）提供全局温和倒计时横幅与关闭按钮。

---

## 不做什么

1. **不破坏 `internal/ratelimit` 零 Redis 依赖定位**：`safehttp.HostLimiter` 与 `sms` 的后台出站按目标站点限速继续保留单进程本地令牌桶，不经过 Redis（低频异步任务无需跨副本共享状态，且需隔离 Redis 故障对后台安全抓取的影响）。
2. **不新增 `migrations/027_*` 及任何数据库表**：分布式限流状态全量托管在 Redis（带自动过期 `PX`），混沌测试与 PG 诊断使用临时表及隔离测试库，不改动持久 schema。
3. **不改动 `api/openapi.yaml` 契约，不新增冗余配置项**：不引入“是否开启分布式限流”的独立开关，完全由 `REDIS_URL` 是否非空统一推导；`429` 响应格式与错误码枚举保持完全兼容。
4. **不把 `SET NX PX` 阻塞式分布式回源锁直接塞进 `internal/cache` 生产读路径（除非步骤 4 实测反证显著受益）**：避免为低收益增加长尾冷键双倍 Redis RTT、持锁慢查超时放大与轮询复杂度；明确后续重评估阈值（例如：公开跳转 `redirector` 扩至 ≥ 32 副本，且回源 SQL 演进为 > 100ms 的重型聚合查询时，再评估逻辑过期/概率提前刷新）。
5. **不让 `internal/chaos` 进入任何生产二进制**：`cmd/*` 禁止引入 `internal/chaos`，由 `Makefile` `arch-check` 静态校验守门。
6. **不引入 Playwright E2E 框架**：前端交互与定时器倒计时验证复用 Vitest + Testing Library + fake timers。

---

## 怎么验证

1. **分布式限流单元与集成测试**：
   - `internal/ratelimit/redisrl`：覆盖纯本地模式、`rps<=0` 放行、父 `ctx` 取消/超时不碰本地桶、模拟慢 Redis 200ms 降级、真 Redis 3 副本并发总放行严格等于 `burst`、拒收不透支未来令牌、动态改速率即时生效、脏键自愈与 `PX` 自动过期。
   - `internal/console/ratelimit_test.go`：覆盖 2 个 `console.Server` 共享 Redis 跨副本租户限流与鉴权前 IP 限流（拦截伪造 Token 穿透）、故障降级计数器/直方图校验及 `DeadlineExceeded -> 504` / `Canceled` 不误计 429。
2. **缓存回源对比与慢依赖混沌/PG 诊断**：
   - `go test -v ./internal/cache -run TestCompareMultiReplicaStampede` 与 `-bench BenchmarkMultiReplicaColdMiss`；
   - `go test -v ./internal/chaos/...` 覆盖 Redis 500ms 卡顿限流降级、Redis 500ms 缓存降级 + 503 舱壁保护、PG 连接池排队与超时取消、Webhook 慢滴流 3 次连续失败自动熔断、`pg_locks` 阻塞定位、`pgx` Generic vs Custom Plan 切换；以及独立临时 PG 容器 `pg_stat_statements` Top SQL 实操采集。
3. **全栈静态检查、测试与前端验证**：
   - `make verify`（含 `arch-check` 校验 `ratelimit` / `ratelimit/redisrl` / `chaos` 依赖边界）；
   - `make test-integration && make shellcheck && NODE_OPTIONS='--no-experimental-webstorage' make web-check`。

---

## 后果

- **收益**：
  - 多副本 `console` 租户限流与鉴权前 IP 限流从“按副本放大 N 倍”收敛为精准的全局原子配额，且具备 200ms 超时平滑降级保底；
  - 对“多副本缓存击穿锁”和“慢依赖韧性”建立了可重复的量化基准与混沌回归测试，而非凭直觉拍脑袋加锁；
  - 形成完整的 PostgreSQL 慢查询/锁阻塞/`pgx` 计划切换诊断手册与前端 `429` 温和冷却交互。
- **代价**：
  - 配置 `REDIS_URL` 时每个管理 API 请求增加 2 次极轻量 Redis `EVALSHA`（IP 限流 + 租户限流，通常 < 1ms）；Redis 抖动瞬间单次 Redis 限流最坏等待 `200ms`（IP + 租户两级连续超时合计至多 `400ms`）后降级到本地桶（`DefaultOpTimeout`）；
  - 运维与前端需关注新增指标 `ori_ratelimit_fallback_total`、`ori_ratelimit_redis_duration_seconds` 与告警 `OriRateLimitFallback`。
