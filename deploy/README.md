<!-- last-reviewed: 2026-12-03 -->

# 生产部署与云原生运维指南

本目录存放 Ori 的生产部署编排、边缘网关、Prometheus 告警规则与 Grafana 可观测性看板。镜像由 [.github/workflows/release.yml](../.github/workflows/release.yml) 按多架构（`linux/amd64`、`linux/arm64`）构建并附带 SLSA provenance 签名，最终运行阶段基于无 OS 包的 `scratch` 非 root（UID `65532:65532`）镜像，内含静态编译的 `redirector`、`console`（内置 `console healthcheck` 供 Compose 探活替代 `wget`）、`migrate`（内嵌 `migrations/*.sql`）、CA 根证书及预构建的前端控制台静态产物（`/srv/web`，生产配置默认启用）。

## 目录地图

| 路径 | 用途 |
| --- | --- |
| [deploy/prod/docker-compose.prod.yml](prod/docker-compose.prod.yml) | 单机/小集群生产 Compose（Caddy 2 自动 TLS、2 副本 `redirector`、非 root 只读容器、优雅摘流、可选 `local-db` / `observability` Profile） |
| [deploy/prod/Caddyfile](prod/Caddyfile) | 自动 HTTPS + HTTP/3 边缘网关（分离公开短链域名与控制台域名，使用 `dynamic a` 动态发现多副本 `redirector`，关闭 SSE/CSV 代理缓冲，剥离入站追踪头，屏蔽运维端点） |
| [deploy/prod/config.prod.yaml](prod/config.prod.yaml) | 生产共享 YAML 配置模板（小连接池 `10/10`、`cache_miss_concurrency: 8`、`local_cache: 32768/30s/10s`、`clicks: 16384/1000/4分片/异步提交`、JSON 日志、1% 跳转访问日志采样、CIDR 可信代理、5s 摘流窗口） |
| [deploy/prod/.env.prod.example](prod/.env.prod.example) | 生产密钥与连接串环境变量模板（切勿提交填写真实密钥的 `.env.prod`） |
| [deploy/prod/prometheus.prod.yml](prod/prometheus.prod.yml) | 生产内网 Prometheus 配置（`dns_sd_configs` 自动发现水平扩容的全部副本，复用 `deploy/alerts.yml`，附 Alertmanager 接入示例） |
| [deploy/loki.yml](loki.yml) | 单体 Loki 3.x 配置（TSDB v13、structured metadata 与 `360h` 15 天自动清理） |
| [deploy/config.alloy](config.alloy) | Grafana Alloy 容器日志采集配置（按 `ori.logs=true` 过滤容器，解析 JSON `level`/`env` 与 `request_id`/`trace_id`/`tenant_id`） |
| [deploy/k8s/](k8s/kustomization.yaml) | 轻量原生 Kustomize 清单（`Namespace` 受限 Pod 安全策略、`ConfigMap`、`Deployment`/`Service`/`PDB`/`HPA`、`Ingress` + `cert-manager` 自动 TLS、独立迁移 `Job` 与可选 `ServiceMonitor`） |
| [deploy/alerts.yml](alerts.yml) | 25 条 Prometheus 告警规则（含 `OriDBPoolSaturated` 连接池饱和/排队与 2 条宿主机磁盘/内存水位告警，唯一事实来源，本地/Compose/K8s 共用） |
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

### 连接池小池子原则与容量折算

- **小连接池预算（`max_open_conns=10` / `max_idle_conns=10` / `cache_miss_concurrency=8`）**：PostgreSQL 采用多进程模型（活跃连接甜点区远小于直觉，类似 Java HikariCP 默认 `10`），需同时防多副本乘法效应打爆库端 `max_connections`。按 K8s 满载含滚动发布峰值计算：`redirector`（HPA 最高 `8` + `maxSurge 1`）+ `console`（`2 + 1`）+ `worker`（`1 + 1`）= **14 Pod × 10 = 140**，安全落在内置/中小规格 PG `max_connections=150` 内；`max_idle_conns` 与 `max_open_conns` 对齐配 `conn_max_idle_time: "10m"` 减少高峰反复建连；`cache_miss_concurrency=8` 保留 `20%` 连接余量给点击批写与探活。副本再多时，中间前置 **PgBouncer（Transaction Pooling 模式）** 即可（本仓 RLS 事务级 `SET LOCAL` 原生兼容）。
- **单容器容量折算**：v1.0 标杆压测在 8 vCPU 单实例测得稳态 `18.4k~19.6k req/s` / 混流 `11.7k req/s`；生产模板默认给单 `redirector` 容器分配 **`1.0 CPU / 256MiB`**，单副本安全水位按 **`3,000 ~ 5,000 req/s`** 预估（默认 2 副本稳态 `6k~10k req/s`），超量交由 HPA 自动扩至 8 副本。
- **点击统计演进边界**：已落地可配置大缓冲（代码默认 `8192` / 生产 `16384`）+ `1000` 条批聚合 + **按 `LinkID` 4 分片并行落库 + 点击事务级 `synchronous_commit = off`**（真实 PG 17 含 30% 新增独立访客实测：50 热链写库达 **`86,836 clicks/s`**［8 分片达 `113,160`］、80/20 混流达 **`40,414 clicks/s`**、500 条均匀长尾达 **`45,898 clicks/s`**，`16384` 缓冲约 `2.6 MiB` 可兜住数万级突发流量）。保持零外部 MQ/OLAP 依赖，刻意不引入共用 Redis 消息队列（避免积压挤占 `/r/{code}` 读缓存及 PEL 重放非幂等翻倍）且不做常驻 `2–5s` 时间窗双缓冲；若未来非压测常态持续 `ori_clicks_dropped_total > 0` 或进入商业计费零丢失场景，直接演进至 OLTP/OLAP 彻底分离（Kafka + 流式聚合 + ClickHouse/Doris）。

### 上线前必核对清单

1. **接通告警推送渠道**：`deploy/alerts.yml` 已覆盖 25 条核心规则（含 `OriDBPoolSaturated`），但需在 `deploy/prod/prometheus.prod.yml` 对接 Alertmanager 或在 Grafana 配置 Contact Point（飞书/钉钉/邮件/Slack），避免告警“只评估不触达”。
2. **数据库自动备份与恢复演练**：生产优先使用托管 PostgreSQL 自动快照；若使用 `--profile local-db` 单机卷 `pgdata`，上线前必须配置定时 `pg_dump` / WAL 归档至异地对象存储并实测恢复。
3. **域名、认证方式与 GeoIP**：替换 `deploy/prod/config.prod.yaml` / `deploy/k8s/configmap.yaml` / `deploy/k8s/ingress.yaml` 中的 `example.com` 域名，至少配置一种 `console.auth` 登录方式（OIDC / GitHub / Email OTP / Phone OTP），并按需挂载 MaxMind MMDB 或可信代理国家头。
4. **最小权限账号与 TLS 匹配**：托管库按 `docs/runbook.md` 创建非属主且带 `BYPASSRLS` + `GRANT ori_tenant` 的 `ori_app` 账号与 `ori_migrate` 账号，保证 `sslmode=require`；若测试 `--profile local-db` 内置 PG（默认无 TLS），注意连接串对应调整。
5. **前置 CDN/SLB 与 Compose 摘流边界**：若 `Caddy` 前方还套有 Cloudflare / 云 SLB，勿直接覆盖 `X-Forwarded-For {remote_host}`（会丢失真实客户端 IP），应改写 `Caddyfile` 透传可信代理头并在 `trusted_proxies` 填入 CDN/SLB 网段；另注意 Compose 模式下 `caddy` 仅接入 `edge` 网络、无法主动探测 `:9090/readyz`，Compose 滚动升级存在短暂摘流窗口（K8s 走 Pod Terminating + EndpointSlice 零丢包）。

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
2. **版本解耦发布（不要手工改 Base YAML 版本号）**：
   - `redirector` / `console` / `worker` 的 K8s 基线清单仅声明无 tag 规范镜像名 `ghcr.io/xiaoyu994/ori`（与 Compose 强制注入 `${ORI_IMAGE:?ORI_IMAGE is required}` 一致），发版时通过环境 Overlay 或 CI/CD 动态注入不可变 Tag / Digest（`kustomize edit set image`），并先用同一镜像渲染迁移任务；
   ```bash
   kubectl apply -f deploy/k8s/namespace.yaml
   # 先确保 ori-secrets 已就绪，再在发布目录/Overlay 动态锁定不可变镜像并先运行一次性迁移 Job
   (cd deploy/k8s && kustomize edit set image ghcr.io/xiaoyu994/ori=ghcr.io/xiaoyu994/ori:v1.0.1)
   kubectl apply -f deploy/k8s/job-migrate.yaml
   kubectl -n ori wait --for=condition=complete job/ori-migrate --timeout=120s

   # 部署 redirector (2 副本 + HPA/PDB) / console (2 副本 + PDB) / worker / Ingress (cert-manager 自动 TLS)
   kubectl apply -k deploy/k8s

   # 可选：若集群已安装 Prometheus Operator，挂载 ServiceMonitor
   kubectl apply -f deploy/k8s/servicemonitor.yaml
   ```

---

## Grafana 看板、集中日志查看与清单自检

- **本地一键体验看板与日志**：运行 `make grafana`（配合 `make stack` 启动容器应用栈）后打开 `http://127.0.0.1:3000`，首页展示 **Ori Shortlink — Production Overview**（6 个分区、35 个面板，含依赖延迟拆解与 `node-exporter` 宿主机 CPU/内存/磁盘监控），右上角可直接切到 **Ori Shortlink — Logs Explorer** 看板。
- **生产集中日志采集（Loki + Alloy）**：启用 `--profile observability` 时，`alloy` 自动发现带 `ori.logs=true` 标签的 Ori 容器（`redirector` / `console` / `worker` / `migrate` / `caddy`），解析 `stdout` JSON 日志并提取 `service`/`level`/`env` 低基数标签与 `request_id`/`trace_id`/`tenant_id`/`actor`/`job_id`/`err_code` 结构化元数据，推送到内网 `loki`（保留 `15` 天，按 `24h` 分块自动清理）。在 Grafana 的 **Logs Explorer** 或 **Explore → Loki** 可直接筛选，常用 LogQL 示例：
  - 查某服务的错误日志：`{service="console", level="error"}`
  - 按响应头 `X-Request-Id` 或 `trace_id` 精确串联单次请求：`{service=~"redirector|console|worker"} | request_id="你的RequestID"`
  - 按 `tenant_id` 或关键词排查：`{service="console"} | tenant_id="1" |= "WEBHOOK"`
- **静态校验全部生产清单与看板**：
  ```bash
  make deploy-check
  ```
  自动校验生产 Compose 配置、Kustomize 渲染、Grafana Dashboard JSON 结构以及 `deploy/prod/config.prod.yaml` 字段合法性。

---

## 自动发布 CD（GitHub Actions）与一键回滚

项目已通过 [.github/workflows/release.yml](../.github/workflows/release.yml)、[.github/workflows/deploy.yml](../.github/workflows/deploy.yml) 与 [scripts/deploy-prod.sh](../scripts/deploy-prod.sh) 接入标准化不可变镜像自动发布（服务器无需安装 Jenkins 或 Go/Node 环境）：

1. **自动发版流程**：推送语义化标签（如 `git push origin main v1.0.2`）→ 构建多架构不可变镜像并推送 GHCR（可选双推国内镜像源）→ 在目标机先独立执行 `migrate up`（失败即止，不动在跑业务容器）→ 原子更新 `.env.prod` 中 `ORI_IMAGE` → `--no-deps` 仅重建 `redirector`/`console`/`worker` 并等待 `/readyz` 就绪 → 自动冒烟验证 HTTPS `/api/v1/capabilities`、`/` 与 `/metrics` `404` 隔离；**任意一步失败自动回滚到上一版本镜像**。
2. **手动发布或回滚**：在 GitHub Actions 运行 **Deploy Production**（`workflow_dispatch`），填入目标版本号（例如回滚到 `v1.0.1` 或 `1.0.1`）即可触发同一套迁移/切流/冒烟流水线。
3. **GitHub 密钥配置**：
   - **`production` Environment secrets**（部署密钥）：`DEPLOY_HOST`（服务器 IP）、`DEPLOY_USER`（如 `ubuntu`）、`DEPLOY_SSH_KEY`（专用部署私钥）；可选 `DEPLOY_PORT`（默认 `22`）、`DEPLOY_DIR`（默认 `/opt/ori/deploy/prod`）、`DEPLOY_SSH_KNOWN_HOSTS`（推荐填 `ssh-keyscan` 公钥以严格校验主机指纹）。
   - **Repository secrets**（可选国内加速仓库；因 `docker-release` 推送与 `deploy-prod` 拉取共用，须配在仓库级 Secrets）：`MIRROR_REGISTRY`、`MIRROR_IMAGE`、`MIRROR_USERNAME`、`MIRROR_PASSWORD`；未配置时 Runner 会自动在海外拉取 `linux/amd64` 镜像并经 `gzip` + SSH 管道直传服务器（绕过国内直接拉 `ghcr.io` 的慢速 CDN 瓶颈）；若配置腾讯云 TCR 个人版等国内仓库，可同时获得构建双推与服务器秒级 `docker pull`。
4. **回滚数据库兼容提醒**：数据库迁移请严格遵循 **Expand & Contract（先扩后缩）**——新增字段先允许为空或设默认值、先发新版本再清理旧列/旧枚举，确保回滚到前一版本镜像时旧代码仍可兼容当前库表结构。
