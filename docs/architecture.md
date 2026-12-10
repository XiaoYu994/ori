<!-- last-reviewed: 2026-12-10 -->

# 系统架构

本文档描述系统的顶层结构：进程职责边界、目录划分、分层依赖方向、核心请求链路，以及配置与停机监控全貌。各领域的详细规则见 [业务域活文档](domains/links.md)，重大架构取舍见 [ADR](adr/README.md)，启动与排障见 [runbook](runbook.md)。

## 系统定位

多租户短链接与访问分析平台：以模块化单体（Modular Monolith）形态构建，读路径提供毫秒级公开 `302` 跳转（含自定义品牌域名与两级读缓存）及异步多维点击采集；控制面提供多身份登录、组织 RBAC 与 PostgreSQL 行级安全（RLS）隔离、异步 URL 风控、Webhook 与审计追溯。

---

## 进程边界

同一个 Go module 编译出 3 个服务端运行态与 1 个独立 AI Agent 客户端进程。服务端进程之间**互不发起 HTTP/RPC 调用**，仅通过 PostgreSQL 与可选的 Redis / Kafka / ClickHouse 协同：

| 进程 | 监听入口与路由 | 职责与依赖边界 |
| --- | --- | --- |
| `redirector` | 业务口：`GET\|HEAD /r/{code}`（默认域）与 `GET\|HEAD /{slug}`（已验证品牌域）<br>运维口（`OPS_ADDR`）：`/healthz`、`/readyz`、`/metrics`、`/internal/tls-ask` | **极简只读跳转热路径**：只读访问 PostgreSQL（`link/redirect`）与可选两级缓存（L1 `otter/v2` + L2 Redis，`REDIS_URL` 留空直连 PG）；开启统计时异步缓冲点击（默认分片批写 PG，配置 `KAFKA_BROKERS` 时切至 `clickkafka`）。零控制面、写事务与外呼依赖 |
| `console serve` | 业务口：`/api/v1/*`（核心 CRUD、`/capabilities`、认证插件、SSE、MCP 及业务模块）与可选静态前端（`console.web_dist_dir`）<br>运维口（`CONSOLE_OPS_ADDR`）：探针与 `/metrics` | **多租户管理控制面**：读写 PostgreSQL（`ori_tenant` RLS 隔离）；可选接入 Redis（写穿刷缓存、分布式 Lua 限流、单连接 Pub/Sub 事件订阅）；配置 `CLICKHOUSE_URL` 时以只读 `olap.Reader` 接管统计与看板重型查询（[ADR 0001](adr/0001-modular-monolith-and-package-boundaries.md)、[ADR 0008](adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0012](adr/0012-optional-kafka-clickhouse-olap-pipeline.md)） |
| `console worker` | 无公开业务路由<br>可选运维口（`WORKER_ADDR`）：探针与 `/metrics` | **异步任务与生命周期维护**：按 `feature_*.go` 垂直装配 `WorkerModule`，基于已注册 `kind` 白名单抢占 PG Outbox `jobs`（风控、DNS 验证、批量导入、Webhook、邮件、数据清理）及执行月分区维护（[ADR 0010](adr/0010-postgres-outbox-jobs-and-worker-isolation.md)）；启用 OLAP 时独占 ClickHouse Schema DDL 与 Kafka 攒批消费 |
| `ori-mcp` | 标准输入输出 `stdio` JSON-RPC（详见 [mcp.md](mcp.md)） | **本地 MCP 客户端桥接**：仅依赖标准库、`platform/buildinfo` 与官方 Go MCP SDK，持 `ORI_API_KEY` 调控制面公开 REST API，零数据库与内部存储依赖 |

反向代理按路径将 `/r/` 转发至 `redirector`，将 `/api/v1/` 与前端页面转发至 `console serve`（见 `deploy/nginx.conf`、`deploy/nginx.stack.conf` 与 `deploy/prod/Caddyfile`）。

---

## 业务域导航

| 业务域 | 核心覆盖范围 | 权威活文档 |
| --- | --- | --- |
| 短链、域名与读缓存 | 随机/自定义短码、自定义品牌域名与 DNS 验证、L1+L2 两级读缓存、月配额、4 态状态机、乐观锁、30 天回收站、标签、`pg_trgm` 搜索、批量导入导出 | [domains/links.md](domains/links.md) |
| 认证、多身份与多租户 | 双轨鉴权（API Key vs 会话+CSRF）、组织生命周期与 RBAC、OIDC/GitHub/OTP、防并户与防锁死、多设备会话、邀请直兑、17 表 RLS 隔离 | [domains/auth-tenancy.md](domains/auth-tenancy.md) |
| 点击分析与分区治理 | 按链分片异步批写、Bot 去噪、6 维画像与离线 GeoIP、按天盐 UV、月分区自动淘汰、单链统计、组织看板与可选 Kafka+ClickHouse OLAP | [domains/analytics.md](domains/analytics.md) |
| 后台任务、风控与审计 | PG Outbox `jobs`（白名单抢占/公平限额/Fencing Token）、L0–L3 风控漏斗、Webhook 签名与熔断、邀请邮件、不可变审计日志与分区检索 | [domains/jobs-integrations.md](domains/jobs-integrations.md) |
| 平台底座与协议契约 | 运维端口隔离、两段式 HTTP 中间件链、扁平错误模型、OpenAPI 3.1、`Idempotency-Key`、分布式限流、跨副本 SSE、分层配置与可观测三支柱 | [domains/platform.md](domains/platform.md) |

---

## 目录结构

```txt
ori/
├── cmd/redirector/      # 公开跳转进程入口
├── cmd/console/         # 控制面进程入口：serve / worker（按 feature_*.go 垂直装配）与运维 CLI
├── cmd/migrate/         # 独立数据库迁移工具（HTTP 进程启动时不自动执行迁移）
├── cmd/ori-mcp/         # 独立本地 stdio MCP Server（仅调用控制面公开 REST API）
├── api/openapi.yaml     # 【唯一契约源】全量 HTTP 路由、Schema 与 ErrorCode 枚举
├── config.example.yaml  # 【唯一默认配置模板】结构化 YAML 参数与代码默认值对齐校验
├── migrations/          # 【唯一 DDL 源】golang-migrate 双向 SQL、索引、RLS 与分区定义
├── internal/
│   ├── platform/        # 零业务依赖纯技术底座（禁止反向依赖任何业务包）
│   │   ├── buildinfo/   # 编译版本元数据
│   │   ├── chaos/       # 测试演练专用可控 TCP 延迟代理（禁入 cmd/* 生产二进制）
│   │   ├── config/      # YAML + Env 分层配置解析与内置特性开关
│   │   ├── csvx/        # 基于 io.Pipe 的流式 CSV 写出与公式注入转义
│   │   ├── events/      # 有界 tenantHub 与单连接复用 Redis Pub/Sub 跨副本事件总线
│   │   ├── httpx/       # HTTP 中间件链、探针、ClientIP、APIError 与泛型三态 PatchField[T]
│   │   ├── job/         # Outbox Worker 池、退避、租约回收与周期调度；子包 jobpg/ 为 PG 实现
│   │   ├── logx/        # 结构化 slog 底座、RequestEvent/JobEvent 宽日志、纵深脱敏与节流器
│   │   ├── mailer/      # 纯标准库 SMTP 出站端口与开发态 LogSender
│   │   ├── pgdb/        # pgx 连接池、QueryTracer 追踪、事务辅助与分批清理原语
│   │   ├── ratelimit/   # 本地 LRU 令牌桶；子包 redisrl/ 为 Redis Lua GCRA 分布式限流
│   │   ├── redisdb/     # 压短超时与重试参数的统一 Redis 客户端构造
│   │   ├── safehttp/    # 单次 DNS 校验防 SSRF 出站客户端与按主机限速
│   │   ├── sms/         # 短信验证码发送抽象（WebhookSender + LogSender）
│   │   ├── tracex/      # 全仓唯一持有 OpenTelemetry SDK 与 OTLP 导出器的追踪底座
│   │   └── webmeta/     # 复用 safehttp 的流式网页 <title> / OG 标题抓取
│   ├── pgtx/            # 租户事务原语：RLS 降权事务、必选审计、TxHook、配额分配与月分区 DDL
│   ├── console/         # 控制面 HTTP 外壳（鉴权、CSRF、限流、幂等与插件扩展点）；子包 consolepg/
│   ├── redirector/      # 公开跳转 HTTP 路由、按需 TLS 校验与离线 GeoIP 解析
│   ├── tenant/          # 租户领域模型、Entitlements 权益快照与解散生命周期事件
│   ├── audit/           # 审计领域模型与白名单；子包 auditpg/（月分区仓储）与 auditapi/（检索导出）
│   ├── identity/        # 身份、RBAC、令牌与 OTP 规则；子包 oauth/、identitypg/、identityapi/、invitejob/
│   ├── link/            # 短链与域名核心模型；子包 redirect/、linkpg/、linkapi/、domainjob/、linkcache/、linkmetrics/、linkmem/
│   ├── bulkimport/      # CSV 异步批量导入垂直模块（上传受理、分块 unnest 落库、错误导出）
│   ├── analytics/       # 点击统计与组织看板；子包 click/（采集分片）、clickkafka/ 与 olap/（可选 ClickHouse）
│   ├── risk/            # L0–L3 分层 URL 风控漏斗、威胁情报缓存与扫描任务
│   ├── webhook/         # Webhook 订阅加密、TxHook 事件扇出与投递熔断
│   ├── sse/             # SSE 实时事件流 HTTP 模块
│   ├── mcpserver/       # MCP 工具与资源定义；子包 mcpapi/ 挂载无状态 Streamable HTTP
│   └── demo/            # 演示环境幂等种子数据与安全隔离重置
├── web/                 # React 19 + TypeScript + Vite + Tailwind v4 前端控制台（见 web/README.md）
├── deploy/              # 生产 Compose/Caddy、K8s 清单、Prometheus/Alertmanager 与 Grafana/Loki 配置
└── scripts/             # 测试库初始化、冒烟测试、备份恢复演练与 doc-check 门禁脚本
```

---

## 分层依赖方向（由 `make arch-check` 编译期守门）

代码包严格遵循自上而下的**单向无环依赖（DAG）**，消费方在自身包内定义窄接口，装饰器（如 `linkcache`、`linkmetrics`）按读写分离提供只读 `Reader` 与完整 `Store`：

```txt
[1. 进程装配层 cmd/*]               按进程角色与 feature_*.go 组合依赖，无业务逻辑
         │
         ▼
[2. 业务垂直域 internal/<domain>]   link · identity · analytics · risk · webhook · audit · bulkimport · sse · mcpserver
         │                          （外围特性通过 console.Module / AuthMethod / WorkerModule / pgtx.TxHook 插拔挂载）
         ▼
[3. 控制面外壳与事务原语]           console（纯 HTTP 壳层） · pgtx（RLS 事务 / 必选审计 / Outbox） · tenant / audit 纯模型
         │
         ▼
[4. 纯技术底座 internal/platform/*] httpx · logx · tracex · pgdb · redisdb · job · ratelimit · safehttp · csvx · events ...
```

**四条静态隔离红线**（逐包白名单细则见 `Makefile` 中的 `arch-check` 目标）：
1. **底座零反向依赖**：`internal/platform/*` 严禁依赖任何业务域、`console` 或 `pgtx`。
2. **跳转面读写物理隔离**：`cmd/redirector` 仅允许引入只读跳转、缓存、指标与点击采集包（`link/redirect`、`linkcache`、`linkmetrics`、`analytics/click`、`clickkafka`），严禁引入 `console`、`pgtx`、`identity`、`risk`、`webhook`、`job` 或 `safehttp` 等控制面与写事务包。
3. **外壳与业务模块解耦**：`internal/console` 不反向依赖 `link`、`analytics`、`webhook`、`risk`、`sse` 等具体业务模块；`cmd/ori-mcp` 与 `internal/mcpserver` 保持零数据库/Redis/ClickHouse 直连依赖。
4. **重型 SDK 与测试包隔离**：OpenTelemetry SDK 仅允许出现在 `internal/platform/tracex`；混沌注入包 `internal/platform/chaos` 严禁进入任何 `cmd/*` 生产二进制。

---

## 核心请求链路

### 1. 公开跳转链路（`redirector`）

```txt
GET /r/{code} 或 <verified-custom-host>/{slug}  (同路由兼容 HEAD)
  -> observe (签发 X-Request-Id / 解析 ClientIP / 宽访问日志 / 指标 / OTel Span) -> recoverer -> timeout
  -> Host 分流与短码格式校验（默认域仅认 /r/{code}；自定义域须已验证且非保留路径，否则直返 404）
  -> store.GetByHostCode (L1 otter -> L2 Redis -> singleflight + 并发舱壁 -> PG 只读查询)
  -> 若为未断连 GET 且开启统计：click.NewClick (Bot/6维/GeoIP/UV) -> clicks.Record (非阻塞入缓冲)
  -> 返回 302 Found + Location: <原始目标 URL>（内部二维码参数 ?qr=1 不向目标站透传）
```

### 2. 控制面 API 链路（`console serve`）

```txt
/api/v1/*
  -> observe -> recoverer -> timeoutExceptStream (默认 5s)
  -> noStore (会话路径) -> ipRateLimit (本地 LRU 或分布式 redisrl)
  -> authenticate (带 Authorization 头固定走 API Key；否则验 ori_session + CSRF + X-Org-ID)
  -> rateLimit (按租户限流) -> requirePerm (Authorizer.Can) -> [requireIdempotency] -> handler
  -> writeMappedError (将领域错误集中映射为扁平 {code, message, details?})
```

- **超时层级与流式豁免**：
  - **常规请求窗口**：`http.Server` 的 `ReadTimeout` / `WriteTimeout` 恒设为 `request_timeout + 5s`，为内层 `timeout` 中间件留出请求体读取与 `504` 写出窗口。
  - **流式路由豁免**：长连接 SSE（`GET /api/v1/events`）与 3 条 CSV 流式导出（`links/export`、`audit-logs/export`、`link-imports/{id}/errors.csv`）经 `SetStreamRoutes` 豁免全局 `5s` 短超时——SSE 按单帧 `SetWriteDeadline` 防慢消费者阻塞，CSV 借助 `csvx.StreamHTTP` 的 `io.Pipe` 在客户端断连时即时取消 DB 查询。

---

## 配置模型

采用 **「代码默认值 < 可选共享 YAML（`--config` 优先于 `ORI_CONFIG`） < 环境变量 < CLI Flag」** 四层覆盖（[ADR 0002](adr/0002-layered-config-and-secret-separation.md)）；三进程通过 `yaml.Node` 仅解码各自归属节点，可通过 `make console ARGS="config dump"` 校验并脱敏打印生效配置：

| 配置类别 | 变量与来源 | 说明 |
| --- | --- | --- |
| **Env-only 数据库与缓存** | `DATABASE_URL`（必填）、`MIGRATE_DATABASE_URL`、`REDIS_URL` | 严禁写入 YAML；`MIGRATE_DATABASE_URL` 供 DDL 专用账号，`REDIS_URL` 留空退化为单 PG 模式 |
| **Env-only 密钥与凭据** | `VISITOR_SALT`、`OIDC_CLIENT_SECRET`、`GITHUB_CLIENT_SECRET`、`SMS_WEBHOOK_TOKEN`、`WEBHOOK_SECRET_KEY`、`SMTP_PASSWORD`、`RISK_GSB_API_KEY`、`RISK_LLM_API_KEY` | 严禁写入 YAML；`VISITOR_SALT` 开统计时必填；另 `ori-mcp` 读取 `ORI_API_URL` 与 `ORI_API_KEY` |
| **Env-only 可选 OLAP** | `KAFKA_BROKERS`、`CLICKHOUSE_URL`（附 `KAFKA_CLICKS_TOPIC` / `KAFKA_CONSUMER_GROUP` / `OLAP_BATCH_SIZE` / `OLAP_FLUSH_INTERVAL`） | 仅启用 Kafka + ClickHouse 扩展管线时配置（[ADR 0012](adr/0012-optional-kafka-clickhouse-olap-pipeline.md)） |
| **高频环境变量覆盖（18 个）** | `ORI_CONFIG`、`ORI_ENV`、`ADDR`、`OPS_ADDR`、`CONSOLE_ADDR`、`CONSOLE_OPS_ADDR`、`WORKER_ADDR`、`PUBLIC_HOSTS`、`LOG_LEVEL`、`LOG_FORMAT`、`DRAIN_DELAY`、`TRUSTED_PROXIES`、`OTEL_EXPORTER_OTLP_ENDPOINT`、`FEATURE_ANALYTICS`、`FEATURE_RISK_SCAN`、`DEMO_MODE`、`ALLOW_DEMO_IN_PRODUCTION`、`DEMO_RESET_INTERVAL` | 覆盖 YAML 同名运行期参数与演示开关 |
| **结构化调优参数** | [config.example.yaml](../config.example.yaml) | 唯一事实源，单测强制校验与代码默认值 100% 一致 |

---

## 优雅退出与监控三支柱

- **分阶段优雅停机**：收到 `SIGINT` / `SIGTERM` 后，`/readyz` 先切换为 `503`（`/healthz` 保持 `200`）并等待 `drain_delay`（默认 `5s`）供上游网关注销流量，随后执行 `http.Server.Shutdown`（上限 `shutdown_timeout` `10s`）；之后 `redirector` 排空内存点击缓冲、`worker` 等待在途任务回写，最后由最外层 `defer` 刷盘 OpenTelemetry Span。收到第二次信号立即强制退出。
- **可观测三支柱**：
  - **Metrics & Alerting**：各进程通过自建 Registry 暴露 `/metrics`（指标目录见 [api.md](api.md)），配合 `deploy/alerts.yml` 29 条告警与 Alertmanager 分级推送飞书及邮件（部署与备份拨测闭环见 [deploy/README.md](../deploy/README.md)）。
  - **Logs**：`internal/platform/logx` 输出单条宽访问日志/任务完成日志（彩色 `text` 或 UTC `json`），自动注入关联 ID 并执行双层凭据脱敏；支持经回环 `pprof_addr` 的 `/debug/log/level` 动态调级，容器环境由 Alloy 采集入 Loki。
  - **Traces**：配置 `OTEL_EXPORTER_OTLP_ENDPOINT` 后经 `internal/platform/tracex` 上报 OTLP/HTTP（未配置时使用无锁 Noop 零开销短路），本地可通过 `make tracing` 启动 Jaeger 联调。
