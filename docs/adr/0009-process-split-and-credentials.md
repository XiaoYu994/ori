# 0009. 两个进程、一种租户身份

- 状态：Accepted
- 日期：2026-11-13（2026-11-15 拆分落地；2026-11-23 扩充为含 worker 的三进程模型）
- 相关：`0001`, `0020`, `0024`, `0029`；细节见 [auth-tenancy.md](../domains/auth-tenancy.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 进程切分 | 同一个 Go module 编译 `cmd/redirector`（公开跳转）与 `cmd/console`（控制面 HTTP `serve` + 后台任务 `worker` + 运维 CLI），彼此不发 HTTP/RPC 调用，共享 PostgreSQL、可选 Redis 与 `internal/` 包 |
| 统一身份模型 | API Key（`orik_`）与浏览器用户会话（`ori_session`）最终都在中间件收口为 `context` 中的同一 `identity.Principal`；业务 handler 只读 `Principal` 并通过 `Authorizer.Can` 鉴权，不自行解析凭证头 |

## 背景与备选方案

1. **为什么拆进程而不是保持单二进制，也不拆成微服务**：跳转（读多写少、高并发、强可用性隔离）与管理（低频写、重鉴权/RBAC/风控/审计/前端托管）的流量形态与故障域完全不同；拆成同仓双二进制可按各自流量独立扩缩容与故障隔离，同时共享领域类型与事务语义，避免微服务间的网络调用链与分布式事务复杂度。
2. **为什么管理端用户身份后续内嵌在 `console` 而非独立 `cmd/platform`**：登录与管理 API 流量同级且共用会话与组织成员表，遵循「handler 只读 context 中的 `Principal`」边界即可随时将身份层外迁。

## 不做什么

- **不在 `redirector` 中挂载任何管理路由、API Key / 会话鉴权、组织概念或外围任务包**（由 `make arch-check` 静态强制）。
- **不让管理进程与跳转进程互相发同步 HTTP / RPC 调用**：两者只通过 PostgreSQL 与（可选）Redis 读缓存协同。

## 后果

- 跳转与管理可以独立扩容、独立部署、独立配置连接池与运维监控，短码仍保持全平台全局唯一。
- 新增任意登录方式（OIDC、GitHub、Phone/Email OTP）时无需修改短链 CRUD handler，只需产出 `ExternalIdentity` 并接入 `Principal`。
