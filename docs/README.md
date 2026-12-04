# 文档中心

README 只保留项目概览与快速启动；这里维护唯一事实源分工地图与核心入口。

## 唯一事实源分工

| 文档 / 位置 | 定位 | 更新节奏 |
| --- | --- | --- |
| [api/openapi.yaml](../api/openapi.yaml) | **HTTP 契约唯一事实源**（路由、Schema、`ErrorCode`） | 改接口/错误码时同步更新，跑 `make web-gen-api` 与契约测试 |
| [config.example.yaml](../config.example.yaml) | **配置默认值唯一模板** | 增改 YAML 配置项时同步更新（单测强制校验一致） |
| [migrations/](../migrations) | **数据库 DDL / 索引 / RLS / 分区唯一源** | 新增线性不可变迁移，保证 `up -> down -> up` |
| [architecture.md](architecture.md) | 系统顶层结构：进程边界、目录、依赖方向、主链路 | 改进程边界、包依赖或核心链路时更新 |
| **业务域活文档（`docs/domains/`）** | **已实现业务能力、状态机、关键表关系与并发不变量** | 新增/变更功能后 **Upsert 覆盖更新对应域文档**，不新开需求文档 |
| — [domains/links.md](domains/links.md) | 短链 CRUD、配额、状态/封禁、回收站、乐观锁、标签、搜索与读缓存 | 改动短链、标签、搜索或跳转缓存时先读并更新 |
| — [domains/auth-tenancy.md](domains/auth-tenancy.md) | 双轨鉴权、RBAC、OIDC/GitHub/OTP、多身份与多设备会话、直兑邀请、RLS | 改动认证、账号、成员、邀请或租户隔离时先读并更新 |
| — [domains/analytics.md](domains/analytics.md) | 点击采集、Bot 去噪、6 维与 GeoIP、按天盐 UV、月分区、单链与组织概览 | 改动点击采集、统计维度、概览看板或分区时先读并更新 |
| — [domains/jobs-integrations.md](domains/jobs-integrations.md) | `jobs` Outbox、4 层风控漏斗、Webhook、异步邮件、审计日志检索 | 改动后台任务、风控、Webhook、邮件或审计时先读并更新 |
| — [domains/platform.md](domains/platform.md) | 运维端口、HTTP 中间件与错误模型、OpenAPI、写幂等、分布式限流、配置与可观测 | 改动底座中间件、错误模型、幂等、限流或观测时先读并更新 |
| [api.md](api.md) | 横向 API 协议（鉴权、幂等、Webhook 签名、跳转）与 `/metrics` 指标目录 | 仅横向协议、公开跳转规则或指标清单变化时更新 |
| [mcp.md](mcp.md) | 独立纯 Go MCP Server（`cmd/ori-mcp`）接入指南、API Key 权限边界与客户端配置 | 增改 MCP Tools / Resources 或启动参数时更新 |
| [runbook.md](runbook.md) | 本地启动、联调、管理员 CLI、线上诊断 SOP 与测试命令 | 运行步骤、CLI、排障手法或告警变化时更新 |
| [deploy/README.md](../deploy/README.md) | 生产级 Docker Compose（自动 TLS）、轻量 K8s Kustomize 清单与 Grafana 看板指南 | 部署编排、资源/GC 基线或监控看板变化时更新 |
| [conventions.md](conventions.md) | Go 工程规范与 Java 对照（面向人类与新项目参考） | 工程规范演进时更新 |
| [roadmap.md](roadmap.md) | **唯一进度与待建规划**（含阶段 C2–D2、上线 6 问与 SQL 索引） | 需求规划或闭环完成时更新（一项一行） |
| [adr/README.md](adr/README.md) | **纯正架构决策档案**（高逆转成本权衡与明确“不做什么”，≤100 行） | 仅满足准入门槛时新增 |
| [postmortems/README.md](postmortems/README.md) | **实证与复盘库**（压测基线、`EXPLAIN`/剖析、故障与混沌复盘） | 深度排障或性能实测后记录 |

## 新增功能该更新什么（速查）

1. **普通需求 / 增量闭环**：动手前在对话 Plan 对齐，编码时把反直觉不变量写进就地 Why 注释与测试；收尾只更新 `api/openapi.yaml`（如涉契约）、**对应 1 份 `docs/domains/<domain>.md`**、勾选 `docs/roadmap.md`，**不要新建 ADR**。
2. **重大架构取舍或明确“不做什么”**：除上述更新外，在 `docs/adr/` 补 1 篇 `<= 100` 行的精简 ADR。
3. **压测、索引优化或线上排障**：在 `docs/postmortems/` 留存复现命令、`EXPLAIN`/基准对比数据与防再犯护栏。
4. **活文档保鲜原则**：域文档与架构/运维手册只写**不变量、边界与归属包**，少写易过期的精确表数或错误码计数（交给测试与契约源守门），更新后顺手刷新顶部 `<!-- last-reviewed: YYYY-MM-DD -->` 日期。
