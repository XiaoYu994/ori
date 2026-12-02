# 0001. 模块化单体、三进程隔离与垂直模块分包

- 状态：Accepted
- 日期：2026-11-13（2026-11-24 加固进程与运维隔离；2026-11-25 建立插件扩展点；2026-11-28 完成底座与垂直模块拆包）
- 相关：`0002`, `0003`, `0008`, `0010`；结构与装配现状见 [architecture.md](../architecture.md)、[platform.md](../domains/platform.md)、[auth-tenancy.md](../domains/auth-tenancy.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 同仓三进程切分 | 同一个 Go module 编译 `cmd/redirector`（纯数据面跳转）与 `cmd/console`（控制面 HTTP `serve` + 后台任务 `worker` + 运维 CLI），彼此不发 HTTP/RPC 调用，仅通过 PostgreSQL 与可选 Redis 协同 |
| 运维隔离与代理鉴权边界 | 支持 `OPS_ADDR`、`CONSOLE_OPS_ADDR`、`WORKER_ADDR` 将探针与 `/metrics` 物理剥离（先起后停保障 `DRAIN_DELAY` 摘流可见 `503`）；统一 `trusted_proxies` 右向剥离 `X-Forwarded-For`；`console` 在鉴权外层挂载有界源 IP 限流，并将 API Key（`orik_`）与会话（`ori_session`）收口为同一 `identity.Principal` |
| 模块化单体扩展点 | 启动期在 `cmd/console/feature_*.go` 显式组合根装配四大扩展点：存储事务钩子 `pgtx.TxHook`、登录与身份绑定 `console.AuthMethod` / `IdentityBinder`、路由模块 `console.Module`、后台任务 `WorkerModule`；`GET /api/v1/capabilities` 自动从已挂载能力推导下发 |
| 底座与垂直切片分包 | `internal/platform/` 集中零业务依赖纯技术底座；业务域平铺于 `internal/`，以 `internal/pgtx`（RLS 事务、必选审计、Outbox 入队）与 `internal/console`（纯 HTTP 控制面外壳）解耦；仅内核域拆域前缀子包（如 `linkpg`/`identitypg`），外围模块（`webhook`/`risk`/`sse`/`bulkimport`）保持单包聚拢 |

## 背景与备选方案

1. **为什么拆三进程而非单二进制或微服务**：跳转（高并发读、强可用性隔离）与管理/后台任务（重鉴权、RBAC、外呼、审计）流量形态与故障域截然不同；同仓多进程既能独立扩缩容与连接池隔离，又共享领域模型与数据库事务，省去微服务网络调用链与分布式事务开销。
2. **为什么选显式装配插件点与「`platform/` + 业务域平铺」**：
   - 抽离 `TxHook` / `AuthMethod` / `Module` / `WorkerModule` 避免每加一个外围特性都污染核心短链写事务或膨胀 `console.Server`，同时支持 `FEATURE_ANALYTICS=false` 与 `REDIS_URL=""` 无缝降级为极简单 PG 服务；
   - 「纯技术底座 vs 业务域」边界客观稳定，而增设 `core/` 与 `modules/` 中间目录会随业务演进引发频繁搬迁；平铺配合域前缀子包可消除组合根满屏 import alias，并由 `make arch-check` 毫秒级静态锁死单向 DAG 依赖。
3. **为什么鉴权前拦截伪造 Token 用按 IP 限流而非 Redis 无效 Key 负缓存**：随机 64 位十六进制密钥空间极大，负缓存命中率趋近于零，反而放大 Redis 内存占用与驱逐风险。

## 关键不变量

- **严格单向 DAG 与数据面零污染**：`叶子模型(audit/tenant/identity/link)` ← `pgtx / console` ← `域适配器与垂直模块` ← `cmd/*`；`internal/platform/...` 零内部业务依赖；`cmd/redirector` 仅依赖 `platform/*`（不含 `job`/`safehttp`/`events`/`mailer`/`sms`/`chaos`）、`link/(redirect|linkcache|linkmetrics)` 与 `analytics/click`（由 `make arch-check` 强制守门）。
- **核心内核不可关闭，关闭特性严格契约**：短链 CRUD 与跳转、租户 RLS、月配额、RBAC 与 `fail-closed` 审计始终启用；关闭特性的残留任务由 `disabledSkipHandler` 返回 `job.Skip` 收尾；`FEATURE_ANALYTICS=false` 时响应省略计数字段（不伪造 `0`），点击排序明确返回 `400 ANALYTICS_DISABLED`。
- **模块自治契约**：外围模块通过 `console.ErrorCodeProvider` / `StreamRouteProvider` 宣告自身错误码与流式路由，不把全仓业务错误码堆回底座。

## 不做什么

1. **不使用 Go `.so` 动态加载、gRPC 子进程插件、`init()` 隐式注册、反射依赖注入容器或自研私有注册查重框架**。
2. **不在 `internal/` 下套 `ori/` 或 `core/`/`modules/` 中间层，也不在外围模块内按 Java 风格硬拆 `model/`/`service/`/`dao/`/`http/` 子包**。
3. **不做插件级独立数据库迁移序列**（`migrations/` 保持单一线性版本），不为已有专属凭据的模块重复造布尔开关。
4. **不在 Redis 做无效 API Key 负缓存，不在 `redirector` 应用层做高基数源 IP 限流映射，也不让管理进程与跳转进程互相发同步 RPC/HTTP 请求**。

## 后果

- **收益**：`cmd/redirector` 保持极小纯净数据面，每个业务闭环在单一垂直边界内同时演进模型、SQL、HTTP、Worker 与 `TxHook`，开发单端口与生产双端口物理隔离无缝切换。
- **代价**：多进程需保持 `REDIS_URL` 与 `FEATURE_*` 配置一致，并维护极简模式与 `arch-check` 回归测试。
