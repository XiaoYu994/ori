# 0024. 进程边界净化、运维端口隔离、可信代理链与鉴权前限流

- 状态：Accepted
- 日期：2026-11-24
- 相关：`0006`, `0009`, `0029`, `0032`, `0035`, `0045`；实施与配置细节见 [platform.md](../domains/platform.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 进程包边界与 `arch-check` | 拆出 `internal/pgdb`、`internal/pgredirect`、`internal/identity/oauth` 与只读 `cache.Reader`/`storemetrics.Reader`，净化 `internal/config`；通过 `Makefile` **`make arch-check`** 静态门禁强制锁定各包依赖边界 |
| 运维端口物理隔离 | 支持可选 `OPS_ADDR`、`CONSOLE_OPS_ADDR` 与 `WORKER_ADDR` 将 `/healthz`、`/readyz`、`/metrics` 与业务端口彻底物理隔离（未设时共端口，由反代屏蔽） |
| 多跳可信代理链 | 通过统一 `trusted_proxies` / `TRUSTED_PROXIES` 配置，仅当直连对端落入可信范围时从右向左剥离 `X-Forwarded-For`；遇到伪造片段立即回退直连 IP |
| 鉴权前按 IP 限流 | `console` 在 `authenticate` 外层挂载有界（`maxBuckets = 65536`）源 IP 限流器，阻断伪造 Bearer Token 洪水直接打穿 PostgreSQL |

## 背景与备选方案

1. **为什么把边界检查写进 `make arch-check` 而不是仅靠代码评审约定**：单靠人工约定极易因某次顺手 import（如从 `config` 间接拖入 `postgres` / `go-oidc` / `otel/sdk`）把 `cmd/redirector` 二进制污染；用 `go list -deps` 与 `go list -f '{{.Imports}}'` 在 CI 与本地 `make verify` 毫秒级自动拦断是最高杠杆的机械护栏。
2. **为什么鉴权前拦截随机伪造 API Key 用进程内有界 IP 限流（及可选 `redisrl`）而不在 Redis 缓存无效 Key 负缓存**：随机 64 位十六进制密钥空间极大，负缓存命中率趋近于零，反而放大 Redis 内存占用与驱逐风险。
3. **为什么运维监听要独立启停顺序**：先启动运维监听、并在业务服务完成 `DRAIN_DELAY` 摘流与 `Shutdown` 之后才关闭运维监听，确保编排器在整个关停窗口都能稳定从 `/readyz` 读到 `503`。

## 不做什么

1. **不在 Redis 引入「无效 API Key 负缓存」**。
2. **不在 `redirector` 应用层引入高基数 IP 限流映射**：跳转数据面由边缘网关 `limit_req`、8 位短码格式预校验及 `cache` 双路并发舱壁共同承压。
3. **不按 `handler/`/`service/`/`dto/` 技术分层强拆 `internal/console` 子包**：保持按业务域文件内聚与消费方小接口边界。

## 后果

- `cmd/redirector` 始终维持最小纯数据面二进制（零管理、身份、风控、出站与任务依赖）；部署支持单端口极简开发与双端口生产物理隔离无缝切换；多跳反代下访客 UV 与源 IP 限流不塌缩。
