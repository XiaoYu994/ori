<!-- last-reviewed: 2026-12-07 -->

# 认证、多身份、组织 RBAC 与租户隔离域

本域覆盖双轨凭证鉴权、可插拔登录与绑定、多身份防锁死、多设备会话治理、组织/成员/RBAC/API Key/邀请链接直兑，以及 PostgreSQL RLS 隔离边界。详细接口契约以 [api/openapi.yaml](../../api/openapi.yaml) 为准，表结构以 [migrations/](../../migrations) 为准。

- 关联核心 ADR：[ADR 0001](../adr/0001-modular-monolith-and-package-boundaries.md)（三进程隔离、统一身份与可插拔扩展点）、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)（PostgreSQL RLS）

## 1. 双轨鉴权与安全边界（`console`）

管理 API 对两种凭证做优先级互斥处理，最终都构造统一的 `identity.Principal` 放进请求 `context`：

- **API Key（`Authorization: Bearer orik_...`）**：
  - 只要请求携带 `Authorization` 头，就只走 API Key 鉴权且**绝不回退到会话 Cookie**；`X-Org-ID` 与 `ori_session` 一律忽略，不受 CSRF 检查约束。
  - `orik_` + 64 位小写 hex，库内只存 SHA-256 哈希，支持过期与吊销；权限严格受限于签发 `scopes`（仅允许 `links:read`、`links:write`、`stats:read`），**永久禁止**访问组织成员、邀请、API Key 管理、审计日志、Webhook 与个人账号接口（即使未来扩展策略引擎，相关 handler 仍显式校验 `ActorKind == identity.ActorUser`）。
- **浏览器会话（`ori_session` HttpOnly Cookie）**：
  - Cookie 设 `Path=/api/`、`HttpOnly`、`SameSite=Lax`（跨站顶层 OAuth 回调必须）、`Secure` 由 `console.public_url` 是否 `https://` 自动推导；出现多个同名 `ori_session` Cookie 一律返回 `401`。
  - 所有经过会话认证的响应强制加 `Cache-Control: no-store`；所有非安全方法（`POST`/`PATCH`/`DELETE`）经标准库 `http.CrossOriginProtection` 防 CSRF（跨站返回 `403 CSRF_REJECTED`）。
  - 租户作用域路由额外要求合法 `X-Org-ID`（缺失/非法 `400 INVALID_ORG_HEADER`；非成员或组织不存在统一返回 `404 ORG_NOT_FOUND` 防枚举）；每次请求实时查库确认会话未登出与当前组织角色，确保踢人、改角色、移出组织后**下一请求立刻生效**。用户级接口（`/api/v1/me`、`/api/v1/account/*`、`POST /api/v1/orgs`、`POST /api/v1/invitations/accept`）不要求 `X-Org-ID`。

## 2. 组织模型、RBAC 与自助闭环

- **组织即租户与完整生命周期**：
  - 用户与组织（`tenants`）通过 `memberships(user_id, tenant_id, role)` 建立多对多关系；用户自助通过 `POST /api/v1/orgs` 建组织时在事务内对 `users` 加 `FOR UPDATE` 行锁，限制单用户最多作为 `owner` 创建 `10` 个活跃组织（`identity.DefaultMaxOwnedOrgs`，由 `identityapi` 与 `identitypg` 共用，统计时自动忽略已软删组织 `tenants.deleted_at IS NOT NULL`）。
  - **组织重命名（`PATCH /api/v1/org`）**：仅 `owner` 可重命名活跃组织并写入 `org.update` 审计；名称未变时幂等返回。
  - **成员主动退出（`POST /api/v1/org/leave`）**：按 `tenants FOR SHARE → memberships ORDER BY user_id FOR UPDATE` 加锁校验；若调用者是组织唯一 `owner` 则拒绝并返回 `409 LAST_OWNER_REQUIRED`，否则移出成员并记录 `member.leave` 审计。
  - **组织解散软删（`DELETE /api/v1/org`）**：仅 `owner` 可触发且需在请求体精确输入 `confirm_name` 匹配当前组织名（不匹配返回 `400`）；当服务挂载 `WithProtectedOrgExternalIDs`（如 `DEMO_MODE=true` 保护内置 `demo:team`/`demo:personal`）时，尝试解散受保护演示组织会返回 `403`（不影响新建测试组织的解散体验）；`identitypg.DeleteOrg` 仅直接维护身份域表（设置 `tenants.deleted_at = now()`，见 [031_org_lifecycle_soft_delete.up.sql](../../migrations/031_org_lifecycle_soft_delete.up.sql)，吊销有效 API Key、撤销待兑现邀请、记录 `org.delete` 审计并入队 `tenant.purge`），同事务经 `pgtx.TxHook` 派发 `tenant.DeletedEvent`（驱动 `linkpg.TenantDeleteHook` 软删域名与未封禁活跃短链、`webhook.TenantDeleteHook` 停用订阅），事务提交后通过 `tenant.OnAfterCommit` 异步动作统一失效受影响短码与自定义域名缓存（回滚则零缓存副作用）；随后由 `cmd/console/worker.go` 按子表到父表拓扑顺序装配的有序步骤表 `TenantPurgeStep`（`identity` → `webhooks` → `bulk_import` → `links` → `idempotency`）分批物理回收外围控制面关联行（保留审计日志与软删短链待保留期清理）；已软删组织禁止鉴权、邀请与一切新写入。
  - **租户权益与配额策略快照（`tenant.Entitlements`）**：各组织默认月度短链配额、自定义域名、标签、Webhook 订阅及批量导入并发/行数上限统一收口于 `tenant.DefaultEntitlements()` / `Tenant.Entitlements()` 并由 `linkapi`/`linkpg`/`webhook`/`bulkimport` 直接消费，消除跨包重复常量并为后续套餐订阅演进提供单一事实来源。
- **固定角色权限矩阵（`identity.MapAuthorizer`）**：
  - `viewer`：`links:read`、`stats:read`、`members:read`
  - `member`：`viewer` 全部 + `links:write`
  - `admin` / `owner`：`member` 全部 + `members:write`、`apikeys:read`/`write`、`audit:read`、`webhooks:read`/`write`、`domains:write`（`domains:write` 刻意排除出 API Key 作用域，仅浏览器会话可用）
  - 资源级越权保护：`admin` 不可修改或移出 `owner`，也不可邀请或撤销 `owner` 邀请；组织内**最后一名 `owner` 不允许降级或自移**（防无主组织）。
- **密钥元数据**：`api_keys` 记录 `name`、`scopes`、`created_by` 与节流更新的 `last_used_at`（不建索引以保 HOT Update）；明文仅在签发当次返回。

## 3. 可插拔登录与统一 OTP 挑战（`AuthMethod` + `IdentityBinder`）

- **两层插件接口**（`internal/console`）：
  - `AuthMethod` + `SessionIssuer` + `IdentityBinder`：覆盖跳转型（`OAuthAuthMethod`，承接 OIDC PKCE 与 GitHub OAuth 2.0，路由 `/api/v1/auth/{id}/login`·`callback`·`link`；`ValidateReturnTo` 拒绝 `#`/`%23` 并仅按 `?` 截断路径再做 `path.Clean`，杜绝 `#` + `..` 绕过 `/r/`·`/api/` 禁止跳转列表；流程 Cookie 要求严格唯一 `len == 1`，上游不可达错误统一脱敏返还 `ErrProviderUnavailable`）、交互校验型（`PhoneOTPAuthMethod` 与 `EmailOTPAuthMethod`，路由 `/api/v1/auth/{id}/send-code`·`verify`·`bind`）以及显式受控演示插件 `DemoAuthMethod`（`console.auth.demo.enabled` / `DEMO_MODE=true`，严格默认关闭且在 `ORI_ENV=production` 下除非显式设置 `ALLOW_DEMO_IN_PRODUCTION=true` 否则启动直接拒绝；开启时在 `/api/v1/capabilities` 暴露 `auth.demo: true` 与角色摘要，并挂载 `POST /api/v1/auth/demo/login` 为预设演示账号签发标准 `ori_session` 会话 Cookie）。
  - 所有已启用插件与特性由 `GET /api/v1/capabilities` 单一事实来源暴露，前端零硬编码登录按钮。
- **账号合并边界（安全红线）**：
  - 外部身份默认严格按 `(issuer, subject)` 隔离，**OIDC 与 GitHub 即使同邮箱也绝不自动合并**；
  - 仅 `EmailOTP`（`urn:ori:email`，核验即证实收件箱控制权）允许在首次登录时沿部分索引 `idx_user_identities_verified_email` 向上挂载到平台内已有且 `email_verified = TRUE` 的最早 `user_id`；对 `email_verified = FALSE` 记录拒绝合并。
- **统一 `otp_challenges (channel, target)` 状态机**：
  - 通道 `phone`（严格 E.164 `^\+[1-9][0-9]{6,14}$`，`internal/platform/sms` 支持 `webhook` / `log`）与 `email`（`identity.NormalizeEmail` 小写去空白并收紧至 RFC 5321 上限 `254` 字节对齐 `maxSubjectBytes=255`，超限在入口即返 `400 INVALID_EMAIL` 零落库副作用；复用顶层 `smtp` 或 `log`，由 `console.auth.email_otp.provider` 显式开启，不从 `smtp.host` 隐式激活）。
  - 挑战表存随机盐 + 纳入 `channel` 隔离的 `HMAC-SHA256` 摘要；发码前以 `pg_advisory_xact_lock` 串行化同目标，校验冷却（`60s`）与小时上限（`5` 次，超限返回 `429` + `Retry-After`）；**事务外同步发信**，若明确未发出且连接未断开则物理删除释放额度，若遇客户端断连或发信超时（含 SMTP 建连后 `context.DeadlineExceeded` / `os.ErrDeadlineExceeded` / `net.Error.Timeout()`，送达未知）则仅标 `invalidated_at` 阻断核验、保留冷却/小时额度计数防刷并返回 `504 REQUEST_TIMEOUT`；核验时 `FOR UPDATE` 锁唯一活跃挑战、`hmac.Equal` 常量时间比对、错试达 `5` 次立即作废。`otp.cleanup` 定期清理过期挑战（固定保留 `24h`）。

## 4. 个人账号设置、多身份绑定与多设备会话

- **多身份绑定 / 解绑防锁死**：
  - `BindIdentityToUser` 与 `UnlinkUserIdentity` 都在事务内先锁 `users WHERE id = $1 FOR UPDATE`；
  - 已占用归属他人 `(issuer, subject)` 一律返回 `409 IDENTITY_ALREADY_BOUND`（**绝不跨 `user_id` 静默并户**）；解绑强制校验剩余身份数 `>= 2`（否则返回 `409 LAST_IDENTITY_REQUIRED`）；新绑定已验证邮箱仅在 `users.email == ''` 时回填主档空邮箱，不覆写用户自定昵称/已有邮箱，也不在绑定时静默兑现邀请；解绑时会通过 `syncUserEmailAfterUnlink` 检查主档邮箱：若被解绑身份正是当前 `users.email` 来源且无其他已验证同邮箱身份，或剩余身份已完全不包含该邮箱，则自动回退到最早保留的已验证邮箱或清空，避免 `users.email` 长期残留失效邮箱。
  - **OAuth Link CSRF 防护**：`/api/v1/auth/{id}/link` 将 `BindUserID` 签入 HMAC 流程 Cookie，`/callback` 在向外部 IdP 兑换授权码前必重新核验当前 `ori_session` 与 `BindUserID` 一致，否则中止并跳回错误提示。
- **多设备会话（`/api/v1/account/sessions*`）**：
  - `sessions` 记录无索引的 `user_agent`、`last_ip`、`last_seen_at`（鉴权读取仅在距上次超过 `5m` 时 best-effort 刷新，**严禁建索引以保 HOT Update**）；设备摘要直接复用 `click.SummarizeUserAgent`；拒绝踢出当前设备（`400 CANNOT_REVOKE_CURRENT_SESSION`，引导走 `/logout`）。
  - 用户级安全操作不写入强租户 `audit_logs`，改为输出带 `event: account.*`、`user_id`、`session_id`、脱敏 `target`（`MaskEmail`/`MaskPhone`）与 `request_id` 的结构化 `slog`。

## 5. 全登录方式直兑邀请闭环

- **双形态邀请**：`invitations` 允许 `email` 为空，新增 `orii_` 随机令牌的 SHA-256 `token_hash`（明文仅创建当次返回或随 `invitation.email` 邮件临时流转，任务进入终态时从 `jobs.payload` 原子剔除 `'token'`）。
  - 指定邮箱邀请：支持 `/invitations/accept` 直兑、异步直兑邮件、以及 OIDC/GitHub/Email OTP 登录携带 `email_verified = true` 自动被动兑现；显式直兑强制校验 `user_identities` 存在一致的 `email_verified = TRUE`（不看 `users.email`）。
  - 无邮箱邀请：不限登录方式（专通 Phone OTP），只能经直兑链接加入；已是成员时返回幂等 `already_member: true` 且**不消耗该一次性链接**。
- **防枚举与锁序**：`POST /api/v1/invitations/preview` 与 `/accept` 用 JSON 请求体传令牌（避免进访问日志与 `Referer`）；不存在/非法/撤销/重邀取代（`superseded_at`）/他人已兑现统一返回 `404 INVITATION_INVALID`；已过期在接受时返回 `410 INVITATION_EXPIRED`。`AcceptInvitation` 统一按 `users FOR UPDATE → invitations FOR UPDATE` 加锁，与登录建会话、建组织偏序一致零死锁。

## 6. 多租户 RLS 边界（17 张受保护表）

所有租户作用域读写必须走 `withTenantTx` / `withTenantReadTx`（事务内 `SET LOCAL ROLE ori_tenant` + `set_config('app.tenant_id', $1, true)`），目前已覆盖全部 **17 张业务与计费外围表**：`tenants`、`domains`、`links`、`link_clicks_daily`、`tenant_dimension_daily`、`tags`、`link_tags`、`api_keys`、`memberships`、`invitations`、`audit_logs`、`webhooks`、`webhook_deliveries`、`idempotency_keys`、`import_jobs`、`import_job_errors`、`jobs`（另登录前/跨租户白名单路径见 [ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)）。

## 7. 关键源码

- 领域与凭据：[internal/identity/](../../internal/identity)、[internal/identity/oauth/](../../internal/identity/oauth)、[internal/identity/invitejob/](../../internal/identity/invitejob)、[internal/platform/sms/](../../internal/platform/sms)
- 控制面与存储：[internal/console/auth.go](../../internal/console/auth.go)、[internal/console/authhandler.go](../../internal/console/authhandler.go)、[internal/identity/identityapi/](../../internal/identity/identityapi)（`oauth.go` / `account.go` / `invitation.go` / `member.go` / `org.go` / `apikey.go` / `otp*.go`）、[internal/identity/identitypg/](../../internal/identity/identitypg)（`session.go` / `account.go` / `invitation.go` / `otp.go` / `apikey.go` / `member.go` / `org.go` / `tenant.go`）
