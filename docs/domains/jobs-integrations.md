<!-- last-reviewed: 2026-12-08 -->

# 后台任务、异步风控、Webhook、邮件与审计日志域

本域覆盖 PostgreSQL Outbox `jobs` 引擎、6 类异步任务消费者（风控漏斗 / 自定义域名 DNS 验证 / 批量 CSV 导入 / Webhook / 邀请邮件 / 统计清理）、出站防 SSRF 底座，以及不可变审计日志与分区裁剪/流式导出。契约以 [api/openapi.yaml](../../api/openapi.yaml) 为准，表结构以 [migrations/](../../migrations) 为准。

- 关联核心 ADR：[ADR 0001](../adr/0001-modular-monolith-and-package-boundaries.md)（`TxHook` 与 `WorkerModule`）、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)（RLS）、[ADR 0007](../adr/0007-timeseries-partitioning-and-retention.md)（分区与保留期）、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)（跨副本 Pub/Sub 事件通知）、[ADR 0010](../adr/0010-postgres-outbox-jobs-and-worker-isolation.md)（Outbox、按 Kind 抢占与死信分流）

## 1. PostgreSQL Outbox 与 `job` 调度底座

- **事务内入队（`TxHook`）**：存储核心写操作提交主表与必选审计后，通过 `internal/pgtx/hook.go` 定义的 `TxHook` 接口分发事件（邀请发信钩子位于 `internal/identity/invitejob/hook.go`，风控与统计钩子分别位于 `internal/risk/hook.go` 与 `internal/analytics/hook.go`，Webhook 扇出及租户解散停用钩子位于 `internal/webhook/hook.go`，短链/域名组织解散级联钩子位于 `internal/link/linkpg/tenant_lifecycle.go`），在**同一数据库事务**内原子插入 `jobs`（附带当前 `traceparent` 供 OTel Span Link 关联源请求）：
  - `link.risk_scan`：创建短链、修改 `url`、批量更新/导入或回收站 `Restore` 时入队（受 `FEATURE_RISK_SCAN` 控制）；
  - `link.bulk_import`：上传 CSV 创建 `import_jobs` 时入队；`worker` 按 `200` 行分块从 `last_processed_row` 断点恢复并用 `unnest` 批量落库与按批通过 `link.BulkCreatedEvent` 触发风控/统计，单次最多连续跑 10 块后走 `job.Defer` 主动让渡租约保多租户公平，失败明细写入 `import_job_errors`；定期 `import_jobs.cleanup` 回收超时僵死作业与过期终态记录及明细（复用 `worker.retention.long` 默认 `30d`），指标记入 `ori_bulk_import_jobs_total{status}` 与 `ori_bulk_import_rows_total{outcome}`；
  - `webhook.deliver`：短链 6 类状态跃迁（`created`/`updated`/`deleted`/`restored`/`banned`/`unbanned`；其中 `link.restored` 由迁移 `032` 放行，`link.created`/`link.updated`/`link.restored` 载荷包含 `tag_ids`）或测试 `webhook.ping` 时入队（受 `WEBHOOK_SECRET_KEY` 控制）；
  - `invitation.email`：指定邮箱邀请创建时入队（按 `invitation:<id>` 去重，受 `smtp.host` 控制）；
  - `link.purge_stats`：彻底删除或回收站过期清理（`CleanupTrashedLinks` 同事务写入 `link.purge` 系统审计，`trigger: "retention"`）时入队（受 `FEATURE_ANALYTICS` 控制）；
  - `domain.verify`：创建自定义域名或手动发起验证时通过 [internal/link/domainjob/](../../internal/link/domainjob) `VerifyHook()` 同事务入队，由 `worker` 带独立 `5s` 超时查询 `_ori-verify.<host>` TXT 记录核验所有权、脱敏 DNS/超时错误原因后落库、调用 `SetDomainVerified`/`InvalidateDomain` 更新域缓存并在 `verified -> failed` 时同步失效关联活跃短码、写 `domain.verify` 审计并经 `events.PublishBestEffort` 发布 SSE；
  - `tenant.purge`：组织解散软删（`DELETE /api/v1/org`）时入队，由 `coreWorkerModule` 驱动 `cmd/console/worker.go` 按子表到父表顺序装配的 `TenantPurgeStep` 注册表（`identity` → `webhooks` → `bulk_import` → `links` → `idempotency`）分批物理回收已软删租户的外围控制面记录。
- **并发抢占、隔离与 Fencing Token**：
  - **两段式短事务**：`FOR UPDATE SKIP LOCKED` 抢占后立即提交释放 DB 连接，外部 I/O 绝不持连接池锁。
  - **按已注册 `kind` 白名单抢占**：`Store.Claim` 沿 3 个 `kind` 前导部分索引只抢占当前 `Runner` 声明的 `Kinds`，彻底防止滚动发布期间旧 `worker` 把新任务误判为未知类型打入 `dead`；已关闭内置特性的存量任务由 `disabledSkipHandler` 注册 `job.Skip` 消化。
  - **单租户公平软上限与槽位释放即时唤醒**（`worker.max_per_tenant` 默认 `4`）：SQL 层基于递归松散索引扫描 + `LATERAL`（`ordered_candidates AS MATERIALIZED`）防单租户大批量积压饿死他人；调度循环 `Runner.pollLoop` 在任意在途任务提交终态并释放槽位时通过非阻塞 `slotFreed` 信号即时复探（数据库抢占错误退避期间不监听），避免 `MaxPerTenant < Concurrency` 截断导致每批强睡 `PollInterval` 锁死单租户消费速率。
  - **Fencing Token（`jobs.lock_version`）与写回观测**：所有 `Complete` / `Retry` / `Dead` / `Defer` 校验 `lock_version`，防止超租约恢复后同进程旧协程的 ABA 覆盖；状态写回遇 `ErrLeaseLost` 记 `ori_jobs_processed_total{kind, result="lease_lost"}`（`WARN`，避免触发严重告警误报），真实 DB/连接池写回错误记 `result="commit_error"`（`ERROR`，驱动 `OriJobCommitErrors`）；所有有效周期任务同步注册 `ori_periodic_task_interval_seconds{task}` 与 `ori_periodic_task_last_success_timestamp_seconds{task}` 对齐，供 `OriPeriodicTaskStale` 按 `max(2×interval, 7200s)` 动态判定；`Lease Reaper` 带 `LIMIT` 分批回收超时租约；`done`（默认 `7d`）与 `dead`（默认 `30d`）任务周期分批清理。

## 2. 分层 URL 风控漏斗（`risk` + `safehttp`）

- **L0 -> L1 -> L2 -> L3 责任链**：
  - **L0 本地规则短路**：统一剥离 FQDN 尾点，依次检查 `blocked_hosts`（黑名单优先，支持 IPv6）→ `allowed_hosts` → 入口 URL `blocked_keywords`。
  - **L1 威胁情报（本地定期同步 Feed + 可选 Google Safe Browsing v4）**：
    - **本地威胁情报快照（`worker.risk.feeds`，`FeedStore`）**：支持按 `refresh_interval`（默认 `1h`、`RunOnStart` 后台首拉不阻塞启动）并发同步多个远程文本源（`format: url` 逐行 URL、`format: host` 域名/hosts 黑名单，默认 `max_entries=200000` 防 OOM、单源故障保留旧快照），经 `atomic.Pointer` 在 L0 白名单之后、L2 外网抓取之前执行无锁 O(1) 短路拦截（域名按点分层向上匹配且永不匹配单段 TLD），并在 L2 抓取后同步复核 3xx 落地 URL 与内嵌目标；
    - **Google Safe Browsing v4**：配置 `RISK_GSB_API_KEY` 时检查入口 URL，并在 L2 抓取后经 `CheckBatch` 批量补查 3xx 重定向最终落地 URL 以及 HTML 内嵌的 `meta refresh` / 跨域 `form action` 目标；错误与追踪均剥离 `?key=`；429/5xx 时 fail-open 降级继续走后续层级并标结果 `Uncacheable`。
  - **L2 防 SSRF 安全抓取 + HTML 净文本与表单/脚本结构信号提取**：复用零业务依赖包 `internal/platform/safehttp`（禁止先查 DNS 再拨号，解析全 IP 拦截私网/回环/云元数据/NAT64/6to4/Teredo 及 `outbound.allowed_ports` 以外端口后直连已验 IP；跨域名重定向补做 `HostLimiter` 限速）；跳过二进制流，流式剥离 `<script>`/`<style>` 等标签提取 `<title>`、`<meta description>`、最多 `4 KiB` 净文本、表单/输入控件特征（`has_form`/`has_password_input`、非隐藏 `input` 摘要、`<img alt>`），以及 `<meta http-equiv="refresh">`、显式跨域脚本重定向（`location.href`/`location.replace` 等）与跨域 `<form action>`（各去重上限 `5` 条）送回 L0/L1 复核；仅含脚本而无可见正文与结构信号的空白/JS 壳标为 `outcome=script_only` 且 `Uncacheable=true`（不误封，严禁写入安全缓存）。正式编译无关闭 SSRF 开关（测试放行严格隔离在 `//go:build devtest` 的 `--allow-test-host`）。
  - **L3 可选 LLM 语义研判**：通过 `PolicyProvider`（嵌入 `prompts/risk_policy.txt` + 哈希版本）、防注入 `PromptAssembler`（`<untrusted_page_data>` 转义，附带 `meta_refresh`、`script_redirect`、`external_form_action`、`has_form`/`has_password_input`/`form_inputs`/`image_alts`）与 `ChatModel`（OpenAI 兼容接口）实现；支持 `ban`/`shadow` 模式、每分钟预算限流（默认 `60/min`，本地预算耗尽前移至 L1/L2 前触发 `job.Defer` 延迟排队等待令牌恢复而不消耗重试次数或直接放行）、429 按 `Retry-After` 退避及厂商内容审核拦截（`outcome=filtered`，不重试、不误封、不写安全缓存）。
- **防误封与缓存治理**：
  - `VerdictCache`（`ori:risk:url:<sha256>`，fail-open）将启用层规则指纹（含策略哈希、不含密钥）编入缓存键，重启改配置自动失效；4xx/降级/`shadow`/低置信度不写安全缓存。
  - 封禁调用 `BanIfURL` 核对 `links.url` 未改写才生效（遇竞态改 URL 或已删除直接 `job.Skip`）；命中软删行会同步拉出回收站留证；封禁写 Redis 负缓存失败仅记 Warn 不重抓外网。
  - 目标属于外部不可扫描（私网/禁端口/超跳/重试耗尽不可达）记录 `ori_risk_scans_total` 后走 `job.Skip`，避免无效污染 `OriJobsDead` 告警。
  - **边界与不做什么**：HTML `<head>` 常含大量内联脚本/样式挤占上下文并放大注入风险，因此只将脱壳后的净文本交由规则与模型分析；明确**不引入无头浏览器（Headless Chrome）、重型 AI 编排框架（LangChainGo / Eino）、图片/PDF OCR 或运行期读磁盘提示词文件**，**不放开 LLM 自主联网抓取工具**，也**不对存量活跃短链做后台周期重扫**。

## 3. Webhook 订阅、投递熔断与异步邀请邮件

- **订阅管理与密钥加密**：受 `WEBHOOK_SECRET_KEY`（64 位 hex）保护，仅 `owner`/`admin` 会话可管理（API Key 与 `member`/`viewer` 禁用），每租户最多 `5` 个订阅（创建前锁 `tenants` 行）。签名密钥 `whsec_` + 64 hex 经 AES-256-GCM 绑定 `ori:webhook-secret:v1:tenant:<id>` AAD 密文入库，明文仅创建/轮换当次返回；已启用订阅修改目标 `url` 时在同事务清零 `consecutive_failures`（不改变已停用订阅的历史熔断记录）。
- **出站投递（`webhook.deliver`）**：
  - `jobs.payload` 不冗余目标 URL 与密文；worker 二次查库生效最新配置并按 `X-Ori-Event`、`X-Ori-Delivery: dlv_<job_id>`、`X-Ori-Signature: t=<ts>,v1=<hex>` 发包；**强制 `DisableRedirects: true` 禁跟 3xx**；密钥解密失败（`ErrDecryptSecret`）同样调用 `RecordWebhookDelivery` 记一条终态 `failed` 投递明细并推进连续失败计数；
  - `2xx` 清零 `consecutive_failures`；`408`/`429`/`5xx`/网络超时按订阅独立退避（默认最多 `6` 次；遇 `429` 时解析 `Retry-After` 秒数或 HTTP-date 并钳位至 `[retry_base_delay, retry_max_delay]` 覆盖默认退避）；`3xx`/其余 `4xx`/SSRF 拦截立即终态失败；连续终态失败达阈值（默认 `10`）自动熔断停用并写 `webhook.auto_disable` 系统审计；
  - `webhook.ping` 仅异步触发 `max_attempts = 1` 测试，不影响失败计数与熔断；`webhook_deliveries` 明细默认保留 `7d`（`webhooks.cleanup_deliveries`）。
- **异步邀请邮件（`internal/identity/invitejob` + `internal/platform/mailer`）**：`internal/platform/mailer` 保持纯净零第三方/零业务依赖 SMTP 出站端口（支持 `starttls`/`smtps`/`none`、`\r\n` 注入防护与孤立 `\r` 归一，驱动 `ctx` 超时并消除 `conn.SetDeadline` 与 `ctx.Err()` 竞态）；邀请领域模型（`InvitationEmailTarget`）与邮件模板渲染分别收口于 `internal/identity/invitation.go` 与 `internal/identity/invitejob/message.go`。5xx 永久失败转 `dead`，4xx/网络超时退避重投；任务终态原子剥离 `jobs.payload` 中的 `'token'`。

## 4. 不可变组织审计日志（`audit`）

- **fail-closed 与全链路追溯**：全部 32 类租户写操作（组织 3 态、限额、短链含批量与清理 8 态、域名 3 态、标签 3 态、成员含退出 3 态、邀请 3 态、API Key 2 态、Webhook 6 态）在同事务写入 `audit_logs`（批量导入在完成后追加 `link.bulk_import` 摘要审计），严禁写凭证明文或哈希；`requireAuditMeta` 缺有效主体直接返回 `audit.ErrMissingMeta` 拒绝提交；`audit_logs` 对 `ori_tenant` 仅授权 `SELECT, INSERT`（不可篡改）。
- **月分区裁剪、受控检索与流式导出**：按 `created_at` 月分区（默认保留 `180d`），列表游标为 `<created_at_unix_nano>:<id>`（排序 `(created_at DESC, id DESC)`，默认 `30d` 窗口、上限 `366d`，SQL 显式加 `a.created_at <= $upper` 触发分区裁剪）。支持 `action`、`actor_kind`、`actor_id`（仅当 `actor_kind` 为 `user` 或 `api_key` 时可指定，查询左连 `users` 与 `api_keys` 补全 `actor_email` / `actor_name`）、`target_type`+`target_id`、`request_id`、`from`/`to` 与受控 9 键白名单（`url`/`previous_url`/`reason`/`source`/`email`/`role`/`delivery_id`/`disabled_reason`/`host`）JSONB `@>` 查询；针对 PG 17 RLS 下 `@>` 非 `LEAKPROOF` 阻断 `jsonb_path_ops` GIN，迁移 `027` 提供窄只读探针 `ori_search_audit_log_ids`（最多 `1000` 条候选键回表，超限回退）；`GET /api/v1/audit-logs/export` 复用 Keyset 游标与 [internal/platform/csvx/](../../internal/platform/csvx) 流式导出合规报表，并在已导出 `>= 1000` 行后置位 `SkipSearchProbe: true` 跳过千行截断探针直接翻完剩余分页。

- **实时通知（Notify-then-Fetch）**：`link.risk_scan` 放行/封禁确认提交后、`domain.verify` 通过/终态失败落库后、`webhook.deliver` 成功/终态失败/自动熔断落库后，以及 `link.bulk_import` 分块推进（`link.bulk_import.progress`）、完成（`completed`）或失败（`failed`）提交后，分别通过 `events.PublishBestEffort`（`1s` 独立超时，`REDIS_URL` 为空时走 `NoopPublisher`）向 `tenant:<id>:events` 发布轻量事件（含 `domain.verified`、`domain.verify_failed`）供 `console serve` SSE 扇出；Redis 失败只记 `Warn` 绝不阻断任务状态，载荷绝不携带 Webhook 密钥、原始 CSV 或响应正文。

## 5. 关键源码

- 任务与风控：[internal/platform/job/](../../internal/platform/job)、[internal/platform/job/jobpg/](../../internal/platform/job/jobpg)、[internal/platform/safehttp/](../../internal/platform/safehttp)、[internal/risk/](../../internal/risk)（`worker.go` / `hook.go`）、[internal/link/domainjob/](../../internal/link/domainjob)、[internal/platform/events/](../../internal/platform/events)、[internal/bulkimport/](../../internal/bulkimport)
- Webhook、统计钩子、邮件与审计：[internal/webhook/](../../internal/webhook)（`store.go` / `api.go` / `hook.go` / `worker.go`）、[internal/analytics/hook.go](../../internal/analytics/hook.go)、[internal/platform/mailer/](../../internal/platform/mailer)、[internal/identity/invitation.go](../../internal/identity/invitation.go)、[internal/identity/invitejob/](../../internal/identity/invitejob)（`hook.go` / `message.go` / `worker.go`）、[internal/link/linkpg/tenant_lifecycle.go](../../internal/link/linkpg/tenant_lifecycle.go)、[internal/audit/audit.go](../../internal/audit/audit.go)、[internal/audit/auditpg/store.go](../../internal/audit/auditpg/store.go)、[internal/audit/auditapi/api.go](../../internal/audit/auditapi/api.go)、[internal/pgtx/hook.go](../../internal/pgtx/hook.go)
