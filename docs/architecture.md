<!-- last-reviewed: 2026-12-07 -->

# 架构

系统当前结构写在这里：进程边界、目录树、依赖方向、主请求链、业务域导航与配置/监控总览。详细业务规则见 [业务域活文档](domains/links.md)，架构取舍见 [ADR](adr/README.md)，操作与排障见 [runbook](runbook.md)。

## 目标

多租户短链接 SaaS 平台：以 8 位 Base62 随机短码提供低延迟公开 `302` 跳转与异步多维点击分析，并以模块化单体形式提供多身份登录、组织 RBAC/RLS、短链团队协作、异步 URL 风控、Webhook 与审计追溯。

## 进程边界

同一个 Go module 产出三个服务端进程及一个独立 AI Agent 客户端进程（服务端间互不发 HTTP/RPC 调用，共享 PostgreSQL、可选 Redis/OLAP 与 `internal/` 包；`ori-mcp` 仅通过公开 REST API 访问 `console`）：

| 进程 | 路由 / 入口 | 依赖与隔离边界 |
| --- | --- | --- |
| `redirector` | `GET /r/{code}`（平台默认域）与 `GET /{slug}`（已验证自定义品牌域名，均同配 `HEAD`）；`OPS_ADDR` 隔离 `/healthz`、`/readyz`、`/metrics` 与 `/internal/tls-ask` | PostgreSQL（只读 `link/redirect`）、可选 Redis（只读 `linkcache.Reader`，`REDIS_URL` 为空时直连 PG）、可选 `ClickRecorder`（`FEATURE_ANALYTICS=false` 不启动；配置 `KAFKA_BROKERS` 时切至 `clickkafka.Producer`，否则直写 PG）；严格零 `console`/`identity`/`risk`/`audit`/`pgtx`/`webhook`/`sse`/`bulkimport`/`mcpserver`/`analytics`（`analytics/click` 与 `analytics/clickkafka` 除外）、`analytics/olap`、`link/(linkpg|linkapi|linkmem|domainjob)`、`clickhouse-go` 与 `platform/(job|safehttp|mailer|sms|events|chaos)` 依赖 |
| `console serve` | 挂载 `/api/v1/*`（核心短链 CRUD、`/capabilities`、`AuthMethod` 插件、会话、`GET /api/v1/events` SSE 与 `console.Module` 业务模块）及可选 `console.web_dist_dir` 前端静态页面；`CONSOLE_OPS_ADDR` 隔离运维端点 | PostgreSQL、可选 Redis（同步覆盖写缓存 + 分布式 `redisrl` 限流 + 单连接复用 Pub/Sub 订阅 `tenant:<id>:events`）、可选 ClickHouse（`CLICKHOUSE_URL` 非空时只读接入 `olap.Reader` 接管统计与看板重型查询，DDL 独占归属 `worker`，[ADR 0012](adr/0012-optional-kafka-clickhouse-olap-pipeline.md)）、可选 OIDC / GitHub / Phone OTP / Email OTP、`WEBHOOK_SECRET_KEY`、`smtp.*`（[ADR 0001](adr/0001-modular-monolith-and-package-boundaries.md)、[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)） |
| `console worker` | 无公开业务路由；`WORKER_ADDR` 可选暴露 `/healthz`、`/readyz`、`/metrics` | PostgreSQL（核心清理与分区维护）、按 `feature_*.go` 垂直装配 `WorkerModule`，抢占按已注册 `kind` 白名单过滤（[ADR 0010](adr/0010-postgres-outbox-jobs-and-worker-isolation.md)）；可选 Redis（风控缓存与 `events.RedisPublisher` 事件发布）、可选 Kafka + ClickHouse（`olap.Consumer` 攒批落 ClickHouse 与删链清理，[ADR 0012](adr/0012-optional-kafka-clickhouse-olap-pipeline.md)）与 SMTP |
| `ori-mcp` | 标准输入输出 stdio JSON-RPC（面向 Claude Desktop / Cursor / Antigravity 等 MCP 宿主，见 [mcp.md](mcp.md)） | 纯薄 REST 客户端（仅依赖标准库、`platform/buildinfo` 与官方 Go MCP SDK），经 `ORI_API_URL` + `ORI_API_KEY`（复用既有 `links:read`/`links:write`/`stats:read` 权限）访问 `console`，严格零数据库与业务存储依赖 |

反向代理将 `/r/` 转到 `redirector`、将 `/api/v1/`（与前端 `/`）转到 `console`：`deploy/nginx.conf`（宿主机）与 `deploy/nginx.stack.conf`（容器栈）。

## 业务域与核心设计导航

| 业务域 | 覆盖能力与不变量 | 权威文档 |
| --- | --- | --- |
| 短链、标签与缓存 | 随机短码与自定义短码、自定义品牌域名与 DNS TXT 验证、CRUD/批量操作/排序、月创建配额、4 态优先级、乐观锁、30 天回收站、多对多标签（`FOR SHARE`）、`pg_trgm` 三列检索、CSV 流式导出/异步导入、多域名 L1+L2 读缓存 | [domains/links.md](domains/links.md) |
| 认证、多身份与多租户 | 双轨鉴权（API Key vs 会话+CSRF）、RBAC、OIDC/GitHub/Phone&Email OTP、多身份防锁死、多设备会话、直兑邀请、17 表 RLS 隔离 | [domains/auth-tenancy.md](domains/auth-tenancy.md) |
| 点击分析与分区治理 | 按链分片异步并行写入、Bot 去噪、6 维体系、零 I/O GeoIP、按天盐 UV、`tenant_dimension_daily` 租户维度预聚合、日/小时表月分区淘汰、单链统计与组织宏观看板 | [domains/analytics.md](domains/analytics.md) |
| 后台任务与集成 | `jobs` Outbox（`SKIP LOCKED`/`kind` 白名单/Fencing Token）、`link.bulk_import`（`unnest` 分块）、4 层 URL 风控漏斗（`safehttp`+GSB+LLM）、Webhook 签名熔断、邀请邮件、审计分区检索/导出 | [domains/jobs-integrations.md](domains/jobs-integrations.md) |
| 平台底座与契约 | 运维端口、HTTP 两段洋葱链、扁平错误模型、`csvx` 流式 CSV 导出、OpenAPI 3.1、`Idempotency-Key`、分布式 Redis 限流、分层配置与 Logs/Metrics/Traces | [domains/platform.md](domains/platform.md) |

## 目录结构

```txt
ori/
├── cmd/redirector/      # 公开跳转进程
├── cmd/console/         # 管理进程：serve / worker（按 feature_*.go 垂直装配）与运维 CLI
├── cmd/migrate/         # 数据库迁移（HTTP 进程启动时不执行迁移）
├── cmd/ori-mcp/         # 独立纯 Go MCP Server（stdio JSON-RPC，仅调控制面 REST API）
├── api/openapi.yaml     # 【唯一契约源】全量 HTTP 路由、Schema 与 85 个 ErrorCode
├── config.example.yaml  # 【唯一默认配置模板】结构化 YAML 参数与内置默认值
├── migrations/          # 【唯一 DDL 源】golang-migrate up/down SQL 与 RLS/分区定义
├── internal/
│   ├── platform/        # 零业务依赖纯技术底座（arch-check 禁止反向依赖任何业务包）
│   │   ├── buildinfo/   # 构建元数据，仅依赖标准库
│   │   ├── chaos/       # 仅测试演练用可控 TCP 延迟代理（arch-check 禁入 cmd/*）
│   │   ├── config/      # 共用 YAML/Env 分层配置、ProxyConfig 与内置特性开关
│   │   ├── csvx/        # 零存储依赖流式 CSV（io.Pipe、公式注入转义与取消传递）
│   │   ├── events/      # 跨副本事件总线接口、有界 tenantHub 与单连接复用 Redis Pub/Sub
│   │   ├── httpx/       # HTTP 底座：中间件链、requestID、observe、recoverer、timeout、探针、ClientIP、APIError 与泛型三态 PatchField[T]
│   │   ├── job/         # 数据库 Outbox 通用 Worker Pool、退避、Lease Reaper 与周期调度；子包 jobpg/（PG 仓储）
│   │   ├── logx/        # 结构化日志底座：tint/json 根 slog、context 顶层字段、RequestEvent 宽日志、脱敏
│   │   ├── mailer/      # 纯净 SMTP 出站端口与开发 LogSender（零第三方与业务域依赖）
│   │   ├── pgdb/        # 连接池打开、pgx.QueryTracer 追踪、事务辅助与批量留存清理
│   │   ├── ratelimit/   # 零外部依赖进程内 LRU 令牌桶；子包 redisrl/ 实现 Redis Lua GCRA 与自动降级
│   │   ├── redisdb/     # 统一超时与重试参数的 Redis 客户端构造与探活（零业务依赖）
│   │   ├── safehttp/    # 防 SSRF 拨号校验、禁重定向客户端与按 host 限速
│   │   ├── sms/         # 短信通道抽象（WebhookSender + LogSender）
│   │   ├── tracex/      # 全仓唯一持有 OpenTelemetry SDK 与 OTLP/HTTP 导出器
│   │   └── webmeta/     # 零业务依赖网页元信息抓取（复用 safehttp 防 SSRF 与流式 HTML <title> 解析）
│   ├── pgtx/            # 应用级事务原语：RLS 降权事务、必选审计、Outbox 入队、TxHook、LinkQuotaAllocator、PurgeTenantBatchSQL 与月分区 DDL 辅助
│   ├── redirector/      # 公开跳转 HTTP 层（/r/{code}、GeoIP 离线解析与只读接口）
│   ├── console/         # 控制面 HTTP 壳层（路由、capabilities、AuthMethod/Module/ErrorMapperProvider 扩展点、鉴权、CSRF、限流与幂等）；子包 consolepg/（幂等 PG 仓储）
│   ├── demo/            # 演示环境种子初始化与隔离清理（console demo seed [--reset]）
│   ├── tenant/          # 租户（组织）领域模型、Entitlements 权益快照与 DeletedEvent/OnAfterCommit 生命周期事件
│   ├── audit/           # 审计领域模型、32 类动作与 9 键元数据白名单（零 PG/HTTP 依赖）；子包 auditpg/（PG 仓储与月分区）与 auditapi/（HTTP 模块含流式导出）
│   ├── identity/        # Principal、令牌格式、RBAC、成员规则、OTP 规范化；子包 oauth/、identitypg/、identityapi/、invitejob/ 与测试假提供方
│   ├── link/            # 短链垂直域：模型/短码与域名校验/状态机；子包 redirect/、linkpg/、linkapi/、domainjob/、linkcache/、linkmetrics/、linkmem/
│   ├── bulkimport/      # CSV 批量导入垂直切片：上传受理、分块 unnest 落库、错误明细导出、清理任务与 HTTP/Worker 模块
│   ├── analytics/       # 点击分析垂直切片：单链统计、组织看板、StatsPartitions、PurgeHook；子包 click/ 为 Bot 过滤/6 维分类/异步 ClickRecorder；clickkafka/ 为可选 Kafka 生产者；olap/ 为可选 ClickHouse 消费者与混合事实源只读查询
│   ├── mcpserver/       # 独立 MCP Server（仅依赖标准库、buildinfo 与官方 MCP SDK，封装 Ori REST API）
│   ├── risk/            # 分层 URL 风控漏斗（L0 规则 + L1 GSB + L2 HTML 净文本 + L3 LLM）、scan 作业与 TxHook
│   ├── webhook/         # Webhook 垂直切片：订阅校验、AES-256-GCM 加解密、HMAC 签名、PostgreSQL 仓储、TxHook 扇出、HTTP 模块与投递熔断
│   └── sse/             # SSE 实时事件流 HTTP 模块（订阅 tenantHub 并推流，与 console 核心路由解耦）
├── web/                 # React 19 + TypeScript + Tailwind v4 + TanStack Query 前端控制台（见 web/README.md）
├── deploy/              # Prometheus 告警、Dex OIDC 配置与 Nginx 反代
└── scripts/             # 测试库准备、冒烟测试与 doc-check 门禁脚本
```

## 依赖方向（由 `make arch-check` 强制守门）

```txt
platform/*            -> 仅允许标准库、第三方库与 platform/* 内部单向依赖（严格零业务包依赖）
cmd/redirector        -> redirector, platform/(httpx,logx,tracex,buildinfo,pgdb,redisdb,config), link(/redirect,/linkcache,/linkmetrics), analytics/(click,clickkafka)
cmd/console           -> console(/consolepg), demo, platform/*(除 chaos), pgtx, tenant, audit(/auditpg,/auditapi), identity(/oauth,/identitypg,/identityapi,/invitejob), link(/linkpg,/linkapi,/domainjob,/linkcache,/linkmetrics), bulkimport, analytics(/olap), risk, webhook, sse
cmd/ori-mcp           -> mcpserver, platform/buildinfo（严格零数据库/存储/业务内部包依赖）
mcpserver             -> platform/buildinfo, modelcontextprotocol/go-sdk（零数据库/PG/Redis/Kafka/ClickHouse/OTel 依赖）
analytics/clickkafka  -> analytics/click, franz-go, prometheus（零 PG/Redis/ClickHouse/console 依赖）
analytics/olap        -> analytics(/click,/clickkafka), pgtx, platform/(pgdb,logx), clickhouse-go/v2, franz-go（零 webhook/risk/sse/bulkimport/linkpg 依赖）
platform/buildinfo    -> 标准库
platform/csvx         -> 标准库（零 internal/* 与存储/OTel 依赖）
audit/link/tenant     -> 标准库（零 OTel）
platform/job          -> platform/logx, prometheus, OTel API（零 PG/HTTP/业务依赖）
platform/job/jobpg    -> platform/(pgdb,job,logx), OTel API
audit/auditpg         -> platform/pgdb, pgtx, audit, tenant
audit/auditapi        -> console, platform/(httpx,csvx), audit, identity
identity/identitypg   -> platform/(pgdb,logx), pgtx, audit, identity, tenant
identity/identityapi  -> console, platform/(httpx,mailer,sms), audit, identity, analytics/click（零 internal/link 依赖）
identity/invitejob    -> platform/(pgdb,job,logx,mailer), pgtx, audit, identity, tenant
platform/events       -> 标准库, go-redis, prometheus（零 internal/* 与 OTel）
platform/ratelimit    -> 标准库, x/time/rate（零 internal/* 与 OTel）
platform/ratelimit/redisrl -> platform/ratelimit, go-redis（零 PG/Prometheus/OTel）
platform/safehttp     -> platform/ratelimit, 标准库（零业务/存储/config/OTel）
platform/mailer       -> 标准库（零 internal/* 与第三方）
platform/sms          -> platform/(safehttp,ratelimit,logx)（零 PG/Redis/OAuth 与直接 OTel）
platform/webmeta      -> platform/safehttp, golang.org/x/net/html（零业务/存储/config/OTel）
platform/pgdb         -> 标准库, pgx, OTel API
platform/redisdb      -> 标准库, go-redis（零 internal/* 与 OTel）
pgtx                  -> platform/pgdb, audit, tenant, OTel API
analytics/click       -> link, prometheus, OTel API, 标准库
link/redirect         -> platform/pgdb, link, analytics/click
link/linkcache        -> link, platform/logx, go-redis, otter/v2, prometheus, OTel API
link/linkmetrics      -> link, prometheus, OTel API
link/linkpg           -> platform/pgdb, pgtx, link/redirect, audit, link, tenant, OTel API
link/linkapi          -> console, platform/(httpx,csvx), identity, link
link/domainjob        -> link, platform/(events,job,logx)
bulkimport            -> console, platform/(pgdb,httpx,csvx,events,job), pgtx, audit, identity, link, tenant, prometheus
console               -> 标准库, platform/(httpx,logx,ratelimit/redisrl), audit, identity（零 PG/job/mailer/sms/safehttp/bulkimport/analytics/webhook/risk/events/sse/link 依赖）
console/consolepg     -> platform/pgdb, pgtx, console
webhook               -> platform/(pgdb,httpx,safehttp,events,job), pgtx, console, audit, identity, link
analytics             -> platform/(pgdb,httpx,job), pgtx, console, analytics/click, identity, link
sse                   -> console, platform/(events,httpx), identity
risk                  -> platform/(safehttp,events,job), pgtx, link/linkcache, audit, link
```

`redirector` 与 `linkapi` 的存储接口均由各自消费方定义，装饰器（`linkcache`、`linkmetrics`）按读写分离提供 `Reader` 与完整 `Store`。

## 请求流程

### 跳转（`redirector`）

```txt
GET /r/{code} 或 <custom-host>/{slug} (同配 HEAD)
  -> observe (X-Request-Id / ClientIP / 访问日志 / HTTP 指标 / OTel Span) -> recoverer -> timeout
  -> Host 分流与格式校验（默认域走 /r/{code} 8 位/Slug 路由；自定义域核验 verified 且校验 Slug 与保留路径，非法直接 404）
  -> store.GetByCode / GetByHostAndCode (L1 otter + L2 linkcache.Reader -> linkmetrics.Reader -> redirect.Store)
  -> 若客户端未断开且为 GET 且开启统计: click.NewClick (6 维/Bot/GeoIP/UV) -> clicks.Record (非阻塞)
  -> 302 Location: l.URL (内部 ?qr=1 不透传)
```

### 管理接口（`console`）

```txt
/api/v1/*
  -> observe (X-Request-Id / ClientIP / 访问日志 / HTTP 指标 / OTel Span) -> recoverer -> timeout
  -> noStore (会话路径) -> ipRateLimit (本地 LRU 或 redisrl) -> authenticate (API Key 优先; 否则 ori_session + CSRF + X-Org-ID)
  -> rateLimit (按租户本地/redisrl) -> requirePerm (Authorizer.Can) -> [requireIdempotency] -> handler
  -> writeMappedError (集中领域错误映射为 {code, message, details?})
```

`timeout` 在全局中间件最内层控制 handler 与 `pgx` 查询时限；`http.Server` 的 `ReadTimeout`/`WriteTimeout` 恒为 `request_timeout + 5s`，留出完整请求体读取与 `504` 写出窗口。流式 SSE 路由（`GET /api/v1/events`）与流式 CSV 导出路由（`GET /api/v1/links/export`、`GET /api/v1/audit-logs/export`、`GET /api/v1/link-imports/{id}/errors.csv`）通过 `SetStreamRoutes` 豁免全局短超时与常规耗时直方图；SSE 在握手后切回长连接并按帧 `SetWriteDeadline` 防慢消费者阻塞（[platform.md](domains/platform.md)），CSV 导出则借助 `csvx.StreamHTTP` 的 `io.Pipe` 沿请求 `ctx` 及时终止上游分页查询。

## 配置

采用**「代码默认值 < 可选共享 YAML（`--config` 优先于 `ORI_CONFIG`） < 环境变量 < CLI Flag」**分层模型（[ADR 0002](adr/0002-layered-config-and-secret-separation.md)），三进程按 `yaml.Node` 仅解码各自节点；可用 `make console ARGS="config dump"` 校验并脱敏输出生效配置。

- **Env-only 连接串与密钥（严禁写入 YAML）**：`DATABASE_URL`（必填）、`MIGRATE_DATABASE_URL`（可选，`cmd/migrate` 专用 DDL 账号覆盖）、`REDIS_URL`（留空禁用缓存与分布式限流）、`KAFKA_BROKERS` 与 `CLICKHOUSE_URL`（可选，启用 OLAP 扩展管线，附可选 `KAFKA_CLICKS_TOPIC`/`KAFKA_CONSUMER_GROUP`/`OLAP_BATCH_SIZE`/`OLAP_FLUSH_INTERVAL`）、`VISITOR_SALT`（开统计时 `redirector` 必填）、`OIDC_CLIENT_SECRET`、`GITHUB_CLIENT_SECRET`、`SMS_WEBHOOK_TOKEN`、`WEBHOOK_SECRET_KEY`、`SMTP_PASSWORD`、`RISK_GSB_API_KEY`、`RISK_LLM_API_KEY`（另 `ori-mcp` 独立读取 `ORI_API_URL` 与 `ORI_API_KEY`）。
- **配置入口与高频覆盖（13 个）**：`ORI_CONFIG`、`ADDR`、`OPS_ADDR`、`CONSOLE_ADDR`、`CONSOLE_OPS_ADDR`、`WORKER_ADDR`、`LOG_LEVEL`、`LOG_FORMAT`、`DRAIN_DELAY`、`TRUSTED_PROXIES`、`OTEL_EXPORTER_OTLP_ENDPOINT`、`FEATURE_ANALYTICS`、`FEATURE_RISK_SCAN`。
- **结构化与低频调优参数**：全部默认键值与注释以 [config.example.yaml](../config.example.yaml) 为唯一模板（受单测校验与代码默认值一致）。

## 退出与监控

- **优雅退出**：收到 `SIGINT`/`SIGTERM` 后，`/readyz` 先返回 `503`（`/healthz` 保持 `200`）等待 `drain_delay`（默认 `5s`），随后进入 `http.Server.Shutdown`（上限 `shutdown_timeout` `10s`）；`redirector` 在 `Shutdown` 后另用 `shutdown_timeout` 排空点击缓冲，`worker` 等待在途任务回写，最后由最外层 LIFO `defer` 刷盘 OTel Span。再次信号立即强制退出。
- **监控三支柱**：
  - **Metrics & Alerting**：各进程通过自建 Registry 暴露 `/metrics`（`deploy/alerts.yml` 配置 29 条告警，含 `OriOverviewHighLatency` OLAP 拐点预警，经 Alertmanager `deploy/alertmanager/` 分级推送飞书与邮件，指标清单见 [api.md](api.md)）；外部黑盒与单机 PG 备份闭环见 [deploy/README.md](../deploy/README.md)；
  - **Logs**：`internal/platform/logx` 输出彩色 `text` 或严格 `json`，自动注入顶层关联 ID 并脱敏凭据；支持在三进程各自的回环 `pprof_addr`（`redirector`/`console`/`worker`）上动态调整 `/debug/log/level`；
  - **Traces**：配置 `OTEL_EXPORTER_OTLP_ENDPOINT` 后经 `internal/platform/tracex` 上报 OTLP/HTTP（未配置零开销 Noop），本地可用 `make tracing` 起 Jaeger。
