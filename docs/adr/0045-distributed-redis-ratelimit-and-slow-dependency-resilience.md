# 0045. 分布式 Redis Lua 限流与多副本缓存击穿对比实证

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0006`, `0024`, `0035`, `0042`, `0043`；限流实现与演练复盘见 [platform.md](../domains/platform.md) 与 [B3 实测复盘](../postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 包边界隔离 | 保持 `internal/ratelimit` 零 Redis/Prometheus/OTel 依赖（`make arch-check` 守门）；在子包 `internal/ratelimit/redisrl` 实现 Redis Lua GCRA 限流 |
| 启用与平滑降级 | 复用 `REDIS_URL` 单一事实来源：非空时 IP 与租户限流切为 `redisrl`（`200ms` 超时）；Redis 故障/超时自动记 `ori_ratelimit_fallback_total` 并平滑降级本地桶；**父 `ctx` 已取消/超时直接短路，不计降级也不误计 429** |
| 时钟与键设计 | Lua 使用 Redis 服务端 `TIME`（固定 epoch 偏移避开浮点精度丢失）与单键 `<rps>:<burst>|<tat_us>`（改值即重置满桶、拒收零写入、按回满时间自动 `PX` 过期） |
| 缓存回源锁实证取舍 | 经真实 Redis 并发对比，**不将阻塞式 `SET NX PX` 分布式回源锁合入 `internal/cache` 主路径**，维持现行 `5m` 短 TTL + `singleflight` + `MissConcurrency` 舱壁 |

## 背景与实测依据

1. **为什么做分布式限流但不破坏 `internal/ratelimit`**：多副本下进程内令牌桶会使租户/IP 限额放大 N 倍；而 `safehttp.HostLimiter` 与 `sms` 的低频出站限流无需跨副本共享且不能受 Redis 故障影响，因此将 Redis 能力严格隔离在子包 `ratelimit/redisrl`。
2. **为什么实测后拒绝 `SET NX PX` 多副本缓存回源锁**：在 `stampede_bench_test.go` 对比后发现，虽然 4 副本极快 DB（5ms）下锁把 DB 从 8 次压到 1 次，但在真实 8 副本 30ms DB 下跨副本轮询使 `p99` 反劣化 **+42.4%**；一旦慢查超 `lockTTL`（80ms vs 50ms），`p99` 飙升 **+77.2%**；长尾冷键使 Redis 命令暴涨 **+197%**、吞吐降为 **1/3**（`2.96x` 慢）。按本仓「实证说话、不做负收益防御」准则不合入主路径。

## 不做什么

1. **不让 `safehttp` / `sms` 的目标主机限速走 Redis**，也不在 `REDIS_URL` 之外再造“是否开启分布式限流”的重复开关。
2. **不把 `SET NX PX` 阻塞式分布式锁引入 `internal/cache` 读路径**（仅当未来 `redirector >= 32 副本` 且回源 SQL `> 100ms` 重聚合时，再评估逻辑过期/概率提前刷新）。
3. **不让测试专用的可控延迟代理 `internal/chaos` 进入任何 `cmd/*` 生产二进制**（`make arch-check` 守门）。

## 后果

- 多副本管理面拥有精准一致且可平滑降级的限流边界；`internal/chaos` 持续守卫 Redis/PG/Webhook 慢依赖韧性，代价是开启 Redis 后每次管理 API 增加两次轻量 `EVALSHA` 往返（故障瞬间单级最坏阻塞 `200ms`）。
