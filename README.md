<div align="center">

<img src="docs/assets/logo.svg" width="84" height="84" alt="Ori · 折羽 Logo" />

# Ori · 折羽

**把冗长网址折成轻巧纸飞机 —— 高颜值、可自托管的多租户短链接与数据分析平台**

[![Go](https://img.shields.io/badge/Go-1.27-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![React](https://img.shields.io/badge/React-19-61DAFB?style=flat-square&logo=react&logoColor=1F1E1B)](web/package.json)
[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-17-4169E1?style=flat-square&logo=postgresql&logoColor=white)](migrations/)
[![Self-Hosted](https://img.shields.io/badge/Deploy-Self--Hosted-FEF08A?style=flat-square&labelColor=1F1E1B)](docs/runbook.md)
[![Live Demo](https://img.shields.io/badge/Live_Demo-hub.smallfish.cloud-22C55E?style=flat-square&labelColor=1F1E1B)](https://hub.smallfish.cloud/)

[在线体验](https://hub.smallfish.cloud/) · [核心体验](#核心体验) · [界面预览](#界面预览) · [快速上手](#快速上手) · [部署档位](#从小团队到高并发按需部署) · [文档中心](#文档中心)

</div>

<br />

<p align="center">
  <img src="docs/assets/demo.gif" alt="Ori · 折羽 交互操作演示：粘贴长链秒生成、二维码导出与数据概览" width="100%" />
</p>

<p align="center">
  <sub>12 秒快速预览：粘贴长链接回车秒生成 → 一键展开高清二维码 → 切换近 30 天组织概览与多维度访客洞察。</sub>
</p>

---

## 核心体验

无论是个人分享、营销活动投放、线下海报二维码，还是团队统一管理对外链接，**Ori（折羽）** 都让你开箱即用、数据自主可控：

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>粘贴即缩短，越用越顺手</h3>
      <p>顶部快捷栏粘贴网址按回车秒生成，弹窗建链自动抓取网页标题；支持定时过期、随时停用与恢复、回收站防误删、多色标签分组、按点击与访客数排序，以及上千条短链的 CSV 批量导入导出。</p>
    </td>
    <td width="50%" valign="top">
      <h3>一眼看懂每一次点击</h3>
      <p>自带 24 小时 / 7 天 / 30 天 / 90 天趋势对比与 7 日均线，按来源网站、国家地区、设备、系统、浏览器与「扫码 vs 点击」拆解访客画像，还能一键隐藏爬虫流量。</p>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>自带二维码，打通线上线下</h3>
      <p>每条短链内置高清 PNG 二维码下载，并自动区分「扫描二维码」与「直接点击」来源。活动海报、展会易拉宝与 PPT 分享都能准确评估转化效果。</p>
    </td>
    <td width="50%" valign="top">
      <h3>天生为团队与多组织设计</h3>
      <p>随时切换多个组织工作空间，内置 <code>Owner / Admin / Member / Viewer</code> 四级权限与邮件邀请链接；所有关键操作自动记录审计日志，团队协作清晰可控。</p>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>开发者友好，轻松串联业务</h3>
      <p>提供组织级 API Key 编程接入与标准 OpenAPI 3.1 接口文档，并支持配置 Webhook 订阅链接创建、变更与风控事件，无缝对接 CI/CD 与内部系统。</p>
    </td>
    <td width="50%" valign="top">
      <h3>免密登录与安全守护，数据归你</h3>
      <p>按需开启邮箱验证码、手机短信、GitHub 或企业 OIDC 登录；后台自动巡检目标网址，帮你拦截钓鱼与恶意外链。全栈开源自托管，不依赖第三方云服务。</p>
    </td>
  </tr>
</table>

---

## 界面预览

### 组织数据概览

总点击、独立访客（UV）、真人占比与上期增幅一屏掌握；趋势图支持对照上期同日与 7 日均线（MA7），下方同步展示热门短链排行与按标签聚合表现。

<p align="center">
  <img src="docs/assets/preview-overview.png" alt="Ori 数据概览仪表盘" width="100%" />
</p>

### 多维度访客洞察

深入任意一条短链，即可查看来源站点排行、国家/地区邮票卡片，以及设备、操作系统、浏览器与访问方式（直接点击 / 扫码）环形分布。

<p align="center">
  <img src="docs/assets/preview-analytics-breakdown.png" alt="Ori 单链多维度访客洞察" width="100%" />
</p>

### 二维码导出与免密登录

<table>
  <tr>
    <td width="50%" align="center" valign="top">
      <img src="docs/assets/preview-qr.png" alt="Ori 短链二维码导出卡片" width="100%" />
      <br />
      <sub><b>高清二维码卡片</b>：一键复制短链或下载 PNG 二维码，自动记录扫码占比。</sub>
    </td>
    <td width="50%" align="center" valign="top">
      <img src="docs/assets/preview-login.png" alt="Ori 免密登录页" width="100%" />
      <br />
      <sub><b>免密登录工作台</b>：按需开启邮箱/手机验证码、GitHub 或企业 OIDC。</sub>
    </td>
  </tr>
</table>

---

## 快速上手

> **在线体验**：公网已部署实例 **[hub.smallfish.cloud](https://hub.smallfish.cloud/)**（公开短链跳转域名为 `https://su.smallfish.cloud`），支持通过 **GitHub** 或 **邮箱验证码（Email OTP）** 登录后直接体验完整控制台与实时分析能力。

### 方式一：一键启动完整演示环境（推荐，仅需 Docker）

一条命令即可拉起包含预置组织、短链、60 天多维统计、审计日志、API Key 与 Webhook 的完整前后端演示环境，并启用免密一键角色切换登录：

```bash
make demo
```

启动后打开浏览器访问 `http://127.0.0.1:28088`，在登录页点击 **Owner / Admin / Member** 任一演示角色即可进入工作台（如需重置演示数据可执行 `docker compose --profile demo run --rm demo-seed console demo seed --reset`；在本地直连开发库时也可直接运行 `make console ARGS="demo seed --reset"`）。

> 演示一键登录（`DEMO_MODE=true`）严格默认关闭，在 `ORI_ENV=production` 下默认拒绝启用；生产部署请配置 OIDC / GitHub / 邮箱或短信验证码登录。

### 方式二：本地完整体验（带 Web 控制台）

需要 Go 1.27+、Node.js（含 pnpm）与 Docker（用于启动本地 PostgreSQL、Redis 与模拟身份服务）。

```bash
# 1. 克隆仓库并准备本地配置
git clone https://github.com/by-allen/ori.git && cd ori
cp .env.example .env

# 2. 启动本地数据库、Redis 与模拟登录服务，并初始化表结构
make up
make migrate

# 3. 分别启动短链跳转、管理后端、后台任务与 Web 控制台（推荐开独立终端）
make run-redirector   # 短链跳转服务 :8080
make run-console      # 管理控制台 API :8081
make run-worker       # 异步风控、Webhook 与统计任务（可选）
make web-install && make web-dev   # Web 控制台界面 :5173
```

打开浏览器访问 `http://127.0.0.1:5173` 即可登录工作台体验完整界面（若未安装热更新工具 `air`，可在 `make run-*` 后附加 `HOT_RELOAD=0`）。

### 方式三：Docker Compose 一键拉起后端栈

如果你只想快速体验短链 API 与高速跳转服务，只需安装 Docker：

```bash
make stack
```

启动后统一网关监听在 `http://127.0.0.1:28088`（仅对外暴露 `/r/` 跳转与 `/api/` 接口），使用方式如下：

```bash
# 在容器内签发一把组织 API Key
KEY=$(docker compose --profile app exec -T console console key issue --name demo | awk '/^api_key: /{print $2}')

# 创建一条短链
curl -s -X POST http://127.0.0.1:28088/api/v1/links \
  -H "Authorization: Bearer $KEY" \
  -H "Content-Type: application/json" \
  -d '{"url":"https://go.dev","title":"Go 官网"}'

# 测试 302 跳转（将 <code> 替换为上一步返回的短码）
curl -i http://127.0.0.1:28088/r/<code>
```

> 生产镜像已内置预构建的前端控制台（`/srv/web`），生产部署清单默认由 `console` 同进程托管前后端；本地二进制部署时可执行 `make web-build` 并在配置文件（参考 [`config.example.yaml`](config.example.yaml)）中设置 `console.web_dist_dir: "web/dist"`。

---

## 从小团队到高并发，按需部署

Ori 支持通过配置自由裁剪组件，既能零负担跑在一台小主机上，也能平滑扩容承接高并发流量：

| 部署档位 | 所需依赖 | 适用场景 |
| --- | --- | --- |
| **轻量单库模式** | 仅 PostgreSQL | 个人自用、内部工具与小团队日常短链管理，关闭可选统计与风控模块，省心省资源 |
| **全栈生产模式** | PostgreSQL + Redis + 后台 Worker | 高并发短链跳转、多维度点击分析、Webhook 事件推送、定时数据清理与自动恶意链接巡检 |

更多配置项、反向代理与运维细节见 [运维与部署手册](docs/runbook.md)。

---

<details>
<summary><b>技术架构、实测性能与目录速览</b></summary>

<br />

### 核心技术栈

- **后端**：Go 1.27 · `net/http` 标准路由 · `pgx/v5` · `go-redis/v9` · OpenTelemetry · Prometheus
- **数据与隔离**：PostgreSQL 17（多租户行级安全策略 RLS + 按月自动分区）· Redis 7（读缓存与分布式限流）
- **前端控制台**：React 19 · TypeScript · Vite · Tailwind CSS · TanStack Query · OpenAPI 3.1 自动生成类型

### 系统结构一览

<p align="center">
  <img src="docs/assets/architecture.svg" alt="Ori 系统结构一览" width="100%" />
</p>

### 实测性能参考

在单实例（8 vCPU / 5.8 GiB）与 10 万短链 / 184 万点击数据集上的 v1.0 标杆及后续 L1 缓存、点击分片与预聚合实证：

| 场景 | 实测结果 |
| --- | --- |
| 热链跳转吞吐（`/r/{code}`） | 纯 L2 Redis 稳态 **18,430 ~ 19,635 req/s**（峰值 **22,778 req/s**，P99 **7.5 ms**）；开启 `otter/v2` L1 近端缓存 + Pub/Sub 失效后，64 并发端到端 HTTP 302 达 **71,956 ~ 72,985 req/s**（P50 **0.69 ms**，Redis 读命令直降 **-99.999%**） |
| 点击分片落库 & 看板聚合 | 按 `LinkID` 4 分片并行 + 事务级异步提交实测 **40,414 ~ 86,836 clicks/s**（较单协程提速 **3.71x ~ 8.29x**）；`tenant_dimension_daily` 预聚合将 36 万维度行组织看板查询从 `199.61 ms` 压至 **1.11 ms**（提速 **180.5x**） |
| 缓存防击穿 / 防穿透 | 冷击穿 **100 : 1** 合并回源；负缓存 **331,727 : 1** 挡回源（22,112 req/s） |
| Redis 宕机容灾降级 | 350,382 次请求 **100% `302` 零报错**（直查 PG 稳定 ~1,500 req/s，恢复 `< 1s`） |
| 批量 CSV 导入 / 流式导出 | 5,000 行导入 **1.04 秒**；4 并发 23.6 万行流式导出 **1.33 秒**（内存仅增 +11.8 MB） |

完整压测方法、基线与边界说明见 [v1.0 发布边界与压测报告](docs/postmortems/2026-11-30-v1-release-boundary-and-load-benchmark.md)、[L1 近端缓存实证](docs/postmortems/2026-12-02-l1-local-cache-and-pubsub-invalidation.md) 与 [点击分片与预聚合调优复盘](docs/postmortems/2026-12-02-sharded-click-recorder-and-analytics-schema-optimization.md)。

### 仓库目录与验证命令

```text
ori/
├── cmd/           # 四个独立进程入口：redirector（跳转）、console（管理+后台任务）、migrate（迁移）、ori-mcp（本地 MCP）
├── internal/      # 领域模型、存储实现、多租户隔离、点击分析、风控与平台底座
├── migrations/    # PostgreSQL 增量迁移脚本（支持 up / down 双向验证）
├── api/           # OpenAPI 3.1 唯一接口契约（api/openapi.yaml）
├── web/           # React 19 + TypeScript Web 控制台源码
└── docs/          # 架构设计、业务域活文档、决策记录（ADR）与运维手册
```

```bash
make verify      # Go 快速检查（格式、vet、竞态单测、架构边界、文档门禁、lint、构建）
make selfcheck   # 完整自检（verify + 真实 PG/Redis 集成测试 + 端到端冒烟测试）
make web-check   # 前端检查（Prettier、TypeScript、ESLint、Vitest、生产构建）
make help        # 查看全部开发与运维命令
```

</details>

---

## 文档中心

项目沉淀了完整的活文档与架构决策记录，方便自托管运维或作为 Go 工程实践参考：

| 文档 | 内容 |
| --- | --- |
| [文档总索引](docs/README.md) | 全部业务域文档、ADR 架构决策与复盘归档入口 |
| [系统架构设计](docs/architecture.md) | 服务边界、读写分离、多租户隔离与异步任务设计 |
| [接口规范与 OpenAPI](docs/api.md) | 认证方式、错误码、游标分页、SSE 与 [`api/openapi.yaml`](api/openapi.yaml) |
| [运维与部署手册](docs/runbook.md) | 单库/全栈配置、Nginx 反代、Prometheus/Jaeger 监控与排查 |
| [前端控制台指南](web/README.md) | 前端架构、视觉规范与本地开发说明 |
| [开发与工程规范](docs/conventions.md) | Go 工程约定、代码分层、日志与测试规范 |
| [迭代路线图](docs/roadmap.md) | 各阶段交付记录与后续演进方向 |
