# 0002. 分层配置架构（YAML + 密钥走 Env）与不可变启动配置

- 状态：Accepted
- 日期：2026-11-27
- 相关：`0001`, `0011`；生效配置模板见 [config.example.yaml](../../config.example.yaml)，运行时说明见 [platform.md](../domains/platform.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 分层与优先级 | **代码内置默认值 < 可选共享 YAML（`--config` 优先于 `ORI_CONFIG`） < 环境变量 < CLI Flag**；未指定 YAML 时可仅靠代码默认值与环境变量零配置启动 |
| 解析器与边界 | 仅引入零传递依赖的 `go.yaml.in/yaml/v3`（**不引入 `spf13/viper`**）；顶层通过 `yaml.Node` 延迟解码各进程节，确保 `cmd/redirector` 只解自身节、不破坏 `make arch-check` |
| 密钥与防误配 | 11 个连接串与敏感密钥 **Env-only**（YAML DTO 结构体不声明且启用 `KnownFields(true)`，误写密钥启动即报错）；自定义 `config.Duration` 拒绝无单位裸整数 |
| 配置收敛与预检 | 收口唯一事实来源：`console.public_url`、`trusted_proxies`、`outbound.allowed_ports`、保留期及原生 YAML 风控规则；提供 `console config dump` 校验并脱敏输出生效配置 |

## 背景与备选方案

1. **为什么不全量堆进扁平 `.env`**：早期环境变量曾膨胀至 95+ 个，不得不把结构化规则和代理网段硬塞成逗号/冒号拼接 DSL，且 `.env.example` 取消注释默认值会掩盖代码默认值演进。
2. **为什么不引入 `spf13/viper`**：Viper 带来大量传递依赖、全局单例易污染并发单测，且默认将 YAML map key 转为小写（破坏主机名/规则精度）。使用 `yaml.Node` + `KnownFields(true)` 代码极薄、并发安全，且由单测强制锁死 `config.example.yaml` 与代码默认值 100% 一致。

## 关键不变量

- **11 个 Env-only 连接串与密钥（严禁写入 YAML）**：`DATABASE_URL`、`MIGRATE_DATABASE_URL`、`REDIS_URL`、`VISITOR_SALT`、`OIDC_CLIENT_SECRET`、`GITHUB_CLIENT_SECRET`、`SMS_WEBHOOK_TOKEN`、`WEBHOOK_SECRET_KEY`、`SMTP_PASSWORD`、`RISK_GSB_API_KEY`、`RISK_LLM_API_KEY`。
- **18 个高频运行期环境变量覆盖**：`ORI_CONFIG`、`ORI_ENV`、`ADDR`、`OPS_ADDR`、`CONSOLE_ADDR`、`CONSOLE_OPS_ADDR`、`WORKER_ADDR`、`PUBLIC_HOSTS`、`LOG_LEVEL`、`LOG_FORMAT`、`DRAIN_DELAY`、`TRUSTED_PROXIES`、`OTEL_EXPORTER_OTLP_ENDPOINT`、`FEATURE_ANALYTICS`、`FEATURE_RISK_SCAN`、`DEMO_MODE`、`ALLOW_DEMO_IN_PRODUCTION`、`DEMO_RESET_INTERVAL`。

## 不做什么

1. **不做运行期配置文件热重载（`fsnotify` / `SIGHUP`）**：进程遵循不可变启动配置，通过编排器滚动重启变更（唯一例外为回环排障端点 `/debug/log/level` 临时动态调级），规避动态重建连接池/定时器带来的并发竞态。
2. **不在数据库建动态配置中心**，不引入 `APP_ENV=dev/test/prod` 万能行为分支（`ORI_ENV` 仅作可观测性标识与生产演示防误开守卫），也不保留废弃环境变量别名。

## 后果

- **收益**：清晰分离“低频结构化调优（YAML）”与“敏感凭据/运行时覆盖（Env）”，`console config dump` 在发布前即可拦截拼写错误与残缺配置组合。
- **代价**：新增配置项时需同步更新 `config.example.yaml` 以通过一致性单测门禁。
