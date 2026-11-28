# 0043. OpenAPI 3.1 单一契约源与 `Idempotency-Key` 写幂等

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0001`, `0010`, `0028`, `0042`；契约与状态机细节见 [platform.md](../domains/platform.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| API 契约单一事实源 | 建立 [api/openapi.yaml](../../api/openapi.yaml)（OpenAPI `3.1.0`），覆盖全部公开跳转、运维探针与控制台 API 及 `ErrorCode` 枚举 |
| 零重型框架双向守门 | 后端 `openapi_contract_test.go` 直接复用 `go.yaml.in/yaml/v3` 校验路由全集、`AllErrorCodes()` 双向一致与实测响应；前端用 `openapi-typescript`（`make web-gen-api`）生成类型与 `Record<ErrorCode, string>` 穷举检查 |
| 写幂等并发状态机 | 迁移 `026` 新增受 RLS 隔离的 `idempotency_keys`；`INSERT ... ON CONFLICT DO NOTHING` 抢占 `30s` 租约，并发 `409`、篡改载荷 `422`、`2xx` 缓存 `24h` 重放（附 `Idempotency-Replayed: true`），非 `2xx`/panic 立即释放 |
| 明文凭据排除边界 | 仅挂载于非一次性凭证写接口（`POST /links`、`/tags`、`/orgs`），**有意排除**返回一次性明文密钥/令牌的接口（`api-keys`、`webhooks`、`rotate-secret`、`invitations`） |

## 背景与备选方案

1. **为什么不用 `oapi-codegen` 等服务器代码生成强管 Go 路由**：保留 `internal/console` 显式洋葱中间件包装、严格 JSON 解码与领域映射灵活性；用轻量单测直接对照 `api/openapi.yaml` 校验契约，无运行期开销也零代码生成样板入侵。
2. **为什么明确排除一次性明文凭证签发接口的幂等响应缓存**：`orik_`、`whsec_`、`orii_` 等高敏明文凭证遵循「仅在诞生当次出现、数据库绝不明文留存」安全红线；若在 `idempotency_keys.response_body` 缓存 24 小时，会违背单向哈希/加密边界并扩大凭据泄漏面。

## 不做什么

1. **不在返回一次性明文密钥/令牌的接口缓存响应体**（如未来确需跨重试幂等，须另立方案仅返回脱敏摘要或加密封存）。
2. **不缓存 4xx/5xx 失败响应**，避免客户端参数修正前误锁死。
3. **不在运行期动态解析 OpenAPI 或引入 Go 服务端代码生成框架**。

## 后果

- 消除前后端契约与错误码手写漂移；关键创建接口弱网重试不再重复创建资源或重复扣减不可返还的月配额。
