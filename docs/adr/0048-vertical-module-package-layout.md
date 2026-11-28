# 0048. 底座层与垂直业务模块分包规范

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0024`, `0029`, `0042`；命名细则见 [conventions.md](../conventions.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 顶层目录形态 | `internal/platform/` 集中纯技术底座（零业务依赖）+ 业务域平铺于 `internal/`，不增设 `core/` 与 `modules/` 中间层 |
| 两大解耦内核 | 抽离 `internal/pgtx`（RLS 事务、必选审计、Outbox 入队、`TxHook`、分区 DDL 辅助）并瘦身 `internal/console` 为纯控制面 HTTP 外壳 |
| 内核子包与外围单包 | 仅在防循环依赖或隔离 `redirector` 的内核域（`audit`/`identity`/`link`/`analytics`）拆域前缀无碰撞子包；外围垂直模块（`webhook`/`risk`/`sse` 及后续新闭环）保持单包聚拢 |
| 文件命名规范 | 模块内固定角色文件名（`<pkg>.go`/`store.go`/`api.go`/`worker.go`/`hook.go`/`metrics.go`），单文件职责用小写连写，同角色拆分用单下划线分组 |
| 项目名与命令路径 | Go 包名与目录不加 `ori` 前缀（`go.mod` 已提供命名空间），`cmd/` 目录保持现状 |

## 背景与备选方案

随着闭环推进，`internal/console`（HTTP）与 `internal/postgres`（SQL）逐渐演化成横向技术蓄水池：其根因在于 RLS 事务、`insertAuditLogTx`、`insertJobTx`、`TxHook` 与统一 HTTP 错误/解码辅助被锁在两包私有实现内，迫使每个新业务横跨多包耦合。

1. **为什么选「`platform/` + 业务域平铺」而非「`platform/` + `core/` + `modules/`」**：
   - 「纯技术底座 vs 业务域」是客观边界（能否独立复制到其他 Go 项目），而「核心 vs 可选模块」随迭代会漂移（如 `analytics/click` 被 `redirector` 引用、`tags` 嵌入短链读写）；平铺可减少嵌套与路径搬迁成本，靠 `make arch-check` 同样可守死单向依赖。
2. **为什么内核域用域前缀无碰撞子包（如 `linkpg`/`identitypg`）而非统一 `pg/`/`api/`**：
   - 组合根（`cmd/console`）会同时导入多域 Store 与 Module，带域前缀可消除满屏 import alias，并与现有 `ratelimit/redisrl`、`fakeoidc` 风格一致。
3. **为什么保留 `tenant`、并入 `idgen`、移出 `invitation_email.go`**：
   - `tenant` 在后续订阅冻结/配额闭环是独立演化轴；`idgen` 仅服务短码且所有调用方均已导入 `link`；业务后台处理器不应留在 `package main`。

## 关键不变量

- **严格 DAG 依赖方向**：`叶子模型(audit/tenant/identity/link)` ← `pgtx / console` ← `域适配器与垂直模块` ← `cmd/*`。
- **纯技术底座零反向依赖**：`internal/platform/...` 不得导入外部任何 `ori/internal/*`。
- **数据面零控制面污染**：`cmd/redirector` 仅依赖 `platform/*`（不含 `job`/`events`/`mailer`/`sms`）、`link/redirect`、`link/linkcache`、`link/linkmetrics` 与 `analytics/click`。
- **模块自治错误处理与契约守门**：业务模块通过 `console.ErrorCodeProvider` / `StreamRouteProvider` 向契约测试与框架宣告自身错误码和流式路由，不把全仓业务错误码写回底座。

## 不做什么

1. **不在 `internal/` 下套 `ori/` 或 `core/`/`modules/` 中间目录**，避免结巴路径与高成本搬迁。
2. **不在外围垂直模块内按 Java 风格硬拆 `model/`/`service/`/`dao/`/`http/` 子包**。
3. **不做一步掀桌子的巨型迁移**：按「立底座内核 → `webhook` 单域样板 → 其余外围模块 → `audit`/`identity`/`link` 拆壳 → `platform/` 归位」5 阶段渐进落地，每阶段独立通过 `make selfcheck`。

## 后果

- **收益**：每个业务闭环在单一垂直边界内同时演进模型、SQL、HTTP、Worker 与 `TxHook`，后续闭环 C3（`bulkimport`）、D1（`customdomain`）、D2（`billing`）零阻力直接落地。
- **代价**：迁移过渡期内新旧风格共存，需要按阶段维护 `arch-check` 边界规则与包名清理。
