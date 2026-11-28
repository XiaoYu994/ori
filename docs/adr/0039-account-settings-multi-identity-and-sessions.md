# 0039. 个人账号设置、多身份绑定/解绑防锁死与多设备会话治理（闭环 A2）

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0010`, `0018`, `0021`, `0022`, `0024`, `0029`, `0030`, `0036`, `0037`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 用户级入口与模块装配 | 新增用户级控制台页面 `/settings/account` 与后端模块 `console.ModuleAccount`（`PATCH /api/v1/account/profile`、`/api/v1/account/identities*`、`/api/v1/account/sessions*`），复用 `requireSession`（不要求 `X-Org-ID`），未加入组织的纯登录用户也可从引导页直接进入 |
| 插件化身份绑定（`IdentityBinder`） | 扩展 `AuthToolkit` 与 `AuthMethodDescriptor`：OAuth/OIDC 新增 `POST /api/v1/auth/{id}/link`（HMAC 流程 Cookie 写入 `BindUserID` 并在回调交换授权码前重校验 `sl_session` 防 Link CSRF）；Email/Phone OTP 复用发码通道并新增 `POST /api/v1/auth/{id}/bind`。`(issuer, subject)` 冲突一律返回 `409 Conflict` 拒绝合并 |
| 解绑防锁死并发不变量 | `UnlinkUserIdentity` 与 `BindIdentityToUser` 在同一非租户事务内先对父行 `users` 执行 `SELECT ... FOR UPDATE`，强制校验剩余身份数 ≥ 2 才允许删除，彻底消除并发解绑最后登录方式的竞态 |
| 会话活跃元数据与 HOT Update | 迁移 `023` 为 `sessions` 新增 `user_agent`、`last_ip`、`last_seen_at`；沿用 `api_keys.last_used_at`（[ADR 0021](0021-tenant-self-service-and-web-console.md)）设计：**严禁给 `last_seen_at` 建索引**，认证读取时仅在 `last_seen_at < now() - interval '5 minutes'` 窗口到期时 best-effort 刷新，最大程度保留 PostgreSQL HOT Update |
| 设备踢出与安全事件日志 | `DELETE /api/v1/account/sessions/{id}` 拒绝踢出当前设备（返回 `400` 引导走 `/auth/logout`），另提供 `DELETE /api/v1/account/sessions` 一键下线其他设备；账号敏感变更记入结构化安全 `slog` 日志，不破坏 `audit_logs` 的强租户 RLS 边界 |

---

## 背景

1. **多身份已有表结构但缺少自助治理闭环**：平台自 [ADR 0018](0018-users-orgs-and-rbac.md) 起便按 `users 1:N user_identities` 设计模型，但此前只有 `EmailOTPAuthMethod` 能在已验证邮箱命中时自动挂载同一 `user_id`（[ADR 0037](0037-email-otp-and-unified-otp-challenges.md)）。以 OIDC、GitHub 或手机号登录的用户无法在登录后手动绑定第二种或第三种登录凭据，也无法解绑不再使用的旧外部身份。
2. **并发解绑自我锁死风险**：若只靠“先查计数再删除”，两个并发的解绑请求可能同时看到 `count = 2` 并各自删掉 1 条，最终让账号彻底失去所有 `user_identities` 而永久无法登录。
3. **缺少多设备会话可观测与紧急下线手段**：`sessions` 此前只有 `created_at` 与 `expires_at`，用户既不知道自己有哪些活跃登录设备，也无法在不清除本机登录态的情况下单独踢掉公用电脑或旧手机的会话。
4. **频繁刷新活跃时间与 HOT Update 冲突**：若每次请求都无节制更新 `sessions.last_seen_at`，或者给 `last_seen_at` 建了 B-Tree 索引，会让原本可由 PostgreSQL Heap-Only Tuple（HOT）就地复用的行更新退化为“每次全索引插新指针”，在管理台轮询下制造不必要的 WAL 与真空（VACUUM）膨胀。

---

## 决策

### 1. 数据模型扩展与 HOT Update 保护（迁移 023）

- 迁移 `023_session_metadata` 为 `sessions` 新增三列（`SET lock_timeout = '3s'`）：
  - `user_agent TEXT NOT NULL DEFAULT ''`（`CHECK (octet_length(user_agent) <= 512)`）
  - `last_ip TEXT NOT NULL DEFAULT ''`（`CHECK (octet_length(last_ip) <= 64)`）
  - `last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now()`
- **严禁在 `last_seen_at`、`last_ip`、`user_agent` 上创建任何索引**：活跃会话列表 `ListUserSessions` 按 `user_id = $1 AND revoked_at IS NULL AND expires_at > now() ORDER BY id DESC LIMIT 100` 走既有 `idx_sessions_user_id (user_id, id)` 反向索引扫描并限制最多 100 条活跃会话，在应用/handler 层再将当前设备置顶并按 `last_seen_at DESC` 排布。
- **5 分钟节流与请求元信息透传**：
  - `httpx.ClientIPFrom(ctx)` 与 `r.UserAgent()` 经 `identity.WithSessionMeta` 注入请求上下文，`CreateSessionForIdentity` 在建会话时规范化写入初始 `user_agent` 与 `last_ip`（非法 UTF-8/控制字符裁剪、非法 IP 置空）。
  - `AuthenticateSessionForOrg` 与 `GetSessionInfo` 在单次 SQL 中顺带计算 `(s.last_seen_at < now() - interval '5 minutes') AS needs_touch`；仅当 `needs_touch = true` 时执行 `UPDATE sessions SET last_seen_at = now(), ... WHERE id = $1 AND revoked_at IS NULL AND last_seen_at < now() - interval '5 minutes'`（best-effort，更新失败不阻断已鉴权请求）。

### 2. 多身份绑定与解绑防锁死（事务级并发安全）

- **统一绑定归属与冲突策略**：
  - `BindIdentityToUser(ctx, userID, extID)` 在事务内先 `SELECT id FROM users WHERE id = $1 FOR UPDATE` 确认主档存在，随后尝试 `INSERT INTO user_identities ... ON CONFLICT (issuer, subject) DO NOTHING RETURNING ...`；
  - 若触发 `(issuer, subject)` 唯一约束冲突，再按 `(issuer, subject)` 查询当前归属 `ownerID`：若 `ownerID != userID` 返回 `identity.ErrIdentityAlreadyBound`（HTTP `409 Conflict`），绝不跨用户静默合并或盗用组织权限；若 `ownerID == userID` 视为幂等成功（`AlreadyBound: true`）；
  - 当新绑定身份自带 `EmailVerified = true` 的非空邮箱时，仅执行 `UPDATE users SET email = $1 WHERE id = $2 AND email = ''` 回填空白主档邮箱（例如最初仅手机号注册的账号补绑邮箱 OTP 后获得展示邮箱），**不覆写已有邮箱，也不在绑定时静默兑现组织邀请**（邀请兑现仍显式经由登录回调或 [ADR 0036](0036-direct-invitation-links.md) 的 `/invitations/accept` 完成）。
- **解绑至少保留 1 种身份**：
  - `UnlinkUserIdentity(ctx, userID, identityID)` 在事务内同样先执行 `SELECT id FROM users WHERE id = $1 FOR UPDATE` 锁定父行，串行化同一用户的一切并发解绑/绑定；
  - 查询当前用户全部 `user_identities`（`WHERE user_id = $1 ORDER BY id ASC`）：目标 `identityID` 不在其中返回 `identity.ErrIdentityNotFound`（HTTP `404`）；总数 `<= 1` 返回 `identity.ErrLastIdentity`（HTTP `409`）；确认剩余 ≥ 2 后执行 `DELETE FROM user_identities WHERE id = $1 AND user_id = $2`。

### 3. AuthMethod 绑定扩展与防 Link CSRF

- `AuthToolkit` 增加 `Sessions SessionManager` 与 `Binder IdentityBinder`；`AuthMethodDescriptor` 新增 `link_url`（redirect 型）与 `bind_url`（OTP 型）。当服务端未同时装配 `Sessions` 与 `IdentityBinder` 时，不注册 `/link` 与 `/bind` 路由，`/api/v1/capabilities` 也不下发这两个字段，保证能力发现为单一事实来源（[ADR 0029](0029-modular-feature-plugins.md)）。
- **OAuth / OIDC 绑定防 Link CSRF 闭环**：
  - 发起端点改为受 CSRF 保护的 `POST /api/v1/auth/{id}/link`（经 `requireSession(writeAction: true)` 校验 `CrossOriginProtection` 与唯一 `sl_session` Cookie），把 `BindUserID = info.User.ID`、`ReturnTo = "/settings/account"` 签入 HMAC flow cookie，返回 `200 {"authorize_url": ...}` 给前端跳转；
  - 在 `/api/v1/auth/{id}/callback` 收到回调且 flow cookie 的 `BindUserID > 0` 时，**在向外部 IdP 兑换授权码 `Exchange` 之前**再次读取当前请求 `sl_session` 调用 `GetSessionInfo` 校验 `info.User.ID == flow.BindUserID`。若已登出、Cookie 丢失或被切换成他人账号（Link CSRF），立即中止流程并带错误参数跳回 `/settings/account?bind_status=error&bind_error=session_mismatch&provider={id}`。
- **Email / Phone OTP 绑定闭环**：
  - 复用既有 `POST /api/v1/auth/{id}/send-code` 发码防刷链路（`otp_challenges`）；
  - 核验提交调用受 `requireSession(writeAction: true)` 保护的 `POST /api/v1/auth/{id}/bind`，先验证 `VerifyOTPChallenge`，通过后再执行 `BindIdentityToUser`。

### 4. 会话治理边界与个人资料编辑

- **设备识别统一复用**：复用 `internal/click` 的 `uaParser` 与浏览器/OS/设备归类能力对外提供只读 `click.SummarizeUserAgent(rawUA)`，在 `/api/v1/account/sessions` 输出 `device` / `os` / `browser`，不额外引入第二套 UA 解析实现。
- **禁止踢出当前设备**：`identity.SessionInfo` 增补 `SessionID int64`，用于精确标识当前设备及执行 `RevokeOtherUserSessions`（`id <> current_session_id`）。`DELETE /api/v1/account/sessions/{id}` 遇到 `id == info.SessionID` 时在 handler 层直接返回 `400`（`"cannot revoke current session; use logout instead"`），避免与 `/api/v1/auth/logout`（清 Cookie 语义）混淆或导致前后端状态撕裂。
- **个人昵称编辑与主档不覆写不变量**：`PATCH /api/v1/account/profile` 校验去空白、非空、≤ 100 字节、无控制字符的 `name` 后更新 `users.name`。同时收敛登录主链路的 `updateUserProfileSQL` 为“仅当主档列为空时补全（`email = '' AND $1 <> ''` / `name = '' AND $2 <> ''`）”，与 `BindIdentityToUser` 的空邮箱回填语义一致；用户改名或绑定多身份切换登录（例如再次用 OIDC 或手机号登录）时，绝不覆盖用户主动编辑的主档昵称或已有主档邮箱（各外部凭据自身的最新邮箱仍在 `user_identities` 行内独立刷新）。
- **结构化安全日志**：资料变更、身份绑定/冲突/解绑、会话单踢/全清均在 handler 输出包含 `event`、`user_id`、`session_id`、`provider`、`target`（邮箱/手机经 `identity.MaskEmail` / `identity.MaskPhone` 脱敏）、`client_ip` 与 `request_id` 的结构化 `slog` 事件。

---

## 不做什么

1. **绝不自动合并分属两个不同 `user_id` 的账号**：无论是 OAuth 还是 OTP，在已登录态绑定到已被其他 `user_id` 占用的 `(issuer, subject)` 时，一律返回 `409 Conflict`；跨账号资产/成员迁移复杂度高且易引发越权，本阶段不做。
2. **绑定新身份不覆盖已有 `users.email`，也不静默兑现待加入邮箱邀请**：仅当 `users.email == ''` 时用新绑定的已验证邮箱补齐展示字段；待兑现邀请需用户手动走登录或 `/invitations/accept` 直兑页面明确确认。
3. **不在账号设置复用或改造租户表 `audit_logs`**：`audit_logs` 受强 `tenant_id NOT NULL` 与 RLS 约束（[ADR 0023](0023-audit-logs.md)、[ADR 0028](0028-postgres-rls-tenant-isolation.md)），也不为本闭环另建 `user_security_events` 表，先通过结构化安全 `slog` 日志沉淀可观测轨迹。
4. **绝不给 `sessions.last_seen_at` 建索引，也不按每次 HTTP 请求同步写 `last_ip`**：避免破坏 PostgreSQL HOT Update 与引入热点行写放大。
5. **`DELETE /api/v1/account/sessions/{id}` 不代为执行当前设备登出**：当前设备退出统一收口到 `POST /api/v1/auth/logout`（清理 `sl_session` Cookie 并跨标签页广播登出）。

---

## 怎么验证

1. **架构边界与迁移验证**：`make arch-check` 验证包依赖未越界；`make test-db` 验证迁移 `023` `up -> down -> up` 可逆；`identityschema_test.go` 验证 `sessions` 新列约束与 `pg_indexes` 中绝无 `last_seen_at` 索引。
2. **存储与并发验证（`internal/postgres`）**：
   - `account_test.go`：验证会话初始 UA/IP 落库、`AuthenticateSessionForOrg` 与 `GetSessionInfo` 的 5 分钟节流更新、绑定空邮箱回填不覆盖已有邮箱且不自动兑现邀请、冲突绑定返回 `ErrIdentityAlreadyBound`、**双 goroutine 并发解绑仅剩 2 个身份精确 1 成功 1 `ErrLastIdentity`**、跨用户踢出返回 `ErrSessionNotFound`、踢出后被踢会话立即返回 `ErrUnauthenticated`；
   - `EXPLAIN (ANALYZE, BUFFERS)` 测试验证 `ListUserIdentities` 走 `idx_user_identities_user_id`、`ListUserSessions` 走 `idx_sessions_user_id`。
3. **HTTP / 插件 / 前端 / 端到端冒烟**：
   - `internal/console/accounthandler_test.go` 与 `internal/postgres/auth_seam_test.go` 验证全部 `/api/v1/account/*`、`/api/v1/auth/{id}/link`、`/api/v1/auth/{id}/bind`、OAuth Link CSRF 防护、OTP 绑定、CSRF 与取消 `ctx` 零副作用；
   - `make web-check` 覆盖 `/settings/account` 昵称保存、多身份展示与绑定弹窗、末位身份禁解绑、409 冲突与 OAuth 回调错误提示、多设备列表与踢出确认；
   - `make selfcheck`（含 `scripts/smoke.sh`）跑通真实进程全链路。

---

## 后果

1. 用户可通过统一工作台完成从任一登录方式入手、按需绑定备用方式、查看/下线其他活跃设备的全生命周期账号安全治理。
2. 由于未单独建立 `user_security_events` 表，审计检索需通过集中式日志平台按 `user_id` 与 `event: account.*` 筛选；如未来产生合规要求可在界面单独追加查询表而不破坏现有契约。
3. 因为保留了外部提供方名称以外的可扩展 `AuthFlowKind`，后续若接入新的 OAuth 提供方（如 Google/飞书）无需修改账号绑定底座。
