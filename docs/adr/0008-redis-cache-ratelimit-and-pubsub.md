# 0008. 可选 Redis 边界：短 TTL 读缓存、分布式限流与跨副本事件通知

- 状态：Accepted
- 日期：2026-11-12（2026-11-26 精简至 `5m` 短 TTL；2026-11-28 合入分布式 Lua 限流实证与跨副本 Pub/Sub 事件流；2026-12-02 增补 `redirector` 有界 L1 近端缓存与 Pub/Sub 失效）
- 相关：`0001`, `0002`, `0009`, `0010`；实测复盘见 [早期压测汇总](../postmortems/2026-11-23-early-benchmarks-and-profiling.md)、[B3 演练复盘](../postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md) 与 [L1 近端缓存实证](../postmortems/2026-12-02-l1-local-cache-and-pubsub-invalidation.md)，运行时细节见 [links.md](../domains/links.md) 与 [platform.md](../domains/platform.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 单一定位与降级总纲 | Redis 在本仓严格限定为**可丢失加速与通知层（fail-open）**，不存不可丢的任务队列、会话或 UV 真值；统一复用 `REDIS_URL` 单一开关，留空时完整退化为无 Redis 极简单 PG 模式（同时关闭 L1 近端缓存） |
| 跳转两级读缓存（L1 近端 + L2 Redis） | `internal/link/linkcache` 在 L2 Redis（`ori:v2:link:<host>:<code>` 与 `ori:v2:domain:verified:<host>`，正 `5m` / 负 `1m`，回源 `SET NX` + `singleflight` + 双路并发舱壁）之上为 `redirector` 提供基于 `otter/v2` 的有界 L1 进程内缓存（默认 `32768` 条、正 `30s` / 负 `10s`，可一键关闭）；管理写在同一 Redis Pipeline 内附带 `PUBLISH ori:link:inv` 毫秒级广播失效，由 64 分片 `invSeq` 写后双检防在途旧快照回填，Pub/Sub 断连或重连瞬间自动清空并旁路 L1 |
| 分布式 Lua 限流与回落 | `internal/platform/ratelimit` 保持零外部依赖，`ratelimit/redisrl` 实现 Redis Lua GCRA（服务端 `TIME`、单键 `<rps>:<burst>|<tat_us>`、拒收零写入）；`REDIS_URL` 非空时接管 IP 与租户限流（`200ms` 超时），故障自动记指标并回落本地令牌桶（父 `ctx` 已取消直接短路） |
| 跨副本 Notify-then-Fetch | `internal/platform/events` 单副本共享 1 条 `*redis.PubSub` 连接按租户引用计数订阅 `tenant:<id>:events`（零 SQL 迁移）；`worker` 尽最大努力发布轻量通知，重连或断流下发 `event: resync` 驱动前端回查 PG 真值 |

## 背景与实证权衡

1. **为什么用 `5m` 短 TTL 取代早期 `1h` 长 TTL + 写后复查 + `cache.reconcile` 对账**：长 TTL 下的写后二次查库与 Outbox 对账使核心写路径多轮往返耦合激增；收窄至 `5m` 后，热链每 5 分钟仅多 1 次 `singleflight` 回源，同时将极端写缓存失败陈旧窗压至 `<= 5m`。
2. **为什么经实测拒绝在读缓存合入多副本 `SET NX PX` 分布式回源锁**：在真实 8 副本 `30ms` DB 压测下，跨副本轮询等待使 `p99` 反劣化 **`+42.4%`**（慢查超 `lockTTL` 时劣化 **`+77.2%`**），长尾冷键使 Redis 命令暴涨 **`+197%`**、吞吐降为 **1/3**；维持 `singleflight` + 舱壁收益更优。
3. **为什么跨副本实时通知选 Redis Pub/Sub 而非 Redis Streams 或 PG `LISTEN/NOTIFY`**：风控与 Webhook 结果本就持久化在 PG，无需中间件重复留存离线流；相比每副本占 PG 连接 `LISTEN`，单连接复用可选 Redis 更契合无状态水平扩容。
4. **为什么显式压短 Redis 客户端超时**：将拨号压至 `500ms`、读写 `200ms`、`MaxRetries=1`，防止默认重试卡住数秒拖垮请求超时。
5. **为什么新增 `otter/v2` L1 近端缓存而非 `go-redis` 内置 CSC 或进程内 Bloom Filter**：热路径 99% 延迟耗在 Redis TCP RTT 与 JSON 解码，单主 Redis 在十几万 QPS 即触天花板；`go-redis/v9` 实验性 CSC 仅限 `DB=0` 且仍需 JSON 解码。落地 `otter/v2` + Pipeline Pub/Sub 失效后，本机真实 Redis 并发热读由 `17.3k` 跃至 **`11.48M ops/s`（`663x`，零分配）**，全栈 64 并发 HTTP 302 由 `29.7k` 提至 **`72.0k req/s`（`2.42x`）**、Redis 读命令直降 **`-99.999%`**。

## 关键不变量

- `redirector` `/readyz` **不探查 Redis 与 PostgreSQL**（防瞬时抖动触发全集群同时摘流）；启动期 `Ping` 失败则 fail-fast 退出。
- L1 近端缓存**仅在 Pub/Sub 订阅健康确认时启用（`ori_cache_l1_active = 1`）**；断连立即清空并旁路退化至 L2，优雅停机须先关闭 L1 订阅再关闭 Redis 连接池。
- 测试专用可控延迟代理 `internal/platform/chaos` 严禁进入任何 `cmd/*` 生产二进制（`make arch-check` 守门）。

## 不做什么

1. **不做进程内 Bloom / Cuckoo Filter 防穿透、写后查库复查、`cache.reconcile` 对账任务或阻塞式 `SET NX PX` 分布式回源锁**：Pub/Sub 属 at-most-once 通知，漏收创链事件会导致 Bloom Filter 产生 False Negative（合法新链永久 404）并拖慢无状态扩容冷启动；现有有界 L1 + `missSlots` 舱壁 + Redis `volatile-lru` 已足够安全。
2. **不让 `safehttp` / `sms` 的目标主机出站限速走 Redis**，也不在 `REDIS_URL` 之外重复造分布式限流或 `FEATURE_EVENTS` 开关。
3. **不建离线事件重放表、不用 Redis Streams 存历史事件，也不引入 WebSocket 推送点击实时跳表**。

## 后果

- **收益**：缓存命中零 DB 占用，多副本管理面限流精准一致且故障平滑自愈，后台状态变更毫秒级跨副本送达前端。
- **代价**：生产 Redis 需配置淘汰策略（禁 `noeviction`），管理 API 开启 Redis 后增加轻量 `EVALSHA` 往返，反代需为 `/api/v1/events` 关闭响应缓冲。
