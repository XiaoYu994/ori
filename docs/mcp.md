# Ori MCP Server 接入指南（远程 Streamable HTTP + 本地 `ori-mcp`）

Ori 同时提供 **远程无状态 Streamable HTTP MCP（推荐，零本地安装）** 与 **本地 stdio 二进制（`ori-mcp`）** 两种接入方式，向 Claude、Cursor、Antigravity 等 AI Agent 暴露短链管理与点击分析能力。

## 1. 架构定位与安全边界

- **双传输层共享同一套工具定义**：
  - **远程 MCP（`POST /api/v1/mcp`，推荐）**：由 `console serve` 通过 [internal/mcpserver/mcpapi/](../internal/mcpserver/mcpapi) 以无状态 **Streamable HTTP**（基于官方 Go SDK `v1.9.0`，原生支持最新 `2026-07-28` 并向下兼容 `2025-11-25` / `2025-06-18` / `2025-03-26`）直接挂载，返回 `application/json`（`JSONResponse: true`），零内存会话态、天然支持多副本水平扩容；入口强制仅接受 `Authorization: Bearer orik_...` API Key（拒绝浏览器 `ori_session` Cookie 防 CSRF/DNS 重绑定），工具调用在进程内直发至现有 `/api/v1/*` 路由，不重复消耗限流额度或二次查库鉴权。
  - **本地 MCP（`cmd/ori-mcp` stdio）**：独立纯 Go 二进制，零数据库、零 Redis、零业务内部包依赖，全部调用经由控制面公开的 REST API（`/api/v1/*`，契约以 [api/openapi.yaml](../api/openapi.yaml) 为准）。
- **复用既有 API Key 权限白名单，零越权风险**：鉴权完全沿用 `Authorization: Bearer orik_...`，受控于密钥签发时授予的最小权限集合（`links:read`、`links:write`、`stats:read`）。Ori 服务端天然禁止 API Key 访问组织管理、成员、密钥签发、审计日志、自定义域名与 Webhook 配置等高危接口（详见 [api.md](api.md)）。
- **凭据与协议保护**：
  - 远程端点固定 `Cache-Control: no-store`、单请求体上限 `1 MiB`，仅接受 `POST`（`GET`/`DELETE` 返回 `405` + `Allow: POST`），且支持通过控制台「API Keys」页面直接复制接入地址与 JSON 配置；
  - 本地 stdio 模式仅通过环境变量 `ORI_API_KEY` 传入凭据，**不提供 `--api-key` 命令行参数**，避免凭据暴露在进程命令行（`ps`）中；所有错误信息先执行密钥脱敏再按 UTF-8 rune 边界截断；HTTP 客户端显式禁用 3xx 自动重定向（`http.ErrUseLastResponse`），防止 `Authorization: Bearer` 凭据跨站泄漏；所有短码入参在路径编码前严格校验 ASCII `[0-9A-Za-z_-]{1,64}` 杜绝路径穿越；`stdout` 仅输出 MCP JSON-RPC 帧，所有诊断提示一律输出到 `stderr`。

## 2. 签发最小权限 API Key

可直接在 Ori 控制台 **「API Keys」** 页面创建专供 AI Agent 使用的密钥（页面同时提供一键复制的远程 MCP 配置），或使用运维命令签发（明文仅打印一次，请妥善保存）：

```bash
# 为已有租户（例如 --tenant 1）签发具备完整短链与分析权限的密钥
go run ./cmd/console key issue --tenant 1 --key-name "ai-agent-mcp" --scope links:read,links:write,stats:read

# 或仅签发只读分析密钥（禁止创建/修改短链）
go run ./cmd/console key issue --tenant 1 --key-name "ai-agent-readonly" --scope links:read,stats:read

# 如果是本地首次初始化租户，也可用 --name 创建租户并签发密钥
make console ARGS="key issue --name acme --key-name ai-agent-mcp --scope links:read,links:write,stats:read"
```

## 3. 方式一：远程 Streamable HTTP 接入（推荐，零本地安装）

只要部署了 `console serve`，即可直接通过控制面公网地址 `https://<console-host>/api/v1/mcp` 接入（已在 Caddy / Nginx / K8s Ingress 的 `/api/` 路由覆盖范围内，无需额外容器）。

在 Claude、Cursor、Antigravity 等支持远程 Streamable HTTP 的 MCP 客户端中添加：

```json
{
  "mcpServers": {
    "ori": {
      "type": "http",
      "url": "https://console.example.com/api/v1/mcp",
      "headers": {
        "Authorization": "Bearer orik_replace_with_your_key"
      }
    }
  }
}
```

> 协议要求：Streamable HTTP `POST` 请求需携带 `Content-Type: application/json`、`Accept: application/json, text/event-stream` 与 `Authorization: Bearer orik_...`；可通过 `GET /api/v1/capabilities` 检查 `features.mcp: true`。

## 4. 方式二：本地 stdio 模式构建与运行（`ori-mcp`）

```bash
# 编译独立二进制
go build -o bin/ori-mcp ./cmd/ori-mcp

# 查看构建版本（不依赖 ORI_API_KEY）
./bin/ori-mcp --version

# 手动启动 stdio 模式（通常由 MCP 宿主客户端自动拉起）
ORI_API_KEY="orik_..." ORI_API_URL="http://127.0.0.1:8081" ./bin/ori-mcp --timeout 15s
```

命令行选项与环境变量：

| 配置项 | 说明 | 默认值 |
| --- | --- | --- |
| `ORI_API_KEY`（环境变量，必填） | Ori 组织 API Key（`orik_...`），缺失时立即向 `stderr` 报错并以退出码 `2` 退出 | 无 |
| `ORI_API_URL`（环境变量） | Ori `console` HTTP 服务基地址 | `http://127.0.0.1:8081` |
| `--api-url`（命令行参数） | 覆盖 `ORI_API_URL` | 跟随 `ORI_API_URL` |
| `--timeout`（命令行参数） | 单个控制面 HTTP 请求超时时间 | `15s` |
| `--version`（命令行参数） | 向 `stdout` 打印版本信息并退出 | `false` |

## 5. 本地 stdio 客户端配置示例

先将 `bin/ori-mcp` 安装到固定绝对路径（例如 `/usr/local/bin/ori-mcp` 或本仓库绝对路径 `<repo>/bin/ori-mcp`），然后按所用宿主工具添加配置：

### Claude Desktop

编辑 `claude_desktop_config.json`（macOS：`~/Library/Application Support/Claude/claude_desktop_config.json`；Linux：`~/.config/Claude/claude_desktop_config.json`）：

```json
{
  "mcpServers": {
    "ori": {
      "command": "/usr/local/bin/ori-mcp",
      "args": ["--timeout", "15s"],
      "env": {
        "ORI_API_URL": "http://127.0.0.1:8081",
        "ORI_API_KEY": "orik_replace_with_your_key"
      }
    }
  }
}
```

### Cursor

编辑项目级 `.cursor/mcp.json` 或全局 `~/.cursor/mcp.json`：

```json
{
  "mcpServers": {
    "ori": {
      "command": "/usr/local/bin/ori-mcp",
      "args": ["--api-url", "http://127.0.0.1:8081"],
      "env": {
        "ORI_API_KEY": "orik_replace_with_your_key"
      }
    }
  }
}
```

### Antigravity

在 Antigravity 的 MCP 配置（如 `mcp_config.json`）中添加：

```json
{
  "mcpServers": {
    "ori": {
      "command": "/usr/local/bin/ori-mcp",
      "args": ["--timeout", "15s"],
      "env": {
        "ORI_API_URL": "http://127.0.0.1:8081",
        "ORI_API_KEY": "orik_replace_with_your_key"
      }
    }
  }
}
```

## 6. 工具与资源一览表

### MCP Tools（6 个）

| 工具名 | 对应 REST 接口 | 所需 API Key 权限 | 说明 |
| --- | --- | --- | --- |
| `create_link` | `POST /api/v1/links` | `links:write` | 创建短链；支持自定义 `code`、`domain_id`、`title`、`expires_at`、`tag_ids` 及可选 `idempotency_key`（经 `Idempotency-Key` 头防重放） |
| `list_links` | `GET /api/v1/links` | `links:read` | 游标分页查询/搜索短链；支持 `limit`、`trashed`、`sort`、`status`、`q`、`tag_id`、`tag_mode`、`domain_id`、`cursor` |
| `get_link` | `GET /api/v1/links/{code}` | `links:read` | 获取单条短链元数据、当前乐观锁 `version` 及点击摘要；支持可选 `domain_id` 消除多域名重名歧义 |
| `update_link` | `PATCH /api/v1/links/{code}` | `links:write`（含 `links:read` 时返回最新对象，否则返回更新确认） | 局部更新 `url`、`title`、`expires_at`（`clear_expires_at: true` 清除过期时间）、`disabled`、`tag_ids`，支持乐观锁 `expected_version` 与 `domain_id` |
| `get_link_stats` | `GET /api/v1/links/{code}/stats` | `stats:read` | 查询单条短链的按天/按小时点击趋势、Bot 计数、UV 与来源/国家/设备/系统/浏览器/触发方式分布 |
| `get_org_overview` | `GET /api/v1/analytics/overview` | `stats:read` | 查询组织近 `7`/`30`/`90` 天宏观点击环比、7 日移动平均、多维分布、热门短链与标签汇总 |

> 业务错误（如 `401 UNAUTHORIZED`、`403 LINK_QUOTA_EXCEEDED`、`404 LINK_NOT_FOUND`、`409 LINK_CODE_CONFLICT` / `LINK_VERSION_CONFLICT`）以 `isError: true` 的结构化 JSON 温和返还给模型便于自主纠错，不会中断 MCP 会话。

### MCP Resources（1 个）

| Resource URI | MIME Type | 对应 REST 接口 | 所需 API Key 权限 | 说明 |
| --- | --- | --- | --- | --- |
| `ori://overview/30d` | `application/json` | `GET /api/v1/analytics/overview?days=30` | `stats:read` | 只读快照，返回当前组织近 30 天宏观点击与标签汇总 JSON |
