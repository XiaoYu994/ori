# HTTP API 协议指南

> **契约单一事实源**：全部路由、请求/响应字段 Schema 与 87 个 `ErrorCode` 枚举均以 [api/openapi.yaml](../api/openapi.yaml) 为准（后端由 `internal/console/openapi_contract_test.go` 双向校验，前端由 `make web-gen-api` 生成 `web/src/lib/openapi.generated.ts`）。本文档只说明 OpenAPI 之外的横向协议、鉴权规则、运维端点与 Prometheus 指标目录。

## 1. 进程监听与端口隔离

- `redirector` 默认监听 `:8080`（默认域名 `GET /r/{code}` 与已验证自定义品牌域名 `GET /{slug}`/`/r/{slug}`）；`console` 默认监听 `:8081`（`/api/v1/*` 及可选 `console.web_dist_dir` 前端静态页面）。
- 配置 `OPS_ADDR` / `CONSOLE_OPS_ADDR` / `WORKER_ADDR` 时，`/healthz`、`/readyz`、`/metrics` 及内部按需 TLS 校验端点 `/internal/tls-ask` 物理隔离到独立运维端口；未设时业务口仅按默认设置隔离（`deploy/nginx.conf` / `deploy/nginx.stack.conf` 与 `deploy/prod/Caddyfile` 屏蔽公网运维路径）。
- 能力发现端点 `GET /api/v1/capabilities`（免鉴权）按服务端实际注册插件与开关自动返回 `auth_methods`、`features`（`analytics`/`webhooks`/`risk_scan`/`email`/`events`/`domains`/`mcp`）及 `public_base_url`。

## 2. 双轨鉴权、安全头与租户隔离

管理 API 按 `Authorization` 请求头优先且**绝不回退**：

| 凭证形态 | 识别方式 | 安全与作用域规则 |
| --- | --- | --- |
| **API Key** | `Authorization: Bearer orik_<64hex>` | 忽略 `ori_session` 与 `X-Org-ID`，不受 CSRF 检查；携带格式非法或无效 `Authorization` 头一律 `401` 不回退 Cookie；仅允许 `links:read`/`links:write`/`stats:read`（永久禁访组织管理、API Key、审计、Webhook 与个人账号接口） |
| **用户会话** | 唯一 `ori_session` HttpOnly Cookie（`Path=/api/`, `SameSite=Lax`） | 响应恒带 `Cache-Control: no-store`；同名 Cookie 多份直接 `401`；`POST`/`PATCH`/`DELETE` 经 `http.CrossOriginProtection` 防跨站（失败 `403 CSRF_REJECTED`）；租户接口必带 `X-Org-ID`（缺失/非法 `400 INVALID_ORG_HEADER`，非成员统一 `404 ORG_NOT_FOUND`）；实时查库确保踢人/改角色下一次请求即生效 |

- **租户隔离与限流顺序**：鉴权前受有界按源 IP 限流（`429`）→ 鉴权写入 `identity.Principal` → 按租户限流（`429` + `Retry-After`；配置 `REDIS_URL` 时走分布式 `redisrl`，否则本地令牌桶）→ `Authorizer.Can` 权限检查（`403 FORBIDDEN`）。跨租户资源一律返回 `404`（自己被平台封禁的链接 `PATCH`/`DELETE` 返回 `403 LINK_BANNED`）。

## 3. 统一错误模型、幂等与并发控制

### 统一扁平错误体（[ADR 0003](adr/0003-http-api-contract-error-model-and-idempotency.md)）

`2xx` 直出资源 JSON 或 `204 No Content`（不套 `{"code":0,"data":...}` 信封）；所有 `4xx`/`5xx` 错误统一返回：

```json
{
  "code": "INVALID_URL",
  "message": "invalid url scheme",
  "details": {
    "field": "url"
  }
}
```

- `code`：稳定的 `UPPER_SNAKE_CASE` 语义码（完整 87 个枚举见 [api/openapi.yaml](../api/openapi.yaml)）；`details` 按需附带 `field`、`retry_after` 等上下文。

### 写接口幂等性（`Idempotency-Key`，[ADR 0003](adr/0003-http-api-contract-error-model-and-idempotency.md)）

- **支持端点**：`POST /api/v1/links`、`POST /api/v1/domains`、`POST /api/v1/tags`、`POST /api/v1/link-imports`（租户作用域）与 `POST /api/v1/orgs`（用户作用域）；返回一次性明文凭据的接口（`api-keys`、`webhooks`、`rotate-secret`、`invitations`）有意排除。
- **格式与语义**：可选头，要求 `1..128` 字节可见 ASCII（`0x21..0x7e`，否则 `400 INVALID_IDEMPOTENCY_KEY`）。进行中并发请求返回 `409 IDEMPOTENCY_IN_PROGRESS` + `Retry-After: 1`；同键不同载荷/查询串返回 `422 IDEMPOTENCY_KEY_REUSED`；`24h` 内同键同载荷命中已完成的 `2xx` 直接重放状态码、白名单响应头（`Content-Type`/`Location`/`ETag`/`X-Content-Type-Options`）与响应体，并附带 `Idempotency-Replayed: true`；非 `2xx` 与 panic 自动释放占用。

### 游标分页与乐观锁

- **Keyset 游标**：短链列表、Webhook 投递默认按 `id DESC` 分页；回收站短链按 `deleted_at DESC, id DESC`；审计日志按 `(created_at DESC, id DESC)` 编码为 `<created_at_unix_nano>:<id>`（默认 30 天窗口，最大 366 天）。游标原样透传 `next_cursor`。
- **乐观锁**：`GET /api/v1/links/{code}` 返回 `ETag: "v<N>"` 与 `version`；`PATCH` 传 `expected_version`（版本不匹配返回 `409 LINK_VERSION_CONFLICT`）。

## 4. Webhook 签名校验

短链 6 类状态变更（`link.created`/`updated`/`deleted`/`restored`/`banned`/`unbanned`）与 `webhook.ping` 由 `console worker` 出站 `POST`（禁跟 3xx 重定向，请求头含 `X-Ori-Event`、`X-Ori-Delivery: dlv_<job_id>` 与 `X-Ori-Signature: t=<unix_sec>,v1=<hex>`）。接收端应验证 `|now - t| <= 300s`，并用常量时间比对 `HMAC-SHA256(secret, "<unix_sec>." + rawBody)`；连续终态失败达阈值（默认 `10`）自动熔断订阅。

### SSE 实时事件流（`GET /api/v1/events`，[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)）

- **启用条件**：仅当 `REDIS_URL` 非空时挂载（`/api/v1/capabilities.features.events=true`）；极简无 Redis 模式返回 `404`。
- **鉴权与按事件隔离**：支持 API Key（至少含 `links:read`）与 `ori_session` Cookie + `X-Org-ID`；`webhook.*` 事件额外限制仅向具备 `webhooks:read` 权限的会话用户（`owner`/`admin`）推送，API Key 与普通成员收不到 Webhook 事件。
- **流控制与重连**：握手期受 `http.request_timeout` 约束，建立 `text/event-stream` 后豁免短请求超时；响应带 `X-Accel-Buffering: no` 与 `Cache-Control: no-cache, no-store`，默认 `25s` 心跳（`: ping`）、`15m` 最大连接寿命、单用户/单 Key 上限 `5` 条并发流（超限 `429 RATE_LIMIT_EXCEEDED` + `Retry-After`）、慢写入（`5s`）或满缓冲（`32`）自动断连。若请求携带 `Last-Event-ID`，服务端首帧后立即下发 `event: resync` 提示客户端基于 DB 重查同步。

### 远程 MCP Streamable HTTP（`POST /api/v1/mcp`）

- **协议与无状态边界**：支持最新无状态 Streamable HTTP（`2026-07-28` 及 `2025-11-25/06-18/03-26`），客户端需携带 `Content-Type: application/json` 与 `Accept: application/json, text/event-stream`，单请求体上限 `1 MiB`，非 `POST` 返回 `405` + `Allow: POST`（详见 [mcp.md](mcp.md)）。
- **鉴权隔离**：仅接受 `Authorization: Bearer orik_...` API Key（绝不回退 `ori_session` Cookie），响应固定 `Cache-Control: no-store`，各工具与资源严格沿用既有 `links:read`/`links:write`/`stats:read` 权限白名单与租户隔离。

## 5. 公开跳转语义（`GET /r/{code}` 与自定义域 `/{slug}`）

- 默认生成大小写敏感 8 位 Base62 随机短码，也支持创建 `3..64` 位自定义短码（首尾 Base62、中间允许 `-`/`_`）；平台默认域响应 `GET|HEAD /r/{code}`，已验证自定义品牌域同时支持根路径 `GET|HEAD /{slug}` 与 `/r/{slug}`。`HEAD` 返回 `302` 但不计点击；仅非断开 `GET` 且开启 `FEATURE_ANALYTICS=true` 时异步记录点击（`?qr=1` 归因 `trigger="qr"` 且 `Location` 始终返回原始 `l.URL` 不透传 `?qr=1`）。
- 6 维分析：`referrer`（去 `www.` 的 host/`direct`/`other`）、`device`（5 类）、`os`（7 类）、`browser`（CLI / App WebView / 浏览器）、`country`（可信代理国家头或离线 MMDB）、`trigger`（`click`/`qr`）；Bot 点击只计总点击、`bot_clicks` 与 `device="bot"`，不写 UV 与人类维度。
- 仅在 `trusted_proxies` / `TRUSTED_PROXIES` 校验通过时剥离 `X-Forwarded-For` 与采信国家头；不存在/过期/停用/封禁/软删统一 `404`；回源舱壁满载返回 `503`。

## 6. 运维端点、请求编号与版本策略

- **探针**：`/healthz`（liveness，不探依赖，恒 `200 ok`）；`/readyz`（`console` 1s 内 Ping PostgreSQL；`redirector` 不探共享依赖防全部副本同时摘流；收到停机信号在 `DRAIN_DELAY` 窗口内返回 `503`）。
- **回环剖析与调级**：分别设置 `redirector.pprof_addr`、`console.pprof_addr` 或 `worker.pprof_addr`（仅允许回环地址）后，各进程在回环端口挂载 `/debug/pprof/` 与 `GET/PUT /debug/log/level`。
- **请求编号**：全路径由服务端签发高熵 128 位十六进制 `X-Request-ID`，同步写入日志 `request_id` 与 `audit_logs.request_id`；合法客户端入站头仅作日志线索记入 `client_request_id`。
- **版本策略**：管理 API 不兼容变更时新增 `/api/v2`；`/r/{code}` 永久不变；运维端点不版本化。

## 7. Prometheus `/metrics` 指标目录（唯一清单）

两进程各自注册暴露（以 Prometheus `job` 区分，`console worker` 配置 `WORKER_ADDR` 时暴露）：

- **HTTP 与运行时**：`ori_build_info`、`ori_log_level`、`go_sql_*`、`process_*`、`ori_http_requests_total` / `ori_http_request_duration_seconds`（`method`: `GET`/`HEAD`/`POST`/`PATCH`/`DELETE`/`other`；流式路由 `GET /api/v1/events`、`GET /api/v1/links/export`、`GET /api/v1/audit-logs/export`、`GET /api/v1/link-imports/{id}/errors.csv` 不写入常规耗时直方图）
- **SSE 与事件总线（`console` / `worker`）**：`ori_sse_active_connections`、`ori_sse_connections_total{result}`、`ori_sse_events_delivered_total{event_type}`、`ori_events_published_total{event_type,result}`、`ori_events_publish_duration_seconds{event_type}`、`ori_events_dropped_total{event_type,reason}`
- **限流（`console`）**：`ori_rate_limited_total`、`ori_ip_rate_limited_total`、`ori_ratelimit_fallback_total{scope}`、`ori_ratelimit_redis_duration_seconds{scope,result}`
- **缓存与存储**：`ori_cache_gets_total{result}`（`l1_hit`/`hit`/`miss`/`fallback`）、`ori_cache_l1_invalidations_total{reason}`（`pubsub`/`reconnect_clear`/`expired_hit`/`local_write`）、`ori_cache_l1_active`、`ori_cache_writes_total{result}`（`success`/`skipped`/`error`）、`ori_cache_shed_total{path}`（`miss`/`fallback`）、`ori_cache_operation_duration_seconds`、`ori_overview_cache_lookups_total{result}`（`hit`/`miss`/`fallback`）、`ori_store_operations_total{operation,result}` / `ori_store_operation_duration_seconds`（`operation` 覆盖 `create`/`get`/`check_domain`/`list`/`get_tenant`/`update`/`delete`/`restore`/`permanent_delete`/`bulk_action`/`ban`/`ban_if_url`/`unban`；`result` 覆盖 `success`/`not_found`/`quota_exceeded`/`banned`/`url_changed`/`version_conflict`/`invalid_tags`/`conflict`/`domain_blocked`/`canceled`/`timeout`/`error`）
- **点击采集（`redirector`）**：`ori_clicks_dropped_total`、`ori_clicks_written_total{result}`、`ori_clicks_recorder_stopped`、`ori_olap_kafka_produced_total{result}`（`success`/`error`，仅启用 `KAFKA_BROKERS` 时注册）
- **后台任务、批量导入、风控、Webhook 与 OLAP（`console worker`）**：`ori_worker_startup_degraded`、`ori_jobs_processed_total{kind,result}`（`done`/`skipped`/`retry`/`dead`/`lease_lost`/`commit_error`）、`ori_job_duration_seconds{kind}`、`ori_jobs_in_flight{kind}`、`ori_jobs_reaped_total{kind}`、`ori_jobs_oldest_pending_age_seconds{kind}`、`ori_periodic_task_runs_total{task,result}`、`ori_periodic_task_last_success_timestamp_seconds{task}`、`ori_periodic_task_interval_seconds{task}`、`ori_bulk_import_jobs_total{status}`、`ori_bulk_import_rows_total{outcome}`、`ori_risk_cache_lookups_total{result}`、`ori_risk_scans_total{stage,outcome}`、`ori_webhook_deliveries_total{event,result}`、`ori_webhook_delivery_duration_seconds{event}`、`ori_webhook_auto_disabled_total`、`ori_olap_ingested_clicks_total{result}`（`success`/`error`/`malformed`）、`ori_olap_flush_duration_seconds`（后两项仅启用 OLAP 时注册）

## 8. 高频调用示例

```bash
# 1. 带幂等键创建短链（API Key）
curl -i -X POST localhost:8081/api/v1/links \
  -H 'Authorization: Bearer orik_...' -H 'Idempotency-Key: draft-001' \
  -H 'Content-Type: application/json' -d '{"url":"https://example.com","title":"活动页"}'

# 2. 带乐观锁更新并筛选标签
curl -i -X PATCH localhost:8081/api/v1/links/AbC123xy \
  -H 'Authorization: Bearer orik_...' -H 'Content-Type: application/json' \
  -d '{"url":"https://example.com/v2","expected_version":1}'
curl -s 'localhost:8081/api/v1/links?tag_id=1,2&tag_mode=all' -H 'Authorization: Bearer orik_...'

# 3. 公开跳转（302）与会话访问组织统计
curl -i localhost:8080/r/AbC123xy
curl -s -b cookies.txt -H 'X-Org-ID: 1' 'localhost:8081/api/v1/analytics/overview?days=7'
```
