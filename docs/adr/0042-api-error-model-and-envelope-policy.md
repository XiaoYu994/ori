# 0042. 统一 API 错误模型、响应信封策略与 HTTP 横切边界演进

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0001`, `0011`, `0019`, `0024`, `0029`, `0035`, `0040`, `0041`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 成功响应信封 | **不做**全站通用的 `{"code":0,"data":...}` 包装信封，继续直出资源 JSON 与 `204 No Content`；HTTP 状态码与响应头本身即信封 |
| 错误响应契约 | 一步切齐为 `{"code": "<UPPER_SNAKE_CASE>", "message": "<human message>", "details"?: {...}}`（不留旧 `"error"` 兼容字段） |
| Go 错误模型 | 保留领域包纯净（零 `net/http` 依赖）+ 协议边界扁平值对象 `httpx.APIError`（替代 Java 异常继承树与纯数字错误码） |
| 错误统一收口 | 在 `internal/console` 收口为集中领域哨兵映射表 `writeMappedError` + `httpx.HandleStoreError` 兜底（保留显式 `*httpx.APIError` 覆盖逃生口） |
| 横切责任链与异常边界 | 固化两段显式洋葱链（全局 `httpx` + 路由级 `consoleRoute`/`userConsoleRoute`）及 `job.Chain`；`panic` 用 `recoverer` 拦截，`error` 显式返回，不引 `@Order`/反射 AOP |
| 实施节奏与契约联动 | **与闭环 B1（OpenAPI 3.1 + `Idempotency-Key`）合并同期落地**，由 `api/openapi.yaml` 单一事实源生成前端 TS `ErrorCode` 联合类型并淘汰英文文案匹配 |
| 配套架构边界 | 延续 [ADR 0035](0035-layered-config-and-secret-separation.md) 分层配置架构；渐进治理 `internal/postgres.Store`（拆文件 + 包内轻量 Repo 句柄）；保持 `Handler -> Store` 精简分层，仅在多入口复杂用例处抽薄编排函数 |

---

## 背景

随着功能演进到多身份登录、账号治理、团队协作回收站与多对多标签（`0036`–`0041`），当前后端错误处理与横切边界已经暴露出明显摩擦，同时团队在对照 Java / Spring 工程经验时也需要先敲定响应信封与扩展边界：

1. **领域错误与 HTTP 错误映射割裂**：
   - `internal/link`、`internal/identity`、`internal/webhook` 等领域包共定义了 **50 余个哨兵错误**（如 `ErrVersionConflict`、`ErrTagConflict`、`ErrLastIdentity`、`OTPRetryAfterError`）；
   - `internal/console/` 散落了 **156 处** `httpx.WriteError(...)` 调用，响应 JSON 只有裸英文句 `{"error": "..."}`，缺乏机器可读的稳定错误码；
   - `handler` 中反复出现长串 `switch errors.Is(...)`，同一领域错误在不同接口容易出现状态码或文案漂移。
2. **前端错误映射脆弱且已经产生真实误判风险**：
   - [web/src/lib/error-messages.ts](../../web/src/lib/error-messages.ts) 维护了 60 余条英文原句精确匹配及多条 `includes(...)` 启发式分支；
   - 一旦后端调整提示措辞、补充细节前缀，或新增同一 HTTP 状态码的新冲突（例如标签重名 `ErrTagConflict` 未录入映射表时回落到 `status === 409` 默认文案），前端就会错误提示「数据版本已更新，请刷新最新内容后重试」。
3. **关于是否引入 Java 常见的 `Result<T>` 统一信封与抽象异常基类的分歧**：
   - Java 团队常习惯所有接口一律返回 HTTP 200 + `{"code":0,"message":"ok","data":{...}}`，以及 `BaseException -> ClientException -> BizException` 类继承树；
   - 若直接照搬进 Go，不仅会破坏已有外部 `Authorization: Bearer slk_...` 客户端对 HTTP 201/204/404/409 状态码与裸资源体（如 `Location` / `ETag` / `{"items":...}`）的真兼容契约，还会在未来 SSE（`text/event-stream`）与 CSV 流式导出时产生格式分裂；在 Go 里维护 50 个嵌入/包装结构体子类也会制造大量样板代码。
4. **配套结构盘点与防误判**：
   - **配置层无需推翻**：[ADR 0035](0035-layered-config-and-secret-separation.md) 已完成“代码默认 < 可选 YAML < Env（含 10 个 Env-only 密钥 + `KnownFields(true)`）”并将环境变量从 95 个收敛至 23 个，虽总行数较多（主要是显式结构体、校验与脱敏 `LogValue()`），但结构清晰，不需回退或引 Viper；
   - **存储层与复杂用例开始承压**：`internal/postgres.Store` 已累积至 **96 个导出方法**，[admin.go](../../internal/postgres/admin.go) 单文件达 1158 行；同时部分流程较复杂的处理器（如 OAuth/绑定与 Webhook）在 `Handler -> Store` 两层间开始承担较多协议外编排。

---

## 决策

### 1. 响应信封策略：2xx 不做通用信封，仅统一错误响应

本项目 **明确不采用** `HTTP 200 + {"code":0,"message":"ok","data":...}` 通用响应信封——这不是为了省改动，而是**现代化公网/SaaS HTTP API 的主流工业标准**：

1. **业界两大流派对比（为什么大厂 REST/SaaS API 不用 `Result<T>`）**：
   - **国际主流 REST / SaaS 规范（Google Cloud AIP、Stripe、GitHub、Cloudflare、Spring Framework 6 RFC 9457 `ProblemDetail`）**：**成功响应一律不套 `Result<T>` 壳**——单资源直出 JSON 对象，列表包在集合对象 `{"items": [...], "next_cursor": ...}` 中，追踪 ID / 版本 / 限流等元数据放进标准 HTTP Header；**只有非 2xx 失败响应**才返回统一的错误 JSON 体。
   - **国内部分内部业务系统 / 传统 Java 脚手架（`Result<T>` 全包 + 全返 HTTP 200）**：多源于早年 RPC-over-HTTP 思维、避开老式代理或移动运营商劫持 4xx/5xx 页面，以及单体内全靠 `ResponseBodyAdvice` 懒人自动拆包的惯性。一旦进入标准化 API 与可观测体系，全返 200 会直接导致：Prometheus / Nginx / OTel 无法从状态码区分 2xx/4xx/5xx、HTTP 客户端（`fetch`/OpenAPI SDK）失去语义拦截能力、`204 No Content` / `Location` / 流式接口行为割裂。
2. **HTTP 协议本身就是最干净的外层信封**：
   - 状态行表达语义结果（`200`/`201`/`204`/`400`/`401`/`403`/`404`/`409`/`429`/`503`）；
   - 元数据已通过标准响应头传递：`X-Request-ID`（链路追踪）、`ETag`（乐观锁 `"v<N>"`）、`Location`（`/r/{code}`）、`Retry-After`（429 等待秒数）、`Cache-Control: no-store`（敏感会话响应）。
3. **流式扩展与工具链原生对齐**：
   - 项目已在使用 `204 No Content`、OpenAPI 类型体系与 [web/src/lib/api-client.ts](../../web/src/lib/api-client.ts)（直接按 `res.ok` 与 `204` 分流）；后续规划的 **SSE 实时推送**（`text/event-stream`）与 **CSV 流式导出** 也天然不能走 JSON 信封。
   - 集合接口已统一使用 `{"items": [...], "next_cursor"?: "..."}` 对象，后续平滑追加 `total` 等字段完全不需要外层再包一层 `data`。
4. **真正有设计缺陷、需要大刀阔斧改的是非 2xx 错误响应**：把现在散落的裸 `{"error":"..."}` 彻底重构为强契约结构化错误体。

---

### 2. 结构化错误响应格式与语义化错误码

参考 Google AIP-193 与 Stripe 的扁平错误模型，在纳入 `api/openapi.yaml` 契约前直接将错误响应一步定型为：

```json
{
  "code": "LINK_VERSION_CONFLICT",
  "message": "link version conflict",
  "details": {
    "current_version": 5
  }
}
```

- **`code`（必填，string）**：`UPPER_SNAKE_CASE` 稳定语义化枚举字符串，**一旦发布永不改名**。禁止使用 `401002` 等无自解释性的纯数字分段码。前端、监控与自动化测试优先按 `code` 分流，文案改版与国际化不影响逻辑判断。
- **`message`（必填，string）**：面向开发者调试或兜底展示的人类可读短句；明确放弃旧 `"error"` 键名并一次性迁移同仓 `docs/api.md`、`web/`、`smoke.sh` 与 Go 测试（符合 [AGENTS.md](../../AGENTS.md) 红线 #2，在外部接入前一步定型、不留“双字段伪兼容”）。
- **`details`（可选，object）**：仅在确有结构化上下文时输出（如 `{"field": "expires_at"}`、`{"retry_after": 30}`、`{"limit": 1000}`），平时用 `omitempty` 省略。
- **不冗余携带 `request_id`**：请求 ID 继续以响应头 `X-Request-ID` 作为唯一权威出口（`api-client.ts` 已自动提取）。

核心错误码命名样例（完整枚举后续与 `api/openapi.yaml` 同步维护）：

| 领域 / 场景 | HTTP | `code` | 对应既有源头 |
| :--- | :---: | :--- | :--- |
| 未登录 / 凭证失效 | 401 | `UNAUTHORIZED` | `identity.ErrUnauthenticated` 等 |
| 跨站请求拒绝 / 无权限 | 403 | `CSRF_REJECTED` / `FORBIDDEN` | `CrossOriginProtection` / `Authorizer` |
| 短链 / 组织 / 标签不存在 | 404 | `LINK_NOT_FOUND` / `ORG_NOT_FOUND` / `TAG_NOT_FOUND` | 各领域 `Err*NotFound` |
| 乐观锁版本冲突 | 409 | `LINK_VERSION_CONFLICT` | `link.ErrVersionConflict` |
| 标签重名 / 邀请待兑现 / 身份冲突 | 409 | `TAG_CONFLICT` / `INVITATION_PENDING` / `IDENTITY_ALREADY_BOUND` | 对应领域冲突哨兵 |
| 月度配额 / 组织数 / Webhook 上限 | 403 / 409 | `LINK_QUOTA_EXCEEDED` / `ORG_LIMIT_EXCEEDED` / `WEBHOOK_LIMIT_EXCEEDED` | 对应上限哨兵 |
| 解绑最后一个登录方式 / 唯一 Owner | 409 | `LAST_IDENTITY_REQUIRED` / `LAST_OWNER_REQUIRED` | `ErrLastIdentity` / `ErrLastOwner` |
| 短链已被平台封禁 | 403 | `LINK_BANNED` | `link.ErrBanned` |
| 请求限流 / OTP 冷却 | 429 | `RATE_LIMIT_EXCEEDED` / `OTP_COOLDOWN` / `OTP_RATE_LIMITED` | `ratelimit` / `ErrOTPCooldown` |
| 请求超时 / 存储过载 / 未知或 Panic | 504 / 503 / 500 | `REQUEST_TIMEOUT` / `SERVICE_OVERLOADED` / `INTERNAL_ERROR` | `httpx.HandleStoreError` / `recoverer` |

---

### 3. Go 错误分层模型：`APIError` 扁平结构 + `writeMappedError` 显式收口

不照搬 Java 的抽象异常基类与继承树，而是在**领域纯净**与**协议统一**之间划清两层边界：

1. **领域层（`internal/link`、`internal/identity`、`internal/webhook`、`internal/audit` 等）继续保持零 HTTP 依赖**：
   - 只定义哨兵 `error` 或领域结构化错误（如 `link.ValidationError`、`identity.OTPRetryAfterError`），供 HTTP、CLI（`cmd/console admin`）与后台 `worker` 共同复用。
2. **协议底座（`internal/httpx`）定义唯一扁平错误值对象与写出辅助**：
   ```go
   type APIError struct {
       Status  int            `json:"-"`
       Code    string         `json:"code"`
       Message string         `json:"message"`
       Details map[string]any `json:"details,omitempty"`
       Cause   error          `json:"-"`
   }
   ```
   - 实现 `Error() string` 与 `Unwrap() error { return e.Cause }`；
   - 提供 `WriteAPIError(logger, ctx, w, apiErr)`（内部调用 `logx.SetError(ctx, apiErr.Code)` 写入宽访问日志后再 `WriteJSON`）；
   - `httpx.HandleStoreError` 与 `httpx.recoverer` 同步按统一格式输出 `REQUEST_TIMEOUT` / `SERVICE_OVERLOADED` / `INTERNAL_ERROR`；
   - **内外彻底隔离**：`Cause` 仅进入后端 `slog` 与 OpenTelemetry Span，绝不序列化进 HTTP JSON 响应。
3. **`internal/console` 统一收口辅助 `writeMappedError`（代替隐式全局切面）**：
   - 各 HTTP handler 保持标准 `http.HandlerFunc` 签名，遇到领域或协议错误统一调用 `writeMappedError(logger, w, r, op, err, attrs...)`；
   - `writeMappedError` 按固定三步处理非 `nil` 错误：
     1. 若 `errors.AsType[*httpx.APIError](err)` 命中 → 直接按其 `Status`/`Code`/`Message`/`Details` 写出；
     2. 否则查 **集中的领域错误映射函数/表** `mapDomainError`（由单测全覆盖断言每个已知领域哨兵都能得到确定 HTTP 状态与稳定 `Code` 与 `details.field`）；
     3. 仍未命中 → 委托 `httpx.HandleStoreError` 处理客户端断开、`context.DeadlineExceeded`（504）、`temporaryError`（503）及兜底 500；
   - **日志分级收口**：4xx 不打成服务端 `Error`，5xx 记录完整 `Cause` 链，防止客户端参数错误污染服务端告警；
   - **保留显式覆盖逃生口**：当特定接口对同一哨兵有特殊安全语义（例如防枚举要把 `NotFound` 映射为 401，或需额外写 `Retry-After` 响应头）时，handler 直接构建 `*httpx.APIError` 写出即可。

---

### 4. 责任链顺序、`panic` 与 `error` 的边界

延续并固化仓库已确立的显式洋葱责任链模型（见 [internal/httpx/server.go](../../internal/httpx/server.go)、[internal/console/routes.go](../../internal/console/routes.go)、[internal/job/middleware.go](../../internal/job/middleware.go)），**不扩展成 `@Order` 动态优先级或注解切面**：

1. **HTTP 执行链顺序显式可见**：
   - 全局底座：`requestID → observe → recoverer → timeout`
   - 用户管理路由：`noStore → ipRateLimit → authenticate → rateLimit → requirePerm → requireUser → [requireIdempotency] → handler`
2. **`panic` 与 `error` 职责分离**：
   - 意外编程错误导致的 `panic` 由 HTTP `recoverer`（当前 goroutine）和 `job.Runner` 的 `defer recover()` 全局兜底，严禁在 handler 内私自裸起不带 `recover` 的异步 goroutine；
   - 正常业务失败与依赖失败一律通过 `error` 显式返回，交由 `writeMappedError` / `job.Runner` 分流。

---

### 5. 配套架构治理边界（配置、存储膨胀与分层取舍）

确认后续配合演进的三项边界，避免过度设计与结构失衡：

1. **配置架构维持 [ADR 0035](0035-layered-config-and-secret-separation.md) 不动**：
   - 仅当 `cmd/console/config.go` 与 `config_worker.go` 随新特性继续变大时，按垂直特性（`feature_*.go`）拆出各自配置结构体、`LogValue()` 与局部校验，仍由 `internal/mailer.SMTPConfig.Validate()` 等领域对象持有跨进程共用校验的唯一事实来源。
2. **渐进治理 `internal/postgres.Store` 膨胀**：
   - 不拆碎成十几个互相难以共享事务的 package；优先按读写职责拆文件（如将 `admin.go` 拆为查询/协作写/封禁生命周期），后续引入标签、幂等、域名、账本等大块领域时，可在 `internal/postgres` 包内按领域拆轻量小结构体句柄（共用同一 `*sql.DB`、RLS `withTenantTx` 与 `withTx`）。
3. **坚持 `Handler → Store` 为主、按复杂度局部抽薄用例**：
   - 简单 CRUD 不为了对称强行补全 `Service` 透传层（避免 Java 式贫血三层）；仅当同一流程同时被 HTTP、CLI、后台任务多处调用或内部编排超过单一职责时，抽出聚焦的用例/协调函数，不使 handler 膨胀成流程脚本。

---

## 不做什么

1. **不做 2xx `Result<T>` 统一包装信封，也不把 HTTP 错包在 200 状态码里**：保持 REST/HTTP 状态码语义与外部 API Key 客户端真兼容，不为未来 SSE/CSV 流式接口埋分裂坑。
2. **不做 Java 式异常继承树，也不让领域包 import `net/http`**：错误语义归领域哨兵，HTTP 状态码与响应格式归 `httpx` / `console` 映射层。
3. **不用纯数字魔数错误码（如 `401002`）**：全面采用 `UPPER_SNAKE_CASE` 语义码，避免跨团队撞号与查表门槛。
4. **不引入反射、结构体标签绑定、`@Order` 式隐式拦截框架**：符合 [AGENTS.md](../../AGENTS.md) 红线 #8，保持显式函数组合与编译期可追踪性。
5. **不在错误 JSON body 里重复复制 `request_id`**：继续以 `X-Request-ID` 响应头作单一事实来源（[AGENTS.md](../../AGENTS.md) 红线 #1）。
6. **不推翻 ADR 0035 配置架构，也不强制引入全量三层 `Service`**：仅按需随特性拆文件或做局部编排收敛。

---

## 怎么验证（与闭环 B1 协同落地时的验收口径）

本 ADR 已采纳（`Accepted`，设计定稿、暂未改业务代码），将在后续 **闭环 B1（OpenAPI 3.1 + `Idempotency-Key` + 统一错误模型）** 一并实施，届时按以下清单验收：

1. **Go 协议与映射单测**：
   - `internal/httpx`：`APIError` 序列化（空 `details` 省略、内部 `Cause` 不输出到 JSON、`errors.Is`/`Unwrap` 穿透、`WriteAPIError` 同步调用 `logx.SetError`）、`recoverer` 与 `HandleStoreError` 返回统一 `{code, message}` 结构；
   - `internal/console`：集中错误映射表覆盖全部领域哨兵错误、未映射未知错误退回 500 `INTERNAL_ERROR`、特例 `APIError` 显式覆盖生效，且 4xx/5xx 日志级别分离。
2. **OpenAPI 契约与前端联动测试**：
   - 在 `api/openapi.yaml` 声明统一错误 Schema 与 `ErrorCode` 枚举并自动生成前端 TS 类型，后端测试校验真实接口错误响应符合 OpenAPI Schema；
   - 更新 [web/src/lib/api-client.ts](../../web/src/lib/api-client.ts)（解析 `parsed.code` 与 `parsed.message`）与 [web/src/lib/error-messages.ts](../../web/src/lib/error-messages.ts)（改按 `ErrorCode` 枚举精确映射中文文案，仅保留网络异常/未知 5xx 兜底），补充同状态码不同 `code`（如 409 版本冲突 vs 标签重名 vs 身份绑定冲突）互不误判的 Vitest 用例。
3. **全量闭环**：
   - 同步更新 [docs/api.md](../api.md)、[scripts/smoke.sh](../../scripts/smoke.sh) 与 `internal/console/*_test.go`（遵守 `AGENTS.md` 红线 #2 一步切齐 `message`，不留旧 `"error"` 双字段假兼容壳），并跑通 `make verify`、`make web-check` 与 `make selfcheck`。

---

## 后果

- **收益**：彻底消除前端靠英文文案匹配后端错误的脆弱耦合与 409 同码误报；156 处分散错误输出收口为单点集中映射表；随 OpenAPI 3.1 一起推进可实现前后端错误码编译期强一致，且保持 2xx 资源直出与未来 SSE/CSV 流式接口的天然契约统一。
- **代价**：改造落地时属于明确的错误体断代升级（`"error"` -> `{"code","message"}`），需一次性同步改完同仓 Go 单测、`web/`、`docs/api.md` 与 `scripts/smoke.sh`；因在闭环 B1 同期推进，一次改造即可完成 OpenAPI 契约化、写幂等与结构化错误三大底座。
