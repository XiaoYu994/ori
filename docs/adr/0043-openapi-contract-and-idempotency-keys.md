# 0043. OpenAPI 3.1 单一契约源、`Idempotency-Key` 写幂等与前端表单契约升级（闭环 B1）

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0001`, `0010`, `0015`, `0023`, `0028`, `0035`, `0040`, `0041`, `0042`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| API 契约单一事实源 | 建立 [api/openapi.yaml](../../api/openapi.yaml)（OpenAPI `3.1.0`），覆盖全部公开跳转、运维探针与控制台 API 契约及 `ErrorCode` 枚举 |
| 后端契约守门 | 在 `internal/console` 新增 `openapi_contract_test.go`（直接复用现有 `go.yaml.in/yaml/v3`，不引入第三方 Go 代码生成库），断言 `AllErrorCodes()`、真实注册路由集合与核心接口实测响应体严格符合 `api/openapi.yaml` |
| 前端类型生成 | 引入 `openapi-typescript`（devDependency，离线构建期执行 `make web-gen-api` 生成 `web/src/lib/openapi.generated.ts`），作为 `ErrorCode` 与共享 DTO 唯一来源；`web/src/lib/error-messages.ts` 改用编译期穷举映射表 `Record<ErrorCode, string>` |
| 写幂等数据表与 RLS | 新增迁移 `026_idempotency_keys`：`scope_kind`（`'tenant'` / `'user'`）+ `scope_id` + `method_route` + `key_hash` 唯一键（仅存 SHA-256 摘要不落明文键）；授予 `shortlink_tenant` 读写权限并开启零 `OR` fail-closed RLS（租户作用域 `tenant_id = scope_id`，用户作用域 `tenant_id IS NULL` 仅经 `s.withTx` 访问） |
| 并发幂等状态机 | `INSERT ... ON CONFLICT DO NOTHING` 原子抢占 `in_progress` 租约（30s）；同键并发中返回 `409 IDEMPOTENCY_IN_PROGRESS` + `Retry-After: 1`；同键不同载荷摘要返回 `422 IDEMPOTENCY_KEY_REUSED`；2xx 写入 `completed`（24h TTL）并重放状态码、安全白名单响应头（`Content-Type` / `Location` / `ETag`）与 `Idempotency-Replayed: true`；非 2xx 与 panic 经 `context.WithoutCancel` 立即释放占用 |
| 幂等覆盖面与安全边界 | 在 **非一次性明文凭证签发类创建写接口**（`POST /api/v1/links`、`POST /api/v1/tags`、`POST /api/v1/orgs`）接入 `Idempotency-Key`（可选头，未传直接放行零开销）；显式排除返回一次性明文密钥/令牌的接口（`api-keys` / `webhooks` / `invitations`），防止高敏明文凭证在 `idempotency_keys.response_body` 滞留 24 小时 |
| 清理与生命周期 | `worker` `coreWorkerModule` 新增 `idempotency_keys.cleanup` 周期批删任务，沿 `idx_idempotency_keys_expires_at` 分批清理过期行 |
| 前端表单与重试幂等 | 安装 `zod`、`react-hook-form` 与 `@hookform/resolvers`，升级 6 个核心业务弹窗：表单 Schema 校验 + 服务端 `details.field` 精准回填输入框 + 脏表单关窗 `<ConfirmDialog />` 二次确认 + 提交草稿级 `Idempotency-Key`（同草稿重试复用、内容修改或成功后轮换） |

---

## 背景

随 [ADR 0042](0042-api-error-model-and-envelope-policy.md) 确立统一错误模型，系统仍存在三处闭环缺口（对应 `docs/saas-evolution-plan.md` 闭环 B1）：

1. **前后端契约与文档手工三处同步**：HTTP 路径、字段、错误响应目前分散在 `internal/console` 结构体、[docs/api.md](../api.md) 与 `web/src/features/*/api.ts` 三处人工维护，缺少自动化契约校验；`ErrorCode` 枚举若不通过单一契约源生成，很快会再次前后端漂移。
2. **创建类写请求弱网重试会重复消费不可逆配额**：`POST /api/v1/links` 扣减当月不可返还配额（`ADR 0015`），`POST /api/v1/orgs` 与 `POST /api/v1/tags` 受组织/标签数量上限约束；浏览器超时或网关瞬断后重试同一请求会生成重复资源甚至多扣配额。
3. **弹窗表单字段校验、字段级服务端错误与未保存防误关缺失**：当前 6 个核心弹窗各自用松散 `useState` 维护表单与顶部 `formError`，后端校验出错无法高亮对应输入框，且缺乏统一草稿级 `Idempotency-Key` 管理。

---

## 决策

### 1. OpenAPI 3.1 单一契约源与双向守门

1. **唯一契约文件**：在仓库根目录新增 [api/openapi.yaml](../../api/openapi.yaml)（`openapi: "3.1.0"`），声明全局 `ErrorCode` 枚举、`ErrorResponse`（`{code, message, details?}`）、`Idempotency-Key` 请求头参数、`Idempotency-Replayed` 响应头以及全部运行时接口（`redirector`、`console` 运维与业务端点）。
2. **Go 侧零额外依赖双向验证**：`internal/console/openapi_contract_test.go` 在 `go test` 时读取 `api/openapi.yaml`：
   - 校验 `console.AllErrorCodes()` 与 `components.schemas.ErrorCode.enum` **双向集合完全相等**；
   - 将完整 `console.Server` 路由表与 `paths` 对比，防止新增 `/api/v1/*` 端点漏写契约；
   - 对代表性 2xx 成功响应、4xx/409/422/404 错误响应与幂等重放响应执行 `httptest` 实测校验（含递归 `oneOf`/类型/`required` 校验及禁止出现旧 `"error"` 键）。
3. **前端编译期同步**：通过 `pnpm --dir web run gen:api`（封装为 `make web-gen-api`）由 `api/openapi.yaml` 生成 `web/src/lib/openapi.generated.ts`。[web/src/lib/error-messages.ts](../../web/src/lib/error-messages.ts) 将 `ErrorCode` 直接绑定为生成类型，配合 `Record<ErrorCode, string>` 与 ESLint `@typescript-eslint/switch-exhaustiveness-check` 在编译期守住全量错误码中文翻译。

### 2. 写幂等数据模型（迁移 `026_idempotency_keys`）与并发状态机

1. **表结构与索引**：
   - 主键与去重作用域：`UNIQUE (scope_kind, scope_id, method_route, key_hash)`；其中 `key_hash = sha256(rawKey)`（32 字节 `BYTEA`），`request_hash = sha256(method + "\n" + routePattern + "\n" + rawBody)`（32 字节 `BYTEA`）。
   - 作用域与 RLS 协同（遵循 `internal/postgres/AGENTS.md` 零 `OR` fail-closed 红线）：
     - `scope_kind = 'tenant'`（如 `POST /api/v1/links`、`POST /api/v1/tags`）：`tenant_id` 必须等于 `scope_id`，全部查询写入经 `s.withTenantTx(ctx, tenantID, ...)` 在 `shortlink_tenant` + `SET LOCAL app.tenant_id` 下执行；
     - `scope_kind = 'user'`（如 `POST /api/v1/orgs`，建组织前尚无 `tenant_id`）：`tenant_id IS NULL`，经 `s.withTx(ctx, ...)` 访问；对 `shortlink_tenant` 配置 `USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint)` 后，受限租户角色既看不到其他租户也看不到任何 `tenant_id IS NULL` 的用户级记录。
   - 生命周期与清理：`in_progress` 状态赋予 **30 秒租约到期**（防进程意外崩溃后键永久锁死）；`completed` 状态赋予 **24 小时保留期**；`idx_idempotency_keys_expires_at` 支撑 `worker` 定时任务 `idempotency_keys.cleanup` 分批淘汰过期行。

2. **状态流转**：
   - 未传 `Idempotency-Key` 请求头 → 中间件零 DB 开销直接透传；
   - 传多份或非合法 ASCII（要求 1..128 字节可见 ASCII `0x21..0x7e`）→ 返回 `400 INVALID_IDEMPOTENCY_KEY`；
   - 事务内先清理匹配的已过期旧键（`expires_at <= now()`），再执行 `INSERT ... ON CONFLICT DO NOTHING RETURNING id` 抢占：
     - 抢占成功（`Acquired`）→ 放行到下游 handler 并缓冲响应；
       - 响应为 2xx：使用 `context.WithoutCancel(ctx)` + 5 秒短超时调用 `CompleteIdempotency` 落库状态码、白名单响应头（`Content-Type`、`Location`、`ETag`）与 JSON 体；若落库意外失败仅记 `Warn` 日志仍如实把 2xx 写回客户端；
       - 响应为非 2xx 或 handler `panic`：立即使用 `context.WithoutCancel(ctx)` 调用 `ReleaseIdempotency` 释放占用并原样返回错误/继续抛出 `panic`，**绝不把校验失败或瞬时故障缓存 24 小时**；
     - 冲突未插入 → 查询当前存量行并核对 `request_hash`：
       - `request_hash` 不一致 → 返回 `422 IDEMPOTENCY_KEY_REUSED`；
       - 仍处于 `in_progress` → 返回 `409 IDEMPOTENCY_IN_PROGRESS` + `Retry-After: 1`；
       - 已是 `completed` → 写入白名单响应头并附加 `Idempotency-Replayed: true`，重放持久化状态码与响应体，不再触发写库、配额扣减、审计或 Webhook。

### 3. 前端错误消费、草稿级 `Idempotency-Key` 与 Zod / React Hook Form 升级

1. **`web/src/lib/api-client.ts` 与 `error-messages.ts`**：
   - `APIError` 升级解析 `code`、`message` 与 `details`（提取 `details.field`），优先按生成类型 `ErrorCode` 查找准确中文文案，彻底淘汰英文消息字符串匹配与同 409 状态码误报；
   - `apiRequest` 支持传入 `idempotencyKey` 自动写入 `Idempotency-Key` 请求头。
2. **共享表单底座（`web/src/lib/form-helpers.ts`、`use-idempotency-key.ts`）与 6 大核心弹窗**：
   - 保持 `src/lib/` 零 UI/零业务隔离（满足 `web/eslint.config.js`）；
   - 升级 `CreateOrgDialog`、`LinkFormDialog`（含快捷新建标签及既有 409 乐观锁冲突对比覆盖流程）、`TagManagerDialog`、`IssueAPIKeyDialog`、`InviteMemberDialog`、`WebhookFormDialog` 为 `react-hook-form` + `@hookform/resolvers/zod`；
   - 字段超限/格式错误实时就近高亮对应输入框，服务端带 `details.field` 时通过 `setError` 映射回具体字段；表单有未保存修改时关闭弹窗触发 `<ConfirmDialog />` 二次确认；
   - `CreateOrgDialog`、`LinkFormDialog`（创建短链与快捷建标签）与 `TagManagerDialog`（新建标签）采用**同一草稿重试复用、内容变动或成功后轮换**策略传递 `Idempotency-Key`。

---

## 不做什么

1. **不在返回一次性明文密钥/令牌的接口缓存响应体**：`POST /api/v1/api-keys`（返回明文 `slk_...`）、`POST /api/v1/webhooks`（返回明文签名密钥）、`POST /api/v1/webhooks/{id}/rotate-secret` 与 `POST /api/v1/invitations`（返回一次性 `invite_token`）明确**不启用 `Idempotency-Key` 响应体持久化缓存**，坚持“明文高敏凭证只在诞生当次出现、数据库绝不明文滞留”的安全边界（若未来确需跨重试幂等，只应以哈希/加密或仅返回脱敏摘要方式另立 ADR）。
2. **不缓存 4xx/5xx 失败响应**：客户端修正参数前误重发同一 key 不应被永久锁死在旧错误里，统一在非 2xx 与 panic 时立即释放。
3. **不在运行期做 OpenAPI 动态解析或在线拉取 Schema**：契约检查仅在测试期、TS 生成仅在开发提交期执行，零运行时性能与传递依赖开销。
4. **不引入 Go OpenAPI 服务器代码生成器（如 `oapi-codegen`）强管现有路由**：保留 [internal/console/routes.go](../../internal/console/routes.go) 的显式洋葱路由包装与严格 JSON 解码，用轻量 `yaml/v3` 契约测试守门即可。

---

## 怎么验证

1. **数据库迁移与 PostgreSQL 集成测试**：
   - `cmd/migrate` 验证迁移 `001`–`026` 成对及 `up -> down -> up`；
   - `internal/postgres/rls_test.go` 验证 `idempotency_keys` 纳入 RLS 全表测试（租户 A/B 隔离、未设 `app.tenant_id` fail-closed 拒访，`tenant_id IS NULL` 用户级记录对 `shortlink_tenant` 不可见），并用 `EXPLAIN (ANALYZE, BUFFERS)` 验证清理索引命中；
   - `internal/postgres/idempotency_test.go` 覆盖抢占、重放、并发 `in_progress`、哈希不一致、过期回收、失败释放及分批清理。
2. **后端与契约测试**：
   - `make verify`（含 `fmt-check`、`go vet`、`-race` 单测、`arch-check`、`mod-check`、`golangci-lint` 0 issues 及三进程编译）；
   - `internal/console/errors_test.go`、`idempotency_test.go`、`openapi_contract_test.go` 验证全部 `{code, message, details}` 结构、错误码 1:1 同步与路由覆盖。
3. **前端与全栈自检**：
   - `make web-check`（Prettier、`tsc --noEmit`、ESLint 依赖边界与穷举检查、Vitest 含字段高亮/409/Zod/幂等键复用测试、`vite build`）；
   - `make selfcheck`（完整 `verify` + PostgreSQL/Redis 集成测试 + `scripts/smoke.sh` 真实进程包含 `{code, message}` 与 `Idempotency-Key` 201 重放 / 422 冲突验证）。

---

## 后果

- **收益**：形成从后端错误码与路由、OpenAPI 3.1 契约到前端 TS 类型、表单校验、字段高亮及重试幂等的全链路工程闭环；重放请求不二次落库、不二次扣配额、不二次写审计。
- **代价**：新增 `migrations/026_idempotency_keys` 数据表、`api/openapi.yaml` 契约文件及前端 `zod`/`react-hook-form`/`openapi-typescript` 依赖；后续新增或调整控制台 API 与错误码时，需同步维护 `api/openapi.yaml` 并运行 `make web-gen-api`（由 Go 契约测试与前端 `tsc` 自动兜底防遗漏）。
