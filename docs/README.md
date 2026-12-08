# 文档中心

产品介绍与本地快速体验见根目录 [README.md](../README.md)。本页提供全仓文档导览与各技术事实源的职责分工。

## 文档导览与唯一事实源分工

| 文档 / 位置 | 内容与定位 | 适用读者 / 查阅时机 |
| --- | --- | --- |
| [architecture.md](architecture.md) | 系统顶层结构：4 进程边界、目录划分、分层依赖方向、主请求链路、配置与可观测全貌 | 初次了解项目整体架构与核心数据流 |
| **业务域设计（`docs/domains/`）** | **各核心业务域的运行机制主线、状态机与底层并发/存储约束** | **深入理解某一业务模块或改动相关代码前** |
| — [domains/links.md](domains/links.md) | 短链生命周期、自定义品牌域名与 DNS 验证、L1+L2 两级跳转缓存、月配额、状态机、标签、检索与批量导入导出 | 短链跳转、域名、标签、缓存或导入导出 |
| — [domains/auth-tenancy.md](domains/auth-tenancy.md) | 双轨凭证鉴权、组织 RBAC、OIDC/GitHub/OTP 登录、多身份防锁死、多设备会话、邀请直兑与 17 表 RLS 隔离 | 登录认证、账号、组织成员、邀请或租户隔离 |
| — [domains/analytics.md](domains/analytics.md) | 异步按链分片批写、Bot 去噪、6 维画像与离线 GeoIP、按天盐 UV、月分区治理、数据看板与可选 Kafka+ClickHouse OLAP | 点击采集、统计口径、看板聚合、分区或 OLAP |
| — [domains/jobs-integrations.md](domains/jobs-integrations.md) | PostgreSQL Outbox `jobs` 调度引擎、L0–L3 URL 风控漏斗、Webhook 投递熔断、邀请邮件与不可变审计日志 | 异步任务、URL 风控、Webhook、邮件或审计检索 |
| — [domains/platform.md](domains/platform.md) | 运维端口隔离、HTTP 洋葱中间件链与扁平错误模型、OpenAPI 契约、`Idempotency-Key`、分布式限流、跨副本 SSE、分层配置与可观测三支柱 | 中间件底座、错误处理、幂等、限流、配置或监控日志 |
| [api.md](api.md) | 横向 HTTP API 协议指南（双轨鉴权、幂等头、游标分页、Webhook 签名、公开跳转语义）与 Prometheus `/metrics` 指标清单 | 对接开放 API、消费 Webhook 或查阅监控指标 |
| [mcp.md](mcp.md) | 远程无状态 Streamable HTTP 与本地 `ori-mcp` 接入指南、API Key 权限边界及客户端配置示例 | 将 Ori 接入 Claude、Cursor、Antigravity 等 AI 客户端 |
| [runbook.md](runbook.md) | 本地环境准备、依赖联调（Dex/OTP/Prometheus/Grafana/Jaeger）、管理员 CLI 速查与线上排障 SOP | 本地开发联调、日常运维操作与故障排查 |
| [deploy/README.md](../deploy/README.md) | 生产级单机 Compose（Caddy 自动 TLS）、轻量 Kubernetes Kustomize 清单、资源基线与数据库备份演练 | 自托管生产部署、云原生编排与容灾演练 |
| [conventions.md](conventions.md) | Go 工程规范与代码约定（含 Java 开发者对照视角、包划分、错误处理、SQL/RLS、性能剖析与工具链护栏） | 参与代码开发或参考本仓实践从 0 搭建 Go 项目 |
| [roadmap.md](roadmap.md) | 项目演进路线图：当前收官边界、超大规模扩容触发条件、上线前 6 问清单与历史里程碑归档 | 回顾项目演进脉络、SQL 实战索引与容量演进计划 |
| [adr/README.md](adr/README.md) | 架构决策记录（ADR）：高逆转成本的技术选型权衡与明确“不做什么”的边界档案 | 了解关键架构取舍背后的“为什么” |
| [postmortems/README.md](postmortems/README.md) | 压测实证与问题复盘库：基准压测数据、`EXPLAIN`/`pprof` 剖析对比、混沌演练与架构审查记录 | 查阅性能实测证据、容量拐点与深层排障复盘 |
| [api/openapi.yaml](../api/openapi.yaml) | **HTTP 接口唯一契约源**（全量路由、请求/响应 Schema 与 `ErrorCode` 枚举） | 核对精确字段定义、生成客户端类型与契约测试 |
| [config.example.yaml](../config.example.yaml) | **结构化配置唯一默认模板**（与代码内置默认值受单测强制对齐） | 查阅完整 YAML 配置项、默认值与调优注释 |
| [migrations/](../migrations) | **数据库 Schema 唯一事实源**（表结构、约束、索引、RLS 策略与月分区函数） | 核对精确列类型、索引定义与双向迁移脚本 |
