<!-- last-reviewed: 2026-12-01 -->

# 生产部署与云原生运维指南

本目录存放 Ori 的生产部署编排、边缘网关、Prometheus 告警规则与 Grafana 可观测性看板。镜像由 [.github/workflows/release.yml](../.github/workflows/release.yml) 按多架构（`linux/amd64`、`linux/arm64`）构建并附带 SLSA provenance 签名，单个非 root（UID `65532`）镜像内含 `redirector`、`console`、`migrate`（内嵌 `migrations/*.sql`）及预构建的前端控制台静态产物（`/srv/web`，生产配置默认启用）。

## 目录地图

| 路径 | 用途 |
| --- | --- |
| [deploy/prod/docker-compose.prod.yml](prod/docker-compose.prod.yml) | 单机/小集群生产 Compose（Caddy 2 自动 TLS、2 副本 `redirector`、非 root 只读容器、优雅摘流、可选 `local-db` / `observability` Profile） |
| [deploy/prod/Caddyfile](prod/Caddyfile) | 自动 HTTPS + HTTP/3 边缘网关（分离公开短链域名与控制台域名，关闭 SSE/CSV 代理缓冲，剥离入站追踪头，屏蔽运维端点） |
| [deploy/prod/config.prod.yaml](prod/config.prod.yaml) | 生产共享 YAML 配置模板（JSON 日志、1% 跳转访问日志采样、CIDR 可信代理、5s 摘流窗口） |
| [deploy/prod/.env.prod.example](prod/.env.prod.example) | 生产密钥与连接串环境变量模板（切勿提交填写真实密钥的 `.env.prod`） |
| [deploy/prod/prometheus.prod.yml](prod/prometheus.prod.yml) | 生产内网 Prometheus 配置（`dns_sd_configs` 自动发现水平扩容的全部副本，复用 `deploy/alerts.yml`） |
| [deploy/loki.yml](loki.yml) | 单体 Loki 3.x 配置（TSDB v13、structured metadata 与 `360h` 15 天自动清理） |
| [deploy/config.alloy](config.alloy) | Grafana Alloy 容器日志采集配置（按 `ori.logs=true` 过滤容器，解析 JSON `level`/`env` 与 `request_id`/`trace_id`/`tenant_id`） |
| [deploy/k8s/](k8s/kustomization.yaml) | 轻量原生 Kustomize 清单（`Namespace` 受限 Pod 安全策略、`ConfigMap`、`Deployment`/`Service`/`PDB`/`HPA`、`Ingress` + `cert-manager` 自动 TLS、独立迁移 `Job` 与可选 `ServiceMonitor`） |
| [deploy/alerts.yml](alerts.yml) | 22 条 Prometheus 告警规则（唯一事实来源，本地/Compose/K8s 共用） |
| [deploy/grafana/](grafana/dashboards/ori-overview.json) | 开箱即用 Grafana Provisioning（Prometheus + Loki 数据源）、**Ori Production Overview** 与 [Ori Logs Explorer](grafana/dashboards/ori-logs.json) 日志看板 |

---

## 资源配比、Go 运行时基线与优雅停机时序

以下默认值直接源自 [Go 运行时与热路径优化复盘](../docs/postmortems/2026-11-30-go-runtime-escape-analysis-and-hotpath-optimization.md) 与 [v1.0 标杆压测报告](../docs/postmortems/2026-11-30-v1-release-boundary-and-load-benchmark.md)：

| 进程 | 默认副本 | 容器内存上限 | Go GC 基线 | 优雅停机宽限 | 探针端口与路径 |
| --- | :---: | :---: | :---: | :---: | --- |
| `redirector` | `2`（HPA `2..8`） | `256 MiB` | `GOGC=150` + `GOMEMLIMIT=210MiB`（82%） | `45s` | `:9090` `/healthz` & `/readyz` |
| `console` | `1`（K8s `2`） | `256 MiB` | `GOGC=150` + `GOMEMLIMIT=210MiB`（82%） | `35s` | `:9091` `/healthz` & `/readyz` |
| `worker` | `1` | `256 MiB` | `GOGC=150` + `GOMEMLIMIT=210MiB`（82%） | `45s` | `:8082` `/healthz` & `/readyz` |

- **为什么设 `GOGC=150` + `GOMEMLIMIT=210MiB`**：兼顾防 OOM、低 GC 停顿与 CPU L2/L3 缓存局部性（不盲目设 `GOGC=off`）；调整容器内存上限时按 `limits.memory × 80%~85%` 同步调整 `GOMEMLIMIT`。
- **零丢包停机时序**：收到 `SIGTERM` → 立刻将 `/readyz` 置为 `503` 并保持 `drain_delay: 5s`（等待 Caddy / K8s EndpointSlice 摘流）→ 进入 `shutdown_timeout: 10s` 排空在途请求 → `redirector` 排空内存点击缓冲并落库（或 `worker` 等在途任务收尾）→ `45s` 容器宽限确保绝不提前 `SIGKILL`。

---

## 方式一：单机云主机生产 Compose（自动 HTTPS）

1. **准备配置与强密钥**：
   ```bash
   cp deploy/prod/.env.prod.example deploy/prod/.env.prod
   chmod 600 deploy/prod/.env.prod
   # 编辑 deploy/prod/.env.prod（填入域名、ACME 邮箱、DATABASE_URL / MIGRATE_DATABASE_URL、REDIS_URL、VISITOR_SALT 等）
   # 编辑 deploy/prod/config.prod.yaml（更新 console.public_url 与 console.public_base_url 为你的 HTTPS 域名）
   ```
   > 若希望单域名同时承载短链与控制台，可将 `deploy/prod/Caddyfile` 的两个站点块合并到同一域名下（保持 `/r/*` 转 `redirector:8080`、`/api/*` 与 `/` 转 `console:8081`、`/metrics|/healthz|/readyz` 返回 `404`）。若宿主机 `80`/`443`/`9090`/`3000` 已被占用，可在 `.env.prod` 中覆盖 `CADDY_HTTP_PORT`、`CADDY_HTTPS_PORT`、`PROMETHEUS_PORT`、`GRAFANA_PORT`。

2. **启动服务**：
   ```bash
   # 场景 A：使用云厂商托管 PostgreSQL + Redis（推荐）并同时开启内网 Prometheus + Grafana
   docker compose -f deploy/prod/docker-compose.prod.yml --env-file deploy/prod/.env.prod \
     --profile observability up -d

   # 场景 B：单台云主机一体化部署（启用内置 PG 17 + Redis 7 + 监控栈）
   docker compose -f deploy/prod/docker-compose.prod.yml --env-file deploy/prod/.env.prod \
     --profile local-db --profile observability up -d
   ```

3. **水平扩缩容与查看监控**：
   ```bash
   # 在线扩容 redirector 至 4 副本（Caddy 自动轮询、Prometheus 通过 DNS SD 自动抓取全部新副本）
   docker compose -f deploy/prod/docker-compose.prod.yml --env-file deploy/prod/.env.prod \
     up -d --scale redirector=4 --no-recreate

   # 通过 SSH 端口转发安全访问仅绑在 127.0.0.1 的 Grafana 与 Prometheus
   ssh -L 3000:127.0.0.1:3000 -L 9090:127.0.0.1:9090 ops@your-server
   ```

---

## 方式二：Kubernetes Kustomize 部署

1. **准备密钥与域名**：
   - 将 `deploy/k8s/configmap.yaml` 与 `deploy/k8s/ingress.yaml` 中的 `s.example.com` / `console.example.com` 替换为真实域名（建议用 Kustomize overlay 覆盖）；
   - 参考 `deploy/k8s/secret.example.yaml`，在 `ori` 命名空间通过 External Secrets / Sealed Secrets 创建 `Secret/ori-secrets`。
2. **先迁移再发版**：
   ```bash
   kubectl apply -f deploy/k8s/namespace.yaml
   # 先确保 ori-secrets 已就绪，再运行一次性迁移 Job
   kubectl apply -f deploy/k8s/job-migrate.yaml
   kubectl -n ori wait --for=condition=complete job/ori-migrate --timeout=120s

   # 部署 redirector (2 副本 + HPA/PDB) / console (2 副本 + PDB) / worker / Ingress (cert-manager 自动 TLS)
   kubectl apply -k deploy/k8s

   # 可选：若集群已安装 Prometheus Operator，挂载 ServiceMonitor
   kubectl apply -f deploy/k8s/servicemonitor.yaml
   ```

---

## Grafana 看板、集中日志查看与清单自检

- **本地一键体验看板与日志**：运行 `make grafana`（配合 `make stack` 启动容器应用栈）后打开 `http://127.0.0.1:3000`，首页展示 **Ori Shortlink — Production Overview**（5 个分区、28 个面板，覆盖跳转 QPS/P99、缓存命中率与回源舱壁 503、点击写入/丢弃、PG 连接池、Go 内存 vs `GOMEMLIMIT`、实时 `B/req`、GC 频率/STW 与后台任务积压），右上角可直接切到 **Ori Shortlink — Logs Explorer** 看板。
- **生产集中日志采集（Loki + Alloy）**：启用 `--profile observability` 时，`alloy` 自动发现带 `ori.logs=true` 标签的 Ori 容器（`redirector` / `console` / `worker` / `migrate` / `caddy`），解析 `stdout` JSON 日志并提取 `service`/`level`/`env` 低基数标签与 `request_id`/`trace_id`/`tenant_id`/`actor`/`job_id`/`err_code` 结构化元数据，推送到内网 `loki`（保留 `15` 天，按 `24h` 分块自动清理）。在 Grafana 的 **Logs Explorer** 或 **Explore → Loki** 可直接筛选，常用 LogQL 示例：
  - 查某服务的错误日志：`{service="console", level="error"}`
  - 按响应头 `X-Request-Id` 或 `trace_id` 精确串联单次请求：`{service=~"redirector|console|worker"} | request_id="你的RequestID"`
  - 按 `tenant_id` 或关键词排查：`{service="console"} | tenant_id="1" |= "WEBHOOK"`
- **静态校验全部生产清单与看板**：
  ```bash
  make deploy-check
  ```
  自动校验生产 Compose 配置、Kustomize 渲染、Grafana Dashboard JSON 结构以及 `deploy/prod/config.prod.yaml` 字段合法性。
