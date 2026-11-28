# HTTP API

## 路由

| 进程 | 方法 | 路径 | 说明 |
| --- | --- | --- | --- |
| redirector | `GET` | `/healthz` | 存活检查，不访问依赖，返回 `ok` |
| redirector | `GET` | `/readyz` | 就绪检查，启动完成后返回 `ok`，不探依赖 |
| redirector | `GET` | `/metrics` | Prometheus 指标，运维端点 |
| redirector | `GET` | `/r/{code}` | 302 跳转到原始 URL |
| console | `GET` | `/healthz` | 存活检查，不访问依赖，返回 `ok` |
| console | `GET` | `/readyz` | 就绪检查，PostgreSQL 能 Ping 通才返回 `ok` |
| console | `GET` | `/metrics` | Prometheus 指标，运维端点 |
| console | `GET` | `/api/v1/capabilities` | 查询当前已挂载的登录方式插件（`auth_methods`）、特性开关（`features`：`analytics`/`webhooks`/`risk_scan`/`email`）与公开跳转基地址（`public_base_url`），无需鉴权（[ADR 0029](adr/0029-modular-feature-plugins.md)） |
| console | `GET` | `/api/v1/auth/oidc/login` | 发起 OIDC 授权码登录（支持可选相对路径 `?return_to=/...`，仅配置完整 `OIDC_*` 时注册） |
| console | `GET` | `/api/v1/auth/oidc/callback` | OIDC 回调：校验 state、PKCE 与 ID Token 并建立服务端会话（有 `return_to` 时 302 跳转，否则返回 200 JSON；若带 `BindUserID` 则改为绑定流程并 302 跳回 `/settings/account`） |
| console | `POST` | `/api/v1/auth/oidc/link` | 已登录用户发起 OIDC 身份绑定（需 `ori_session` + CSRF，返回 `authorize_url` 并写入绑定流 Cookie） |
| console | `GET` | `/api/v1/auth/github/login` | 发起 GitHub OAuth 2.0 登录（支持可选 `?return_to=/...`，仅配置完整 `GITHUB_*` 时注册） |
| console | `GET` | `/api/v1/auth/github/callback` | GitHub 回调并建立服务端会话或执行身份绑定（仅配置完整 `GITHUB_*` 时注册） |
| console | `POST` | `/api/v1/auth/github/link` | 已登录用户发起 GitHub 身份绑定（需 `ori_session` + CSRF，返回 `authorize_url` 并写入绑定流 Cookie） |
| console | `POST` | `/api/v1/auth/phone/send-code` | 发送手机号 6 位短信验证码（供登录与已登录绑定共用，受 IP 限流、CSRF、单号冷却与小时频控保护；仅配置 `console.auth.phone_otp.provider` 时注册，[ADR 0030](adr/0030-phone-otp-and-vertical-console-assembly.md)） |
| console | `POST` | `/api/v1/auth/phone/verify` | 核验手机号验证码并建立服务端会话（一次性原子消费，写入 `ori_session` Cookie 并返回 200 JSON；仅配置 `console.auth.phone_otp.provider` 时注册） |
| console | `POST` | `/api/v1/auth/phone/bind` | 已登录用户核验手机号验证码并绑定手机身份（不重建会话，冲突返回 409；仅启用 Phone OTP 且会话开启时注册） |
| console | `POST` | `/api/v1/auth/email/send-code` | 发送邮箱 6 位验证码（供登录与已登录绑定共用，受 IP 限流、CSRF、单邮箱冷却与小时频控保护；仅配置 `console.auth.email_otp.provider` 时注册，[ADR 0037](adr/0037-email-otp-and-unified-otp-challenges.md)） |
| console | `POST` | `/api/v1/auth/email/verify` | 核验邮箱验证码并建立服务端会话（支持按已验证邮箱关联既有用户并自动兑现指定邮箱邀请，写入 `ori_session` Cookie；仅配置 `console.auth.email_otp.provider` 时注册） |
| console | `POST` | `/api/v1/auth/email/bind` | 已登录用户核验邮箱验证码并绑定邮箱身份（不触发静默邀请兑现，冲突返回 409；仅启用 Email OTP 且会话开启时注册） |
| console | `POST` | `/api/v1/auth/logout` | 吊销当前服务端会话并清除会话 Cookie（启用任意用户登录方式时注册） |
| console | `GET` | `/api/v1/me` | 返回当前登录用户信息与所属组织列表（启用任意用户登录方式时注册） |
| console | `PATCH` | `/api/v1/account/profile` | 更新当前登录用户展示昵称（`name` 1..100 UTF-8 字节，需 `ori_session` + CSRF，[ADR 0039](adr/0039-account-settings-multi-identity-and-sessions.md)） |
| console | `GET` | `/api/v1/account/identities` | 列出当前用户已绑定登录方式与脱敏展示标签（需 `ori_session`） |
| console | `DELETE` | `/api/v1/account/identities/{id}` | 解绑指定登录方式（至少保留 1 个凭据，最后一个返回 409，需 `ori_session` + CSRF） |
| console | `GET` | `/api/v1/account/sessions` | 列出当前用户活跃会话列表（最多 100 条，含 `click.SummarizeUserAgent` 解析出的设备摘要与 `current` 标记） |
| console | `DELETE` | `/api/v1/account/sessions/{id}` | 下线指定其他设备会话（禁止传入当前会话 ID，否则返回 400） |
| console | `DELETE` | `/api/v1/account/sessions` | 一键下线除当前会话以外的全部活跃设备（返回 `revoked_count`） |
| console | `POST` | `/api/v1/orgs` | 当前登录用户自助创建组织并成为 `owner`（支持可选 `Idempotency-Key`，仅会话 + CSRF，不要求 `X-Org-ID`） |
| console | `GET` | `/api/v1/members` | 当前组织成员列表（启用任意用户登录方式时注册，需要 `members:read`） |
| console | `PATCH` | `/api/v1/members/{user_id}` | 修改当前组织成员角色（启用任意用户登录方式时注册，需要 `members:write`） |
| console | `DELETE` | `/api/v1/members/{user_id}` | 将成员移出当前组织（启用任意用户登录方式时注册，需要 `members:write`） |
| console | `GET` | `/api/v1/invitations` | 当前组织邀请列表（启用任意用户登录方式时注册，需要 `members:read`） |
| console | `POST` | `/api/v1/invitations` | 发起组织邀请（支持指定邮箱或无邮箱直兑链接，明文 `invite_token` 仅返回一次，需要 `members:write`） |
| console | `DELETE` | `/api/v1/invitations/{id}` | 撤销待兑现邀请（启用任意用户登录方式时注册，需要 `members:write`） |
| console | `POST` | `/api/v1/invitations/preview` | 匿名或已登录预览一次性直兑邀请摘要（请求体传 `token`，防日志泄漏与防枚举，[ADR 0036](adr/0036-direct-invitation-links.md)） |
| console | `POST` | `/api/v1/invitations/accept` | 已登录用户（OIDC/GitHub/Email OTP/Phone OTP）凭一次性直兑令牌加入组织（只认 `ori_session`，不要求 `X-Org-ID`） |
| console | `GET` | `/api/v1/api-keys` | 当前组织 API Key 列表（不含明文，需要 `apikeys:read`，仅 `owner`/`admin` 会话） |
| console | `POST` | `/api/v1/api-keys` | 为当前组织签发 API Key（明文只返回一次，需要 `apikeys:write`，仅 `owner`/`admin` 会话） |
| console | `DELETE` | `/api/v1/api-keys/{id}` | 吊销当前组织的 API Key（需要 `apikeys:write`，仅 `owner`/`admin` 会话） |
| console | `GET` | `/api/v1/audit-logs` | 查询当前组织的操作审计日志（支持时间窗、动作、目标对象、请求编号与受控元数据筛选及复合游标分页，需要 `audit:read`） |
| console | `GET` | `/api/v1/webhooks` | 当前组织 Webhook 订阅列表（不含密文，需同时配置 `WEBHOOK_SECRET_KEY` 且启用 OIDC/GitHub 登录，需要 `webhooks:read`，仅 `owner`/`admin` 会话） |
| console | `POST` | `/api/v1/webhooks` | 创建 Webhook 订阅（`secret` 明文仅返回一次，最多 5 个，需要 `webhooks:write`，仅 `owner`/`admin` 会话） |
| console | `PATCH` | `/api/v1/webhooks/{id}` | 修改 Webhook `url`、`description`、`events` 或 `enabled`（手动启用清零连续失败计数，需要 `webhooks:write`） |
| console | `DELETE` | `/api/v1/webhooks/{id}` | 删除 Webhook 订阅并写审计日志（排队任务自动跳过，历史投递明细不可再查并由后台保留期任务分批清理；返回 204，需要 `webhooks:write`） |
| console | `POST` | `/api/v1/webhooks/{id}/rotate-secret` | 轮换签名密钥（旧密钥立即失效，新 `secret` 明文仅返回一次，需要 `webhooks:write`） |
| console | `POST` | `/api/v1/webhooks/{id}/test` | 异步入队一条 `webhook.ping` 测试任务（返回 `202 Accepted`，需要 `webhooks:write`） |
| console | `GET` | `/api/v1/webhooks/{id}/deliveries` | 按 Keyset 游标分页查询指定 Webhook 的投递历史（需要 `webhooks:read`） |
| console | `GET` | `/`（及前端路径） | 可选：配置 `WEB_DIST_DIR` 时托管最小前端控制台 SPA，`/api/*`、`/r/*`、运维路径严格保持隔离 |
| console | `POST` | `/api/v1/links` | 创建短链（支持可选 `title`、`tag_ids` 与 `Idempotency-Key`，返回 `ETag: "v1"`，需要 `links:write`） |
| console | `GET` | `/api/v1/links` | 当前租户的链接列表，支持排序、状态、关键词搜索（`code`/`url`/`title`）、多标签筛选（`tag_id`/`tag_mode`）、回收站（`trashed=true`）与游标分页（需要 `links:read`） |
| console | `GET` | `/api/v1/links/{code}` | 单条详情（返回 `ETag: "v<N>"`、`version`、`title`、`created_by`、`tags`），包含已过期、已停用和已封禁的链接（需要 `links:read`） |
| console | `PATCH` | `/api/v1/links/{code}` | 修改 `url`、`title`、`expires_at`、`disabled` 和/或 `tag_ids`，支持可选乐观锁 `expected_version`（冲突返回 409；同时有 `links:read` 返回 200 及新 `ETag`，否则 204，需要 `links:write`） |
| console | `DELETE` | `/api/v1/links/{code}` | 软删除移入 30 天回收站（返回 204，写负缓存且保留统计与标签；封禁链接返回 403，需要 `links:write`） |
| console | `POST` | `/api/v1/links/{code}/restore` | 将回收站短链恢复为主列表可管理状态并递增 `version`、重入队安全风控（有 `links:read` 返回 200 及新 `ETag`，否则 204，需要 `links:write`） |
| console | `DELETE` | `/api/v1/links/{code}/permanent` | 永久物理删除已在回收站中的短链并清理 `link_tags`、异步清理统计表，返回 204（需要 `links:write`） |
| console | `GET` | `/api/v1/links/{code}/stats` | 点击统计：日趋势、来源、设备、客户端、访客（需要 `stats:read`；`FEATURE_ANALYTICS=false` 时不注册返回 404） |
| console | `GET` | `/api/v1/analytics/overview` | 组织级宏观数据看板：总点击/UV 环比、短链状态与月配额水位、当期/上期日趋势及 7 日移动平均、6 维分布（含精确分母）、Top 热门短链与按标签维度聚合（需要 `stats:read`；`FEATURE_ANALYTICS=false` 时不注册返回 404，[ADR 0046](adr/0046-org-overview-analytics-dashboard.md)） |
| console | `GET` | `/api/v1/tags` | 列出当前租户全部标签及关联未软删短链数 `link_count`（需要 `links:read`） |
| console | `POST` | `/api/v1/tags` | 创建组织标签（`name` 大小写不敏感唯一，`color` 7 色枚举，每租户上限 100；支持可选 `Idempotency-Key`，需要 `links:write`） |
| console | `PATCH` | `/api/v1/tags/{id}` | 修改标签 `name` 和/或 `color`（至少传其一，需要 `links:write`） |
| console | `DELETE` | `/api/v1/tags/{id}` | 删除标签并清理关联关系，不影响已有短链状态与跳转（返回 204，需要 `links:write`） |

本地开发时 redirector 默认监听 `:8080`，console 默认监听 `:8081`；生产可分别配置 `OPS_ADDR`、`CONSOLE_OPS_ADDR` 将 `/healthz`、`/readyz`、`/metrics` 与业务端口彻底物理隔离（未设时共端口，由 `deploy/nginx.conf` / `deploy/nginx.stack.conf` 不转发运维路径）。管理面除按租户限流外，在 `authenticate` 之前还设有按客户端 IP 的鉴权前有界限流（超限返回 429）。

管理 API 支持两种凭证，按 `Authorization` 头优先且不回退：

- **API Key**（带 `Authorization: Bearer orik_...`）：租户与权限只来自密钥本身，`X-Org-ID` 请求头和 `ori_session` Cookie 一律忽略，也不受跨站写保护约束。如果请求带了 `Authorization` 头但格式不对或密钥无效，直接返回 401，不会回退到会话 Cookie。
- **用户会话**（不带 `Authorization` 头、携带 `ori_session` Cookie）：需要同时带 `X-Org-ID: <组织 ID>` 请求头。这条路径的响应一律带 `Cache-Control: no-store`。同名 Cookie 多于一份时返回 401，不选用其中任何一份，也不查库。缺失或格式非法的 `X-Org-ID` 返回 `400 {"code":"INVALID_ORG_HEADER","message":"..."}`，此时不查会话是否已失效。非安全方法（`POST`/`PATCH`/`DELETE`）会经过 Go 标准库 `http.CrossOriginProtection` 检查，跨站写请求返回 `403 {"code":"CSRF_REJECTED","message":"cross-origin request rejected"}`。令牌格式非法，或 `X-Org-ID` 合法但令牌无效、过期或已登出，返回 401，且不带 `WWW-Authenticate`。没有 Cookie，或未启用会话存储时，401 仍带 `Bearer`，方便只使用 API Key 的客户端。用户不是该组织成员或组织不存在一律返回 `404 {"code":"ORG_NOT_FOUND","message":"organization not found"}`，不暴露组织是否存在。成员角色变更、移出组织、登出或调整租户限流后，下一次请求立刻生效；管理 API 要带上合法的 `X-Org-ID` 才会表现为 401，否则仍是 400。

链接的 `tenant_id` 由服务端从鉴权结果写入，请求体、查询参数和路径里都不能传。其他租户的链接和不存在的链接一律返回 404，不透露链接是否存在；自己的被封禁链接是例外，修改和删除返回 403。每个管理请求按顺序经过鉴权、按租户限流和权限校验：凭证无效返回 401，超限返回 429 和 `Retry-After`，缺少当前接口所需权限（API Key 看 `scopes`，用户看组织角色映射）返回 `403 {"code":"FORBIDDEN","message":"forbidden"}`。每个租户还有每月创建数配额，满了返回 403。配额和限流都由租户配置决定，查看和调整见 [runbook](runbook.md)。公开跳转、探针、指标和未鉴权的 401 流量不经过限流。

## 统一错误响应与 OpenAPI 3.1 契约

所有 4xx / 5xx 错误响应均返回扁平 JSON 对象（不再使用旧版 `"error"` 键，也无 `2xx` 统一信封包裹，详见 [ADR 0042](adr/0042-api-error-model-and-envelope-policy.md) 与唯一契约源 [api/openapi.yaml](../api/openapi.yaml)）：

```json
{
  "code": "INVALID_URL",
  "message": "invalid url scheme",
  "details": {
    "field": "url"
  }
}
```

- `code`：稳定的 `SCREAMING_SNAKE_CASE` 机器可读错误码（全量 70 个枚举见 `components.schemas.ErrorCode`）。
- `message`：可读英文摘要，供日志、CLI 与未知错误回退展示；前端控制台按 `code` 映射中文提示（[error-messages.ts](../web/src/lib/error-messages.ts)）。
- `details`：可选附加元数据；字段校验失败时附带 `details.field`（表单直接标红到对应输入框），OTP 限频/冷却或幂等进行中可附带 `details.retry_after` 等上下文。

## 写接口幂等性（Idempotency-Key）

遵循 [ADR 0043](adr/0043-openapi-contract-and-idempotency-keys.md)，非一次性敏感写接口支持通过 `Idempotency-Key` 请求头实现安全重试：

- **支持端点**：`POST /api/v1/links`、`POST /api/v1/tags`（租户作用域 `tenant`）与 `POST /api/v1/orgs`（用户作用域 `user`）。签发/轮换一次性明文秘钥的端点（`POST /api/v1/api-keys`、`POST /api/v1/webhooks`、`POST /api/v1/webhooks/{id}/rotate-secret`、`POST /api/v1/invitations`）有意排除，避免缓存 `orik_`/`whsec_`/`orii_` 明文供重放读取。
- **请求头格式**：`1..128` 位可打印 ASCII 字符（`0x21..0x7e`）；不传直接零开销跳过，传重复头或非法字符返回 `400 INVALID_IDEMPOTENCY_KEY`。
- **冲突与重放语义**（摘要覆盖 `method + route_pattern + raw_body`）：
  - 并发同 Key 仍在处理中（30s 租约）：返回 `409 Conflict`（`IDEMPOTENCY_IN_PROGRESS`）与 `Retry-After: 1`。
  - 24 小时保留期内同 Key + 同载荷命中已完成 `2xx` 记录：直接重放持久化状态码、白名单头（`Content-Type`、`Location`、`ETag`）与响应体，并附带响应头 `Idempotency-Replayed: true`，不二次扣配额、不二次写审计。
  - 同 Key + 不同载荷：返回 `422 Unprocessable Entity`（`IDEMPOTENCY_KEY_REUSED`）。
  - 业务 handler 返回 `>=400` 或失败时自动释放幂等键，修正参数后可用同一或新 Key 重试。

## 创建短链

```bash
curl -i -X POST localhost:8081/api/v1/links \
  -H 'Authorization: Bearer orik_...' \
  -H 'Content-Type: application/json' \
  -d '{"url":"https://example.com/path?q=1"}'
```

`orik_` 后面是 64 位小写十六进制。明文只在 `cmd/console key issue` 成功时出现一次，服务里只存 SHA-256。密钥代表一个租户，链接的 `tenant_id` 由服务端写入，请求体里不能传。签发、查看和吊销见 [runbook](runbook.md)。

成功：

```http
HTTP/1.1 201 Created
Content-Type: application/json; charset=utf-8
ETag: "v1"
Location: /r/AbC123xy
X-Request-ID: 6f1c0b5e9a2d47c8b3e1d4a607958f12

{"code":"AbC123xy","url":"https://example.com/path?q=1","title":"发布会主落地页","version":1,"status":"active","created_at":"2026-11-15T10:00:00Z","clicks":0,"clicks_today":0}
```

规则：

- 请求体最多约 14KB。
- `url` 必填，最多 2048 字节。
- `title` 可选（团队协作标题/备注），去除首尾空白后最长 200 UTF-8 字节且禁止控制字符；超限或非法类型返回 400。
- `tag_ids` 可选，正整数标签 ID 数组（每条短链最多绑定 `10` 个，服务端自动去重升序）；传入 `null`、非数组或非正整数返回 `400 INVALID_TAG_IDS`（或 JSON 类型错误 `INVALID_REQUEST`），传入不存在或属于其他租户的标签 ID 返回 `400 {"code":"INVALID_TAG_IDS","message":"one or more tags not found","details":{"field":"tag_ids"}}` 并整事务回滚、不扣本月创建配额。
- 只允许 `http` / `https` 绝对 URL。
- URL 内部不能有空白；空格需要百分号编码。
- 请求体必须恰好是一个 JSON 值，尾部多余内容返回 400。
- `expires_at` 可选，用 RFC3339 时间，例如 `"2026-12-01T00:00:00Z"`。省略或 `null` 表示永不过期。必须是将来的时间，到期时刻本身算过期。格式不对或非将来时间返回 `400 {"code":"INVALID_EXPIRES_AT","message":"invalid expires_at","details":{"field":"expires_at"}}`。过期后短码仍被占着，跳转返回 404。响应里带上同一个时刻；没有设置时响应不包含这个字段。
- 未知字段返回 400。`expires_at` 拼错时如果被静默忽略，会创建一条永不过期的链接。
- 通过浏览器会话创建时，服务端自动记录 `created_by`（创建者用户 ID / 名称 / 邮箱摘要）；API Key 创建时不写入 `created_by`。
- 响应包含 `version`（初始 `1`）、关联标签 `tags`（创建时写入的标签摘录为空则省略）与 `ETag: "v<N>"` 响应头，老客户端仍可忽略。

配额和限流：

- 租户每个 UTC 自然月最多创建 `link_quota` 条链接（默认 1000），计的是创建动作：链接之后过期、停用、被封禁、软删除或彻底删除都不返还额度。每月 1 日 00:00 UTC 起用量重新从 0 计，没用完的额度不结转。用完返回 403：

  ```http
  HTTP/1.1 403 Forbidden
  Content-Type: application/json; charset=utf-8

  {"code":"LINK_QUOTA_EXCEEDED","message":"link quota exceeded"}
  ```

- 管理 API 按租户限流。超限返回 429，`Retry-After` 是整数秒，至少 1：

  ```http
  HTTP/1.1 429 Too Many Requests
  Retry-After: 1
  Content-Type: application/json; charset=utf-8

  {"code":"RATE_LIMIT_EXCEEDED","message":"rate limit exceeded"}
  ```

- 限制是每租户的配置，`rate_limit_per_second` 为 0 表示不限流，`link_quota` 为 0 表示不能创建。配置 `REDIS_URL` 时，租户限流与鉴权前按源 IP 限流切换为基于 Redis Lua GCRA 的跨副本分布式原子限流（Redis 故障或超过 200ms 时平滑降级到本地令牌桶并记录 `ori_ratelimit_fallback_total`，[ADR 0045](adr/0045-distributed-redis-ratelimit-and-slow-dependency-resilience.md)）；未配置 `REDIS_URL` 时纯本地模式运行。
- 403 和 429 都是租户策略，不是存储故障。403 只能等下个月 1 日 00:00 UTC 重置，或由运维调高配额；删除链接不会返还额度。429 按 `Retry-After` 等待后重试（控制台 UI 自动呈现倒计时并冷却重试按钮）。

## 管理接口的链接表示

创建、详情、修改、恢复和列表项使用同一个对象：

```json
{
  "code": "AbC123xy",
  "url": "https://example.com/path?q=1",
  "title": "发布会主落地页",
  "version": 1,
  "status": "active",
  "expires_at": "2026-12-01T00:00:00Z",
  "created_at": "2026-11-15T10:00:00Z",
  "created_by": {
    "id": 7,
    "name": "Alice",
    "email": "alice@example.com"
  },
  "tags": [
    {"id": 3, "name": "促销", "color": "peach"}
  ],
  "clicks": 42,
  "clicks_today": 3,
  "last_clicked_at": "2026-11-15T12:30:00Z"
}
```

`title`、`expires_at`、`disabled_at`、`deleted_at`、`banned_at`、`ban_reason`、`created_by`、`tags` 和 `last_clicked_at` 为空时省略。启用统计（`FEATURE_ANALYTICS=true`）时 `clicks` 是终身累计、`clicks_today` 是 UTC 今天的点击数（包括 `0`），`last_clicked_at` 在有记录时返回最近一次点击 UTC 时间；关闭统计（`FEATURE_ANALYTICS=false`）时响应直接省略 `clicks`、`clicks_today` 与 `last_clicked_at` 字段，不输出假默认值（[ADR 0029](adr/0029-modular-feature-plugins.md)）。

`status` 总是有，按优先级取第一个成立的值：

| `status` | 含义 | 谁可以撤销 |
| --- | --- | --- |
| `banned` | 平台封禁，附 `banned_at` 和 `ban_reason` | 只有平台 |
| `disabled` | 租户停用，附 `disabled_at` | 租户 |
| `expired` | 已过 `expires_at` | 租户改 `expires_at` |
| `active` | 可以跳转 | — |

几种状态可以同时成立，`status` 只是选择一个对外展示；比如已停用的链接再被封禁，解封后仍然是 `disabled`。`ban_reason` 取值为 `phishing`、`malware`、`adult`、`gambling`、`drugs`、`spam`、`other`。封禁来源 `ban_source` 不对外。客户端不要再根据 `expires_at` 自己推状态，直接读 `status`。

## 列表

```bash
curl -s localhost:8081/api/v1/links?limit=20 \
  -H 'Authorization: Bearer orik_...'
```

查询参数：

| 参数 | 说明 |
| --- | --- |
| `limit` | 每页条数，默认 20，最大 100；其他值返回 400 |
| `trashed` | `true`/`1` 时独立查询 30 天回收站（按 `deleted_at DESC, id DESC` 游标分页），默认 `false`/`0`；开启时不可同时传 `status` 或按点击排序，否则返回 400 |
| `sort` | `id`（默认）、`clicks`（历史累计）、`clicks_today`（今日）；当 `FEATURE_ANALYTICS=false` 时传入 `clicks` 或 `clicks_today` 返回 `400 Bad Request`（`analytics is disabled`） |
| `status` | 可选状态过滤：`active`、`disabled`、`expired`、`banned`（按 `banned > disabled > expired > active` 互斥分类）；非法值返回 400 |
| `q` | 可选关键词搜索：首尾空白忽略，最长 200 字节且不可含控制字符（超限返回 400）。第一页（无 `cursor`）若输入符合 8 位 Base62 短码则先探针直击唯一索引 `links_code_key`（命中即返回），未命中再通过 `pg_trgm` GIN 索引（`idx_links_search_trgm`）与精确三列 `ILIKE` 复核在 `code`/`url`/`title` 内做大小写不敏感子串检索（同时覆盖活跃与回收站） |
| `tag_id` | 可选标签 ID 过滤，支持逗号分隔或重复参数（如 `?tag_id=1,2` 或 `?tag_id=1&tag_id=2`），最多 `10` 个正整数，去重后筛选；非法格式或超限返回 `400 invalid tag_id`；支持与 `status`、`q`、`sort`、`trashed` 组合 |
| `tag_mode` | 多标签匹配模式：`all`（默认，交集：必须同时包含全部指定标签）或 `any`（并集：包含任一标签即可）；非法值返回 `400 invalid tag_mode` |
| `cursor` | 上一页响应里的 `next_cursor`，原样传回；不透明 |

列表固定降序，未传 `status` 时包含全部非删除状态的链接。列表只有当前租户的行。

```json
{
  "items": [
    {"code":"AbC123xy","url":"https://example.com/path","version":1,"status":"active","created_at":"2026-11-15T10:00:00Z","clicks":42,"clicks_today":3,"last_clicked_at":"2026-11-15T12:30:00Z"}
  ],
  "next_cursor": "42:7"
}
```

没有下一页时省略 `next_cursor`。不返回总数。`sort=id` 的游标稳定，适合翻完整列表；`clicks` 和 `clicks_today` 会随点击变化，翻页时可能出现重复或漏项，适合看板 Top N，不适合精确导出。非法 `limit`、`trashed`、`sort`、`tag_id`、`tag_mode` 或游标返回 400。

## 详情

```bash
curl -s localhost:8081/api/v1/links/AbC123xy \
  -H 'Authorization: Bearer orik_...'
```

返回 200、响应头 `ETag: "v<N>"` 和链接对象。过期、停用和封禁的链接在管理视角仍然可见，`status` 标出它们的派生状态；被封禁的链接只读。不存在、已移入回收站、已彻底删除或其他租户的链接返回 404。

## 修改

```bash
curl -i -X PATCH localhost:8081/api/v1/links/AbC123xy \
  -H 'Authorization: Bearer orik_...' \
  -H 'Content-Type: application/json' \
  -d '{"url":"https://example.com/new","title":"新标题","expires_at":null,"tag_ids":[3],"expected_version":1}'
```

只处理 `url`、`title`、`expires_at`、`disabled`、`tag_ids` 与可选乐观锁 `expected_version`：

- `url` 出现时按创建规则校验。
- `title` 出现时必须是字符串，允许传入空串 `""` 清空标题，禁止 `null` 或非字符串。
- `expires_at` 出现且为字符串时必须是将来时间。
- `expires_at` 出现且为 `null` 时清除过期时间，改为永不过期。
- `disabled` 出现且为 `true` 时停用，为 `false` 时启用；重复停用保留第一次的 `disabled_at`。`null` 和非布尔值返回 400。
- `tag_ids` 出现时必须是正整数数组（全量替换当前短链关联标签，最多 `10` 个，传入 `[]` 清空全部标签；`null`、非数组、非正整数或超限返回 `400 INVALID_TAG_IDS` / `INVALID_REQUEST`，传入不存在或跨租户标签 ID 返回 `400 {"code":"INVALID_TAG_IDS","message":"one or more tags not found","details":{"field":"tag_ids"}}`；省略时保持原标签不变）。
- `expected_version` 可选（前端控制台每次提交都会携带，外部 API Key 客户端省略时保持最后写入生效兼容）；传入时必须是正整数，服务端核对版本一致并递增 `version`，若版本已过期返回 `409 Conflict`（`{"code":"LINK_VERSION_CONFLICT","message":"link version conflict"}`）。
- 仅传 `expected_version` 而未修改任何实质字段、空对象、未知字段、尾部多余内容都返回 400。
- 不能改 `code`、`tenant_id`、`created_by`、`created_at`、`clicks`、`clicks_today`。

成功时，密钥同时有 `links:read` 则返回 200（附新 `ETag: "v<N>"` 头）和修改后的链接对象；只有 `links:write` 则返回 204，响应体为空。不存在、已软删或其他租户的链接仍然是 404。修改 URL 不改变过期状态；把 `expires_at` 改到将来可以让过期链接重新生效。停用的链接仍然可以改 URL、改过期时间和删除。

被封禁的链接对租户只读：`PATCH` 返回 403 和 `{"code":"LINK_BANNED","message":"link is banned"}`，任何字段都不改。其他租户的链接不管封没封都是 404。封禁由平台运维命令执行，没有 HTTP 接口；命令和原因取值见 [runbook](runbook.md) 的「封禁和解封链接」。

修改提交后 console 会覆盖 Redis 缓存，之后开始的跳转看到新值；链接不可跳转（过期、停用或封禁）时写负缓存，跳转直接 404。已经发出、正在处理的跳转仍可能按旧 URL 返回一次 302。

## 删除、恢复与彻底删除（30 天回收站）

```bash
curl -i -X DELETE localhost:8081/api/v1/links/AbC123xy \
  -H 'Authorization: Bearer orik_...'

curl -i -X POST localhost:8081/api/v1/links/AbC123xy/restore \
  -H 'Authorization: Bearer orik_...'

curl -i -X DELETE localhost:8081/api/v1/links/AbC123xy/permanent \
  -H 'Authorization: Bearer orik_...'
```

- `DELETE /api/v1/links/{code}`：软删除移入 30 天回收站，成功返回 204（记 `link.delete` 审计、触发 `link.deleted` Webhook 并立即写 Redis 负缓存），**保留历史统计与标签关联且不返还本月创建配额**。短链在回收站期间继续占位，跳转和主列表查不到，返回 404。
- `POST /api/v1/links/{code}/restore`：从回收站恢复为主列表正常链接，自动保留原关联标签、递增 `version`、按 `Servable` 同步回填正/负缓存、写 `link.restore` 审计并重入队一次异步 URL 风控扫描（[ADR 0040](adr/0040-rls-hardening-and-link-collaboration.md)）。拥有 `links:read` 时返回 `200 OK`（带 `ETag`）与链接对象，否则返回 204。
- `DELETE /api/v1/links/{code}/permanent`：仅允许彻底物理删除已在回收站内的链接，同事务清理 `link_tags`、写 `link.purge` 审计并异步入队 `link.purge_stats` 分批清理统计表，成功返回 204。若链接尚在主列表（未先软删）或不存在，返回 404。
- 回收站过期自动清理：后台 `worker` 周期任务 `links.cleanup_trashed` 复用 `worker.retention.long`（默认 `720h` / 30 天）分批物理删除超时记录并清理 `link_tags`、入队 `link.purge_stats`。
- 被封禁的链接与回收站严格互斥：封禁链接调用 `DELETE`、`POST /restore` 或 `DELETE /permanent` 一律返回 `403 {"code":"LINK_BANNED","message":"link is banned"}`；若短链创建后先被软删进回收站再被风控/管理员封禁，后台会自动清零 `deleted_at` 将其拉回主列表只读封禁态留证。

删除不是强撤销：已经在途的跳转仍可能返回 302；删除提交后 console 写负缓存，之后的新请求返回 404。Redis 写失败时旧值可能保留到缓存 TTL，下一次写路径会自愈。

## 标签管理（Tags）

```bash
curl -s localhost:8081/api/v1/tags -H 'Authorization: Bearer orik_...'

curl -i -X POST localhost:8081/api/v1/tags \
  -H 'Authorization: Bearer orik_...' \
  -H 'Content-Type: application/json' \
  -d '{"name":"促销","color":"peach"}'

curl -i -X PATCH localhost:8081/api/v1/tags/3 \
  -H 'Authorization: Bearer orik_...' \
  -H 'Content-Type: application/json' \
  -d '{"name":"大促","color":"rose"}'

curl -i -X DELETE localhost:8081/api/v1/tags/3 -H 'Authorization: Bearer orik_...'
```

- 标签接口通过管理通用鉴权链（同时支持会话 Cookie + `X-Org-ID` + CSRF 与 API Key）：`GET /api/v1/tags` 需要 `links:read`；`POST` / `PATCH` / `DELETE` 需要 `links:write`。
- `name`：去除首尾空白后 `1..50` UTF-8 字节，禁止控制字符，同租户大小写不敏感唯一（重复返回 `409 {"code":"TAG_CONFLICT","message":"tag name already exists","details":{"field":"name"}}`）。
- `color`：`create` 省略或传 `""` 默认为 `slate`；`update` 允许选 `slate`、`yellow`、`mint`、`peach`、`sky`、`rose`、`violet`（`PATCH` 传 `""` 或 `null` 返回 `400 {"code":"INVALID_TAG_COLOR","message":"invalid color","details":{"field":"color"}}`）。
- 上限：每个组织最多 `100` 个标签（超出返回 `403 {"code":"TAG_LIMIT_EXCEEDED","message":"tag limit exceeded"}`）；不存在或跨租户标签 ID 返回 `404 {"code":"TAG_NOT_FOUND","message":"tag not found"}`；路径 `{id}` 非正整数返回 `400 {"code":"INVALID_REQUEST","message":"invalid tag id"}`。
- `GET /api/v1/tags` 按名称忽略大小写升序返回列表 `{"items":[{"id":3,"name":"促销","color":"peach","link_count":5,"created_at":"...","updated_at":"..."}]}`，其中 `link_count` 仅统计未移入回收站（`deleted_at IS NULL`）的短链数量。
- `DELETE /api/v1/tags/{id}` 在同一事务内删除 `link_tags` 关联并写 `tag.delete` 审计，不会删除或停用已关联短链，也不触发公开缓存变更。

## 统计

```bash
curl -s 'localhost:8081/api/v1/links/AbC123xy/stats?granularity=day&from=2026-11-08T00:00:00Z&to=2026-11-15T00:00:00Z' \
  -H 'Authorization: Bearer orik_...'
```

查询参数：

- `granularity`：`day`（默认）或 `hour`；其他值返回 400。
- `from`、`to`：RFC3339，按粒度归约到 UTC 日起点（`day`）或 UTC 整点（`hour`），要求 `from < to`；非法参数返回 400：
  - `granularity=day`：默认 `to` 为当前 UTC 日期、`from` 为 `to - 7 天`，跨度不超过 90 天；两端所在的整日都计入。
  - `granularity=hour`：默认 `to` 为当前 UTC 整点、`from` 为 `to - 23 小时`（共 24 个小时桶），跨度不超过 168 小时（7 天）；两端所在的整点小时都计入。
- 链接按 `code + tenant_id` 查；过期链接可以看，已删除或其他租户的链接返回 404。当 `FEATURE_ANALYTICS=false` 时该端点未挂载，返回 404。

`granularity=day` 示例响应：

```json
{
  "code": "AbC123xy",
  "granularity": "day",
  "total_clicks": 1234,
  "last_clicked_at": "2026-11-15T12:30:00Z",
  "range_clicks": 120,
  "range_bot_clicks": 15,
  "from": "2026-11-08T00:00:00Z",
  "to": "2026-11-15T00:00:00Z",
  "clicks": [{"day":"2026-11-08","clicks":10,"bot_clicks":2}],
  "referrers": [{"referrer":"news.ycombinator.com","clicks":30}],
  "countries": [{"country":"US","clicks":40},{"country":"unknown","clicks":65}],
  "devices": [{"device":"desktop","clicks":40},{"device":"mobile","clicks":65},{"device":"bot","clicks":15}],
  "os": [{"os":"macos","clicks":40},{"os":"ios","clicks":65}],
  "browsers": [{"browser":"wechat","clicks":55},{"browser":"chrome","clicks":50}],
  "triggers": [{"trigger":"click","clicks":90},{"trigger":"qr","clicks":15}],
  "daily_visitors": [{"day":"2026-11-08","visitors":8}],
  "unique_visitors": 42
}
```

当 `granularity=hour` 时，响应省略 `clicks`，改返回连续整点补零的 `hourly_clicks`：

```json
"hourly_clicks": [{"hour":"2026-11-15T11:00:00Z","clicks":12,"bot_clicks":1}]
```

- `total_clicks` 取 `links.clicks`，是终身累计；`last_clicked_at` 在有记录时返回最近一次点击时间（未记录过时省略）；`range_clicks` 为本次时间窗口内的总点击之和，`range_bot_clicks` 为其中机器人/预览爬虫点击数（纯真人点击 = `clicks - bot_clicks`）。
- 趋势与补零：`granularity=day` 返回按天补零的 `clicks`；`granularity=hour` 返回按 UTC 整点补零的 `hourly_clicks`（小时表默认保留 30 天）；`daily_visitors` 始终按所覆盖的 UTC 自然日区间补零。
- 机器人去噪语义：`bot` 点击仅计入 `total_clicks`、`range_clicks` / `bot_clicks` 与 `devices` 中的 `bot` 类，不写入 `daily_visitors` 和其余人类维度（`referrers`、`countries`、`os`、`browsers`、`triggers`）。
- 维度口径：
  - `referrers` Top 10、`countries` Top 10（标准两位 ISO 3166-1 alpha-2 代码或 `unknown`）、`browsers` Top 12（含 `wechat`、`wecom`、`dingtalk`、`lark`、`cli` 等），均按点击降序、取值升序；
  - `devices`（`desktop`、`mobile`、`tablet`、`bot`、`other`）、`os`（`ios`、`android`、`windows`、`macos`、`linux`、`chromeos`、`other`）、`triggers`（`click`、`qr`）按固定类别顺序补 0。
- `granularity=hour` 对齐说明：小时窗口下 `hourly_clicks`、`range_clicks`、`range_bot_clicks` 按精确 UTC 整点汇总；由于维度和访客表为日粒度，`referrers`、`countries`、`devices`、`os`、`browsers`、`triggers` 与 `daily_visitors` 按该窗口覆盖的 UTC 自然日区间汇总。
- `unique_visitors` 是 `daily_visitors` 之和，按天去重后相加（已排除机器人），不是跨天唯一人数。同一访客换 IP、换 User-Agent 或跨天都会算成多个。

### 组织级宏观概览

```bash
curl -s 'localhost:8081/api/v1/analytics/overview?days=30' \
  -H 'Authorization: Bearer orik_...'
```

- **权限与能力开关**：通过通用管理鉴权链（支持 `Authorization: Bearer orik_...` API Key，或 `ori_session` + `X-Org-ID` 会话并自动附带 `Cache-Control: no-store`），要求 `stats:read` 权限（组织 `owner`/`admin`/`member`/`viewer` 角色均具备）；当 `FEATURE_ANALYTICS=false` 时不挂载，返回 `404`。
- **查询参数**：
  - `days`：可选，仅接受 `7`（默认）、`30`、`90`（基于当前 UTC 自然日 `to` 计算当期 `[to-(days-1), to]` 与对比上期 `[to-(2*days-1), to-days]`）；传入其他值直接拦截并返回 `400 {"code":"INVALID_REQUEST","message":"days must be one of 7, 30, 90","details":{"field":"days"}}`。

示例响应（截断部分列表）：

```json
{
  "days": 7,
  "from": "2026-11-22",
  "to": "2026-11-28",
  "previous_from": "2026-11-15",
  "previous_to": "2026-11-21",
  "summary": {
    "clicks": 320,
    "bot_clicks": 24,
    "previous_clicks": 250,
    "previous_bot_clicks": 20,
    "clicks_change_pct": 28,
    "human_clicks_change_pct": 28.7,
    "unique_visitors": 148,
    "previous_unique_visitors": 120,
    "unique_visitors_change_pct": 23.3,
    "total_links": 18,
    "active_links": 15,
    "disabled_links": 1,
    "expired_links": 1,
    "banned_links": 1,
    "link_usage": 12,
    "link_quota": 100
  },
  "daily": [
    {
      "day": "2026-11-22",
      "clicks": 40,
      "bot_clicks": 3,
      "visitors": 19,
      "previous_day": "2026-11-15",
      "previous_clicks": 32,
      "previous_bot_clicks": 2,
      "previous_visitors": 15,
      "ma7_clicks": 36.14,
      "ma7_human_clicks": 33.43
    }
  ],
  "dimensions": {
    "referrers_total": 296,
    "countries_total": 296,
    "browsers_total": 296,
    "devices_total": 320,
    "os_total": 296,
    "triggers_total": 296,
    "referrers": [{"value":"news.ycombinator.com","clicks":120,"previous_clicks":90}],
    "countries": [{"value":"CN","clicks":180,"previous_clicks":140}],
    "devices": [{"value":"desktop","clicks":160,"previous_clicks":120}],
    "os": [{"value":"macos","clicks":110,"previous_clicks":85}],
    "browsers": [{"value":"chrome","clicks":140,"previous_clicks":100}],
    "triggers": [{"value":"click","clicks":250,"previous_clicks":200},{"value":"qr","clicks":46,"previous_clicks":30}]
  },
  "top_links": [
    {
      "rank": 1,
      "code": "AbC123xy",
      "url": "https://example.com/landing",
      "title": "主推活动",
      "status": "active",
      "clicks": 150,
      "bot_clicks": 10,
      "previous_clicks": 100,
      "previous_bot_clicks": 8,
      "clicks_change_pct": 50,
      "total_clicks": 980,
      "last_clicked_at": "2026-11-28T11:20:00Z",
      "tags": [{"id":3,"name":"promo","color":"peach"}]
    }
  ],
  "tags": [
    {
      "rank": 1,
      "id": 3,
      "name": "promo",
      "color": "peach",
      "link_count": 5,
      "active_link_count": 4,
      "clicks": 210,
      "bot_clicks": 12,
      "previous_clicks": 140,
      "previous_bot_clicks": 10,
      "clicks_change_pct": 50
    }
  ],
  "untagged": {
    "link_count": 3,
    "active_link_count": 2,
    "clicks": 40,
    "bot_clicks": 4,
    "previous_clicks": 50,
    "previous_bot_clicks": 5,
    "clicks_change_pct": -20
  }
}
```

- **口径说明**（[ADR 0046](adr/0046-org-overview-analytics-dashboard.md)）：
  - **环比字段**：当上期对比基线 `previous <= 0` 时，对应 `*_change_pct` 字段省略（无基准可比）；其余情况保留 1 位小数。
  - **趋势与 7 日均线**：`daily` 按当期完整 UTC 自然日连续补零输出，并利用前置对比上期窗口实现当期首日即平滑的 7 日移动平均（`ma7_clicks`、`ma7_human_clicks`）；90 天窗口的上期对应 91–180 天前数据，若历史分区已按默认 `stats_days = 90` 淘汰则上期自然记为 `0`。
  - **组织日去重访客（UV）**：每日先在组织所有短链间对 `link_visitors_daily.visitor_hash` 去重（同日同访客点击多条同组织短链只计 1 人次），再对窗口内每日 UV 求和，不做跨天去重。
  - **维度真实分母与排名**：`dimensions` 中的 `referrers`、`countries`、`browsers` 返回 Top 10，`devices` / `os` / `triggers` 返回固定全量分类（自动补 0）；`*_total` 由 SQL `GROUPING SETS` 产出的未截断当期真实总计，确保比例计算分母不受 Top N 截断失真。
  - **Top 热门短链与按标签维度聚合**：`top_links`（最多 10 条）和 `tags`（最多 12 个标签 + `untagged` 未打标汇总）均剔除已移入回收站的短链（`deleted_at IS NULL`）；因短链与标签为多对多关系，同一短链可绑定多个标签，各标签点击之和允许自然重叠而不强行拆半分摊。

## 能力发现与回调跳转

`GET /api/v1/capabilities` 始终注册、无需鉴权，响应带 `Cache-Control: no-store`，内容由服务端实际挂载的 `AuthMethod` 与 `Module` 自动推导（[ADR 0029](adr/0029-modular-feature-plugins.md)）：

```json
{
  "auth_methods": [
    {
      "id": "oidc",
      "kind": "redirect",
      "login_url": "/api/v1/auth/oidc/login",
      "link_url": "/api/v1/auth/oidc/link"
    },
    {
      "id": "email",
      "kind": "email_otp",
      "send_code_url": "/api/v1/auth/email/send-code",
      "verify_code_url": "/api/v1/auth/email/verify",
      "bind_url": "/api/v1/auth/email/bind"
    },
    {
      "id": "phone",
      "kind": "phone_otp",
      "send_code_url": "/api/v1/auth/phone/send-code",
      "verify_code_url": "/api/v1/auth/phone/verify",
      "bind_url": "/api/v1/auth/phone/bind"
    }
  ],
  "features": {
    "analytics": true,
    "webhooks": true,
    "risk_scan": true,
    "email": false
  },
  "public_base_url": "http://127.0.0.1:8080"
}
```

未配置 `console.public_base_url` 时省略 `public_base_url`；未配置登录插件时 `auth_methods` 为 `[]`。前端控制台据该端点动态渲染登录按钮、侧边栏菜单与统计控件。

所有跳转型登录插件（`/api/v1/auth/{id}/login`，例如 `/api/v1/auth/oidc/login` 与 `/api/v1/auth/github/login`）支持可选查询参数 `?return_to=/...`：

- 仅接受以单个 `/` 开头的相对路径，拒绝 `//`、`\`、控制字符、超过 256 字节以及 `/api`、`/api/*`、`/r`、`/r/*`，不合法返回 `400`。
- 合法值随 `state`/`nonce` 一起写入 HMAC 签名的流程 Cookie。回调建完会话并写入 `ori_session` 后，若 `return_to` 非空则返回 `302 Found` 跳回该相对路径；省略时维持原样返回 `200 OK` JSON，兼容现有脚本和 `curl` 流程。

## OIDC 登录

只有在 `console.auth.oidc.issuer`、`console.auth.oidc.client_id`、`OIDC_CLIENT_SECRET` 与 `console.public_url` 全部配置时，console 才注册 OIDC 登录和回调路由（回调自动推导为 `{console.public_url}/api/v1/auth/oidc/callback`）；全空时不挂载路由，只配一部分时启动失败。两个端点都不走 API Key 鉴权和按租户限流，响应一律带 `Cache-Control: no-store`，并且只接受 `GET`（`HEAD` 返回 405，避免探针消费授权码）。

发起登录：

```bash
curl -i -c cookies.txt localhost:8081/api/v1/auth/oidc/login
```

返回 `302 Found`，`Location` 指向身份提供方的授权端点（带 `response_type=code`、`scope=openid email profile`、随机 `state`、PKCE `S256` 的 `code_challenge` 和随机 `nonce`），同时写入短期流程 Cookie `ori_oidc_flow`：

- `HttpOnly`、`SameSite=Lax`、`Path=/api/v1/auth/oidc/callback`、`Max-Age=600`（10 分钟）。
- `console.public_url` 为 `https://` 时带 `Secure`；本地 HTTP 开发和冒烟（`http://127.0.0.1:...`）不带 `Secure`。
- 值是 HMAC 签过的，客户端不能改 `state`、PKCE verifier、nonce 或过期时间。

回调建会话：

```http
GET /api/v1/auth/oidc/callback?code=...&state=...
Cookie: ori_oidc_flow=...
```

服务端行为：

1. 读取流程 Cookie。缺失、HMAC 不符、损坏或超过 10 分钟返回 `400 {"code":"INVALID_LOGIN_STATE","message":"invalid login state"}`，并且不写 `Set-Cookie`，避免清掉浏览器里仍有效的登录。
2. 常量时间比对回调 `state` 与流程 Cookie 中的 `state`。不符同样返回 400，不删除 Cookie，也不联系身份提供方。
3. `state` 相符后立即删除一次性流程 Cookie。上游返回 `error` 参数（如 `access_denied`）返回 `401 {"code":"AUTHENTICATION_FAILED","message":"authentication failed"}`；缺少 `code` 返回 `400 {"code":"MISSING_AUTHORIZATION_CODE","message":"missing authorization code"}`。
4. 用 `code` 和 PKCE `code_verifier` 向令牌端点换令牌，用 `go-oidc` 校验 ID Token 的签名（JWKS）、`iss`、`aud`、`exp`，再与流程 Cookie 中的 `nonce` 做常量时间比对。ID Token 只在回调里消费一次，不持久化。
5. 按 `(issuer, subject)` 在 PostgreSQL 里查找或创建用户（不按邮箱自动关联不同提供方）。再次登录只在新声明非空时覆盖邮箱和昵称；邮箱缺失时保留原来的 `email_verified`，同一邮箱已经验证过的不会被后来的 `false` 降回去。如果本次已校验的 ID Token 同时满足 `email_verified` 为 `true` 且邮箱非空，会在同一事务里把该邮箱名下尚未过期、未撤销的待兑现组织邀请全部兑现成 `memberships`（已经是组织成员时保留原有角色）。每次登录都用 `crypto/rand` 签发全新的服务端会话令牌（`oris_` 加 64 位小写十六进制，库里只存 SHA-256，默认有效期 7 天）。
6. 写入会话 Cookie `ori_session`（`HttpOnly`、`SameSite=Lax`、`Path=/api/`、`Max-Age` 取数据库时钟下 `expires_at - now()`，`console.public_url` 为 `https://` 时带 `Secure`），返回 `200 OK` 和用户摘要：

```json
{
  "user": {
    "id": 1,
    "email": "alice@example.com",
    "name": "Alice"
  },
  "expires_at": "2026-11-28T14:15:00Z"
}
```

响应体不包含会话明文令牌。授权码过期/重放或 ID Token 校验失败返回 `401 {"code":"AUTHENTICATION_FAILED","message":"authentication failed"}`；身份提供方不可达、JWKS 拉取失败、令牌端点返回 `server_error` / `temporarily_unavailable`、5xx 或客户端密钥配置错误返回 `502 {"code":"PROVIDER_UNAVAILABLE","message":"identity provider unavailable"}`；超时返回 `504 REQUEST_TIMEOUT`。

## GitHub OAuth 2.0 登录

只有在 `console.auth.github.client_id`、`GITHUB_CLIENT_SECRET` 与 `console.public_url` 全部配置时，console 才注册 GitHub 登录和回调路由（回调自动推导为 `{console.public_url}/api/v1/auth/github/callback`；全空返回 404，只配一部分时启动失败），可与 OIDC 独立启用或同时启用。两个端点同样不走 API Key 鉴权和按租户限流，响应一律带 `Cache-Control: no-store` 且只接受 `GET`。

- `GET /api/v1/auth/github/login`：返回 `302 Found` 跳转到 `https://github.com/login/oauth/authorize`（`scope=read:user user:email`，带随机 `state` 与 PKCE `S256` `code_challenge`，**不传 `nonce`**），并写入短期 `ori_github_flow` Cookie（`Path=/api/v1/auth/github/callback`、`HttpOnly`、`SameSite=Lax`、`Max-Age=600`、`console.public_url` 为 `https://` 时带 `Secure`）。
- `GET /api/v1/auth/github/callback`：校验 `ori_github_flow` Cookie 与 `state` 后立即清除该 Cookie；用 `code` + PKCE `code_verifier` 换取 GitHub access token，再在线调用 `GET /user`（取不可变的数字用户 `id` 作为 `subject`、`name` 为空时回退到 `login`）与 `GET /user/emails`（只信任 `primary` 且 `verified` 的主邮箱），以 `(issuer="https://github.com", subject="<numeric id>")` 查找或创建用户、按已验证主邮箱兑现待兑现邀请，并签发同一个 `ori_session` 服务端会话（access token 只在本请求使用，不落库、不打日志）。
- 与标准 OIDC 的协议差异对照：

| 对比维度 | 标准 OIDC（Dex） | GitHub 纯 OAuth 2.0 |
| --- | --- | --- |
| 发现与密钥 | `console.auth.oidc.issuer` + `/.well-known/openid-configuration` 与 JWKS | 无发现文档，硬编码官方授权/令牌/REST 地址 |
| 身份承载与重放防护 | 签名 JWT（ID Token）+ `nonce` 常量时间比对 | 无 ID Token 与 `nonce`；换回 `access_token` 后在线查 API |
| 令牌端点错误语义 | HTTP 400（`invalid_grant` 等） | 授权码/凭据错误常返回 **HTTP 200** + 表单 `error=...` |
| 主体与邮箱验证 | 声明自带 `sub`、`email`、`email_verified` | `/user` 缺可信验证状态，须调 `/user/emails` 取 `primary && verified` |

- 账号隔离：按 `(issuer, subject)` 区分身份，GitHub 与 OIDC 即使主邮箱相同也不会自动合并成同一个平台用户。

## 手机号短信验证码登录（Phone OTP）

配置 `console.auth.phone_otp.provider`（`webhook` 或本地开发用 `log`）后，console 注册以下两个 `POST` 端点（未配置时返回 404），与 OIDC / GitHub 共享同一套会话底座（[ADR 0030](adr/0030-phone-otp-and-vertical-console-assembly.md)）。Cookie 的 `Secure` 属性同样按 `console.public_url` 是否 `https://` 自动推导；两个端点均受鉴权前 IP 限流与 `CrossOriginProtection` 保护，响应一律带 `Cache-Control: no-store`。

### 发送验证码

```bash
curl -i -X POST localhost:8081/api/v1/auth/phone/send-code \
  -H 'Content-Type: application/json' \
  -d '{"phone":"+8613800138000"}'
```

- `phone` 必填，必须满足严格 E.164 格式（`^\+[1-9][0-9]{6,14}$`），否则返回 `400 {"code":"INVALID_PHONE","message":"invalid phone","details":{"field":"phone"}}`。
- 同一手机号在冷却期（默认 60s）或近 1 小时发送次数达到上限（默认 5 次）时返回 `429 Too Many Requests` + `Retry-After`（整数秒），错误码为 `OTP_COOLDOWN` 或 `OTP_RATE_LIMITED`（附 `details.retry_after`）。
- 短信同步发送失败时自动回滚刚写入的挑战行（不消耗冷却期与小时额度），网关错误返回 `502 PROVIDER_UNAVAILABLE`，超时返回 `504 REQUEST_TIMEOUT`。
- 成功返回 `200 OK`：`{"expires_in":300,"cooldown_seconds":60}`（绝不返回验证码明文）。

### 核验验证码并建会话

```bash
curl -i -c cookies.txt -X POST localhost:8081/api/v1/auth/phone/verify \
  -H 'Content-Type: application/json' \
  -d '{"phone":"+8613800138000","code":"123456"}'
```

- `phone` 格式非法返回 `400 {"code":"INVALID_PHONE","message":"invalid phone","details":{"field":"phone"}}`；`code` 不是 6 位数字返回 `400 {"code":"OTP_INVALID","message":"invalid verification code","details":{"field":"code"}}`。
- 验证码不存在、已过期、不匹配、已被消费或错误达到上限（默认 5 次自动作废）一律返回 `401 {"code":"OTP_INVALID","message":"invalid verification code"}`；并发重放受数据库行锁串行化，保证一码仅生效一次。
- 核验通过后以 `(issuer="urn:ori:phone", subject="<E.164>", email="", email_verified=false, name="+86****8000")` 签发统一 `ori_session` Cookie 并返回 `200 OK` `loginResponse` JSON（不自动兑现邮箱邀请；用户随后可访问 `/api/v1/me` 或自助 `POST /api/v1/orgs`）。

## 邮箱一次性验证码登录（Email OTP）

配置 `console.auth.email_otp.provider`（`smtp` 复用顶层 `smtp` 发信配置，或本地开发用 `log`）后，console 注册以下两个 `POST` 端点（未配置时返回 404），与 OIDC / GitHub / Phone OTP 共用统一 `otp_challenges` 防刷状态机与会话底座（[ADR 0037](adr/0037-email-otp-and-unified-otp-challenges.md)）。两个端点均受鉴权前 IP 限流与 `CrossOriginProtection` 保护，响应一律带 `Cache-Control: no-store`。

### 发送邮箱验证码

```bash
curl -i -X POST localhost:8081/api/v1/auth/email/send-code \
  -H 'Content-Type: application/json' \
  -d '{"email":"alice@example.com"}'
```

- `email` 必填，需满足规范小写邮箱格式，否则返回 `400 {"code":"INVALID_EMAIL","message":"invalid email","details":{"field":"email"}}`。
- 同一邮箱在冷却期（默认 60s）或近 1 小时发送次数达到上限（默认 5 次）时返回 `429 Too Many Requests` + `Retry-After`（整数秒），错误码为 `OTP_COOLDOWN` 或 `OTP_RATE_LIMITED`（附 `details.retry_after`）。
- 邮件同步发送失败时自动回滚刚写入的挑战行（不消耗冷却期与小时额度），发信错误返回 `502 PROVIDER_UNAVAILABLE`，超时返回 `504 REQUEST_TIMEOUT`。
- 成功返回 `200 OK`：`{"expires_in":300,"cooldown_seconds":60}`（绝不返回验证码明文）。

### 核验邮箱验证码并建会话

```bash
curl -i -c cookies.txt -X POST localhost:8081/api/v1/auth/email/verify \
  -H 'Content-Type: application/json' \
  -d '{"email":"alice@example.com","code":"123456"}'
```

- `email` 格式非法返回 `400 {"code":"INVALID_EMAIL","message":"invalid email","details":{"field":"email"}}`；`code` 不是 6 位数字返回 `400 {"code":"OTP_INVALID","message":"invalid verification code","details":{"field":"code"}}`。
- 验证码不存在、已过期、不匹配、已被消费或错误达到上限（默认 5 次自动作废）一律返回 `401 {"code":"OTP_INVALID","message":"invalid verification code"}`；并发重放受数据库行锁串行化，保证一码仅生效一次。
- 核验通过后产出 `(issuer="urn:ori:email", subject="<email>", email="<email>", email_verified=true, LinkByVerifiedEmail=true)`：若平台内已存在 `email_verified=true` 的同邮箱账号（如历史 OIDC/GitHub 用户），自动将该邮箱 OTP 身份关联到同一 `user_id`（保留原昵称与组织成员关系）；若仅有未验证邮箱记录或无匹配记录，则新建独立用户。同时自动兑现该邮箱名下待加入的指定邮箱组织邀请并签发统一 `ori_session` Cookie。

## 当前用户与登出

启用任意用户登录方式（OIDC、GitHub、Email OTP 或 Phone OTP）后，console 同时注册 `GET /api/v1/me` 和 `POST /api/v1/auth/logout`（全部未配置时返回 404）。两个端点只认唯一的 `ori_session` Cookie，不走 `X-Org-ID` 校验和按租户限流，响应一律带 `Cache-Control: no-store`。同名 Cookie 多于一份时返回 401，不查询、不吊销。

### 查询当前用户

```bash
curl -s -b cookies.txt localhost:8081/api/v1/me
```

不需要传 `X-Org-ID`（传了也会忽略），即使尚未加入任何组织也能调用；只带 `Authorization: Bearer orik_...` 而没有有效会话 Cookie 时返回 `401 {"code":"UNAUTHORIZED","message":"unauthorized"}`。成功返回 `200 OK`：

```json
{
  "user": {
    "id": 1,
    "email": "alice@example.com",
    "name": "Alice"
  },
  "expires_at": "2026-11-28T14:15:00Z",
  "organizations": [
    {
      "id": 1,
      "name": "acme",
      "role": "owner",
      "link_usage": 12,
      "link_quota": 1000
    }
  ]
}
```

尚未加入任何组织时 `organizations` 为 `[]`。

### 登出

```bash
curl -i -X POST -b cookies.txt -c cookies.txt localhost:8081/api/v1/auth/logout
```

经过 `http.CrossOriginProtection` 检查，跨站 `POST` 返回 `403 {"code":"CSRF_REJECTED","message":"cross-origin request rejected"}`（不吊销会话也不清 Cookie）。同源或非浏览器请求在数据库里将当前会话标记为已吊销并清除 `ori_session` Cookie，返回 `204 No Content`。无 Cookie、Cookie 格式无效或已吊销时同样返回 204（幂等）。请求里有多份 `ori_session` 时返回 401，不吊销、也不清 Cookie。登出后，下一次 `/api/v1/me` 立刻返回 401。管理 API 在 `X-Org-ID` 合法时立刻返回 401；`X-Org-ID` 缺失或非法时仍返回 400，不因会话已失效而改成 401。

## 个人账号设置与多身份 / 多设备会话（ADR 0039）

启用任意用户登录方式（OIDC、GitHub、Email OTP 或 Phone OTP）后，`console` 同步注册 `/api/v1/account/*` 与各已启用方式的 `/link`·`/bind` 绑定入口（全部未启用时返回 404）。所有端点仅认唯一 `ori_session` Cookie，不要求 `X-Org-ID`；所有 `POST`/`PATCH`/`DELETE` 均经过 `http.CrossOriginProtection` 校验，响应统一附带 `Cache-Control: no-store`。

### 更新个人资料（展示昵称）

```bash
curl -s -X PATCH -b cookies.txt \
  -H 'Content-Type: application/json' \
  -d '{"name":"Alice"}' \
  localhost:8081/api/v1/account/profile
```

- 请求体字段 `name` 经 `TrimSpace` 后须为 1..100 UTF-8 字节且不得含控制字符（`\x00-\x1f`、`\x7f`），否则返回 `400 {"code":"INVALID_USER_NAME","message":"invalid user name","details":{"field":"name"}}`。
- 成功返回 `200 OK`：`{"user":{"id":1,"email":"alice@example.com","name":"Alice"}}`。
- 主档非空 `name` 与 `email` 一旦确立（含用户自行修改昵称），后续任意登录或绑定操作均只在原字段为空时补全，绝不覆写。

### 查询已绑定登录身份

```bash
curl -s -b cookies.txt localhost:8081/api/v1/account/identities
```

返回 `200 OK`：

```json
{
  "items": [
    {
      "id": 10,
      "provider": "oidc",
      "issuer": "http://127.0.0.1:5556/dex",
      "label": "alice@example.com",
      "email": "alice@example.com",
      "email_verified": true,
      "created_at": "2026-11-28T00:00:00Z"
    }
  ]
}
```

- 原始 `subject` 不在响应中明文暴露；手机号等非邮箱凭据会脱敏为 `label`（如 `+86****8000`）。

### 在已登录态绑定新身份（OAuth Link / OTP Bind）

- **OAuth 2.0 / OIDC 跳转绑定（`POST /api/v1/auth/{id}/link`，如 `oidc`、`github`）**：
  - 由已登录会话通过同源 `fetch` 发起 `POST`（受 `CrossOriginProtection` 与会话守卫保护），响应 `200 OK`：`{"authorize_url":"..."}`，并写入带 HMAC 签名及当前 `BindUserID` 的短期流 Cookie；前端随后整页跳转至 `authorize_url`。
  - 外部提供方回跳 `/api/v1/auth/{id}/callback` 时，**先于 `Exchange` 核验当前请求的 `ori_session` 是否仍有效且所属 `user_id` 等于流 Cookie 中的 `BindUserID`**，不匹配则直接记录 `account.identity_link_session_mismatch` 并 `302` 重定向至 `/settings/account?bind_status=error&provider={id}&bind_error=session_mismatch`（阻断 Link CSRF）。
  - 通过后以独立事务绑定到当前账号，并 `302` 重定向回 `/settings/account`：
    - 成功：`?bind_status=success&provider={id}`（同一账号重复绑定同一凭据额外带 `&already_bound=1`）。
    - 冲突：`?bind_status=error&provider={id}&bind_error=conflict`（该外部凭据已属于平台内另一个 `user_id`，拒绝自动合并账号）。
    - 其他：`bind_error` 取 `cancelled` / `timeout` / `provider_unavailable` / `auth_failed` / `internal`。
- **邮箱 / 手机 OTP 绑定（`POST /api/v1/auth/email/bind`、`POST /api/v1/auth/phone/bind`）**：
  - 先复用公开 `send-code` 接口发送 6 位验证码，再在已登录态带着对应目标字段（`email` 或 `phone`）与 `code` 提交到 `/bind`。
  - 核验通过后返回 `200 OK`：`{"identity":{...},"already_bound":false}`。
  - 若该凭据已属于其他账号，返回 `409 Conflict` `{"code":"IDENTITY_ALREADY_BOUND","message":"identity already bound to another account"}`；验证码非法或已过期返回 400/401。
- **邮箱只补全空值规则**：绑定的新凭据若携带 `email_verified=true`，仅在 `users.email == ""`（例如最早由手机号注册的账号）时顺带补全主档邮箱，不覆盖已有 `users.email`，也不在绑定动作内静默兑现待处理邮箱邀请。

### 解绑登录身份

```bash
curl -i -X DELETE -b cookies.txt localhost:8081/api/v1/account/identities/10
```

- 服务端先在数据库内锁住当前用户的 `users` 主档行（`SELECT ... FOR UPDATE`）再校验剩余凭据数量，防止并发解绑两份凭据导致账号陷入无登录方式死锁。
- 成功删除返回 `204 No Content`（不自动吊销当前会话）。
- 仅剩最后 1 个登录身份时返回 `409 Conflict` `{"code":"LAST_IDENTITY_REQUIRED","message":"account must keep at least one login method"}`；目标 ID 非正整数返回 `400 {"code":"INVALID_REQUEST","message":"invalid identity id"}`；不属于当前用户或不存在返回 `404 {"code":"IDENTITY_NOT_FOUND","message":"identity not found"}`。

### 查询活跃会话（多设备管理）

```bash
curl -s -b cookies.txt localhost:8081/api/v1/account/sessions
```

返回按最近活跃时间倒序排列（最多 100 条未吊销、未过期会话）的 `200 OK`：

```json
{
  "items": [
    {
      "id": 42,
      "device": "mobile",
      "os": "android",
      "browser": "chrome",
      "last_ip": "127.0.0.1",
      "current": true,
      "created_at": "2026-11-28T00:00:00Z",
      "last_seen_at": "2026-11-28T00:10:00Z",
      "expires_at": "2026-12-05T00:00:00Z"
    }
  ]
}
```

- `device`/`os`/`browser` 由 `internal/click.SummarizeUserAgent` 统一解析；`last_seen_at` 在会话鉴权读路径以 **5 分钟节流窗口** 异步尽力更新（`sessions.last_seen_at` 不建索引，保留 PostgreSQL HOT Update）。

### 下线指定设备 / 一键踢出其余所有设备

```bash
# 踢出指定历史/其他设备（返回 204）
curl -i -X DELETE -b cookies.txt localhost:8081/api/v1/account/sessions/41

# 踢出除当前会话以外的全部其他设备（返回 200 {"revoked_count":2}）
curl -s -X DELETE -b cookies.txt localhost:8081/api/v1/account/sessions
```

- `DELETE /api/v1/account/sessions/{id}` 禁止传入当前会话 ID：若 `{id}` 等于当前会话，返回 `400 Bad Request` `{"code":"CANNOT_REVOKE_CURRENT_SESSION","message":"cannot revoke current session; use logout instead"}`（请改用 `POST /api/v1/auth/logout`）。
- ID 非正整数返回 `400 {"code":"INVALID_REQUEST","message":"invalid session id"}`；会话不存在、已过期、已吊销或不属于当前用户返回 `404 {"code":"SESSION_NOT_FOUND","message":"session not found"}`。
- 成功下线后，被踢设备的 `ori_session` 在下一次请求立刻失效（401）。

## 成员管理

启用任意用户登录方式后，console 同时注册以下成员管理接口（全部未配置时返回 404）。三个接口都走管理 API 鉴权链（要求 `ori_session` + `X-Org-ID`、受按租户限流和 `CrossOriginProtection` 保护，响应带 `Cache-Control: no-store`）。API Key 永远不包含 `members:read` / `members:write` scope，携带有效 API Key 访问这三个接口固定返回 `403 {"code":"FORBIDDEN","message":"forbidden"}`。

### 列出成员

```bash
curl -s -b cookies.txt -H 'X-Org-ID: 1' localhost:8081/api/v1/members
```

需要 `members:read`（`owner`、`admin`、`member`、`viewer` 均可）。按 `user_id` 升序返回当前组织的全部成员：

```json
{
  "items": [
    {
      "user_id": 1,
      "email": "alice@example.com",
      "name": "Alice",
      "role": "owner",
      "joined_at": "2026-11-22T04:00:00Z"
    }
  ]
}
```

### 修改成员角色

```bash
curl -i -X PATCH -b cookies.txt -H 'X-Org-ID: 1' \
  -H 'Content-Type: application/json' \
  -d '{"role":"member"}' \
  localhost:8081/api/v1/members/2
```

需要 `members:write`（`owner`、`admin`）。成功后返回 `200 OK` 和更新后的单个成员对象；修改在数据库提交，目标成员原有会话的下一次请求立刻按新角色生效。

资源级规则与错误码：

- `owner` 可以修改任何成员的角色（含自我降级），但不能把组织最后一名 `owner` 降成非 `owner`（返回 `409 {"code":"LAST_OWNER_REQUIRED","message":"organization must have at least one owner"}`）。
- `admin` 不能修改 `owner`，也不能把任何人（包括不存在的目标）设为 `owner`，否则返回 `403 {"code":"MEMBER_FORBIDDEN","message":"forbidden"}`；可以修改 `admin`、`member`、`viewer`（含自我降级）。
- `{user_id}` 非正整数、JSON 非法、包含未知字段或 `role` 非法时返回 `400`；目标用户不属于当前组织返回 `404 {"code":"MEMBER_NOT_FOUND","message":"member not found"}`。

### 移出成员

```bash
curl -i -X DELETE -b cookies.txt -H 'X-Org-ID: 1' \
  localhost:8081/api/v1/members/2
```

需要 `members:write`（`owner`、`admin`）。成功返回 `204 No Content`，无响应体。只删除当前组织的 `memberships` 行，不吊销该用户的会话：

- 被移出成员的现有会话再带当前组织的 `X-Org-ID` 访问任何管理接口，下一次请求立刻返回 `404 {"code":"ORG_NOT_FOUND","message":"organization not found"}`，`GET /api/v1/me` 里也不再包含该组织。
- 该用户在其他组织中的成员关系和会话访问不受影响。
- `admin` 不能移出 `owner`（返回 `403 {"code":"MEMBER_FORBIDDEN","message":"forbidden"}`）；不能移出组织最后一名 `owner`（返回 `409 {"code":"LAST_OWNER_REQUIRED","message":"organization must have at least one owner"}`）；目标不是当前组织成员返回 `404 {"code":"MEMBER_NOT_FOUND","message":"member not found"}`。

## 租户自助闭环（组织、邀请与 API Key）

配置完整 `OIDC_*` 或 `GITHUB_*` 之一后，console 同时注册以下自助管理接口（详见 [ADR 0021](adr/0021-tenant-self-service-and-web-console.md)）。

### 自助创建组织

```bash
curl -i -X POST -b cookies.txt \
  -H 'Content-Type: application/json' \
  -d '{"name":"Acme Corp"}' \
  localhost:8081/api/v1/orgs
```

- 只认唯一的 `ori_session` Cookie，不要求 `X-Org-ID`，拒绝带 `Authorization` 头的请求（返回 401）；经过 `http.CrossOriginProtection` 检查，支持可选 `Idempotency-Key`（用户作用域，[ADR 0043](adr/0043-openapi-contract-and-idempotency-keys.md)），响应带 `Cache-Control: no-store`。
- 名称去除首尾空白后不能为空且不超过 100 字节（否则 `400 {"code":"INVALID_ORG_NAME","message":"...","details":{"field":"name"}}`）；每个用户作为 `owner` 最多拥有 10 个组织（并发加行锁校验，超限返回 `409 {"code":"ORG_LIMIT_EXCEEDED","message":"organization limit exceeded"}`）。
- 成功在同一事务内创建 `tenants` 与 `memberships(role='owner')`，返回 `201 Created`：`{"id":2,"name":"Acme Corp","role":"owner","created_at":"..."}`。

### 组织邀请管理与直兑（ADR 0021、ADR 0036）

管理端三个接口走管理 API 鉴权链（要求 `ori_session` + `X-Org-ID`，受限流和跨站写保护），权限沿用 `members:read` / `members:write`；直兑预览与接受两个接口走 `IPRateLimit` + `CrossOriginProtection` + `Cache-Control: no-store`，免传 `X-Org-ID`：

- `GET /api/v1/invitations`（需要 `members:read`）：按 `id` 降序返回当前组织的全部邀请，含派生状态 `status`（`pending`/`accepted`/`revoked`/`expired`）、`email`（无邮箱直兑链接为空串）、`invited_by`、`created_at`、`expires_at`、`accepted_at`、`revoked_at`（绝不返回 `invite_token` 或 `token_hash`）。
- `POST /api/v1/invitations`（需要 `members:write`）：请求体 `{"email":"bob@example.com","role":"member","expires_at":"..."}`（`email` 可省略或传空串以生成不限邮箱的直兑邀请链接；`expires_at` 可选，须为将来时间）。自动写入 `invited_by = 当前用户 ID`；遵循角色等级（`admin` 不可邀请 `owner`，返回 403）；指定邮箱时同组织同邮箱已存在待兑现邀请返回 409（无邮箱直兑链接可并存多条）。响应返回 `201 Created` 与仅此一次出现明文的 `"invite_token":"orii_<64位hex>"`。指定邮箱邀请在同事务原子入队 `invitation.email` 任务（配置 `smtp.host` 时异步发送含 `/invitations/accept?token=...` 直兑链接的邮件，任务进入 `done`/`dead` 终态时原子剔除载荷里的 `token`），且保留受邀人用同已验证邮箱经 OIDC/GitHub 登录时自动被动兑现的能力；无邮箱邀请不入队发信且不触发登录自动兑现。
- `DELETE /api/v1/invitations/{id}`（需要 `members:write`）：撤销当前组织的待兑现邀请，成功返回 `204 No Content`。跨组织或不存在返回 404；非 `pending` 状态返回 409；`admin` 不可撤销 `owner` 邀请（403）。
- `POST /api/v1/invitations/preview`（公开或已登录双态，拒绝跨站 403）：请求体 `{"token":"orii_..."}`（通过请求体传递避免明文令牌进入访问日志与 `Referer`）。令牌格式非法、不存在、已撤销、被取代、他人已兑现或组织已删统一返回 `404 {"code":"INVITATION_INVALID","message":"invitation is invalid or unavailable"}`（防枚举）；有效待兑现或已过期返回 `200 OK` 脱敏摘要：`organization_name`、`role`、`requires_email`、可选 `masked_email`（如 `a***e@example.com`）、可选 `expires_at`、`expired`（不暴露 `organization_id`）。若携带有效 `ori_session` 且当前用户正是已兑现人且仍为组织成员，则额外返回 `"already_accepted_by_me":true` 与 `"organization_id"`（失效会话静默回退匿名视角，绝不返回 401）。
- `POST /api/v1/invitations/accept`（仅认唯一 `ori_session` Cookie，拒绝 `Authorization` API Key 返回 401）：请求体 `{"token":"orii_..."}`。已过期返回 `410 {"code":"INVITATION_EXPIRED","message":"invitation has expired"}`；指定邮箱邀请要求当前用户在 `user_identities` 中拥有一致且 `email_verified=true` 的记录，否则返回 `403 {"code":"INVITATION_EMAIL_MISMATCH","message":"invitation email does not match your verified account email"}`（手机号 OTP 仅可接受无邮箱邀请）；接受 `owner` 邀请受 `DefaultMaxOwnedOrgs`（10 个）上限校验，超限返回 `409`；其它无效态统一返回 `404`。成功返回 `200 OK`：`{"organization_id":1,"organization_name":"acme","role":"member","already_member":false}`；若已是该组织成员则返回 `already_member:true` 并保持原有角色不降级（无邮箱链接此时不消耗一次性令牌）。

### 组织 API Key 自助管理

三个接口均走管理 API 鉴权链，使用新增权限 `apikeys:read` / `apikeys:write`（**仅授 `owner` 与 `admin` 会话**；API Key 永远不能拥有这两个 scope，携带 API Key 调用一律 403），响应一律带 `Cache-Control: no-store`：

- `GET /api/v1/api-keys`（需要 `apikeys:read`）：返回当前组织全部 API Key 的元数据（`id`、可选 `name`、`scopes`、`status`、`created_by`、`created_at`、可选 `last_used_at`、`expires_at`、`revoked_at`），永不返回明文或哈希。`last_used_at` 在密钥通过鉴权时按 5 分钟节流窗口更新。
- `POST /api/v1/api-keys`（需要 `apikeys:write`）：请求体 `{"name":"prod-ci","scopes":["links:read","links:write"],"expires_at":"..."}`（`name` 可选，最长 100 字节且不可含控制字符；`scopes` 必填且仅允许 `links:read`/`links:write`/`stats:read`；`expires_at` 可选且须为将来时间）。写入 `created_by = 当前用户 ID`，返回 `201 Created` 与仅此一次出现的明文 `"api_key":"orik_..."`。
- `DELETE /api/v1/api-keys/{id}`（需要 `apikeys:write`）：按 `(id, tenant_id)` 隔离吊销当前组织的 API Key，成功返回 `204 No Content`（立即生效）；其他组织或不存在的 ID 返回 404，已吊销返回 409。

### 组织操作审计日志

```bash
curl -i -b cookies.txt -H 'X-Org-ID: 1' \
  'localhost:8081/api/v1/audit-logs?limit=20&action=link.ban&target_type=link&target_id=AbC123xy'
```

- 需要 `audit:read`（**仅授 `owner` 与 `admin` 会话**；`member`、`viewer` 与任何 API Key 一律返回 403），走管理 API 鉴权链并附带 `Cache-Control: no-store`（详见 [ADR 0023](adr/0023-audit-logs.md)、[ADR 0044](adr/0044-link-search-trgm-and-audit-partition-query.md)）。
- 列表固定按 `(created_at DESC, id DESC)` 倒序返回，默认自动限定近 30 天时间窗以配合月分区裁剪与零 `Sort` 扫描：
  - `limit`：每页条数，默认 `20`，最大 `100`，非法值返回 `400 {"code":"INVALID_REQUEST","message":"invalid limit"}`。
  - `from` / `to`：可选 RFC3339 起止时间戳。未传 `from` 时以 `to`（若传）或当前 UTC 时刻自动回推 `30` 天；要求 `from <= to` 且单次查询跨度不超过 `366` 天，否则返回 `400 INVALID_REQUEST`。
  - `action`：可选动作过滤，枚举值：`org.create`、`tenant.limits_update`、`link.create`、`link.update`、`link.delete`、`link.restore`、`link.purge`、`link.ban`、`link.unban`、`tag.create`、`tag.update`、`tag.delete`、`member.role_update`、`member.remove`、`invitation.create`、`invitation.revoke`、`invitation.redeem`、`apikey.issue`、`apikey.revoke`、`webhook.create`、`webhook.update`、`webhook.delete`、`webhook.rotate_secret`、`webhook.test`、`webhook.auto_disable`；非法值返回 `400 INVALID_REQUEST`。
  - `target_type` / `target_id`：可选目标资源过滤。`target_type` 枚举为 `org`、`link`、`tag`、`member`、`invitation`、`api_key`、`webhook`；传 `target_id` 时必须同时传 `target_type`，且 `target_id` 最长 `128` UTF-8 字节。
  - `request_id`：可选精确请求追踪号或后台任务号（`job:<id>`），最长 `128` UTF-8 字节。
  - `meta_key` / `meta_value`：可选元数据 JSONB 精确键值过滤（`metadata @> {meta_key: meta_value}`），必须成对传递；`meta_key` 严格限定为 `url`、`previous_url`、`reason`、`source`、`email`、`role`、`delivery_id`、`disabled_reason` 8 个白名单键，`meta_value` 最长 `2048` UTF-8 字节。
  - `cursor`：可选复合 Keyset 游标（上一页返回的 `next_cursor`，格式为 `<created_at_unix_nano>:<id>`）；旧版单整数游标或格式非法一律返回 `400 {"code":"INVALID_REQUEST","message":"invalid cursor"}`。
- 返回 `200 OK`：`{"items":[...],"next_cursor":"..."}`（无下一页时省略 `next_cursor`）。每项包含 `id`、`actor_kind`（`user` / `api_key` / `operator` / `system`）、可选 `actor_id` / `actor_email` / `actor_name`、`action`、`target_type`、`target_id`、可选 `request_id`（HTTP 请求 ID 或 worker `job:<id>`）、非敏感 `metadata` 对象（其中 `link.update` 仅在真实修改 `url` 时额外记录 `previous_url`）与 `created_at`（UTC RFC3339）。
- 审计事件与业务变更在同一数据库事务内原子提交，仅记录真实发生的状态变更（重复幂等 `ban`/`unban` 或校验失败的写操作不写入审计行）。

## Webhooks

仅当 `console` 同时配置了 64 位小写 hex 主密钥 `WEBHOOK_SECRET_KEY` 且启用了至少一种会话登录方式时，才会挂载 `/api/v1/webhooks*`（任一缺失时路由返回 404，且 `GET /api/v1/capabilities` 返回 `"webhooks":false`）。详见 [ADR 0027](adr/0027-webhooks-and-async-invitation-email.md)。

全部 Webhook 接口走管理 API 鉴权链（`ori_session` + `X-Org-ID` + 按租户限流 + `CrossOriginProtection`），**仅授予 `owner` 与 `admin` 会话**（`webhooks:read` / `webhooks:write`；API Key 永远返回 403），响应一律带 `Cache-Control: no-store`。每个组织最多配置 `5` 个 Webhook（并发加行锁校验，超限返回 `409 {"code":"WEBHOOK_LIMIT_EXCEEDED","message":"webhook limit exceeded"}`）。

### 订阅管理接口

- `GET /api/v1/webhooks`（`webhooks:read`）：按 `id` 降序返回当前组织全部订阅元数据（`id`、`url`、可选 `description`、`events`、`secret_prefix`、`enabled`、`consecutive_failures`、可选 `disabled_reason`/`disabled_at`、可选 `created_by`、`created_at`、`updated_at`）。
- `POST /api/v1/webhooks`（`webhooks:write`）：请求体 `{"url":"https://hooks.example.com/ori","description":"prod","events":["link.created","link.banned"]}`。URL 经过严格 SSRF 校验（禁止内网/回环/元数据网段，只允许 80/443 或 `outbound.allowed_ports` 白名单端口，最长 2048 字节）；`events` 为非空子集（可选：`link.created`、`link.updated`、`link.deleted`、`link.banned`、`link.unbanned`）。成功返回 `201 Created` 与仅出现一次的明文 `"secret":"whsec_<64位hex>"`（AES-256-GCM 密文绑定 `tenant_id` AAD 存库）。
- `PATCH /api/v1/webhooks/{id}`（`webhooks:write`）：部分更新 `url`、`description`、`events`、`enabled`（至少传一个字段）。将 `enabled` 设为 `true` 时会清零 `consecutive_failures` 并清空 `disabled_reason`/`disabled_at`。
- `DELETE /api/v1/webhooks/{id}`（`webhooks:write`）：在单事务内删除 `webhooks` 订阅行并写入 `webhook.delete` 审计日志，返回 `204 No Content`。尚未投递的排队任务回表查不到订阅时自动 `Skip`；关联的历史 `webhook_deliveries` 行不再对管理接口可见，由 worker 周期保留期清理任务分批删除。
- `POST /api/v1/webhooks/{id}/rotate-secret`（`webhooks:write`）：立即生成新密钥覆盖密文并返回 `200 OK` + 新 `"secret":"whsec_..."`。
- `POST /api/v1/webhooks/{id}/test`（`webhooks:write`）：无论订阅当前是否启用，立即入队一条 `webhook.ping` 任务（单次尝试不重试，不影响连续失败计数），返回 `202 Accepted`：`{"job_id":123,"delivery_id":"dlv_123"}`。
- `GET /api/v1/webhooks/{id}/deliveries`（`webhooks:read`）：按 `id` 降序分页查询指定订阅的投递尝试记录（支持 `limit` 默认 20/最大 100、`cursor` 游标），每项含 `id`、`webhook_id`、`job_id`、`delivery_id`、`event`、`attempt`、`status`（`success`/`retry`/`failed`）、可选 `http_status`、`duration_ms`、可选 `error_message`/`response_snippet`（已脱敏截断）、`created_at`。

### 投递格式与 HMAC 签名校验

短链写入路径（`link.created`、`link.updated`、`link.deleted`、`link.banned`、`link.unbanned`）在 PostgreSQL 业务事务内按条件 `enabled = TRUE AND events @> ARRAY[$event]` 原子扇出 `webhook.deliver` 任务到 `jobs` 队列。`console worker` 投递 HTTP POST 请求：

- 固定禁用自动重定向（收到 `3xx` 直接判终态失败），默认单次超时 `5s`，按目标 `host` 令牌桶限速（超限调用 `job.Defer` 延迟调度，不消耗尝试次数）。
- 请求头包含：`Content-Type: application/json; charset=utf-8`、`User-Agent: ori-webhook/1.0`、`X-Ori-Event`、`X-Ori-Delivery: dlv_<job_id>`（同一任务跨重试保持不变，供接收端幂等去重）与 `X-Ori-Signature: t=<unix_sec>,v1=<hex_hmac>`。
- 签名明文为 `"<unix_sec>." + <原始请求体字节>`，使用订阅明文密钥做 `HMAC-SHA256`（十六进制小写）。建议接收端先检查 `|now - t| <= 300s`，再对完整原始请求体计算 HMAC 并用常量时间比较（如 Go `hmac.Equal` / Python `hmac.compare_digest`）。
- 投递结果判定：`2xx` 记成功（并清零 `consecutive_failures`）；网络超时、`408`、`429`、`5xx` 按独立指数退避重试（默认最多 `6` 次）；`3xx`、除 `408`/`429` 外的 `4xx` 与 SSRF 拦截直接标记终态失败。非 `webhook.ping` 终态失败连续达到阈值（默认 `10`，配置 `0` 关闭）时自动熔断停用订阅并写 `webhook.auto_disable` 系统审计日志。

## 跳转

```bash
curl -i localhost:8080/r/AbC123xy
```

成功返回 302，`Location` 是原始 URL。只有 GET 记一次点击。`GET /r/{code}` 也匹配 HEAD（探针、预览、扫描器），HEAD 同样返回 302，但不记点击。查出链接时客户端已经断开的，不记点击。短码不存在、已过期、已停用或已封禁返回 404，响应不区分这几种状态；存储错误返回 500，处理超时返回 504；回源并发已满返回 503（临时过载，可重试），包括普通缓存未命中超过 `redirector.cache_miss_concurrency` 和 Redis 不可用时的回源。错误体都是 JSON。

点击记录带这些元数据：

- 来源：`Referer` 的 host，转小写并去掉一个前导 `www.`；空值记 `direct`，非法或超长记 `other`。
- 设备：`desktop`、`mobile`、`tablet`、`bot`、`other`。
- 客户端：`browser`、`bot`、`cli`、`other`。
- 访客：`HMAC-SHA256(VISITOR_SALT, 按天盐 + IP + User-Agent)` 的前 16 字节。不存原始 IP 和 User-Agent。

客户端 IP 默认取连接地址。只有 `TRUST_PROXY_HEADERS=true` 时才解析 `X-Forwarded-For`：结合 `TRUSTED_PROXY_CIDRS`（配置了可信代理网段时从右往左剥离可信代理跳，否则取最右一段合法 IP），既防客户端伪造，也防止多层反代（CDN + Nginx）导致 UV 塌缩（[ADR 0024](adr/0024-process-boundary-and-ops-isolation.md)）。`VISITOR_SALT` 在 `FEATURE_ANALYTICS=true` 时由 redirector 启动必填，关闭点击统计（`FEATURE_ANALYTICS=false`）时可留空且不启动点击记录器。

## 健康检查

```bash
curl -i localhost:8080/healthz   # redirector 存活
curl -i localhost:8080/readyz    # redirector 就绪
curl -i localhost:8081/healthz   # console 存活
curl -i localhost:8081/readyz    # console 就绪
```

`/healthz` 返回 200 和 `ok`。它是 liveness 探针，故意不访问数据库：依赖抖一下不应该让编排器重启进程。

`/readyz` 就绪时返回 200 和 `ok`，否则返回 503 和 `unavailable`，编排器用它摘流量。两个进程查的东西不一样：

- console 在 1 秒内 Ping PostgreSQL。每个管理请求都要查库鉴权，库不通就一个请求也处理不了。Redis 不探，写缓存失败不影响管理请求成功。
- redirector 不探依赖，启动时连上 PostgreSQL 和 Redis 之后就一直就绪。Redis 故障时它降级查库，数据库故障时缓存命中的链接还能跳；这两个依赖是所有副本共用的，探针失败会把全部副本同时摘掉，降级就变成了全站不可用。依赖故障看 `/metrics`。

关停开始后，两个进程的 `/readyz` 都返回 503，`/healthz` 仍是 200。监听还开着，这段时间进来的请求照常处理，等 `DRAIN_DELAY`（默认 5s）再关。这段等待给主动探测一个周期把副本摘掉。

两个路径都打在进程自己的端口上，公网入口不转发。

## 指标

```bash
curl -i localhost:8080/metrics   # redirector
curl -i localhost:8081/metrics   # console
```

两个进程各自返回 Prometheus 文本格式，指标名相同，用 Prometheus 的 `job` 区分。redirector 暴露 Go 运行时、进程、HTTP、缓存、存储、连接池和点击指标；console 暴露 Go 运行时、进程、HTTP、存储和连接池指标，以及创建、修改、删除时写缓存的计数。目前暴露的指标：

- `ori_http_requests_total`、`ori_http_request_duration_seconds`（`method` 为 `GET`、`HEAD`、`POST`、`PATCH`、`DELETE`，其余记成 `other`）
- `ori_rate_limited_total`（被按租户限流拒绝的管理请求数；没有 label。两个进程都暴露，只有 console 会累加，redirector 恒为 0）
- `ori_ip_rate_limited_total`（管理面鉴权前按客户端 IP 限流拒绝的请求数；仅 console 暴露，防伪造凭证穿透数据库）
- `ori_ratelimit_fallback_total`（分布式限流因 Redis 故障或超时平滑降级到本地桶的次数，`scope` 为 `tenant` 或 `ip`；仅 console 累加）
- `ori_ratelimit_redis_duration_seconds`（分布式 Redis Lua 限流脚本耗时直方图，`scope` 为 `tenant`/`ip`，`result` 为 `allowed`/`rejected`/`fallback`；仅 console 累加）
- `ori_cache_gets_total`（`result` 为 `hit`、`miss`、`fallback`。负缓存记成 `hit`）
- `ori_cache_writes_total`（`result` 为 `success`、`skipped`、`error`。创建、修改、删除和回源写缓存都会计数；`skipped` 表示回源的 `SET NX` 发现 key 已有更新的值，可能是并发的创建或管理写。封禁和解封的缓存写入发生在 `console link` 命令里，不进这个进程的 `/metrics`）
- `ori_cache_operation_duration_seconds`（缓存操作耗时，`operation` 为 `get`、`set`，`result` 取值同上面两个计数器）
- `ori_store_operations_total`、`ori_store_operation_duration_seconds`（`operation` 为 `create`、`get`、`list`、`get_tenant`、`update`、`delete`、`restore`、`permanent_delete`、`stats`、`ban`、`unban`；`result` 为 `success`、`not_found`、`quota_exceeded`、`banned`、`url_changed`、`version_conflict`、`canceled`、`timeout`、`error`。租户修改或删除被封禁的链接记成 `banned`，乐观锁版本冲突记成 `version_conflict`，风控封禁前发现 URL 已被改写记成 `url_changed`，都是策略或并发冲突生效，不算存储失败。`console link` 不经过这个装饰器，`ban`、`unban` 出现在 `console worker` 的 `/metrics` 里）
- `go_sql_*`（连接池，`db_name="ori"`）
- `process_*`（进程 CPU、内存、文件描述符）
- `ori_build_info`（构建版本元数据常值指标，`service`、`version`、`commit`、`go_version`，三进程启动即暴露）
- `ori_clicks_dropped_total`（缓冲满、没能记下的点击。启动后就是 0，没有 label；只有 redirector 有）
- `ori_clicks_written_total`（交给存储的点击数，`result` 为 `success` 或 `error`。启动后两个序列都是 0。写失败时 dropped 仍是 0，要看 `error`；只有 redirector 有）
- `ori_clicks_recorder_stopped`（`ClickRecorder` 后台写入协程因 panic 停机时置 `1`，触发紧急告警）
- `ori_jobs_processed_total`（后台任务完成计数，`kind` 包括 `link.risk_scan`、`link.purge_stats`、`webhook.deliver`、`invitation.email`，`result` 为 `done`、`skipped`、`retry`、`dead`；仅 `console worker` 配置 `WORKER_ADDR` 时暴露）
- `ori_job_duration_seconds`（后台任务执行耗时直方图，`kind`；仅 `console worker`）
- `ori_jobs_in_flight`（当前执行中的后台任务数，`kind`；仅 `console worker`）
- `ori_jobs_reaped_total`（超时租约回收次数，`kind`；仅 `console worker`）
- `ori_jobs_oldest_pending_age_seconds`（最老待执行任务等待秒数，`kind`，反映异步风控暴露窗口；仅 `console worker`）
- `ori_risk_cache_lookups_total`（风控扫描结果缓存查找次数，`result` 为 `hit`、`miss`、`fallback`；仅 `console worker`）
- `ori_risk_scans_total`（风控各阶段与裁决结果计数，`stage` 为 `cache`、`local_allow`、`local_host`、`local_keyword`、`gsb`、`fetch`、`body_keyword`、`llm`，`outcome` 为 `safe`、`unsafe`、`shadow_unsafe`、`low_confidence`、`filtered`、`budget_limited`、`rate_limited`、`blocked_address`、`blocked_port`、`invalid_scheme`、`too_many_redirects`、`unreachable`、`binary_skipped`、`http_4xx`、`error`；仅 `console worker`）
- `ori_webhook_deliveries_total`（Webhook 出站投递结果计数，`event` 为订阅事件或 `webhook.ping`，`result` 为 `success`、`retry`、`failed`、`skipped`、`deferred`；仅 `console worker`）
- `ori_webhook_delivery_duration_seconds`（Webhook 出站 HTTP 投递耗时直方图，`event`；仅 `console worker`）
- `ori_webhook_auto_disabled_total`（Webhook 连续终态失败触发自动熔断停用的累计次数；仅 `console worker`）

它是运维端点，不版本化，公网隔离由部署层保证。

## 剖析

redirector 设了 `PPROF_ADDR` 时，在那个地址上另起一个监听提供 `/debug/pprof/`（Go 的 `net/http/pprof`）。
默认不开，只接受回环地址；业务端口上没有这组路径。用法见 [runbook](runbook.md)。

## 请求编号

经过路由的响应均由服务端签发高熵 128 位十六进制编号，写入响应头 `X-Request-ID`、结构化日志 `request_id` 与审计记录 `audit_logs.request_id`（[ADR 0025](adr/0025-reconcile-cache-async-purge-and-audit-hardening.md)）。客户端传入且符合长度不超过 128、仅含字母/数字/`.`/`_`/`-` 字符集的 `X-Request-ID` 只作为排障线索记录到日志字段 `client_request_id`，不会覆盖服务端签发的内部编号。

## 版本策略

- `/api/v1` 出现不兼容改动时新增 `/api/v2`，v1 按计划保留。
- `/r/{code}` 不随 API 版本变化；已经发出去的短链必须一直可用。
- `/healthz`、`/readyz`、`/metrics` 等运维端点不进版本前缀。`/metrics` 只给抓取端，应用不做鉴权，公网隔离由部署层保证。
- 短码大小写敏感。
