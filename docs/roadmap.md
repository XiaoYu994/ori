# 路线图

按顺序做，每个阶段结束跑 `make selfcheck`（没有 Docker 时至少跑 `make verify`）。

这里只记做到哪了，一项一行。为什么这样做写在 [ADR](adr/README.md)，压测数据和操作步骤写在
[runbook](runbook.md)，实现时要注意的细节写在代码注释里；条目只链接过去，不重复内容。

## 阶段 1：Base62（第 2、6 课）

- [x] `internal/idgen`：`EncodeBase62`、`DecodeBase62`（阶段 3 改为随机短码后已删除，见 git 历史）
- [x] 表驱动测试，包含非法字符和溢出

## 阶段 2：内存版服务（第 3、4、6 课）

- [x] `internal/link`：`Link`、`NewLink`、`ErrNotFound`、`ValidationError`、URL 校验
- [x] 内存版 Store（map 加 `sync.RWMutex`），放在 `internal/memorystore`
- [x] `httpapi`：`POST /api/v1/links` 和 `GET /r/{code}`，在 `Server` 里定义 `LinkStore` 接口（[ADR 0001](adr/0001-api-versioning-and-route-namespace.md)）
- [x] 用 httptest 测试：创建成功、非法 URL 返回 400、不存在的短码返回 404、跳转返回 302
- [x] 限制请求体大小

## 阶段 3：PostgreSQL（第 7 课）

- [x] `internal/postgres`：`Store` 实现 `LinkStore`，连接池参数从环境变量读取（[ADR 0003](adr/0003-postgres-and-pool-config.md)、[ADR 0004](adr/0004-storage-package-layout.md)）
- [x] 错误处理：`sql.ErrNoRows` 转 `link.ErrNotFound`，唯一约束冲突触发短码重试
- [x] 集成测试（没有 `TEST_DATABASE_URL` 时 `t.Skip`）
- [x] 短码改为随机生成，id 仅作内部主键（[ADR 0002](adr/0002-random-short-codes.md)）
- [x] 接入迁移工具 golang-migrate：`cmd/migrate`、`make migrate`

## 阶段 4：配置、日志、中间件、优雅退出（第 8 课）

- [x] `internal/config`：`LoadConfig` 和测试
- [x] logging、recoverer、request_id 中间件和 `chain`，各自有测试
- [x] `signal.NotifyContext` 加 `Shutdown`，手动验证：请求处理到一半时按 Ctrl+C

## 阶段 5：指标、Redis 缓存与点击统计（第 9、10 课）

指标不在课程里，排在 Redis 前面做：缓存有没有效果要靠数字验收（[ADR 0005](adr/0005-prometheus-before-tracing.md)）。
指标名和 label 见 [api.md](api.md)。

- [x] `GET /metrics`：自建 Registry，由 `main` 注入
- [x] HTTP 指标中间件：按路由模式、方法、状态码记请求数和耗时直方图
- [x] 存储耗时：`internal/storemetrics` 装饰器，按操作记耗时和结果
- [x] 连接池和进程指标
- [x] Prometheus 抓取，压一轮无缓存基线（runbook“基线压测”）
- [x] `CachedStore`：命中、负缓存、singleflight、Redis 故障降级（[ADR 0006](adr/0006-redis-cache-design.md)）
- [x] 缓存指标；同样的压测再跑一轮和基线对比（runbook“缓存压测”）
- [x] 缓存雪崩防护：TTL 随机抖动；Redis 读失败时限制回源并发
- [x] singleflight 的共享回源改用独立 ctx，领头请求取消不再连累等待者
- [x] `ClickRecorder`：非阻塞投递、批量写出、关停时不丢数据，dropped 计数暴露到 `/metrics`（[ADR 0007](adr/0007-async-click-recording.md)）
- [x] 链接过期：`expires_at` 生效，查询过滤过期链接，缓存 TTL 取剩余时间
- [x] 用泛型的 `doTyped` 去掉 singleflight 的类型断言
- [x] 冷缓存/长尾短码的读路径保护（[ADR 0008](adr/0008-cold-cache-read-path.md)，runbook“多 key 压测”）

## 阶段 6：一个 SaaS 功能

- [x] 多租户加 API Key 鉴权（中间件加 context 传值）
- [x] 拆分 `cmd/redirector` 和 `cmd/console`（[ADR 0009](adr/0009-process-split-and-credentials.md)）
- [x] console 的管理员命令：创建租户，签发、查看和吊销 API Key（runbook“签发 API Key”）
- [x] （可选）缓存击穿的多副本方案：已在 `internal/cache/stampede_bench_test.go` 实测对比 `SET NX PX` 互斥锁与现有短 TTL + `singleflight`（冷键基准慢 2.96x、慢查超时 p99 劣化 +77.2%），按实证结论保持现行主路径（[ADR 0045](adr/0045-distributed-redis-ratelimit-and-slow-dependency-resilience.md)、[B3 复盘](postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md)）
- [ ] （可选）OpenTelemetry 追踪：拆分后两个进程互不调用，追踪看的是单个请求内部各环节的耗时，等指标解释不了慢请求时再加
- 用户操作短链的平台不在本阶段。人的登录和 API Key 以后都写成 context 里的同一个租户，见 ADR 0009（已在阶段 11 落地规划）

## 阶段 7：短链管理和点击统计（第 11 课）

决策见 [ADR 0011](adr/0011-link-crud-api.md)、[ADR 0012](adr/0012-click-analytics.md)，接口见 [api.md](api.md)。

- [x] 迁移 003：三张日聚合表和列表排序索引
- [x] 管理 API：列表、详情、修改、删除；租户隔离、游标分页、过期链接管理可见
- [x] 缓存一致性：回源用 `SET NX`，更新/删除后无条件 `SET`；补并发语义和测试
- [x] 管理接口的存储实现和测试
- [x] 点击元数据：Referer host、设备分类、客户端分类、按天盐的访客哈希
- [x] `ClickRecorder` 和 `postgres.Store` 在同一事务里批量写日聚合表与 `links.clicks`
- [x] 统计接口 `GET /api/v1/links/{code}/stats`
- [x] 列表按历史点击和今日点击排序
- [x] 配置和文档同步
- [x] 集成测试和 `make smoke` 覆盖管理、统计和租户隔离；压一轮观察 dropped 和连接池（runbook“点击写入压测”）

## 阶段 8：性能剖析

- [x] redirector 的 pprof 端点：单独的回环监听，默认不开（[ADR 0013](adr/0013-pprof-on-loopback-listener.md)）
- [x] 点击写入的 benchmark 和剖析，定位单写入者上限的来源（runbook“点击写入剖析”）
- [x] 按剖析结论决定是否改点击写入：暂不改，写明重新评估的条件和到时的顺序（[ADR 0017](adr/0017-defer-click-write-optimization.md)）

## 阶段 9：限流和链接配额

决策见 [ADR 0014](adr/0014-per-tenant-rate-limit-and-quota.md)，操作见 [runbook](runbook.md)。

- [x] 每租户链接配额：`tenants.link_count` 和 `link_quota`，创建时原子占配额、删除释放，超限 403
- [x] 管理 API 按租户限流：进程内令牌桶，超限 429 带 `Retry-After`，空闲桶自动清理

## 阶段 10：配额口径和下架

决策见 [ADR 0015](adr/0015-monthly-link-quota.md)、[ADR 0016](adr/0016-link-states-and-takedown.md)，两篇都已采纳。

- [x] 配额改为每月创建数：迁移 005，创建语句里跨月重置，删除不返还
- [x] 链接状态：迁移 006，`Status` 和 `Servable`，跳转过滤停用和封禁
- [x] 租户停用和启用：`PATCH` 的 `disabled` 字段，响应带 `status`
- [x] 平台封禁和解封：`console link ban/unban`，被封禁的链接对租户只读
- [x] 下架的缓存一致性：封禁报告缓存写失败，管理写写完正缓存后复查

## 阶段 11：用户、组织和权限

决策见 [ADR 0018](adr/0018-users-orgs-and-rbac.md)；`httpapi` 的结构体与分包演进见 [ADR 0019](adr/0019-httpapi-package-evolution.md)（本阶段登录和成员 API 先在包内拆小结构体，不往 `Server` 堆字段）。

- [x] `Principal` 替换 context 里的 `tenant.Tenant`，`Authorizer` 接口加 map 实现，handler 改成 `Can` 检查；行为不变
- [x] 迁移 007：`users`、`user_identities`、`memberships`、`sessions`、`invitations`；`api_keys` 加 `scopes`、`created_by`
- [x] API Key scope：存量 Key 全部 scope，`console key issue --scope`
- [x] compose 加 Dex 和测试用户；`internal/identity` 的假 OIDC 服务（httptest）
- [x] 登录流程：login 跳转（state、PKCE、nonce）、callback 校验 ID Token、建会话
- [x] 会话鉴权中间件、`X-Org-ID` 成员校验、`CrossOriginProtection`；logout 和 `GET /api/v1/me`
- [x] 邀请：`console member invite`，首次登录按已验证邮箱兑现
- [x] 成员管理 API：列表、改角色、移出组织；立刻生效的集成测试
- [x] `make smoke` 走一次 Dex 登录；配置和文档同步
- [ ] （可选）把 `Authorizer` 换成 Casbin 实现，验证策略模式接口边界
- [x] （可选）接入 GitHub 作为第二个身份提供方，对比纯 OAuth 2.0 和 OIDC
- [x] （可选）用 `testing/synctest` 重写限流器和 `ClickRecorder` 依赖时间的测试

## 阶段 12：可靠后台任务与异步 URL 风控

决策见 [ADR 0020](adr/0020-background-jobs-and-async-risk-scan.md)（已采纳）；[ADR 0019](adr/0019-httpapi-package-evolution.md) 第 3 步（`internal/httpx`、`internal/redirector`、`internal/console` 拆包）已完成。

- [x] 迁移 009：`jobs` 表（含 `tenant_id`）及部分索引，验证 `up -> down -> up`
- [x] `internal/postgres`：`Create`/`Update`（仅改 URL）同事务入队、`FOR UPDATE SKIP LOCKED` 抢占（含租户公平软上限）、状态回写、租约回收、`Ban` 期望 URL 校验与过期 `sessions`/`done` 任务分批清理
- [x] `internal/job`：通用 Worker Pool `Runner`、指数退避重试、Lease Reaper、周期清理调度、Prometheus 指标与 `testing/synctest` 测试
- [x] `internal/risk`：防 SSRF 的安全 `DialContext`/重定向/响应体上限、按 host 限速、Redis fail-open 扫描结果缓存、`Scanner` 接口与规则实现、`link.risk_scan` handler
- [x] `internal/cache`：`Create` 写正缓存后补 `recheckAfterPositiveWrite` 与并发交错测试
- [x] `cmd/console`：`console worker` 子命令、`LoadWorkerConfig`、优雅退出、`make smoke` 端到端自动封禁与压测记录（`BenchmarkEnqueueInCreate`、`SKIP LOCKED` 并发曲线、可控延迟全链路吞吐）

## 阶段 13：租户自助闭环与最小控制台

决策见 [ADR 0021](adr/0021-tenant-self-service-and-web-console.md)（已采纳）。

- [x] 认证辅助：`GET /api/v1/auth/providers` 与受签名保护的可选 `?return_to=/...` 登录回调跳转
- [x] 自助创建组织：`POST /api/v1/orgs`（仅会话 + CSRF，同事务建租户与 `owner` 成员，含每用户上限）
- [x] 组织邀请管理：`GET/POST/DELETE /api/v1/invitations`（写入 `invited_by`，沿用 `members:*` 与角色等级校验）
- [x] 组织 API Key 管理：`GET/POST/DELETE /api/v1/api-keys`（新增 `apikeys:read`/`write` 仅授 `owner`/`admin`，写入 `created_by`，吊销按租户隔离）
- [x] 最小前端控制台（`web/`，Vite + TypeScript）与 `console` 可选 `WEB_DIST_DIR` 静态托管及 SPA 路由隔离
- [x] 集成测试、`make smoke` 自助闭环与文档同步

## 阶段 14：审计日志

决策见 [ADR 0023](adr/0023-audit-logs.md)（已采纳）。

- [x] 审计表和查询接口：记录操作人、动作、目标、时间和请求编号；与业务写在同一事务里提交；前端控制台新增审计日志视图
- [x] （产品体验留痕）`api_keys` 补充 `name`（名称/备注）与 `last_used_at`（最后使用时间），方便团队识别与清理长期未用密钥
- [x] （产品体验留痕）短链列表接口支持按 `status` 筛选（如快速筛出 `banned` 被风控自动封禁的短链）与服务端关键词搜索

## 阶段 15：Webhook 投递

决策见 [ADR 0027](adr/0027-webhooks-and-async-invitation-email.md)（已采纳）。

- [x] 租户 Webhook 订阅配置与 HMAC 签名校验
- [x] 复用阶段 12 的 `jobs` 引擎接入 `webhook.deliver` 消费者，实现可靠投递与退避重试
- [x] （产品体验留痕）成员邀请邮件异步通知（复用 `jobs` 引擎，替代当前手动复制登录入口）

## 阶段 16：租户隔离兜底与可观测性（[ADR 0028](adr/0028-postgres-rls-tenant-isolation.md) / [ADR 0005](adr/0005-prometheus-before-tracing.md) / [ADR 0032](adr/0032-opentelemetry-tracing-and-log-correlation.md)）

- [x] PostgreSQL 行级安全（RLS）作为租户隔离的第二道防线（`SET LOCAL` 绑定当前租户，[ADR 0028](adr/0028-postgres-rls-tenant-isolation.md)）
- [x] OpenTelemetry 追踪：串联跳转、管理与 worker 请求里的缓存（含 `singleflight` Span Link）、存储与 `pgx` 查询，以及 `jobs.traceparent` + Consumer Span Link 跨进程异步关联（[ADR 0032](adr/0032-opentelemetry-tracing-and-log-correlation.md)）
- [x] 日志体系加固：根 logger 统一上下文透传、`Canonical Log Lines` 宽访问日志、数据面采样、脱敏与动态调级（Phase A/B 已落地；Phase C 已通过 `logx.contextHandler` 自动注入 `trace_id`/`span_id` 合流，[ADR 0032](adr/0032-opentelemetry-tracing-and-log-correlation.md)），具体问题清单见 [日志体系架构审查](postmortems/2026-11-24-logging-system-audit.md)

## 架构审查加固（第 1–4 批，已完成）

对应复盘见 [全量架构深度审查复盘](postmortems/2026-11-24-full-architecture-audit.md)，核心架构决策见 [ADR 0024](adr/0024-process-boundary-and-ops-isolation.md)、[ADR 0025](adr/0025-reconcile-cache-async-purge-and-audit-hardening.md)、[ADR 0026](adr/0026-timeseries-partitioning-and-retention.md)。

- [x] 第 1 批：迁移 `012` 部分清理索引、`ClickRecorder` panic 告警指标、SSRF NAT64/6to4 与端口白名单、9 条 Prometheus 告警、nginx 网关限流、`devtest` 编译隔离与前端修复
- [x] 第 2 批：拆出 `pgdb`/`pgredirect`/`identity/oauth` 与只读缓存装饰器净化 `redirector` 二进制（新增 `make arch-check`）、支持 `OPS_ADDR`/`CONSOLE_OPS_ADDR` 独立运维端口、`TRUSTED_PROXY_CIDRS` 多跳客户端 IP 提取、管理面鉴权前按 IP 限流
- [x] 第 3 批：引入无去重键电平对账 `cache.reconcile`、`Delete` 异步 `link.purge_stats`（按 PK 元组批删）、审计元数据 `fail-closed`（`audit.ErrMissingMeta`）与服务端权威签发 `X-Request-ID`
- [x] 第 4 批：迁移 `013` 将三张日统计表与 `audit_logs` 转为按月范围分区表（含 `_default`）、worker 自动预建未来月表与整月 `DROP TABLE` 保留期淘汰（`90d`/`180d`）及 `EXPLAIN (ANALYZE, BUFFERS)` 实测验证

## 模块化可插拔特性架构（[ADR 0029](adr/0029-modular-feature-plugins.md)，已完成）

- [x] 阶段 A：`internal/config` 内置特性开关（`FEATURE_ANALYTICS`/`FEATURE_RISK_SCAN`）、`internal/postgres` 事务内扩展点 `TxHook`（5 个内置钩子）与 `cmd/console` 共享存储装配（`serve` / `worker` / CLI 一致）
- [x] 阶段 B：两层登录插件抽象（`AuthMethod` + `SessionIssuer` + `OAuthAuthMethod`，统一 `/api/v1/auth/{id}/login·callback`）、`console.Module` 路由模块化、`GET /api/v1/capabilities` 与前端能力感知改造
- [x] 阶段 C：`WorkerModule` 后台模块封装、`EnsureStatsPartitions`/`EnsureAuditPartitions` 拆分与已关闭特性任务 `disabledSkipHandler`（`job.Skip`）
- [x] 阶段 D：数据面与基础设施轻量化（`FEATURE_ANALYTICS=false` 全链路裁剪点击采集/统计查询/点击字段与排序，`REDIS_URL=""` 可选无 Redis 极简单 PG 模式）与端到端极简模式冒烟验证

## 手机号短信验证码登录与垂直特性装配（[ADR 0030](adr/0030-phone-otp-and-vertical-console-assembly.md)，已完成）

- [x] `internal/identity` 严格 E.164 手机号校验、脱敏展示名与 HMAC-SHA256 验证码加盐摘要；`internal/sms` 防 SSRF Webhook 发送器与开发日志发送器（纳入 `make arch-check`）
- [x] 迁移 `017` `phone_otp_challenges` 表与 `internal/postgres` 事务级冷却/小时频控、发信失败回滚、5 次错试作废、`FOR UPDATE` 防并发重放与分批清理
- [x] `internal/console` `PhoneOTPAuthMethod`（`POST /api/v1/auth/phone/send-code`·`verify`）直插 `AuthMethod` + `SessionIssuer` 与 `/api/v1/capabilities` 动态路径下发
- [x] `cmd/console/` 演进为 `feature_*.go` 垂直特性自包含装配（收口 `serve.go`、`worker.go`、`workermodule.go`）并接入 `phone_otp.cleanup`
- [x] 前端 `LoginPage` + `PhoneOTPLoginForm` 能力驱动渲染与 `make smoke` 本地 SMS Webhook 桩端到端闭环验证

## 缓存写路径与 Worker 模块装配做减法（[ADR 0031](adr/0031-cache-and-worker-assembly-simplification.md)，已完成）

- [x] `internal/cache` 正缓存 TTL 收窄至 5 分钟，移除 `recheckAfterPositiveWrite` 写后查库复查与 `cache.reconcile` Outbox 全链路（`KindCacheReconcile`、`CacheReconcileHook`、`Reader.Reconcile`、`cacheWorkerModule`），保留压测验证的读路径保护与 `Ban`/`Unban` 的 `ErrNotUpdated` 幂等重跑提示
- [x] `cmd/console/workermodule.go` 与 `cmd/console/features.go` 移除私有模块泛型校验框架、冗余 `ori_jobs_feature_disabled_skipped_total` 指标、`OriJobsFeatureDisabledSkipped` 告警及 `webhooks_fanout` 启动日志细分，复用 `job.Runner` 原生 `ori_jobs_processed_total{result="skipped"}` 指标

## SaaS 闭环演进（见 [演进规划](saas-evolution-plan.md)）

- [x] 闭环 A1：全登录方式通用的邀请链接直兑闭环（迁移 `020` 允许 `invitations.email` 可空并新增 `orii_` 令牌 `token_hash`、严查 `user_identities.email_verified` 兼容被动兑现、新增 `POST /api/v1/invitations/preview`·`accept`、`invitation.email` 邮件携带直兑链接并于终态剥离载荷令牌、前端 `/invitations/accept` 双态落地页与无邮箱直兑创建界面，[ADR 0036](adr/0036-direct-invitation-links.md)）
- [x] 登录能力扩展：邮箱一次性验证码登录（Email OTP）与统一 `otp_challenges` 模型（迁移 `021` 合并 `otp_challenges` 并新增 `idx_user_identities_verified_email`、独立开关 `console.auth.email_otp.provider` 复用顶层 `smtp` 或 `log` 开发模式、已验证邮箱自动关联既有用户并触发邀请兑现、前端 `EmailOTPLoginForm` 与双通道 `SegmentedControl` 切换，[ADR 0037](adr/0037-email-otp-and-unified-otp-challenges.md)）
- [x] 点击分析详情 V2：多维度分析、Bot 去噪与小时趋势（迁移 `022` 扩展 `links.last_clicked_at`、`link_clicks_daily.bot_clicks` 与月分区小时表 `link_clicks_hourly`；引入 `go-useragent` + App WebView 优先级提取操作系统与浏览器、`trusted_proxies` 验真国家头 + `maxminddb-golang/v2` 离线地域解析、`?qr=1` 二维码扫码归因；明确保留 PG `link_visitors_daily` 作为 UV 唯一事实源；前端 `24 小时` 趋势图、“隐藏机器人”开关与国家/4 维环境卡及 `BenchmarkRecordClicks*` 基线验证，[ADR 0038](adr/0038-click-analytics-v2-dimensions-hourly-and-bot-filtering.md)）
- [x] 闭环 A2：个人账号设置与多身份 / 多设备会话治理闭环（迁移 `023` 为 `sessions` 扩展无索引 `user_agent`/`last_ip`/`last_seen_at` 并以 5 分钟节流尽力更新保住 HOT Update；新增 `/api/v1/account/*` 与各 `AuthMethod` `/link`·`/bind` 接口、`users` 行锁防并发解绑最后凭据、`handleLinkCallback` 先验会话阻断 Link CSRF 并拒绝 409 静默并户、复用 `click.SummarizeUserAgent` 展示多设备列表与独立账号安全 `slog` 事件、前端 `/settings/account` 与 `UserRouteGuard` 解耦无组织访问，[ADR 0039](adr/0039-account-settings-multi-identity-and-sessions.md)）
- [x] 闭环 A3-1：RLS 全覆盖兜底与短链团队协作、乐观锁与软删回收站闭环（迁移 `024` 为 `tenants` 与 `link_clicks_daily` 开启零 `OR` fail-closed RLS，为 `links` 新增 `title` / `created_by` / `version` / `deleted_at` 与 `ck_links_not_both_banned_and_deleted` 并重建 5 个活跃部分索引、新增 `idx_links_tenant_deleted` 与 `idx_links_deleted_at`；封禁与回收站严格互斥、`Ban`/`BanIfURL` 将回收站行拉回留证、`Restore` 重扫风控；新增 `GET /links?trashed=true`、`POST /links/{code}/restore`、`DELETE /links/{code}/permanent`、`ETag`/`expected_version` `409 Conflict` 与 `worker` `links.cleanup_trashed` 30 天批删；前端支持 `?trashed=1`、`409` 拉新覆盖、TanStack Query `onMutate` 乐观更新回滚与详情预热，[ADR 0040](adr/0040-rls-hardening-and-link-collaboration.md)）
- [x] 闭环 A3-2：多对多短链标签与前端路由级按需拆包（迁移 `025` 新增无外键的 `tags` 与 `link_tags` 并补全全部 11 张业务表零 `OR` fail-closed RLS；创建/修改短链绑定 `tag_ids` 时锁定 `tenants`/`tags`（按 `id ASC` 加 `FOR SHARE` 防并发删标签遗留孤儿行），软删保留关联，删标签/彻删/过期清理同步清理 `link_tags`；列表支持 `tag_id` + `tag_mode=all|any` 交并集组合检索与单事务批量回填消除 N+1；新增 `/api/v1/tags*` 模块接口兼容会话与 API Key；前端全量切换 `React.lazy` + `<Suspense>` 按需拆包与 30 秒冷却 Chunk 404 自愈，新增 7 色标签管理、`TagBadge` 与 URL 同步多标签筛选，[ADR 0041](adr/0041-link-tags-and-lazy-routing.md)）
- [x] 闭环 B1：统一 API 错误模型、OpenAPI 3.1 单一契约源、`Idempotency-Key` 写幂等与前端 Zod/RHF 表单升级（收口扁平 `{code, message, details?}` 错误体并移除旧 `"error"` 键、明确 2xx 不包裹 `Result<T>` 信封、集中领域哨兵映射表与 `field` 精准回填；新建 `api/openapi.yaml` 3.1 契约并由 Go 单测双向校验 70 个 `ErrorCode` 与核心路径 Schema、`openapi-typescript` 生成前端类型；迁移 `026` 新增 `idempotency_keys` 并发状态机并开启 RLS，为 `POST /api/v1/links` / `/tags` / `/orgs` 接入 `Idempotency-Key` 与 `Idempotency-Replayed: true` 重放、故意排除一次性秘钥接口防缓存明文、`worker` 新增 `idempotency_keys.cleanup` 周期清理；前端全面升级 `zod` + `react-hook-form`、`error-messages` 全覆盖映射、`useIdempotencyKey` 草稿级幂等键与未保存关闭 `ConfirmDialog` 守卫，[ADR 0042](adr/0042-api-error-model-and-envelope-policy.md)、[ADR 0043](adr/0043-openapi-contract-and-idempotency-keys.md)）
- [x] 闭环 B2：短链模糊搜索优化与审计日志分区裁剪及 JSONB 检索闭环（迁移 `027` 启用 `pg_trgm` 并建组合表达式 GIN 索引 `idx_links_search_trgm`，`Store.List` 首屏 8 位 Base62 精确探针优先直击 `links_code_key` 后回 fallback；重建对齐 `(created_at DESC, id DESC)` 的审计目标/请求号部分索引与 `jsonb_path_ops` GIN，并提供默认拒绝、无 `tenant_id` 入参的只读 `SECURITY DEFINER` 候选探针解决 PG 17 RLS `LEAKPROOF` 阻断 GIN 问题；升级 `(created_at, id)` `<unix_nano>:<id>` 复合游标、默认 30 天（上限 366 天）时间窗、`target_type`/`target_id`/`request_id`/`meta_key`+`meta_value` 检索与 `previous_url` 变更留痕，留存 10 万行 `EXPLAIN (ANALYZE, BUFFERS)` 实证对比复盘；前端抽离 `AuditTimeline`、审计页筛选同步 URL Query 并为短链详情新增权限感知「操作历史」Tab，[ADR 0044](adr/0044-link-search-trgm-and-audit-partition-query.md)）
- [x] 闭环 B3：分布式 Redis Lua 限流、多副本缓存击穿对比、慢依赖混沌演练与前端 429 倒计时（保持 `internal/ratelimit` 零外部依赖并新增 `internal/ratelimit/redisrl` Lua GCRA 原子限流，配置 `REDIS_URL` 时租户与鉴权前 IP 限流自动切分布式并在故障/200ms 超时平滑降级本地、父 `ctx` 取消/超时不误记 429 与 fallback；新增 `ori_ratelimit_fallback_total`/`ori_ratelimit_redis_duration_seconds` 与 `OriRateLimitFallback` 告警；实测对比 `SET NX PX` 回源锁并按实证决定维持短 TTL + `singleflight` 主路径；新增测试隔离 `internal/chaos` 可控延迟代理验证 Redis 500ms 卡顿、PG 慢查询排队取消与 Webhook 慢响应熔断，实操沉淀 `pg_stat_statements`/`pg_locks`/`pgx` Generic vs Custom Plan 诊断到 [runbook](runbook.md)；前端升级 `<ErrorAlert>` 与 `<RateLimitBanner>` 429 实时倒计时与防狂点冷却，[ADR 0045](adr/0045-distributed-redis-ratelimit-and-slow-dependency-resilience.md)、[B3 复盘](postmortems/2026-11-28-b3-distributed-ratelimit-cache-and-chaos.md)）
- [x] 闭环 C1：组织级宏观数据看板与标签维度聚合分析（零新增 `migrations/` 与预聚合表，基于现有分区日统计表与 `tags`/`link_tags` 在单一 `REPEATABLE READ` + `ori_tenant` RLS 只读事务内实时聚合；新增 `GET /api/v1/analytics/overview?days=7|30|90` 与 `console.NewOverviewModule` 受 `FEATURE_ANALYTICS` 能力开关统一控制，覆盖 `generate_series` 日历补零、`LAG` 环比、7 日移动平均、`GROUPING SETS` + `FILTER` 精确分母、Top 热门短链及多对多标签/未打标分析，完成十万级合成数据集跨分区 `EXPLAIN (ANALYZE, BUFFERS)` 实证；同步 OpenAPI 3.1 与 `openapi-typescript` 生成类型；前端独立隔离域 `web/src/features/overview/` 与懒加载路由 `/orgs/:orgId/overview` 双向同步 `?range=7d|30d|90d`，自研 SVG 对比趋势图、多维分布、热门短链与按标签维度分析，[ADR 0046](adr/0046-org-overview-analytics-dashboard.md)）
