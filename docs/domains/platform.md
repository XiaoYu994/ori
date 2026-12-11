<!-- last-reviewed: 2026-12-11 -->

# 平台底座、API 契约、限流、配置与可观测性域

本域负责多进程运行时隔离、HTTP 洋葱中间件与错误模型、OpenAPI 3.1 契约与写幂等、分布式限流、跨副本 SSE 推送、分层配置，以及 Logs / Metrics / Traces 可观测三支柱。具体接口契约以 [api/openapi.yaml](../../api/openapi.yaml) 为准，默认配置模板以 [config.example.yaml](../../config.example.yaml) 为准。

- 关联决策：[ADR 0001](../adr/0001-modular-monolith-and-package-boundaries.md)（进程边界与模块装配）、[ADR 0002](../adr/0002-layered-config-and-secret-separation.md)（分层配置与密钥隔离）、[ADR 0003](../adr/0003-http-api-contract-error-model-and-idempotency.md)（错误模型、OpenAPI 与幂等）、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)（分布式限流与 Pub/Sub）、[ADR 0011](../adr/0011-opentelemetry-tracing-and-log-correlation.md)（OTel 与宽日志关联）

---

## 1. 进程隔离、运维端点与部署基线

- **同模块多进程与静态依赖门禁**：
  - `cmd/redirector`（只读跳转）、`cmd/console serve`（按 `feature_*.go` 垂直装配管理 API 与可选前端静态资源 `console.web_dist_dir`）、`cmd/console worker`（后台任务与分区维护）与 `cmd/ori-mcp`（纯 REST MCP）互不发内部 RPC。
  - `Makefile` `arch-check` 强制守护 `internal/platform/...` 零业务依赖、阻断测试包 `internal/platform/chaos` 进入生产二进制，并锁定 OpenTelemetry SDK 仅归属 `internal/platform/tracex`。
- **独立运维端口与回环动态调级**：
  - 配置 `OPS_ADDR` / `CONSOLE_OPS_ADDR` / `WORKER_ADDR` 后，`/healthz`、`/readyz`、`/metrics` 与 `/internal/tls-ask` 经 `httpx.StartOpsServer` 物理剥离到独立内网监听（含 `worker` 进程，**先于业务启动、晚于排空关闭**，确保摘流窗口期上游观测到 `503`）。
  - 三进程支持各自配置回环 `pprof_addr`，挂载 `/debug/pprof/` 与免重启动态调级端点 `GET/PUT /debug/log/level`（支持 `ttl` 到期自动回滚、强制记录调级日志，并经 `ori_log_level` 指标暴露当前级别）。
- **HTTP、网关、迁移与容器安全基线**：
  - **HTTP 与反代**：`httpx.WriteJSON` 统一带 `X-Content-Type-Options: nosniff`，所有 HTTP Server 限制 `MaxHeaderBytes = 64 KiB`；Nginx/Caddy 入口剥离外部伪造的 `traceparent`/`tracestate`，并为 SSE 与 CSV 流式导出关闭响应缓冲；生产 [Caddyfile](../../deploy/prod/Caddyfile) 按单副本 IP 轮询并通过内网 `/internal/tls-ask` 为已验证自定义域名按需签发 ACME 证书（详见 [deploy/README.md](../../deploy/README.md)）。
  - **数据库迁移（[cmd/migrate](../../cmd/migrate)）**：`go:embed` 内嵌 [migrations/](../../migrations)，按 `-database > MIGRATE_DATABASE_URL > DATABASE_URL` 支持 DDL 专用账号，默认注入会话级 `lock_timeout=3s` 与 `statement_timeout=30s`，并对新增迁移执行 DDL 安全静态检查。
  - **极简镜像与演示隔离**：生产镜像基于 `scratch`（`CGO_ENABLED=0` 静态二进制 + 非特权 UID `65532` + 内置 `console healthcheck` 探活）；演示种子 [internal/demo/](../../internal/demo)（`console demo seed [--reset]`）用咨询锁串行化，仅按 `demo:team`、`demo:personal`、`urn:ori:demo` 及纯演示成员临时组织精准清理，绝不误伤真实数据。

---

## 2. HTTP 洋葱中间件链、错误模型与契约收口

### 两段显式中间件链（零反射 AOP）

```txt
全局底座 (httpx)   : observe (签发 128-bit X-Request-Id / ClientIP / RequestEvent / 指标 / Span) -> recoverer -> timeoutExceptStream (默认 5s)
管理路由 (console) : noStore (会话路径) -> ipRateLimit -> authenticate -> rateLimit -> requirePerm -> [requireUser] -> [requireIdempotency] -> handler
```

- **流式路由与外网路由独立超时**：SSE 与 CSV 流式导出经 `StreamRouteProvider` 豁免全局 `5s` 短超时，并在鉴权后清除 `WriteTimeout`（`csvx.StreamHTTP` 对 producer 协程做 `recover()`，停机时先拉前写截止时间并 `cancel()` 再 `wg.Wait()`）；涉外网往返路由（如 OAuth 回调）可经 `RouteTimeoutProvider` 声明最小请求超时并同步放宽单请求 `WriteDeadline`。
- **异常恢复与 IP 解析边界**：`recoverer` 在响应头已提交时转 `http.ErrAbortHandler` 防止尾部拼脏 JSON；`clientip` 拒绝 XFF 带 zone 的 IPv6 并剥离 `RemoteAddr` zone。

### 扁平错误模型、OpenAPI 与远程 MCP

- **扁平错误体与局部更新契约（2xx 不套信封）**：
  - `2xx` 直出资源 JSON 或 `204`；非 `2xx` 统一返回 `{"code": "<UPPER_SNAKE_CASE>", "message": "...", "details"?: {...}}`，由各业务模块经 `console.ErrorMapperProvider` 自带领域错误映射表收口（使 `console` 核心保持零 `internal/link` 等具体业务包依赖）。
  - 请求体局部更新统一用泛型 `httpx.PatchField[T]` 区分“未传 / 显式 `null` / 赋值”；`5xx` 根因统一汇入入口单条访问日志与 Span，避免内层重复打 `ERROR` 日志。
- **OpenAPI 3.1 双向门禁**：[api/openapi.yaml](../../api/openapi.yaml) 为全量路由与 `ErrorCode` 唯一事实源；后端契约单测自动校验已注册路由、错误码全集与响应 Schema 一致性，前端通过 `make web-gen-api` 生成强类型定义。
- **远程无状态 MCP（`POST /api/v1/mcp`）**：由 `console serve` 默认挂载（`capabilities.features.mcp=true`），强制走 `RouteRegistrar.APIKeyOnly`（仅接受 `Bearer orik_...`，拒绝会话 Cookie），并通过 `InternalAPITransport` 在进程内直发现有 `/api/v1/*` 路由——完整复用权限与领域校验，且不重复扣减限流或二次查库鉴权。

---

## 3. `Idempotency-Key` 写幂等状态机

- **启用范围与安全排除**：覆盖 `POST /api/v1/links`、`/domains`、`/tags`、`/link-imports`（租户作用域，开 RLS）与 `POST /api/v1/orgs`（用户作用域）；**刻意排除**返回一次性明文密钥或邀请令牌的接口（`api-keys`、`webhooks`、`rotate-secret`、`invitations`），防止高敏明文在 `idempotency_keys` 表滞留 24 小时。
- **并发状态流转**：未传头零开销放行；传参须为 `1..128` 字节可见 ASCII（否则返 `400 INVALID_IDEMPOTENCY_KEY`）。清理同键过期记录后以 `INSERT ... ON CONFLICT DO NOTHING` 抢占 `30s` `in_progress` 租约：
  - **并发执行中**：返回 `409 IDEMPOTENCY_IN_PROGRESS` + `Retry-After: 1`；
  - **同键异参**（校验 `method + route + raw_query + raw_body` 摘要）：返回 `422 IDEMPOTENCY_KEY_REUSED`；
  - **`2xx` 成功**：用 `context.WithoutCancel` 保存状态码、响应体与白名单头（`Content-Type`/`Location`/`ETag`/`X-Content-Type-Options`），`24h` 内重放并附带 `Idempotency-Replayed: true`；
  - **非 `2xx` 或 `panic`**：立即删除占用键允许客户端重试；后台 `idempotency_keys.cleanup` 定期批删过期快照。

---

## 4. 两级限流与跨副本 SSE 事件总线

- **本地桶内核 + Redis Lua 分布式限流**：
  - `internal/platform/ratelimit` 保持零外部依赖（供出站 `safehttp`、`sms` 与本地降级共用）；子包 `redisrl` 实现基于 Redis 服务端 `TIME` 的 Lua GCRA 原子限流（单键存 `<rps>:<burst>|<tat_us>` 改配置即生效，拒收零写入）。
  - **降级与取消短路约束**：配置 `REDIS_URL` 时，`console` 源 IP 限流与租户限流自动走 `redisrl`（单次 `200ms` 超时），Redis 故障平滑回落本地有界 LRU 桶并计 `ori_ratelimit_fallback_total`。**若父请求 `ctx` 已取消或超时，必须立即短路返回，严禁回落扣减本地桶、记 fallback 指标或误报 `429`**。
- **跨副本 SSE 推送（`GET /api/v1/events`）**：
  - 仅在 `REDIS_URL` 非空时挂载（`capabilities.features.events=true`）；单副本共享 **1 条 `*redis.PubSub` 连接**按活跃租户引用计数动态订阅 `tenant:<id>:events`；采用 **Notify-then-Fetch** 模式，携带 `Last-Event-ID` 重连或 Pub/Sub 恢复后首帧下发 `event: resync` 驱动前端回查数据库真值。
  - **权限过滤与流控边界**：入口要求 `PermLinksRead`，下发前逐事件二次过滤（`webhook.*` 仅推给具备 `PermWebhooksRead` 的会话用户）；锁定 `25s` 心跳、`15m` 最大连接寿命、单帧 `5s` 写超时、`32` 条有界缓冲与单主体 `5` 条并发流上限。明确**不建离线事件表或 Redis Streams 重放，不引入 WebSocket**。

---

## 5. 分层配置与可观测性三支柱

- **配置优先级与密钥隔离**：遵循 **代码默认值 < 可选共享 YAML（`--config` 优先于 `ORI_CONFIG`） < 环境变量 < CLI Flag**；所有连接串与密钥严格 Env-only（YAML 开启 `KnownFields(true)` 拒绝未知或敏感字段）；可用 `console config dump` 脱敏核验生效值。
- **Logs（`internal/platform/logx` + Alloy/Loki）**：
  - 统一 `slog` 根与 `contextHandler` 自动去重注入 `request_id`/`client_request_id`/`tenant_id`/`actor`/`job_id`/`job_kind`/`trace_id`/`span_id`；HTTP 与后台任务在收尾输出**唯一一条宽日志（Canonical Log Line）**，支持 Trace 采样对齐、慢请求阈值过滤与 `source_trace_id` 跨进程关联。
  - **分级与归因约定**：`http.Server.ErrorLog` 固定为 `WARN`；慢 499 与头已提交后 `panic` 强制升 `WARN`（且入口 Span 标错）；鉴权 401/403/429、幂等重放、OAuth 302 失败与跳转 404 均向宽事件补充低基数原因字段。
  - **公网常态探测降噪**：`/internal/tls-ask` 预期 400/403 拒签及 SPA 托管层缺失静态/点文件（含 `.` 或 `/assets/*`）返回 404 时标记 `MarkExpectedClientError`，非慢请求降级为 `DEBUG` 防刷屏 `WARN`（慢请求与 5xx 仍告警）。
  - **内存与脱敏硬约束**：`RequestEvent` 采用 `[2]slog.Attr` Small-Vector 控制堆尺寸，**严禁放入 `sync.Pool` 池化**；日志层内置键名 + 字符串值双层纵深脱敏，高频故障循环统一用 `logx.Throttler` 节流。容器 JSON 日志由 Alloy 按 `ori.logs=true` 采集入 Loki。
- **Metrics、Alerting 与灾备拨测**：
  - **指标与告警**：各进程经自建 Prometheus Registry 暴露 `/metrics`（清单见 [api.md](../api.md)），配合 `deploy/alerts.yml` 29 条告警与 Alertmanager 飞书/邮件双路由（`feishu-relay.py` 强制 `Content-Length`、设读超时并安全关闭错误流）。
  - **备份恢复与拨测**：`backup-pg.sh` 支持 `--snapshot-only` 与按前缀时间戳精确裁剪；`restore-pg.sh` 用 PL/pgSQL 强断言迁移状态、17 张表 RLS 与 `ori_tenant` 探针；`uptime-probe.py` 启用系统根 CA 校验做异地拨测。
- **Traces（`internal/platform/tracex`）**：配置 `OTEL_EXPORTER_OTLP_ENDPOINT` 时启用 OTLP/HTTP 上报，串联 HTTP、`singleflight` Span Link、`pgx.QueryTracer`（脱敏不记 SQL 参数值，连接池区分 `ori-redirector`/`ori-console`/`ori-worker` `application_name`）与 `jobs.traceparent` 跨进程消费链路；**未配置时显式安装无锁 `noop.TracerProvider`**，供热路径零分配短路。

---

## 6. 核心源码地图

- **HTTP、流式导出、配置与数据库底座**：[internal/platform/httpx/](../../internal/platform/httpx)、[internal/platform/csvx/](../../internal/platform/csvx)、[internal/platform/webmeta/](../../internal/platform/webmeta)、[internal/platform/config/](../../internal/platform/config)、[internal/platform/pgdb/](../../internal/platform/pgdb)、[internal/platform/redisdb/](../../internal/platform/redisdb)
- **日志、追踪与事件总线**：[internal/platform/logx/](../../internal/platform/logx)、[internal/platform/tracex/](../../internal/platform/tracex)、[internal/platform/events/](../../internal/platform/events)
- **限流、幂等、错误收口与契约测试**：[internal/platform/ratelimit/](../../internal/platform/ratelimit)、[internal/console/idempotency.go](../../internal/console/idempotency.go)、[internal/console/consolepg/store.go](../../internal/console/consolepg/store.go)、[internal/console/errors.go](../../internal/console/errors.go)、[internal/console/openapi_contract_test.go](../../internal/console/openapi_contract_test.go)、[internal/console/openapi_routes_test.go](../../internal/console/openapi_routes_test.go)
- **SSE、远程 MCP、演示种子与混沌代理**：[internal/sse/api.go](../../internal/sse/api.go)、[internal/mcpserver/](../../internal/mcpserver)、[internal/mcpserver/mcpapi/module.go](../../internal/mcpserver/mcpapi/module.go)、[internal/console/internal_dispatch.go](../../internal/console/internal_dispatch.go)、[internal/demo/](../../internal/demo)、[internal/platform/chaos/](../../internal/platform/chaos)
