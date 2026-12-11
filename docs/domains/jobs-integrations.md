<!-- last-reviewed: 2026-12-11 -->

# 后台任务、异步风控、Webhook、邮件与审计日志域

本域负责基于 PostgreSQL Outbox 的 `jobs` 异步任务调度引擎、四层 URL 安全风控漏斗、Webhook 出站投递与熔断、邀请邮件发送，以及不可变组织审计日志与分区检索/导出。HTTP Schema 以 [api/openapi.yaml](../../api/openapi.yaml) 为准，表结构以 [migrations/](../../migrations) 为准。

- 关联决策：[ADR 0001](../adr/0001-modular-monolith-and-package-boundaries.md)（`TxHook` 与 `WorkerModule`）、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)（RLS）、[ADR 0007](../adr/0007-timeseries-partitioning-and-retention.md)（月分区与保留期）、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)（跨副本事件通知）、[ADR 0010](../adr/0010-postgres-outbox-jobs-and-worker-isolation.md)（Outbox 调度与隔离）

---

## 1. PostgreSQL Outbox 与 `job` 调度底座

### 事务内入队（`TxHook`）与任务目录

核心写操作在提交业务表与审计日志的**同一数据库事务**内，经 `pgtx.TxHook` 原子写入 `jobs` 表（自动携带 `traceparent` 供 OTel 串联异步 Span）：

| 任务 `kind` | 触发时机与开关 | 消费与生命周期要点 |
| --- | --- | --- |
| `link.risk_scan` | 创建/恢复短链、修改 `url`、批量导入（`FEATURE_RISK_SCAN`） | 走 L0→L3 风控漏斗研判，命中恶意外链调 `BanIfURL` 封禁下架 |
| `link.bulk_import` | 上传 CSV 创建 `import_jobs` | 按 `200` 行分块从 `last_processed_row` 断点恢复并用 `unnest` 落库；单次连跑 `10` 块后调 `job.Defer` 主动让渡租约保多租户公平；`import_jobs.cleanup` 默认保留 `30d` |
| `webhook.deliver` | 短链 6 类状态变更（`created`/`updated`/`deleted`/`restored`/`banned`/`unbanned`）或 `ping`（`WEBHOOK_SECRET_KEY`） | 二次查库取最新配置与密钥并发出 HMAC 签名 `POST`，支持按订阅独立退避与连续失败熔断 |
| `invitation.email` | 创建指定邮箱的组织邀请（`smtp.host`） | 按 `invitation:<id>` 去重发信；进入终态时原子剔除 `jobs.payload` 中的明文 `'token'` |
| `domain.verify` | 绑定自定义域名或手动重触发核验 | `5s` 超时查 `_ori-verify.<host>` TXT 记录，更新域缓存并推送 SSE（详见 [links.md](links.md)） |
| `link.purge_stats` | 彻底删链或回收站 30 天到期清理（`FEATURE_ANALYTICS`） | 按完整主键元组分批回收统计分区表及 ClickHouse 残留数据 |
| `tenant.purge` | 组织软删解散（`DELETE /api/v1/org`） | 按子表→父表的 `TenantPurgeStep` 拓扑顺序分批物理清理已解散租户的外围控制面记录 |

### 调度实现与防坑约束

- **两段式短事务（零长连接占用）**：`FOR UPDATE SKIP LOCKED` 抢占任务后立即提交释放 DB 连接，耗时外部网络/磁盘 I/O 期间绝不持有连接池连接。
- **按已注册 `kind` 白名单抢占**：`Store.Claim` 仅抢占当前 `Runner` 已注册的 `Kinds`，防止滚动发布期间旧 `worker` 将新类型任务误判为未知并打入 `dead`；已关闭特性的存量任务由 `disabledSkipHandler` 走 `job.Skip` 安全消化。
- **单租户公平上限与槽位即时唤醒**：SQL 层通过递归松散索引扫描 + `LATERAL` 限制单租户在途任务数（`worker.max_per_tenant` 默认 `4`），防大户积压饿死他人；任意任务结束释放槽位时通过非阻塞 `slotFreed` 信号即时唤醒 `pollLoop`（DB 错误退避期除外），避免受并发上限截断后干等整个 `PollInterval`。
- **Fencing Token（`lock_version`）与告警分流**：所有回写强制核对 `jobs.lock_version` 防 ABA 覆盖；租约丢失记 `lease_lost`（`WARN`），真实写库失败记 `commit_error`（`ERROR`），永久/耗尽重试进死信（`dead`）记 `ERROR`，任务宽日志同步输出 `source_trace_id` 关联上游请求。
- **分批回收与周期任务宽日志**：`Lease Reaper`（记录 `by_kind`、`dead` 与样本 `sample_job_ids`）与 `done`/`dead` 清理一律带 `LIMIT` 分批执行；周期任务同步挂载 `JobEvent` 汇总业务属性至单条 `periodic task completed`（并暴露 `interval` 与 `last_success` 指标）。

---

## 2. 四层 URL 风控漏斗（`risk` + `safehttp`）

### L0 → L3 逐级短路漏斗

```txt
目标 URL -> VerdictCache 查缓存 -> L0 本地黑白名单/关键词 -> L1 本地情报 Feed + GSB v4 -> L2 safehttp 安全抓取脱壳 -> L3 可选 LLM 语义研判
                                                                ▲                                    │
                                                                └──── 回送 3xx 落地页 / meta refresh / 脚本跳转 / 跨域 form 复核 ────┘
```

- **L0 本地规则短路**：剥离 FQDN 尾点后，按 `blocked_hosts`（黑名单优先，支持 IPv6）→ `allowed_hosts` → 入口 URL `blocked_keywords` 判定。
- **L1 威胁情报（本地 Feed + Google Safe Browsing v4）**：
  - **本地情报快照（`FeedStore`）**：后台定期并发拉取远程 URL/域名黑名单（默认 `1h` 刷新、`max_entries=200000` 防 OOM、单源失败保留旧快照），经 `atomic.Pointer` 无锁 `O(1)` 匹配（域名按点向上匹配且永不匹配顶级域 TLD）。
  - **GSB v4**：配置 `RISK_GSB_API_KEY` 时启用（日志与 Span 剥离 `?key=`）；遇上游 `429`/`5xx` 时 fail-open 继续走后续层级并标记 `Uncacheable`。
- **L2 防 SSRF 安全抓取与结构信号提取**：
  - 复用 `internal/platform/safehttp`：**禁止先查 DNS 再二次拨号**，单次解析全部 IP 拦截私网/回环/云元数据/NAT64/6to4/Teredo 及 `outbound.allowed_ports` 之外的端口后直连已验 IP，跨域名重定向补做 `HostLimiter` 限速（正式编译无旁路开关，测试放行隔离于 `//go:build devtest`）。
  - 跳过二进制流，用类型化标签栈全量扫描页面（无 4 KiB 提前截断绕过，正确提取 `<svg><script>`/`<svg><foreignObject>`、`<button|input formaction>` 与多 `<meta refresh>`，忽略孤立闭合标签）；将 3xx 全部中间跳与落地 URL、meta/脚本跳转及跨域表单送回 L0/L1（含 Feeds 与 GSB）复核。
  - 仅含脚本无可见正文与结构信号的空白壳标为 `script_only` 且 `Uncacheable=true`（不误封、不缓存）；风控封禁 SSE `link.risk_scan.banned` 附带 `domain_id` 与 `domain_host` 供前端按域精准更新缓存。
- **L3 可选 LLM 语义研判**：内置版本化策略提示词（`prompts/risk_policy.txt`），经 `<untrusted_page_data>` 标签转义防提示词注入后调用 OpenAI 兼容接口；支持 `ban` / `shadow` 模式与每分钟预算限流（默认 `60/min`，耗尽直接 `job.Defer`）。内容审核识别仅匹配结构化错误码/过滤短语，防止普通 400/403 误判封禁。

### 防误封约束与明确“不做什么”

- **安全缓存与竞态防误封**：`VerdictCache`（`ori:risk:url:<sha256>`，fail-open）将启用层规则与策略哈希编入键名（改配置自动失效），降级/`shadow`/低置信度结果一律禁写缓存；封禁调用 `BanIfURL` 核对 `links.url` 未被并发修改才生效（已改或已删直接 `job.Skip`），命中回收站软删行时自动拉回主列表只读留证；私网/禁端口/不可达目标记指标后走 `job.Skip`，避免污染 `dead` 告警。
- **明确不做什么**：不引入无头浏览器（Headless Chrome）、重型 AI 编排框架、图片/PDF OCR 或运行期外部提示词文件；不开放 LLM 自主联网工具；不对存量活跃短链做后台周期重扫。

---

## 3. Webhook 熔断、邀请邮件与跨副本通知

- **Webhook 订阅与出站投递（`webhook`）**：
  - **权限与密文存储**：受 `WEBHOOK_SECRET_KEY` 保护，仅 `owner`/`admin` 会话可管理，每租户上限 `5` 个订阅（创建锁 `tenants` 行）。签名密钥 `whsec_<64hex>` 经 AES-256-GCM 绑定 `ori:webhook-secret:v1:tenant:<id>` AAD 加密入库（明文仅创建/轮换当次返回）；修改已启用订阅的 `url` 时同事务清零 `consecutive_failures`。
  - **二次查库与禁跟重定向**：`jobs.payload` 不冗余 URL 与密文，投递前二次查库取最新配置，附带 `X-Ori-Event`、`X-Ori-Delivery: dlv_<job_id>`、`X-Ori-Signature: t=<ts>,v1=<hex>` 发包，并**强制 `DisableRedirects: true` 禁跟 3xx**。
  - **退避重试与熔断**：`2xx` 仅在 `enabled = TRUE` 时清零失败计数；`408`/`429`（遵循 `Retry-After` 钳位）/`5xx`/非标准状态码（`<100` 或 `>599`，不写 `http_status`）/超时退避重试（默认 `6` 次）。
  - **终态失败与安全边界**：`3xx`/其余 `4xx`/SSRF/解密失败立即记终态 `failed`，连败达阈值（默认 `10`）自动熔断停用并写 `webhook.auto_disable` 审计；`VerifySignature` 采用无溢出区间比对，`WithExcludedTenantExternalIDs` 跳过演示租户出站扇出。
- **异步邀请邮件（`invitejob` + `platform/mailer`）**：`mailer` 保持零第三方与零业务依赖（支持 `starttls`/`smtps`/`none`、防 `\r\n` 头注入并消除 `SetDeadline` 与 `ctx` 竞态）；SMTP `5xx` 永久失败直接进 `dead`，`4xx`/网络超时退避重试。
- **跨副本实时通知（Notify-then-Fetch）**：风控研判、域名验证、Webhook 投递/熔断及批量导入推进/完成提交后，统一经 `events.PublishBestEffort`（`1s` 超时，`REDIS_URL` 为空走 Noop，失败仅记 `Warn`）向 `tenant:<id>:events` 发布轻量通知驱动前端回查，载荷严禁携带密钥、原始 CSV 或响应正文。

---

## 4. 不可变组织审计日志（`audit`）

- **同事务必选与物理防篡改（fail-closed）**：全部 32 类租户写操作在同事务写入 `audit_logs`（批量导入完成后追加摘要审计），`requireAuditMeta` 发现缺失有效操作主体直接返回 `audit.ErrMissingMeta` 拒绝提交；严禁写入任何凭证明文或哈希；数据库对 `ori_tenant` 角色仅授予 `audit_logs` 的 `SELECT, INSERT` 权限（无 `UPDATE`/`DELETE`）。
- **月分区裁剪、受控 JSONB 检索与流式导出**：
  - 按 `created_at` 月分区（默认保留 `180d`），采用 `<created_at_unix_nano>:<id>` 复合游标翻页（默认窗口 `30d`、上限 `366d`；列表未传 `to`/`cursor` 时锚定 `now + 1m` 并显式绑定 `a.created_at <= $upper` 裁剪未来及默认分区）。
  - 支持按 `action`、`actor_kind`、`actor_id`、`target_type`+`target_id`、`request_id`（附带 `a.request_id <> ''` 确保 PG 通用计划命中部分索引）、时间区间及 9 键白名单 JSONB `@>` 过滤。
  - **RLS 下的 GIN 探针与导出续翻约束**：因 PG 17 RLS 下 `@>` 非 `LEAKPROOF` 无法直推 `jsonb_path_ops` GIN 索引，检索经窄只读 `SECURITY DEFINER` 函数 `ori_search_audit_log_ids` 取最多 `1000` 条候选键；`GET /api/v1/audit-logs/export` 经 [internal/platform/csvx/](../../internal/platform/csvx) 流式导出，并在已导出满 `1000` 行后置 `SkipSearchProbe: true` 跳过千行探针直接按游标翻完剩余数据。

---

## 5. 核心源码地图

- **Outbox 调度、事件与防 SSRF 底座**：[internal/pgtx/hook.go](../../internal/pgtx/hook.go)、[internal/platform/job/](../../internal/platform/job)、[internal/platform/job/jobpg/](../../internal/platform/job/jobpg)、[internal/platform/safehttp/](../../internal/platform/safehttp)、[internal/platform/events/](../../internal/platform/events)
- **风控、域名核验与批量导入任务**：[internal/risk/](../../internal/risk)、[internal/link/domainjob/](../../internal/link/domainjob)、[internal/bulkimport/](../../internal/bulkimport)、[internal/analytics/hook.go](../../internal/analytics/hook.go)、[internal/link/linkpg/tenant_lifecycle.go](../../internal/link/linkpg/tenant_lifecycle.go)
- **Webhook 与异步邀请邮件**：[internal/webhook/](../../internal/webhook)、[internal/platform/mailer/](../../internal/platform/mailer)、[internal/identity/invitation.go](../../internal/identity/invitation.go)、[internal/identity/invitejob/](../../internal/identity/invitejob)
- **不可变审计日志**：[internal/audit/audit.go](../../internal/audit/audit.go)、[internal/audit/auditpg/store.go](../../internal/audit/auditpg/store.go)、[internal/audit/auditapi/api.go](../../internal/audit/auditapi/api.go)
