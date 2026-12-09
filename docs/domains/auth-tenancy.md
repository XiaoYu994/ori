<!-- last-reviewed: 2026-12-09 -->

# 认证、多身份、组织 RBAC 与租户隔离域

本域负责双轨凭证鉴权、可插拔登录与多身份绑定、多设备会话、组织与成员 RBAC、邀请直兑闭环，以及 PostgreSQL 行级安全（RLS）租户隔离。HTTP Schema 以 [api/openapi.yaml](../../api/openapi.yaml) 为准，表结构以 [migrations/](../../migrations) 为准。

- 关联决策：[ADR 0001](../adr/0001-modular-monolith-and-package-boundaries.md)（进程隔离、统一身份与可插拔认证扩展点）、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)（PostgreSQL RLS 租户隔离）

---

## 1. 双轨鉴权与安全边界（`console`）

管理 API 对两种凭证做优先级互斥处理，鉴权通过后统一构造 `identity.Principal` 注入请求 `context`：

| 凭证形态 | 识别与优先级 | 作用域、CSRF 与安全约束 |
| --- | --- | --- |
| **API Key** | 请求含 `Authorization` 头即固定走 API Key（`Bearer orik_<64hex>`），**失败直接 `401`，绝不回退 Cookie** | 库内仅存 SHA-256 哈希，支持过期与吊销；忽略 `ori_session` 与 `X-Org-ID`，免 CSRF 检查；权限严格受限于签发 `scopes`（仅限 `links:read`、`links:write`、`stats:read`），**永久禁访**组织、成员、邀请、API Key、审计、Webhook、自定义域名与个人账号接口（相关 handler 显式校验 `ActorKind == identity.ActorUser`） |
| **浏览器会话** | 唯一 `ori_session` Cookie（`Path=/api/`、`HttpOnly`、`SameSite=Lax`，`Secure` 由 `console.public_url` `https://` 自动推导；多个同名 Cookie 直接 `401`） | 响应恒带 `Cache-Control: no-store`；写请求（`POST`/`PATCH`/`DELETE`）经 `http.CrossOriginProtection` 防跨站（失败返 `403 CSRF_REJECTED`）；租户接口必带 `X-Org-ID`（缺失/非法返 `400 INVALID_ORG_HEADER`，非成员或不存在统一返 `404 ORG_NOT_FOUND`）；每次请求实时查库确认会话与角色，踢人或改角色**下一请求即生效** |

> 用户级接口（`/api/v1/me`、`/api/v1/account/*`、`POST /api/v1/orgs`、`POST /api/v1/invitations/accept`）工作在个人维度，不要求 `X-Org-ID`。

---

## 2. 组织生命周期、RBAC 与配额快照

### 角色权限矩阵（`identity.MapAuthorizer`）

| 角色 | 拥有权限 |
| --- | --- |
| `viewer` | `links:read`、`stats:read`、`members:read` |
| `member` | `viewer` 全部 + `links:write` |
| `admin` / `owner` | `member` 全部 + `members:write`、`apikeys:read`/`write`、`audit:read`、`webhooks:read`/`write`、`domains:write`（`domains:write` 仅浏览器会话可用） |

- **防越权与防无主组织**：`admin` 不可修改、移出 `owner`，也不可发起或撤销 `owner` 邀请；组织内**最后一名 `owner` 禁止降级或主动退出**（返回 `409 LAST_OWNER_REQUIRED`）。

### 组织自助管理与权益收口

- **创建与重命名**：用户通过 `memberships(user_id, tenant_id, role)` 与组织多对多关联，单用户最多作为 `owner` 创建 `10` 个活跃组织（`identity.DefaultMaxOwnedOrgs`，忽略已软删组织）；仅 `owner` 可通过 `PATCH /api/v1/org` 重命名组织（记 `org.update` 审计，同名幂等返回）。
- **主动退出（`POST /api/v1/org/leave`）**：校验非唯一 `owner` 后移出当前成员并记录 `member.leave` 审计。
- **组织软删解散（`DELETE /api/v1/org`）**：
  - 仅 `owner` 可执行，请求体 `confirm_name` 须精确匹配当前组织名（否则返 `400`）；挂载 `WithProtectedOrgExternalIDs` 时（如演示环境 `demo:team`/`demo:personal`）拒绝解散并返回 `403`。
  - 事务内设 `tenants.deleted_at = now()`、吊销有效 API Key、撤销待兑现邀请、记 `org.delete` 审计并入队 `tenant.purge`；同事务经 `pgtx.TxHook` 派发 `tenant.DeletedEvent`（级联软删域名与未封禁短链、停用 Webhook），提交后经 `tenant.OnAfterCommit` 统一失效关联缓存。
  - 后台 `worker` 按子表到父表的 `TenantPurgeStep` 拓扑顺序（`identity` → `webhooks` → `bulk_import` → `links` → `idempotency`）分批物理清理控制面记录（保留审计日志与软删短链待保留期自然淘汰）；已软删组织拒绝鉴权与一切新写入。
- **租户权益单一事实源（`tenant.Entitlements`）**：月度短链配额、自定义域名、标签、Webhook 订阅及批量导入上限统一收口于 `tenant.DefaultEntitlements()` / `Tenant.Entitlements()`，供各业务模块直接消费。

### 实现与防坑约束

- **并发锁序**：自助建组织在事务内锁 `users FOR UPDATE` 防超额；成员退组织严格按 **`tenants FOR SHARE -> memberships ORDER BY user_id FOR UPDATE`** 加锁。
- **API Key 活跃时间免写放大**：`api_keys` 明文仅签发当次返回；`last_used_at` 节流刷新且**严禁建索引**，以保护 PostgreSQL HOT Update。

---

## 3. 可插拔登录、账号合并边界与 OTP 状态机

### 登录插件与能力发现

- **统一扩展点（`internal/console`）**：通过 `AuthMethod` + `SessionIssuer` + `IdentityBinder` 装配三类认证：
  - **跳转型 OAuth/OIDC**（`OAuthAuthMethod`：OIDC PKCE 与 GitHub OAuth 2.0，挂载 `/api/v1/auth/{id}/login`·`callback`·`link`）；
  - **验证码交互型**（`PhoneOTPAuthMethod` 与 `EmailOTPAuthMethod`，挂载 `/api/v1/auth/{id}/send-code`·`verify`·`bind`）；
  - **受控演示登录**（`DemoAuthMethod`：默认关闭，`ORI_ENV=production` 下须同时显式设置 `ALLOW_DEMO_IN_PRODUCTION=true` 才允许启动，挂载 `POST /api/v1/auth/demo/login`）。
- 所有已启用登录方式由 `GET /api/v1/capabilities` 自动对外宣告，前端零硬编码。
- **注册准入与公开演示沙盒（`registration_mode` + `DemoSandboxPolicy`）**：
  - `console.auth.registration_mode` 支持 `open`（默认）与 `invite_only`：`invite_only` 禁止陌生人自助建号与自建组织；新用户在建号事务内**必须原子锁定并兑现至少 1 条待兑现邮箱或令牌邀请**，若并发被他人抢先兑现则整事务回滚返 `403 REGISTRATION_CLOSED`（零孤儿用户与会话）。
  - OTP 发码前先核验准入，拒绝时直接返回 `403 REGISTRATION_CLOSED` 且零发信、零落库；浏览器 OAuth 回调遇拒跳回 `/login?auth_error=registration_closed`。
  - 开启 `DEMO_MODE=true` 时激活 `DemoSandboxPolicy`：演示组织仅允许创建/修改/导入/抓标题（含 3xx 跳转每跳复核）指向白名单站点，禁止绑自定义域名、改名、改/删成员、主动退组织、发邀请及改/删/轮换/测 Webhook，且后台扇出跳过演示租户出站任务；演示账号禁止自建组织、改资料、接受邀请、发 OTP 或绑/解绑凭据（统一返 `403 DEMO_SANDBOX_RESTRICTED`）。
- **前端多标签会话切换缓存隔离**：OTP/Demo 登录成功与 `AuthGuard` 侦测 `user.id` 变更时自动清除全部已鉴权 TanStack Query 缓存（仅保留 `capabilities`）并按 `userId` 隔离 `accountKeys`，配合工作区 `key={user.id}` 杜绝同浏览器切换账号后串显旧数据。

### 账号合并红线与 OTP 挑战状态机

- **防静默并户（安全红线）**：外部身份严格按 `(issuer, subject)` 隔离，**OIDC 与 GitHub 即使同邮箱也绝不自动合并**；仅 `EmailOTP`（`urn:ori:email`，已证实收件箱控制权）首次登录时允许沿 `idx_user_identities_verified_email` 挂载到已有且 `email_verified = TRUE` 的最早 `user_id`（对 `FALSE` 拒绝合并）。
- **统一 `otp_challenges (channel, target)` 流转**：
  - **输入规范**：`phone` 要求严格 E.164（`^\+[1-9][0-9]{6,14}$`）；`email` 经 `identity.NormalizeEmail` 小写去空白并限制 `<= 254` 字节（须显式配置 `email_otp.provider` 开启，不从 `smtp.host` 隐式激活）。
  - **频控与防刷**：库内存随机盐 + 含 `channel` 隔离的 `HMAC-SHA256` 摘要；发码前用 `pg_advisory_xact_lock` 串行化同目标，校验 `60s` 冷却与每小时 `5` 次上限（超限返 `429` + `Retry-After`）。
  - **事务外同步发信与超时处置**：若明确未发出且客户端未断连，物理删除挑战释放额度；若客户端断连或发信超时（送达状态未知），仅标记 `invalidated_at` 阻断核验、**保留冷却与小时额度计数防刷**并返回 `504 REQUEST_TIMEOUT`。
  - **核验与清理**：核验时 `FOR UPDATE` 锁唯一活跃挑战并用 `hmac.Equal` 常量时间比对，连续错试 `5` 次立即作废；后台 `otp.cleanup` 定期清理超过 `24h` 的挑战记录。
- **OAuth 回调超时与建连容错**：`OAuthAuthMethod` 通过 `console.RouteTimeoutProvider` 为 `/api/v1/auth/{id}/callback` 声明至少 `15s` 独立超时预算并同步放宽 `WriteDeadline`，避免被全局 `5s` `request_timeout` 截断；默认 OAuth HTTP 客户端仅在 TCP 建连阶段（未发 HTTP 字节、对一次性授权码幂等）执行 `2.5s × 3` 换连接重试，GitHub 换取令牌后并行查询 `/user` 与 `/user/emails`。
- **OAuth 重定向与 Cookie 防护**：`ValidateReturnTo` 拒绝 `#`/`%23` 并先按 `?` 截断再 `path.Clean`，防止绕过 `/r/`·`/api/` 禁跳列表；流程临时 Cookie 要求严格唯一（`len == 1`），上游 IdP 不可达统一脱敏返回 `ErrProviderUnavailable`。

---

## 4. 个人账号、多身份防锁死与多设备会话

- **多身份绑定与解绑防锁死**：
  - `BindIdentityToUser` 与 `UnlinkUserIdentity` 均在事务内先锁 `users WHERE id = $1 FOR UPDATE`。
  - 已被他人绑定的 `(issuer, subject)` 一律返回 `409 IDENTITY_ALREADY_BOUND`（严禁跨 `user_id` 并户）；解绑后至少保留 1 种登录身份（即解绑前身份数须 `>= 2`，否则返 `409 LAST_IDENTITY_REQUIRED`）。
  - 绑定新验证邮箱仅在 `users.email == ''` 时回填，不覆盖已有主档信息且不静默兑现邀请；解绑后经 `syncUserEmailAfterUnlink` 检查，若原主档邮箱已无保留身份支撑，自动回退到最早保留的已验证邮箱或清空。
  - **OAuth Link CSRF 防护**：`/link` 将当前 `BindUserID` 签入 HMAC 流程 Cookie，`/callback` 在向外部 IdP 换取令牌前强制复核当前 `ori_session` 与 `BindUserID` 一致。
- **多设备会话治理（`/api/v1/account/sessions*`）**：
  - `sessions` 记录 `user_agent`、`last_ip` 与 `last_seen_at`（距上次超 `5m` 时 best-effort 刷新，**严禁建索引以保 HOT Update**）；设备摘要复用 `click.SummarizeUserAgent`；禁止踢出当前会话（返 `400 CANNOT_REVOKE_CURRENT_SESSION`，引导走 `/logout`）。
  - 个人账号级安全操作不写租户 `audit_logs`，统一输出带 `event: account.*`、脱敏 `target`（`MaskEmail`/`MaskPhone`）与 `request_id` 的结构化 `slog`。

---

## 5. 全登录方式直兑邀请闭环

- **双形态邀请（`orii_` 令牌）**：`invitations` 仅存随机令牌的 SHA-256 `token_hash`（明文仅创建当次返回或随 `invitation.email` 临时流转，邮件任务终态原子剔除 `jobs.payload` 中的 `'token'`）：
  - **指定邮箱邀请**：支持直兑链接、邀请邮件，以及 OIDC/GitHub/Email OTP 登录（`email_verified = true`）自动被动兑现；显式直兑强制校验 `user_identities` 存在匹配的 `email_verified = TRUE` 记录（不信 `users.email` 展示字段）。
  - **无邮箱通用邀请**：兼容 Phone OTP 等任意登录方式，仅限直兑链接加入；已是组织成员时幂等返回 `already_member: true` 且**不消耗该一次性令牌**。
- **防泄漏、防枚举与死锁预防**：`POST /api/v1/invitations/preview` 与 `/accept` 统一经 JSON 请求体传令牌（避免出现在 URL 访问日志与 `Referer` 中）；不存在、撤销、被重邀取代（`superseded_at`）或已被他人兑现统一返回 `404 INVITATION_INVALID`，过期返回 `410 INVITATION_EXPIRED`。`AcceptInvitation` 严格按 **`users FOR UPDATE -> invitations FOR UPDATE`** 加锁，与登录及建组织锁序一致。

---

## 6. 多租户 RLS 隔离边界（17 张受保护表）

所有租户作用域读写必须经 `pgtx.WithTenantTx` / `pgtx.WithTenantReadTx` 在事务内切换受限角色 `SET LOCAL ROLE ori_tenant` 并绑定 `set_config('app.tenant_id', $1, true)`。当前已覆盖全部 **17 张租户数据表**：

`tenants`、`domains`、`links`、`link_clicks_daily`、`tenant_dimension_daily`、`tags`、`link_tags`、`api_keys`、`memberships`、`invitations`、`audit_logs`、`webhooks`、`webhook_deliveries`、`idempotency_keys`、`import_jobs`、`import_job_errors`、`jobs`（登录前与跨租户运维白名单边界见 [ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)）。

---

## 7. 核心源码地图

- **身份模型、RBAC 与 OAuth/短信底座**：[internal/identity/](../../internal/identity)、[internal/identity/oauth/](../../internal/identity/oauth)、[internal/identity/invitejob/](../../internal/identity/invitejob)、[internal/platform/sms/](../../internal/platform/sms)
- **控制面鉴权外壳**：[internal/console/auth.go](../../internal/console/auth.go)、[internal/console/authhandler.go](../../internal/console/authhandler.go)、[internal/console/sandbox.go](../../internal/console/sandbox.go)
- **认证与组织 HTTP 模块**：[internal/identity/identityapi/](../../internal/identity/identityapi)（`oauth.go` / `otp*.go` / `account.go` / `org.go` / `member.go` / `invitation.go` / `apikey.go`）
- **PostgreSQL 仓储实现**：[internal/identity/identitypg/](../../internal/identity/identitypg)（`session.go` / `account.go` / `otp.go` / `org.go` / `tenant.go` / `member.go` / `invitation.go` / `apikey.go`）
