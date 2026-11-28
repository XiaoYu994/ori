# 0029. 模块化特性插件架构与垂直特性装配

- 状态：Accepted
- 日期：2026-11-25（2026-11-26 落地 `cmd/console/feature_*.go` 垂直装配并简化 Worker 注册框架）
- 相关：`0009`, `0020`, `0024`, `0028`, `0035`；扩展点与模块清单见 [architecture.md](../architecture.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 架构形态 | 采用显式组合根装配的**模块化单体（Modular Monolith）**；启动期在 `cmd/` 显式装配，禁止 Go `.so` 动态加载、`init()` 隐式注册或反射容器 |
| 四大正式扩展点 | 存储事务内事件 **`postgres.TxHook`**、控制面登录与绑定 **`console.AuthMethod` / `SessionIssuer` / `IdentityBinder`**、控制面路由模块 **`console.Module`**、后台任务模块 **`WorkerModule`** |
| 开关与能力发现单一事实源 | 依赖外部凭据的特性“配置存在即启用”（`REDIS_URL`/`WEBHOOK_SECRET_KEY`/`smtp.host`/`OIDC`/`GITHUB`/`OTP`/`WEB_DIST_DIR`）；内置能力采用 `FEATURE_ANALYTICS` / `FEATURE_RISK_SCAN`（默认 `true`）；控制面通过 `GET /api/v1/capabilities` 自动从已挂载插件推导下发 |
| 垂直装配与减法原则 | `cmd/console/` 按 `feature_*.go`（`cache`/`analytics`/`risk`/`webhooks`/`email`/`otp`）垂直自包含装配各模块与 `TxHook`；关闭特性残留任务由 `disabledSkipHandler` 返回 `job.Skip` 收尾并复用 `ori_jobs_processed_total{result="skipped"}`，**不自研私有注册校验框架** |

## 背景与备选方案

1. **为什么抽 `TxHook` / `AuthMethod` / `console.Module` / `WorkerModule`**：
   - 避免每增删一个外围特性都要把耦合塞进核心短链写事务（`postgres.Store.Create`/`Update`/`Delete`）或膨胀 `console.Server` 字段；
   - 两层登录插件抽象（`AuthMethod` 面向全部交互/跳转协议 + `OAuthAuthMethod` 公共模板）既统一 `OIDC`/`GitHub`，也无需大改底座就能平滑接入 `PhoneOTP`/`EmailOTP`；
   - `FEATURE_ANALYTICS=false` 与 `REDIS_URL=""` 支持将同一套二进制无缝降级为极简“单 PG 短链服务”。
2. **为什么砍掉初版私有 `WorkerModule` 泛型查重器与重复告警**：同仓 `package main` 内只有固定的几个私有特性模块，装配错误应由启动单测兜底，而不是在生产路径维护多余的泛型校验框架与专有 skipped 计数器。

## 关键不变量

- **核心内核不可关闭**：短链 CRUD 与 302 跳转、租户与 RLS、月配额、API Key/RBAC 与 `fail-closed` 审计日志始终启用。
- **关闭统计的严格契约**：`FEATURE_ANALYTICS=false` 时不挂载统计与概览路由，响应省略 `clicks`/`clicks_today`（`*int64` + `omitempty`，不伪造 `0`），`sort=clicks*` 明确返回 `400 ANALYTICS_DISABLED`。
- **同仓真伪兼容分离**：以 `GET /api/v1/capabilities` 与 `/api/v1/auth/{id}/login·callback` 一步替换旧路径，不留兼容壳。

## 不做什么

1. **不使用 Go `plugin`（`.so`）、gRPC 子进程插件、`init()` 全局注册或反射装配**。
2. **不做插件级独立数据库迁移序列**：`migrations/` 维持单一线性版本，关闭模块时表存在但不读写即可。
3. **不为已带专属凭据的模块重复增加冗余布尔开关**。

## 后果

- 新增或关停外围特性只需增删对应 `feature_*.go` 或配置开关，所有入口（`serve` / `worker` / CLI）与前端菜单自动保持一致；代价是需保持多进程间 `REDIS_URL` 与 `FEATURE_*` 配置一致并维护极简模式回归测试。
