<!-- last-reviewed: 2026-12-03 -->

# 平台底座、API 契约、限流、配置与可观测性域

本域覆盖三进程运行时边界、HTTP 洋葱中间件与错误模型、OpenAPI 3.1 契约与写幂等、分布式限流、分层配置体系，以及日志/指标/链路追踪三支柱协同。具体 HTTP Schema 见 [api/openapi.yaml](../../api/openapi.yaml)，全部配置默认值见 [config.example.yaml](../../config.example.yaml)。

- 关联核心 ADR：[ADR 0001](../adr/0001-modular-monolith-and-package-boundaries.md)（进程边界与运维隔离）、[ADR 0002](../adr/0002-layered-config-and-secret-separation.md)（分层配置）、[ADR 0003](../adr/0003-http-api-contract-error-model-and-idempotency.md)（错误模型、OpenAPI 与写幂等）、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)（分布式限流与跨副本 Pub/Sub）、[ADR 0011](../adr/0011-opentelemetry-tracing-and-log-correlation.md)（OTel 与日志关联）

## 1. 进程边界、运维隔离与静态门禁

- **同模块三进程（互不 RPC 调用）**：
  - `cmd/redirector`：公开跳转面，严禁引入 `console`/`identity`/`risk`/`audit`/`pgtx`/`webhook`/`sse`/`analytics`（`analytics/click` 除外）、`link/(linkpg|linkapi|linkmem)` 及 `platform/(job|safehttp|mailer|sms|events|chaos)`；
  - `cmd/console serve`：管理 HTTP API（按 `feature_*.go` 垂直装配）与可选前端静态托管（`console.web_dist_dir`，严格不拦截 `/api/*`、`/r/*` 与运维路径）；
  - `cmd/console worker`：独立后台任务与定期维护进程；
  - **依赖守护**：由 `Makefile` `arch-check` 自动锁定 `internal/platform/...` 零业务依赖、各底座与业务域单向依赖、隔离 `internal/platform/chaos` 禁入生产二进制、隔离 `otel/sdk` 仅归属 `internal/platform/tracex`。
- **独立运维监听与回环剖析**：配置 `OPS_ADDR` / `CONSOLE_OPS_ADDR` / `WORKER_ADDR` 后，`/healthz`、`/readyz`、`/metrics` 从业务端口物理剥离到独立监听（先起后停保证 `DRAIN_DELAY` 摘流窗口可见 503）；三进程均可通过各自回环 `pprof_addr`（`redirector.pprof_addr` / `console.pprof_addr` / `worker.pprof_addr`）统一挂载 `/debug/pprof/` 与不重启动态日志调级 `GET/PUT /debug/log/level`（支持可选 `ttl` 到期自动回滚、强制审计调级变更，并通过 Prometheus `ori_log_level` 暴露当前生效级别）。
- **边缘代理、连接池与 HTTP 安全基线**：`httpx.WriteJSON` 统一附带 `X-Content-Type-Options: nosniff`，`httpx.Serve` / `StartOpsServer` / `StartDebugServer` 统一限制 `MaxHeaderBytes`（`64 KiB`）；`deploy/nginx.conf` 与 `deploy/nginx.stack.conf` 启用上游 `keepalive 32` + HTTP/1.1 长连、剥离公网入站 `traceparent`/`tracestate` 防伪造采样放大，并为 `/api/v1/links/export`、`/api/v1/audit-logs/export` 与 `/api/v1/link-imports/.+/errors.csv` 关闭代理缓冲并将 `proxy_read_timeout` 放宽至 `5m`；生产网关 [Caddyfile](../../deploy/prod/Caddyfile) 通过 `dynamic a redirector 8080` 按单副本 IP 独立轮询与被动熔断（若前方套有 CDN/云 SLB 需改为透传可信头并配置 `trusted_proxies`），生产连接池遵循 PostgreSQL 小连接池原则与 HPA 预算（单实例 `max_open_conns=10`、`max_idle_conns=10`、`cache_miss_concurrency=8`，详见 [deploy/README.md](../../deploy/README.md)）；`docker-compose.yml` 中 `redirector` `stop_grace_period` 提升至 `45s` 覆盖摘流与点击排空窗口。
- **迁移加固与镜像安全扫描**：[cmd/migrate](../../cmd/migrate) 通过 `go:embed` 内嵌 [migrations/](../../migrations) 摆脱工作目录依赖，按 `-database > MIGRATE_DATABASE_URL > DATABASE_URL` 支持 DDL/DML 账号隔离，统一在会话级注入 `lock_timeout`（默认 `3s`）与 `statement_timeout`（默认 `30s`），支持 `steps` 与 `force -v <N> -yes` 恢复，并对 `028+` 新增迁移实施增量 DDL 安全静态守门；生产镜像最终阶段基于 `scratch`（`CGO_ENABLED=0` 静态二进制 + 根证书 PEM + UID `65532:65532`，Compose 探活走内置 `console healthcheck --url ...` 替代 `wget`），零 OS 软件包攻击面，CI 与每周安全巡检通过 SHA 锁定的 Trivy 扫描镜像 `HIGH,CRITICAL` 漏洞。
- **演示环境与数据初始化（`console demo seed` + `make demo` + 线上体验站模式）**：[internal/demo/](../../internal/demo) 与 `cmd/console/demo.go` 提供 `console demo seed [--reset]`，通过 `pg_advisory_xact_lock` 串行化并发初始化，按 `tenants.external_id`（`demo:team`、`demo:personal`）、`urn:ori:demo` 身份及「仅含演示成员的临时组织」精准隔离 `--reset` 清理范围（不传 `--reset` 时幂等跳过，传 `--reset` 时绝不误删非演示或含真实用户的组织与行）。本地可通过 `make demo`（`docker-compose.yml` `demo` profile）一键拉起；在独立公网体验站配置 `DEMO_MODE=true`（`ORI_ENV=production` 需配合 `ALLOW_DEMO_IN_PRODUCTION=true`）后，`console serve` 启动自动幂等初始化演示数据、保护内置演示组织不被解散并在控制台顶部展示演示横幅，`worker` 可选配置 `DEMO_RESET_INTERVAL`（如 `6h`，至少 `1m`）周期重置演示数据并失效对应短码缓存。
- **零业务依赖网页元信息抓取（`internal/platform/webmeta`）**：[internal/platform/webmeta/](../../internal/platform/webmeta) 复用 `safehttp.NewClient`（`2500ms` 超时、最多 `3` 跳、`HostLimiter` 防 SSRF）与 `golang.org/x/net/html` + `charset` 流式解析 HTML（上限 `64 KiB` 或至 `</head>` 提前截断），按 `og:title > twitter:title > <title>` 提取并按 UTF-8 rune 边界安全截断供 `POST /api/v1/links/fetch-title` 消费。

## 2. HTTP 洋葱中间件链、错误模型与 OpenAPI 契约

- **两段显式责任链**（零反射/注解 AOP）：
  - 全局底座（`httpx`）：`observe`（入口统一签发 128-bit hex `X-Request-Id` 并将客户端合法值记入 `client_request_id`，单遍零分配解析 `ClientIP`/可信代理并收口 `RequestEvent`/`requestMeta`/可选 OTel Span 为单次 `r.WithContext`，合流访问日志、写时复制原子缓存的 Prometheus 指标与同步池化 `statusWriter`，跳过 `/metrics` 观测并在访问日志采样丢弃前短路 `ev.Snapshot()`）→ `recoverer` → `timeoutExceptStream`（`http.request_timeout` 默认 `5s`；SSE 与 CSV 流式导出路由经 `SetStreamRoutes`/`StreamRouteProvider` 豁免全局短超时、慢请求日志与耗时直方图，且不提前创建空直方图序列）；
  - 管理路由（`console`）：`noStore`（会话路径）→ `ipRateLimit` → `authenticate` → `rateLimit` → `requirePerm` → `[requireUser]` → `[requireIdempotency]` → handler；SSE 路由经 `streamConsoleRoute` 在握手期施加短超时、通过后切回基础 `ctx` 并监听 `SetDraining` 停机广播以零阻塞退出；CSV 导出（`/api/v1/links/export`、`/api/v1/audit-logs/export`、`/api/v1/link-imports/{id}/errors.csv`）经 `internal/platform/csvx` 基于 `io.Pipe` 边产边写，在生产者退出或停机信号时先触发 `cancel()` 再 `wg.Wait()` 防协程死锁，并转义公式注入前缀；Nginx 同步放宽 CSV 上传体上限至 `client_max_body_size 3m`。
- **统一扁平错误模型（不做 2xx 包装信封）**：
  - 2xx 直出资源 JSON 或 `204`（状态码与 `Location`/`ETag`/`Retry-After`/`X-Request-ID`/`Cache-Control` 本身即外层信封）；
  - 非 2xx 一律返回 `{"code": "<UPPER_SNAKE_CASE>", "message": "...", "details"?: {...}}`，由 `console` 集中映射表 `WriteMappedError` + `httpx.HandleStoreError` 收口（领域包保持零 `net/http` 依赖；当请求挂载了 `RequestEvent` 时，5xx 根因 `op`/`err_code`/`err` 汇总进单条 Canonical Access Log 与入口 Span `RecordError`，消除双打 `ERROR` 日志）。
- **OpenAPI 3.1 单一契约源**：[api/openapi.yaml](../../api/openapi.yaml) 覆盖全部运行时接口（含短链标题抓取 `POST /api/v1/links/fetch-title`、`unique_visitors` 字段与排序、组织重命名/退出/解散、Webhook `link.restored` 事件以及 `POST /api/v1/auth/demo/login` 与 `CapabilitiesResponse.auth`）与 `ErrorCode` 枚举；后端 `openapi_contract_test.go` 与 `openapi_routes_test.go` 校验注册路由集合、错误码全集与实测响应 Schema；前端通过 `make web-gen-api` 生成 `web/src/lib/openapi.generated.ts` 驱动编译期穷举映射。

## 3. `Idempotency-Key` 并发状态机与写幂等

- **覆盖边界**：启用在 `POST /api/v1/links`、`POST /api/v1/tags`、`POST /api/v1/link-imports`（`tenant` 作用域，受 RLS 隔离）及 `POST /api/v1/orgs`（`user` 作用域，`tenant_id IS NULL`）；**有意排除**返回一次性明文密钥/令牌的接口（`api-keys`、`webhooks`、`rotate-secret`、`invitations`），防止高敏明文在 `idempotency_keys` 滞留 24h。
- **状态流转**：未传头零开销放行；格式合法为 `1..128` 字节可见 ASCII（`0x21..0x7e`，否则 `400 INVALID_IDEMPOTENCY_KEY`）。事务内清理已过期键后 `INSERT ... ON CONFLICT DO NOTHING` 抢占 `in_progress`（`30s` 租约）：
  - 并发进行中 → `409 IDEMPOTENCY_IN_PROGRESS` + `Retry-After: 1`；
  - 同键不同请求摘要（`method + route + raw_body`）→ `422 IDEMPOTENCY_KEY_REUSED`；
  - `2xx` 成功 → `context.WithoutCancel` 保存响应体与白名单头（`Content-Type`/`Location`/`ETag`），24h 内重放附带 `Idempotency-Replayed: true`；
  - 非 `2xx` 或 `panic` → 立即释放键占用不锁死重试。`worker` `idempotency_keys.cleanup` 定期批删过期记录。

## 4. 两级限流、慢依赖弹性与跨副本 SSE 推送

- **零依赖内核与分布式子包**：`internal/platform/ratelimit` 保持零外部基础设施依赖（仅 `time/rate`，供 `safehttp`、`sms` 与本地降级复用）；`internal/platform/ratelimit/redisrl` 封装 Redis Lua GCRA 原子限流（基于 Redis 服务端 `TIME` 防多副本时钟漂移、单键 `<rps>:<burst>|<tat_us>` 改值即生效、超限不写键、按回满时间设 `PX` 过期）。
- **自动降级与取消边界**：`REDIS_URL` 非空时，`console` 鉴权前按源 IP（本地有界 LRU 上限 65536）与按租户限流自动切为 `redisrl`（单次调用受 `200ms` 子超时限制）；Redis 故障或超时时记录 `ori_ratelimit_fallback_total` 并平滑回落本地桶。**若父 `ctx` 已取消或超时（`Canceled`/`DeadlineExceeded`），立即短路不碰本地桶、不计 fallback、不误报 429**。
- **跨副本 SSE 实时推送（`GET /api/v1/events`，`internal/platform/events` + `internal/sse`）**：`REDIS_URL != ""` 时挂载 `ModuleEvents` 并暴露 `capabilities.features.events=true`（无 Redis 极简模式不挂载返回 `404`）；单副本复用 **1 条 `*redis.PubSub` 连接**按活跃租户引用计数动态 `SUBSCRIBE`/`UNSUBSCRIBE` `tenant:<id>:events`（零 SQL 迁移，**Notify-then-Fetch**：携带 `Last-Event-ID` 重连或 Pub/Sub 恢复后下发 `event: resync` 驱动前端 TanStack Query 重查数据库真值）。入口要求 `PermLinksRead`，下发前逐事件二次过滤（`webhook.*` 仅推给具备 `PermWebhooksRead` 的 `ActorUser`）；流内锁定 `25s` 心跳、`15m` 最大存活、每帧 `http.ResponseController.SetWriteDeadline(5s)` 写完归零、`32` 条有界缓冲与单主体 `5` 并发上限，并监听 `SetDraining` 停机广播立即退出绝不阻塞优雅停机；前端使用 `fetch()` + `ReadableStream` 实现 `useEventSource`（原生 `EventSource` 无法携带 `X-Org-ID` 头及精细控制 `401`/`429`/切后台暂停）。明确**不建离线事件历史表或 Redis Streams 重放**，**不引入 WebSocket 或点击实时跳表**，也**不在 `REDIS_URL` 外增设 `FEATURE_EVENTS` 或心跳/缓冲配置开关**。

## 5. 分层配置与可观测性三支柱

- **三层配置**：**代码内置默认值 < 可选共享 YAML（`--config` 优先于 `ORI_CONFIG`） < 环境变量 < CLI Flag**；11 个连接串与密钥严格 Env-only（YAML `KnownFields(true)` 启动拦截误写密钥）；`console config dump` 校验并脱敏输出生效配置；支持仅靠默认值 + `DATABASE_URL` 启动极简模式。
- **Logs / Metrics / Traces 协同**：
  - `internal/platform/logx`：根 `slog` 统一包装（本地 `tint` 彩色 text / 生产 UTC JSON，附加进程 `version`/`commit`/`env`，并在三进程启动后调用 `slog.SetDefault` + `redisdb.SetLogger` 桥接第三方库日志）；`contextHandler` 去重注入顶层 `request_id`/`client_request_id`/`tenant_id`/`actor`/`job_id`/`job_kind`/`trace_id`/`span_id`/`trace_sampled`；`RequestEvent` 汇聚宽访问日志（`action`/`resource`/`op`/`err_code`/`err` 与最多 8 个低基数业务扩展属性，采用 `[2]slog.Attr` Small-Vector + 溢出切片将结构体收敛在 `288B` 档位并延迟拼接 `resource`，严禁池化以防 `context.WithoutCancel` 越界复用），`URLHost` 为常规 ASCII `http/https` URL 提供零分配切片快路径，支持**追踪对齐采样**（已采样 Trace 强制保留访问日志、随机保留的采样 `INFO` 附带 `sample_rate` 便于推算总量）及 `console.access_log_slow_threshold`（默认 `500ms`）；`JobEvent` 由 `job.Runner` 在任务结束时汇聚为单条 Canonical Job Log（`msg="job"`，含 `result`/`duration_ms`/`attempts`/业务属性）；键级 + 值级纵深脱敏拦截常见密钥键名、内嵌令牌前缀（`orik_`/`oris_`/`orii_`/`whsec_`）、`Bearer` 凭据与 URL 密码；`logx.Throttler` 与指数退避保护高频故障循环（`job` Claim、`events` Pub/Sub、`linkcache`、`click`、`console` 限流降级）不触发日志风暴；
  - Prometheus `/metrics` 与 Alertmanager 分级告警：自建 Registry 注入（含 `ori_log_level` 与 28 条 `deploy/alerts.yml` 告警，新增 `OriLowTraffic5xxSpike`、`OriPGBackupFailed`/`Stale` 与 `OriDBPoolSaturated`，完整指标清单见 [docs/api.md](../api.md)）；`deploy/alertmanager/` 按 `critical`（飞书 + SMTP 双通道）、`warning`（飞书）、`info`（静默）路由并带抑制防风暴；单机 `--profile local-db` 经 `scripts/backup-pg.sh` / `scripts/restore-pg.sh` 闭环备份、textfile 指标与 RLS 演练，外部公网与 TLS 到期由 `scripts/uptime-probe.py`（`.github/workflows/uptime-probe.yml`）异地拨测；
  - Loki + Alloy 集中日志与 Grafana 看板：[deploy/config.alloy](../../deploy/config.alloy) 按 `ori.logs=true` 过滤容器采集 `stdout` JSON 日志（保留低基数 `service`/`level`/`env` 标签，并将 `request_id`/`trace_id`/`tenant_id`/`actor`/`job_id`/`job_kind`/`err_code` 存入 structured metadata），汇入 [deploy/loki.yml](../../deploy/loki.yml)（TSDB v13、`360h` 15 天自动清理），在 Grafana **Ori Logs Explorer** 与 **Explore → Loki** 直接查询；
  - `internal/platform/tracex`：配置 `OTEL_EXPORTER_OTLP_ENDPOINT` 时启用，未配置时显式安装无锁 `noop.TracerProvider` 与空传播器（替换 OTel 默认带全局互斥锁的占位代理），热路径（`httpx`/`linkcache`）凭 `noop.TracerProvider` 与 `span.IsRecording()` 零分配短路；Resource 携带 `service.version` 与 `deployment.environment.name` 并通过 `otel.SetLogger(logr.FromSlogHandler(...))` 桥接内部诊断日志；覆盖 HTTP 入口、`singleflight` 等待者 Span Link、`link/linkmetrics`、`pgx.QueryTracer`（脱敏不记参数值；三进程连接池分别注入 `application_name` 为 `ori-redirector`/`ori-console`/`ori-worker`）及 `jobs.traceparent` `SpanKindConsumer` 跨进程异步串联。

## 6. 关键源码

- HTTP 与底座：[internal/platform/httpx/](../../internal/platform/httpx)、[internal/platform/csvx/](../../internal/platform/csvx)、[internal/platform/webmeta/](../../internal/platform/webmeta)、[internal/platform/logx/](../../internal/platform/logx)、[internal/platform/tracex/](../../internal/platform/tracex)、[internal/platform/config/](../../internal/platform/config)、[internal/platform/pgdb/](../../internal/platform/pgdb)、[internal/platform/redisdb/](../../internal/platform/redisdb)、[internal/platform/events/](../../internal/platform/events)
- 限流、幂等、SSE 与契约：[internal/platform/ratelimit/](../../internal/platform/ratelimit)、[internal/console/idempotency.go](../../internal/console/idempotency.go)、[internal/console/consolepg/store.go](../../internal/console/consolepg/store.go)、[internal/sse/api.go](../../internal/sse/api.go)、[internal/console/errors.go](../../internal/console/errors.go)、[internal/console/openapi_contract_test.go](../../internal/console/openapi_contract_test.go)、[internal/console/openapi_routes_test.go](../../internal/console/openapi_routes_test.go)、[internal/platform/chaos/](../../internal/platform/chaos)
