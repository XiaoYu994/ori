# 0042. 统一 API 错误模型、响应信封策略与 HTTP 横切边界

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0001`, `0024`, `0029`, `0035`, `0043`；落地细节见 [platform.md](../domains/platform.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 成功响应信封 | **不做**全站通用的 `{"code":0,"data":...}` 包装信封，继续直出资源 JSON 与 `204 No Content`；HTTP 状态码与响应头本身即信封 |
| 错误响应契约 | 一步切齐为 `{"code": "<UPPER_SNAKE_CASE>", "message": "<human message>", "details"?: {...}}`（不留旧 `"error"` 兼容字段） |
| Go 错误分层 | 领域包保持零 `net/http` 依赖（哨兵错误 + 领域结构体）；协议边界使用扁平值对象 `httpx.APIError`（`Cause` 仅进后端日志与 Span，不序列化） |
| 统一收口与责任链 | `internal/console` 收口为集中映射表 `writeMappedError` + `httpx.HandleStoreError`（保留 `*httpx.APIError` 显式覆盖逃生口）；固化两段显式洋葱中间件链，`panic` 用 `recoverer`、`error` 显式返回 |

## 背景与备选方案

1. **为什么拒绝 Java 脚手架常见的 `Result<T>`（全返 HTTP 200 + `{"code":0,"data":...}`）**：
   - 破坏 REST HTTP 状态码语义（导致网关、Prometheus 指标、OTel、OpenAPI SDK 失去 2xx/4xx/5xx 区分能力），也与 `204 No Content`、未来 SSE（`text/event-stream`）与 CSV 流式导出天然冲突；
   - 国际主流 SaaS/REST 规范（Google AIP-193、Stripe、GitHub、Cloudflare、RFC 9457）均仅规范非 2xx 错误体而不包裹成功体。
2. **为什么用语义化 `UPPER_SNAKE_CASE` 字符串码与扁平 `APIError`**：
   - 替换脆弱的英文原句字符串匹配（防止 409 同状态码误判），避免纯数字魔数（`401002`）查表门槛；
   - 不照搬 Java 抽象异常继承树与 `@Order`/反射 AOP，维持显式函数组合和编译期可追踪性，同时坚持 `Handler -> Store` 为主、按文件职责拆分，不强套贫血 `Service` 透传层。

## 不做什么

1. **不做 2xx `Result<T>` 包装信封，也不用纯数字魔数错误码**。
2. **不做 Java 异常继承树、不让领域包 import `net/http`、不引入反射 / 注解 AOP 框架**。
3. **不在错误 JSON body 里冗余复制 `request_id`**（`X-Request-ID` 响应头为唯一权威出口）。
4. **不强制在所有简单 CRUD 之间堆叠 `Service` 透传层**。

## 后果

- 分散错误输出统一收口到单点映射表，4xx/5xx 日志分级清晰；配合 OpenAPI 3.1 `ErrorCode` 枚举实现前后端错误码编译期强一致。
