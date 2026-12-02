# 0008. 可选 Redis 边界：短 TTL 读缓存、分布式限流与跨副本事件通知

- 状态：Accepted
- 日期：2026-11-12（2026-11-26 精简至 `5m` 短 TTL；2026-11-28 合入分布式 Lua 限流实证与跨副本 Pub/Sub 事件流）
- 相关：`0001`, `0002`, `0009`, `0010`；实测复盘见 [早期压测汇总](../postmortems/2026-11-23-early-benchmarks-and-profiling.md) 与 [B3 演练复盘](../postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md)，运行时细节见 [links.md](../domains/links.md) 与 [platform.md](../domains/platform.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 单一定位与降级总纲 | Redis 在本仓严格限定为**可丢失加速与通知层（fail-open）**，不存不可丢的任务队列、会话或 UV 真值；统一复用 `REDIS_URL` 单一开关，留空时完整退化为无 Redis 极简单 PG 模式 |
| 跳转读缓存与短 TTL 减法 | `internal/link/linkcache` 以 `ori:link:<code>` 存精简 `link.Link` JSON（不含计数与标签）；正缓存 `min(5m, 剩余寿命)`、负缓存 JSON `null`（`1m`，均带 10% 抖动）；回源 `singleflight`（`context.WithoutCancel` + `1s` 超时）+ 双路并发舱壁（默认 `8`，满载返 `503`）；回源用 `SET NX`，管理写提交后执行无条件 `SET`，靠 `5m` 短 TTL 自然兜底 |
| 分布式 Lua 限流与回落 | `internal/platform/ratelimit` 保持零外部依赖，`ratelimit/redisrl` 实现 Redis Lua GCRA（服务端 `TIME`、单键 `<rps>:<burst>|<tat_us>`、拒收零写入）；`REDIS_URL` 非空时接管 IP 与租户限流（`200ms` 超时），故障自动记指标并回落本地令牌桶（父 `ctx` 已取消直接短路） |
| 跨副本 Notify-then-Fetch | `internal/platform/events` 单副本共享 1 条 `*redis.PubSub` 连接按租户引用计数订阅 `tenant:<id>:events`（零 SQL 迁移）；`worker` 尽最大努力发布轻量通知，重连或断流下发 `event: resync` 驱动前端回查 PG 真值 |

## 背景与实证权衡

1. **为什么用 `5m` 短 TTL 取代早期 `1h` 长 TTL + 写后复查 + `cache.reconcile` 对账**：长 TTL 下的写后二次查库与 Outbox 对账使核心写路径多轮往返耦合激增；收窄至 `5m` 后，热链每 5 分钟仅多 1 次 `singleflight` 回源，同时将极端写缓存失败陈旧窗压至 `<= 5m`。
2. **为什么经实测拒绝在读缓存合入多副本 `SET NX PX` 分布式回源锁**：在真实 8 副本 `30ms` DB 压测下，跨副本轮询等待使 `p99` 反劣化 **`+42.4%`**（慢查超 `lockTTL` 时劣化 **`+77.2%`**），长尾冷键使 Redis 命令暴涨 **`+197%`**、吞吐降为 **1/3**；维持 `singleflight` + 舱壁收益更优。
3. **为什么跨副本实时通知选 Redis Pub/Sub 而非 Redis Streams 或 PG `LISTEN/NOTIFY`**：风控与 Webhook 结果本就持久化在 PG，无需中间件重复留存离线流；相比每副本占 PG 连接 `LISTEN`，单连接复用可选 Redis 更契合无状态水平扩容。
4. **为什么显式压短 Redis 客户端超时**：将拨号压至 `500ms`、读写 `200ms`、`MaxRetries=1`，防止默认重试卡住数秒拖垮请求超时。

## 关键不变量

- `redirector` `/readyz` **不探查 Redis 与 PostgreSQL**（防瞬时抖动触发全集群同时摘流）；启动期 `Ping` 失败则 fail-fast 退出。
- 测试专用可控延迟代理 `internal/platform/chaos` 严禁进入任何 `cmd/*` 生产二进制（`make arch-check` 守门）。

## 不做什么

1. **不做进程内 L1 缓存、Bloom Filter、写后查库复查、`cache.reconcile` 对账任务或阻塞式 `SET NX PX` 分布式回源锁**（仅当未来 `redirector >= 32 副本` 且回源 `> 100ms` 时再评估逻辑过期提前刷新）。
2. **不让 `safehttp` / `sms` 的目标主机出站限速走 Redis**，也不在 `REDIS_URL` 之外重复造分布式限流或 `FEATURE_EVENTS` 开关。
3. **不建离线事件重放表、不用 Redis Streams 存历史事件，也不引入 WebSocket 推送点击实时跳表**。

## 后果

- **收益**：缓存命中零 DB 占用，多副本管理面限流精准一致且故障平滑自愈，后台状态变更毫秒级跨副本送达前端。
- **代价**：生产 Redis 需配置淘汰策略（禁 `noeviction`），管理 API 开启 Redis 后增加轻量 `EVALSHA` 往返，反代需为 `/api/v1/events` 关闭响应缓冲。
