# 0006. Redis 读缓存设计、冷缓存保护与短 TTL 减法

- 状态：Accepted
- 日期：2026-11-12（2026-11-14 补冷缓存读保护；2026-11-26 精简写路径至 5 分钟短 TTL）
- 相关：`0007`, `0024`, `0029`, `0045`；功能细节见 [links.md](../domains/links.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 缓存定位 | Redis 为**可丢失纯读缓存（fail-open）**，不承载不可丢的队列、会话或 UV 状态；`REDIS_URL` 留空时完整跳过缓存层直连 PostgreSQL |
| 值格式与 TTL | key 为 `ori:link:<code>`，value 存完整 `link.Link` JSON（不含计数与标签）；正缓存 TTL `min(5m, 剩余寿命)`，负缓存写 JSON `null`（TTL `1m`），均加 10% 随机抖动 |
| 读路径保护（防雪崩/打穿） | `singleflight` 合并回源（`context.WithoutCancel` + 独立 `cache.fetch_timeout` `1s`）；普通未命中与故障 `fallback` 各自受并发舱壁限流（默认 `8`），超限立即返回 `503` |
| 写一致性策略 | 回源写使用 `SET NX`；管理写（创建/更新/删除/恢复/封禁/解封）在库提交后用独立 `context.WithoutCancel` 执行无条件 `SET`。靠 `5m` 短 TTL 自然兜底，**不做**写后查库复查、Outbox `cache.reconcile` 或多副本 `SET NX PX` 分布式互斥回源锁 |

## 背景与备选方案

1. **为什么存完整 `Link` JSON 而不是仅存 URL**：命中缓存的跳转请求需要 `Link.ID` 与状态字段供 `ClickRecorder` 记点击与校验过期/停用/封禁；JSON 自描述且便于字段演进，仅在读出后校验 `Code` 与 `Servable`。
2. **为什么不选长 TTL + 写后复查 + Outbox 对账**：早期曾引入 `1h` 正缓存配合 `recheckAfterPositiveWrite` 与 `cache.reconcile` 对账任务防范“写瞬间 Redis 闪断或管理写/封禁并发交错导致 1 小时陈旧读”，但多轮额外 DB/Redis 往返使核心路径复杂度激增。将 `positiveTTL` 收窄为 **5 分钟**后，热链每 5 分钟仅多 1 次 `singleflight` 回源，同时把最坏陈旧窗口天然压至 `<= 5m`（Redis 宕机期间 `redirector` 本就会降级回源读数据库真值）。
3. **为什么不加多副本 `SET NX PX` 分布式回源锁**：见 [ADR 0045](0045-distributed-redis-ratelimit-and-slow-dependency-resilience.md) 与 [B3 实测复盘](../postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md)——实测 8 副本 30ms DB 下互斥锁使 `p99` 反升 42.4%、长尾冷键 Redis 命令数翻 3 倍。
4. **为什么调短 Redis 客户端重试**：`go-redis` 默认 5 次拨号重试 + 读超时会让不可达连接卡住 ~6 秒直接拖垮 `REQUEST_TIMEOUT`；因此显式压为 `DialTimeout=500ms`、`Read/WriteTimeout=200ms`、`MaxRetries=1`、`DialerRetries=1`。

## 关键不变量

- 组合顺序固定为 `HTTP -> cache -> storemetrics -> postgres`，缓存命中不进入存储指标；`redirector` 使用只读 `cache.Reader`。
- `redirector` `/readyz` **不探查 Redis 与 PostgreSQL**（防共性依赖抖动导致全部副本同时摘流）；启动期 `Ping` 失败则 fail-fast 退出。
- `Update`/`Delete`/`Create` 写缓存失败只记日志与指标；`Ban`/`Unban` 返还 `cache.ErrNotUpdated` 提醒 CLI 重跑，异步风控记录 Warn 不重抓外网。
- 各消费方（`redirector`/`console`/`storemetrics`/`cache`）按最小能力各自声明接口，不抽大公共仓储接口。

## 不做什么

1. **不做进程内 L1 缓存或 Bloom Filter**：对长尾冷短码收益有限且引入跨副本一致性维护成本。
2. **不再维护写后查库复查、`cache.reconcile` Outbox 任务或 Redis Lua 版本号校验**：明确接受写失败或并发竞态下最长 5 分钟陈旧窗口（除非未来升级为“封禁必须秒级全网生效”并实测立项）。
3. **不引入 `APP_ENV=dev/test/prod` 万能环境分支**：以具体行为配置和独立 `TEST_REDIS_URL` 隔离替代。

## 后果

- 跳转热路径在缓存命中时零数据库占用，长尾扫描与 Redis 故障下通过双路舱壁将连接池保护在 `8` 以内且快速 `503` 降级。
- 需要生产 Redis 配置 `maxmemory` 与淘汰策略（而非 `noeviction`），并确保同集群所有进程对 `REDIS_URL` 开关保持一致。
