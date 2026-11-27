# 0037. 邮箱验证码登录（Email OTP）与统一验证码挑战模型

- 状态：Accepted
- 日期：2026-11-27
- 相关：`0010`, `0018`, `0021`, `0027`, `0029`, `0030`, `0035`, `0036`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 显式独立开关 | 在 `console.auth.email_otp.provider` 提供显式配置（`""` 关闭 / `"smtp"` 复用顶层 `smtp:` 配置同步发码 / `"log"` 本地开发日志输出）；不以 `smtp.host` 自动隐式开启账号登录面，避免只想开启邀请邮件通知的部署意外开放无密码邮箱登录 |
| 统一 `AuthMethod` 接入 | 新增 `console.EmailOTPAuthMethod` 实现 [ADR 0029](0029-modular-feature-plugins.md) 的 `AuthMethod` 接口（`kind: "email_otp"`），暴露 `POST /api/v1/auth/{id}/send-code` 与 `POST /api/v1/auth/{id}/verify`，复用底座 IP 限流、`CrossOriginProtection` 与 `SessionIssuer` |
| 已验证邮箱账号合并边界 | 邮箱验证码核验通过等同于强证实收件邮箱控制权（`EmailIssuer = "urn:shortlink:email"`, `EmailVerified = true`, `LinkByVerifiedEmail = true`）；首次用邮箱验证码登录若平台内已存在 `user_identities.email_verified = TRUE` 的同邮箱 OIDC/GitHub 账号，则自动把 `urn:shortlink:email` 身份绑定到同一 `user_id`（保留既有用户名、组织成员与权限） |
| 统一验证码挑战表 | 将原 `phone_otp_challenges` 通过迁移 `021` 演进为统一的 `otp_challenges (channel, target)`（`channel IN ('phone', 'email')`），共用 `identity.OTPChallengeParams`、`console.OTPStore`、`postgres` 通用存储方法和 `otp.cleanup` 后台清理，消除双份重复表与状态机实现 |

---

## 背景

1. **降低外部 IdP 与纯邮箱成员接入门槛**：此前账号登录仅支持 OIDC、GitHub 与手机号 OTP；对于没有自建 Dex/OIDC 或手机短信网关的团队，拥有标准 SMTP 服务（如企业邮箱/Resend/SES）即可让成员无密码通过一次性邮箱验证码登录，同时无缝加入 [ADR 0036](0036-direct-invitation-links.md) 的指定邮箱邀请。
2. **避免已有账号身份割裂**：用户可能此前已经用公司 SSO（OIDC）或 GitHub 登录过平台，在没有外部 SSO 可用的场景改用同邮箱验证码登录时，应当直接回到同一个 `user_id` 与既有组织空间，前提是原账号上的邮箱**已经经过可信核验（`email_verified = TRUE`）**，绝不能被未核实邮箱的账号抢占。
3. **消除 Phone OTP 与 Email OTP 的结构性重复**：两者在发码冷却、小时滑动窗频控、单码最多错试 5 次锁定、加盐 HMAC-SHA256 摘要、`pg_advisory_xact_lock` 防并发双发与过期清理上完全同构，仅在通道名、目标规范化、发送器与产出身份上不同。

---

## 决策

### 1. 显式配置边界与 `smtp` 复用（ADR 0035）

- 在 `console.auth.email_otp` 下定义与 `phone_otp` 对称的参数：`provider`（`""` / `"smtp"` / `"log"`）、`ttl`（默认 `5m`）、`cooldown`（默认 `60s`）、`max_per_hour`（默认 `5`）、`max_attempts`（默认 `5`）。
- 当 `provider = "smtp"` 时，直接复用顶层 `smtp:` 区块与环境变量 `SMTP_PASSWORD`，不另起第二套 SMTP 配置；`loadConsoleConfig` 在启动期即校验 `smtp.host` / `smtp.from` / 端口 / TLS / 超时及配对凭据合法性，配置残缺时快速失败。
- 当 `provider = "log"` 时，仅通过结构化日志输出脱敏目标、主题与正文以便本地零外部依赖联调，启动时输出 `WARN` 提醒禁止用于生产环境。
- **不以 `smtp.host` 自动开启登录**：异步邀请邮件（[ADR 0027](0027-webhooks-and-async-invitation-email.md)）与邮箱验证码登录属于不同安全面，`email_otp.provider` 默认为空，由运维显式打开。

### 2. 同步发码与统一存储/领域接口（迁移 021）

- **实时同步发送而非 Outbox**：与短信验证码一致，登录验证码要求即时反馈发送成败，不进入异步 `jobs` 队列；`EmailOTPAuthMethod.handleSendCode` 在短事务写入 `otp_challenges` 后事务外同步调用 `mailer.Sender.Send`，若发送失败或请求 `ctx` 取消则使用短超时独立 `context` 回滚删除未送达挑战行，不扣用户冷却期与小时额度。
- **统一 `otp_challenges (channel, target)`**：
  - 将 `phone_otp_challenges` 重命名为 `otp_challenges`，新增 `channel TEXT NOT NULL`（移除默认值要求调用方显式传值，约束 `channel IN ('phone', 'email')`），并将 `phone` 重命名为 `target`；
  - `ck_otp_target` 按 `channel` 分别约束手机号 E.164（8–16 字节 `^\+[1-9][0-9]{6,14}$`）与小写去空白邮箱（3–320 字节且含 `@`）；
  - 唯一活跃部分索引 `uq_otp_active_channel_target (channel, target) WHERE consumed_at IS NULL AND invalidated_at IS NULL` 与窗口索引 `idx_otp_channel_target_created_at (channel, target, created_at DESC)` 确保双通道完全隔离；
  - 领域层 `HashOTPCode` 将 `channel` 纳入 HMAC 输入（`channel + "\x00" + target + "\x00" + code`），提供跨域分离保护；
  - 后台维护任务统一为 `otp.cleanup`，单条分批清理语句覆盖双通道历史过期挑战。

### 3. 已验证邮箱账号合并与安全不变量

- `EmailOTPAuthMethod` 核验通过后产出：
  - `Issuer: identity.EmailIssuer`（`"urn:shortlink:email"`）
  - `Subject: normalizedEmail`
  - `Email: normalizedEmail`
  - `EmailVerified: true`
  - `Name: ""`
  - `LinkByVerifiedEmail: true`
- 在 `Store.CreateSessionForIdentity`（`upsertExternalUserTx`）内，当 `(urn:shortlink:email, email)` 尚未建过独立 `user_identities` 行时：
  - 仅在 `id.LinkByVerifiedEmail && id.EmailVerified && id.Email != ""` 为真时，沿部分索引 `idx_user_identities_verified_email` 查询现有 `user_identities`（要求 `email <> '' AND email = $1 AND email_verified = TRUE`），按 `ORDER BY user_id ASC, id ASC LIMIT 1` 确定性选定最早建档的主账号；
  - 若命中，在同一登录事务中调用 `linkExternalIdentityTx` 将新的 `(issuer, subject)` 挂载到该 `user_id`（借助 `updateUserProfileSQL` 仅在非空时覆写字段，从而保留原账号的 `users.name`、已有成员关系与权限），随后正常触发同邮箱待兑现邀请自动入组并签发 `sl_session`；
  - 若未命中任何 `email_verified = TRUE` 的已有身份（包括存在同名邮箱但仅 `email_verified = FALSE` 的记录），拒绝合并到未核实账号，转为新建独立 `users` + `user_identities` 行；
  - **严格维持多 IdP 不互并**：OIDC 与 GitHub 均不置 `LinkByVerifiedEmail = true`，两者之间仍保持 [ADR 0018](0018-users-orgs-and-rbac.md) 的 `(issuer, subject)` 独立隔离边界。

---

## 不做什么

1. **不做 OIDC 与 GitHub 之间的自动账号合并**：[ADR 0018](0018-users-orgs-and-rbac.md) 边界不变，只有经高可信一次性邮箱验证码证实当前收件箱控制权的 `EmailOTP` 才允许向上挂载到 `email_verified = TRUE` 的既有账号。
2. **绝不基于未验证邮箱（`email_verified = FALSE`）合并账号**：防止攻击者先用恶意或不验证邮箱的第三方身份占坑后再诱导合并或接管他人历史账号。
3. **不把登录验证码塞进 `jobs` 异步任务表**：避免登录路径受队列堆积拖慢且无法在发信失败时及时回滚冷却。
4. **不在前端按提供方名称硬编码逻辑**：`AuthFlowEmailOTP` 与 `AuthFlowPhoneOTP` 同为 `AuthMethodDescriptor` 自描述，前端由 `/api/v1/capabilities` 动态渲染；双开时通过分段切换器共存，单开时只展示对应表单。

---

## 怎么验证

1. **迁移可逆与约束索引验证**：`make test-db` 验证 `021` `up -> down -> up`；集成测试验证 `ck_otp_channel`、`ck_otp_target`、`idx_user_identities_verified_email` 及 `EXPLAIN (ANALYZE, BUFFERS)` 零 `Seq Scan`。
2. **存储与并发验证（`internal/postgres`）**：
   - `otp_test.go`：验证手机与邮箱双通道隔离、冷却期、小时限流、发信失败回滚、5 次错试作废、并发重放唯一成功与分批清理；
   - `session_test.go`：验证 Email OTP 合并到已验证邮箱的 OIDC/GitHub 用户并保留昵称、拒绝合并未验证邮箱账号、确定性选择最早 `user_id`、并发首次登录无孤儿行及待兑现邮箱邀请自动入组；
   - `auth_seam_test.go`：跑通 OIDC ↔ Email OTP 账号合并与指定邮箱邀请/直兑链接闭环。
3. **HTTP 插件、配置、前端与端到端冒烟**：
   - `internal/mailer`、`internal/identity`、`internal/console` 与 `cmd/console` 覆盖发码/核验/防刷/CSRF/400/401/429/502/504/取消 `ctx` 零副作用与 `config.example.yaml` 一致性及密钥脱敏；
   - `make web-check` 覆盖独立邮箱验证码表单、`SegmentedControl` 双通道切换与错误翻译；
   - `make selfcheck`（含 `scripts/smoke.sh`）验证 SMTP 桩接收验证码、与现有 Dex 用户合并同 `user.id`、以及新受邀邮箱用验证码登录自动加入组织全部通过。
