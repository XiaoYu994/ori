# 0036. 全登录方式通用的邀请链接直兑闭环

- 状态：Accepted
- 日期：2026-11-27
- 相关：`0010`, `0018`, `0021`, `0022`, `0023`, `0027`, `0028`, `0029`, `0030`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 令牌格式与持久化 | 新增 `identity.InvitationToken`（`sli_` + 64 位小写 hex）；数据库仅存 32 字节 SHA-256 `invitations.token_hash`（`UNIQUE`），明文只在创建响应出现一次与异步发信期间临时流转 |
| 双形态邀请与可空邮箱 | 放宽 `invitations.email` 为可空：指定邮箱邀请支持「直兑链接 + OIDC/GitHub 登录已验证邮箱自动被动兑现 + 异步邮件」；无邮箱邀请（`email IS NULL`）生成不限邮箱直兑链接，**专供手机号 OTP 或不限身份入口使用**，不入队邮件且绝不触发登录自动被动兑现 |
| 直兑邮箱严格校验 | 接受指定邮箱邀请时，强制查 `user_identities` 中存在一致邮箱且 `email_verified = TRUE`（绝不信任未核实或回落覆盖的 `users.email`）；未验证或邮箱不一致返回 `403` |
| 预览与接受接口形态 | 新增 `POST /api/v1/invitations/preview` 与 `POST /api/v1/invitations/accept`，令牌放 JSON 请求体而非 URL Query，避免一次性明文令牌进入访问日志与 `Referer`，并全路径加 `Cache-Control: no-store` 与 `CrossOriginProtection` |
| 防枚举与幂等语义 | 不存在、格式非法、已撤销、已被取代、他人已兑现或组织已删统一返回 `404 invitation is invalid or unavailable`；仅明确已过期在预览返回 `expired: true`、接受返回 `410 Gone`；当前用户即已兑现人且仍为成员时，预览返回 `already_accepted_by_me: true`、接受返回幂等 `200 already_member: true` |
| 事务锁序与无邮箱防误销 | `AcceptInvitation` 严格按 **`users FOR UPDATE` → `invitations FOR UPDATE`** 加锁（与 `CreateSessionForIdentity` / `CreateOrgForUser` 一致，零死锁）；已是成员接受无邮箱链接时返回 `already_member: true` 且**不消耗该链接**；接受 `owner` 邀请同步校验 `DefaultMaxOwnedOrgs` |
| 异步邮件载荷脱敏 | 指定邮箱邀请由 `InvitationEmailHook` 将一次性 `token` 随 `invitation.email` 任务载荷传递给 worker 拼装 `/invitations/accept?token=...`；`jobs` 进入终态（`Complete`、`Dead` 或 `ReapExpired` 超限转 `dead`）时在 SQL 中原子剔除 `payload - 'token'`，`Retry` 保留以便临时故障重试 |

---

## 背景

在阶段 11（[ADR 0018](0018-users-orgs-and-rbac.md)）和阶段 15（[ADR 0027](0027-webhooks-and-async-invitation-email.md)）落地后，`invitations` 表将 `email` 设为 `NOT NULL`，且仅在 OIDC / GitHub 登录回调携带 `email_verified = true` 时按邮箱自动兑现成员身份。这一设计留下三个实际断点：

1. **手机号 OTP 用户无法加入既有组织**：阶段 16 引入的 Phone OTP 登录插件（[ADR 0030](0030-phone-otp-and-vertical-console-assembly.md)）生成 `(issuer="urn:shortlink:phone", email="", email_verified=false)` 的账号，既不能在创建邀请时登记，也无法在登录后被动兑现，只能自己新建空组织。
2. **已登录老用户必须退出重登或盲等邮件**：用户已有活跃会话时打开登录入口不会触发 OAuth 回调，原有控制台只能复制通用 `/login` 入口并提示“用受邀邮箱登录”。
3. **邀请邮件缺直达链接**：邮件正文只能引导到 `/login`，无法把用户精准带回待接受的组织邀请上下文。

---

## 决策

### 1. 数据模型与部分索引调整（迁移 020）

- **令牌格式**：沿用 `identity.TokenFormat` 体系新增 `InvitationToken`（前缀 `sli_`，32 字节 `crypto/rand` + 64 位小写 hex），通过 `HashToken` 存 32 字节 SHA-256 到 `invitations.token_hash BYTEA`。
- **可空邮箱与互斥/兜底约束**：
  - `invitations.email` 改为可空；非空时仍要求为去空白小写邮箱（拒绝空串 `''`），空值代表「无邮箱直兑链接邀请」。
  - `ck_invitations_token_hash_length` 约束 `token_hash IS NULL OR octet_length(token_hash) = 32`；`uq_invitations_token_hash` 保证哈希全库唯一。
  - `ck_invitations_redeem_target` 要求 `email IS NOT NULL OR token_hash IS NOT NULL`，防止出现既无邮箱又无令牌的不可兑现死行。
- **部分索引显式隔离无邮箱行**：
  - 重建 `uq_invitations_pending_tenant_email` 与 `idx_invitations_pending_email`，在 `WHERE` 条件中补充 `email IS NOT NULL`（零 `OR`）：同租户下允许同时存在多条无邮箱直兑链接，同时保证指定邮箱邀请在同租户仍唯一待兑现，且登录回调按已验证邮箱查询时完全忽略无邮箱行。

### 2. 双形态邀请、保留被动兑现与跨租户边界

- **指定邮箱邀请**：
  - 既可通过直兑链接显式确认加入，也保留 `CreateSessionForIdentity` 在 OIDC/GitHub 登录且 `email_verified = true` 时自动被动兑现的兼容能力。
  - 显式直兑时严格核对 `EXISTS (SELECT 1 FROM user_identities WHERE user_id = $1 AND email = $2 AND email_verified = TRUE)`，不读取 `users.email`（因为未验证的登录声明也可能同步进 `users.email`），防止未验证身份冒领组织邀请。
- **无邮箱直兑链接邀请**：
  - `POST /api/v1/invitations` 请求体 `email` 可省略或传空串；`console member invite` 命令行 `--email` 变为可选。
  - 任何已登录用户（包括手机号 OTP、OIDC、GitHub）均可凭该一次性直兑链接加入组织，用后即失效；未填邮箱时不入队 `invitation.email`。
- **跨租户点查边界（与 RLS 协同）**：
  - `CreateInvitation`、`ListInvitations`、`RevokeInvitation` 仍经 `withTenantTx` / `withTenantReadTx`（受 `shortlink_tenant` RLS 保护，[ADR 0028](0028-postgres-rls-tenant-isolation.md)）。
  - `PreviewInvitation` 与 `AcceptInvitation` 需要在未知 `tenant_id` 前提下按 `token_hash` 全局唯一定位邀请并校验 `user_identities` / `memberships`，经 `s.db` 入口点查（与 `Authenticate`、`CreateSessionForIdentity` 属于同一类跨租户准入路径）；事务内立即写同组织 `audit_logs` 且要求完整 `audit.UserMeta`（`fail-closed`）。

### 3. 预览与接受 HTTP 契约（POST Body + 防枚举）

- **使用 `POST` JSON 请求体传令牌**：
  - `POST /api/v1/invitations/preview` 与 `POST /api/v1/invitations/accept` 均通过请求体 `{"token":"sli_..."}` 传递令牌，避免 `GET /invitations/preview?token=...` 将一次性明文令牌写入服务端 HTTP 访问日志、代理日志或浏览器缓存；两者均受 `IPRateLimit`、`CrossOriginProtection` 与 `Cache-Control: no-store` 保护，且免传 `X-Org-ID`。
  - 后端入口先做 `identity.InvitationToken.Valid(token)` 静态格式校验，非法格式直接返回 `404`，零数据库查询开销。
- **防枚举统一语义**：
  - 令牌不存在、格式非法、已撤销（`revoked_at`）、重邀被取代（`superseded_at`）、被他人兑现、或所属组织已不存在，一律统一返回 `404 {"error":"invitation is invalid or unavailable"}`，不泄漏内部状态差异。
  - 预览接口匿名与已登录双态通用：不暴露 `invitations.id`、完整邮箱或组织成员信息，只返回组织名称（未接受时不返回 `organization_id`）、目标角色、`requires_email`、`masked_email`（脱敏如 `a***e@example.com`）、`expires_at`、`expired`。
  - 当携带唯一合法 `sl_session` 且当前用户正是该邀请的 `accepted_by` 并仍是该组织成员时，预览返回 `already_accepted_by_me: true` 及 `organization_id`（与当前真实角色），让受邀人经 OIDC 登录被动兑现后按 `return_to=/invitations/accept?token=...` 回跳时看到“你已加入该组织”并一键进入工作台，而不是报错 404；若该用户后续被管理员移出组织，则不再触发此分支（统一返回 404）。
- **接受接口状态码与身份边界**：
  - `POST /api/v1/invitations/accept` 只接受唯一有效的 `sl_session` Cookie，拒绝 `Authorization: Bearer slk_...` 机器密钥（返回 `401`），校验 `CrossOriginProtection`。
  - 已过期返回 `410 {"error":"invitation has expired"}`；指定邮箱与当前账号已验证邮箱不匹配返回 `403 {"error":"invitation email does not match your verified account email"}`；接受 `owner` 邀请触发 `DefaultMaxOwnedOrgs`（10 个）上限返回 `409 {"error":"organization limit exceeded"}`；其余失效态返回 `404`。

### 4. 并发锁序、已是成员语义与任务载荷令牌清理

- **统一锁序杜绝死锁**：`AcceptInvitation` 事务内严格先锁 `users WHERE id = $1 FOR UPDATE`，再锁 `invitations i JOIN tenants t ON t.id = i.tenant_id WHERE i.token_hash = $1 FOR UPDATE OF i`。与 `CreateSessionForIdentity`（先 `user_identities` / `users` 后 `invitations FOR UPDATE`）及 `CreateOrgForUser`（先 `users FOR UPDATE` 后统计 `memberships`）保持相同偏序。
- **已是成员（`already_member`）分流**：
  - **指定邮箱邀请**：目标用户本就是该组织成员时，保持原有成员角色不降级，同时标记该专属邮箱邀请为已兑现并写审计日志（`already_member: true`），避免该待兑现邀请永久挂起阻塞后续重邀。
  - **无邮箱直兑链接**：当前用户已是成员时返回幂等成功（`already_member: true` 与原有真实角色）且**不消耗该一次性链接**、不写冗余兑现审计，防止管理员误点自己发出的通用链接导致链接提前作废。
- **异步邮件传递与终态清除 `token`**：
  - `InvitationEmailHook` 仅在 `e.Invitation.Email != ""` 时入队 `invitation.email`，并在 `payload` 中写入 `{"invitation_id":..., "token":"sli_..."}`；若 `console.public_url` 非空，`worker` 拼装直兑链接 `{public_url}/invitations/accept?token={token}` 发送邮件，否则降级文案。
  - 为遵守「明文令牌不在队列长久留存」的原则，`postgres.Store` 在 `completeJobSQL`、`deadJobSQL` 以及 `reapExpiredJobsSQL`（尝试耗尽转 `dead` 分支）中对 `kind = 'invitation.email'` 原子执行 `payload = payload - 'token'`；`retryJobSQL` 保留 `token` 以支撑临时 SMTP 故障退避重试；同时 `shortlink_tenant` 角色本身无权读取 `jobs.payload`。

---

## 不做什么

1. **不做可重复使用的多人共享邀请码**：每条有效直兑链接仍严格对应 1 个组织席位（1-use），需要邀请多人时管理员发起多条无邮箱链接即可，避免“无限次链接泄漏后难以精确追溯与吊销”的权限风险。
2. **不做邮箱不匹配时强行确认放行开关**：指定邮箱邀请严格要求 `user_identities.email_verified = TRUE` 匹配；手机号 OTP 或无邮箱场景显式选用无邮箱直兑链接，语义清晰无越权灰区。
3. **不做按邮箱自动合并账号**：若用户先用手机号登录并需要关联公司 SSO 邮箱，留待后续闭环 A2（个人账号多身份主动绑定）解决，不在直兑链路中隐式合并不同 `(issuer, subject)`。
4. **不提供创建后再次查看明文直兑链接的接口**：`invitations` 主表只存 `token_hash`，明文 `invite_token` 仅在 `POST /api/v1/invitations`（及 `console member invite`）返回一次；链接遗失时撤销重发即可（同 `api_keys` 与 `webhooks` 密钥模型）。

---

## 怎么验证

1. **数据库与存储集成测试（`internal/postgres`）**：
   - 验证 `migrations/020` 的 `up -> down -> up` 可逆性、空邮箱/半截约束及两张部分索引对无邮箱行的排除；
   - 覆盖无邮箱直兑、指定邮箱直兑、Phone OTP 用户接受无邮箱成功与被指定邮箱拒绝、未验证邮箱拒绝、错误邮箱拒绝、过期/撤销/取代/不存在/他人已用/被移出后重用、`already_member` 双分支、`owner` 组织上限、多用户并发抢兑同一链接仅 1 人成功、以及 OIDC 登录与链接直兑并发零死锁；
   - 在合成数据上执行 `EXPLAIN (ANALYZE, BUFFERS)` 断言按 `token_hash` 点查走 `uq_invitations_token_hash` 且按邮箱被动兑现走 `idx_invitations_pending_email`；
   - 验证无邮箱邀请入队 0 条邮件任务，指定邮箱邀请入队含 `token`，且任务经 `Retry` 保留 `token`、进入 `Complete` / `Dead` / `ReapExpired`→`dead` 后 `jobs.payload` 均已清除 `token`。
2. **HTTP 契约、Worker、CLI 与端到端测试**：
   - `internal/console` 与 `internal/postgres/auth_seam_test.go` 覆盖 `handleCreate`、`handlePreview`、`handleAccept` 全部状态码与非法 token 零查库断言，并跑通 Phone OTP + 邀请链接直兑、OIDC `return_to` 回跳自动已加入提示；
   - `internal/mailer` 与 `cmd/console` 覆盖带直兑链接的邮件内容、CLI 可选 `--email` 输出 `invite_token`。
3. **前端与全栈验收**：
   - `web/` 使用 Vitest + Testing Library 覆盖双模式邀请创建弹窗、邀请列表无邮箱兼容展示、以及 `/invitations/accept` 全部状态与登出换号流；
   - 运行 `make web-check` 与 `make selfcheck`（含 `scripts/smoke.sh` 校验邮件内直兑链接、`jobs.payload` 脱敏及 Phone OTP 直兑闭环）全部通过。

---

## 后果

- **收益**：彻底打通 OIDC、GitHub、手机号 OTP 以及已登录老用户的组织加入闭环，消灭“手机号用户无法受邀”的业务断点，并从设计源头隔离一次性格令牌与长生命周期队列载荷的泄漏面。
- **代价**：旧版 `POST /api/v1/invitations`（与 CLI `member invite`）的管理员在创建失败或丢失未发送链接时，无法从列表二次取回明文直兑链接，需撤销后重发（与 `api_keys`、`webhooks` 一致，符合最小持久暴露面原则）。
