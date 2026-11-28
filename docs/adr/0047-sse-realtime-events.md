# 0047. SSE 跨副本实时事件推送与 Notify-then-Fetch 边界（闭环 C2）

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0009`, `0020`, `0024`, `0029`, `0035`, `0042`；运行时与契约见 [platform.md](../domains/platform.md)、[jobs-integrations.md](../domains/jobs-integrations.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 跨副本总线 | 在零内部依赖包 `internal/events` 实现 Redis Pub/Sub（通道 `tenant:<id>:events`），**单副本共享 1 条 `*redis.PubSub` 连接**并按租户引用计数 `SUBSCRIBE`/`UNSUBSCRIBE`，**零 SQL 迁移** |
| 数据一致性模型 | **Notify-then-Fetch**：PostgreSQL 业务表仍是唯一事实来源；Pub/Sub 仅做无持久化轻量通知，Redis 故障/断开后由 `Last-Event-ID` + 服务端下发 `event: resync` 触发前端 TanStack Query 精准失效刷新 |
| 路由豁免与连接保护 | `httpx.Server.SetStreamRoutes` 为流式路由豁免全局短超时、跳过 `slow=true` 访问日志告警与 HTTP 耗时直方图；`console` 仅在鉴权/限流握手期套 `requestTimeout`，流内通过 `ShutdownCh`、`MaxLifetime`、每帧 `ResponseController.SetWriteDeadline`、有界订阅缓冲与单主体并发上限防泄漏 |
| 权限隔离（防越权推送） | 入口要求 `PermLinksRead`（会话或 API Key）；下发前逐事件二次过滤，`webhook.*` 仅推送给具备 `PermWebhooksRead` 的 `ActorUser` |
| 能力感知与极简模式 | `REDIS_URL != ""` 时挂载 `ModuleEvents` 并通过 `/api/v1/capabilities` 暴露 `features.events=true`；无 Redis 的极简模式自动降级为不挂载（`GET /api/v1/events` 返回 `404`） |
| 前端消费机制 | 使用 `fetch()` + `ReadableStream` + `AbortController` 自主实现 `useEventSource`（支持 `X-Org-ID`、`Last-Event-ID`、`401/429` 联动与 `visibilitychange` 后台暂停） |

## 背景与备选方案

1. **为什么选 Redis Pub/Sub 而不是 Redis Streams / PostgreSQL LISTEN-NOTIFY**：风控与 Webhook 结果均已持久化在 PG，无需在消息中间件重复存历史流；相比每个副本向 PG 占连接 `LISTEN`，复用既有可选 Redis 更贴合无状态水平扩容，且不影响极简单 PG 模式（`REDIS_URL == ""` 时 `NoopPublisher` + `features.events=false`）。
2. **为什么前端不用浏览器原生 `EventSource`**：原生 `EventSource` 无法携带管理台租户隔离所需的自定义请求头 `X-Org-ID`，且对 `401`、`429 Retry-After` 与标签页切后台暂停的可控性不足。
3. **为什么不直接把心跳/寿命/缓冲写成一堆 env 开关**：遵循 ADR 0035 精简配置原则，除复用 `REDIS_URL` 开关外，运维默认值（25s 心跳、15m 最大存活、5s 帧写超时、32 条有界缓冲、单主体 5 并发）在代码中锁定，避免低收益配置膨胀。

## 关键不变量

1. **`internal/events` 保持零 `ori/internal/*` 依赖**，保证 `cmd/redirector` 通过 `make arch-check` 完全隔离，不在数据面引入 Pub/Sub 代码。
2. **绝不阻塞优雅停机**：`console.Server.SetDraining()` 必须广播关闭 `shutdownCh`，所有活跃 SSE 处理器收到信号立即退出，确保 `http.Server.Shutdown` 在 `ShutdownTimeout` 内零阻塞完成。
3. **跨过期/重启的 `WriteTimeout` 安全**：`httpx.Serve` 配置了连接级 `WriteTimeout`，SSE 每帧必须通过 `http.ResponseController.SetWriteDeadline` 写入并 Flush 后归零截止时间。
4. **发布不阻断主库落库，载荷不含高敏字段**：`worker` 仅在风控封禁/通过与 Webhook 终态或自动熔断落库后以独立短超时尽最大努力发布；事件载荷绝不携带 Webhook 密钥、请求头或响应正文片段。

## 不做什么

1. **不新增事件历史表或基于 Redis Streams 的离线事件精确重放**（重连丢失统一由 `event: resync` 驱动 DB 重查补齐，除非未来出现毫秒级高并发协同编辑需求）。
2. **不引入 WebSocket 双向长连接**，也不通过 SSE 推送高频点击实时跳表（统计数据由概览看板按需拉取）。
3. **不在 `REDIS_URL` 之外增设 `FEATURE_EVENTS` 开关，也不暴露心跳/缓冲阈值到 YAML/Env**（如需调整仅在确有线上实证瓶颈后按需放开）。

## 后果

- **收益**：`worker` 风控封禁与 Webhook 投递/熔断状态可跨多副本毫秒级送达前端工作区，零 SQL 迁移且完全兼容极简单 PG 模式。
- **代价**：`console serve` 保持订阅时多维护 1 条到 Redis 的持久 Pub/Sub 连接，反向代理需为 `/api/v1/events` 关闭响应缓冲（`proxy_buffering off` / `X-Accel-Buffering: no`）。
