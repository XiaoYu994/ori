# 0003. HTTP 路由命名空间、统一错误模型、OpenAPI 契约与写幂等

- 状态：Accepted
- 日期：2026-11-11（2026-11-28 合入统一扁平错误模型、OpenAPI 3.1 单一契约源与 `Idempotency-Key` 写幂等）
- 相关：`0001`, `0006`；契约见 [api/openapi.yaml](../../api/openapi.yaml)，协议与中间件细节见 [platform.md](../domains/platform.md) 与 [api.md](../api.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 路由命名空间隔离 | 公开跳转固定在无版本 `/r/{code}`（永久外部契约，与顶层路径天然隔离免维护保留字表）；管理 API 统一挂载 `/api/v1/*`；运维探针 `/healthz`、`/readyz`、`/metrics` 保持无版本 |
| 响应信封与错误契约 | **不做**全站 `{"code":0,"data":...}` 2xx 包装信封，成功直出资源 JSON 或 `204 No Content`；非 2xx 统一返回 `{"code": "<UPPER_SNAKE_CASE>", "message": "...", "details"?: {...}}` |
| Go 错误分层与契约守门 | 领域包保持零 `net/http` 依赖，边界由 `console` 集中映射表 `WriteMappedError` + `httpx.APIError` 收口（`Cause` 仅进日志与 Span）；建立 [api/openapi.yaml](../../api/openapi.yaml)（OpenAPI `3.1.0`），后端单测与前端 `openapi-typescript` 双向编译期校验，不引入重型服务端代码生成 |
| `Idempotency-Key` 写幂等 | 受 RLS 隔离的 `idempotency_keys` 以 `INSERT ... ON CONFLICT DO NOTHING` 抢占 `30s` 租约（并发 `409`、异构载荷 `422`、`2xx` 缓存 `24h` 重放并标 `Idempotency-Replayed: true`、非 `2xx`/panic 立即释放）；仅挂载于非明文凭据创建接口（`/links`、`/domains`、`/tags`、`/link-imports`、`/orgs`） |

## 背景与备选方案

1. **为什么短链用 `/r/{code}` 而不直接挂根路径 `/{code}`**：已发出的短链不能随管理 API 版本演进而失效，且置于 `/r/` 命名空间下可彻底消除新增前端页面、`/api/*` 或运维端点与随机短码碰撞的风险。
2. **为什么拒绝 Java 常见的 `Result<T>`（全返 HTTP 200 + `{"code":0,"data":...}`）**：包裹 2xx 会破坏网关、Prometheus、OTel 与 OpenAPI 对 2xx/4xx/5xx 的原生语义识别，且与 `204`、SSE（`text/event-stream`）及 CSV 流式导出冲突；语义化 `UPPER_SNAKE_CASE` 字符串码兼顾前端精确分支与可读性，避免魔数查表。
3. **为什么不用 `oapi-codegen` 生成 Go 服务端桩，且排除一次性明文凭证接口幂等缓存**：手写显式洋葱中间件 + YAML 契约单测零运行期反射与样板入侵；而 `orik_`、`whsec_`、`orii_` 遵循“仅诞生当次出现、库内绝不明文留存”红线，若在 `idempotency_keys.response_body` 缓存 24 小时会扩大高敏凭据泄漏面。

## 关键不变量

- `X-Request-Id` 响应头为请求标识唯一权威出口，不在错误 JSON 体中冗余复制。
- 所有新增路由与 `ErrorCode` 必须同步注册到 `api/openapi.yaml` 并通过 `openapi_contract_test.go` 与前端 `Record<ErrorCode, string>` 穷举校验。

## 不做什么

1. **不做 2xx `Result<T>` 包装信封，不用纯数字魔数错误码，也不保留旧 `"error"` 兼容字段**。
2. **不引入 Java 式异常继承树、反射/注解 AOP 或强制贫血 `Service` 透传层，也不用服务端 OpenAPI 代码生成框架接管路由**。
3. **不在返回一次性明文密钥/令牌的接口（`api-keys`、`webhooks`、`rotate-secret`、`invitations`）缓存幂等响应体，也不缓存 4xx/5xx 失败响应**。

## 后果

- **收益**：旧短链永久免疫控制面演进，前后端契约与错误码零漂移，弱网重试不会重复创建短链/组织或重复扣减不可返还的月配额。
- **代价**：短链路径比根路径多 `/r` 两个字符；若未来需改变公开跳转协议，须保留 `/r/` 兼容另开前缀。
