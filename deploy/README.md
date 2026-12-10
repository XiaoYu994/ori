<!-- last-reviewed: 2026-12-10 -->

# 生产部署与云原生运维指南

本目录存放 Ori 的生产部署编排、边缘网关、Prometheus 告警规则与 Grafana 可观测性看板。镜像由 [.github/workflows/release.yml](../.github/workflows/release.yml)（海外 GHCR + SLSA provenance）与 [.cnb.yml](../.cnb.yml)（国内腾讯云 CNB 同云构建与发布）按生产架构 `linux/amd64` 构建，最终运行阶段基于无 OS 包的 `scratch` 非 root（UID `65532:65532`）镜像，内含静态编译的 `redirector`、`console`（内置 `console healthcheck` 供 Compose 探活替代 `wget`）、`migrate`（内嵌 `migrations/*.sql`）、CA 根证书及预构建的前端控制台静态产物（`/srv/web`，生产配置默认启用）。

## 目录地图

| 路径 | 用途 |
| --- | --- |
| [deploy/prod/docker-compose.prod.yml](prod/docker-compose.prod.yml) | 单机/小集群生产 Compose（Caddy 2 自动 TLS、2 副本 `redirector`、非 root 只读容器、优雅摘流、可选 `local-db`［内置 PG 已配 `shm_size: 512m`］/ `observability` Profile） |
| [deploy/prod/Caddyfile](prod/Caddyfile) | 自动 HTTPS + HTTP/3 边缘网关（分离公开短链域名与控制台域名，内置 `on_demand_tls` 经 `/internal/tls-ask` 为已验证自定义品牌域名按需签发证书，使用 `dynamic a` 动态发现多副本 `redirector`，关闭 SSE/CSV 代理缓冲，剥离入站追踪头，屏蔽运维端点） |
| [deploy/prod/config.prod.yaml](prod/config.prod.yaml) | 生产共享 YAML 配置模板（小连接池 `10/10`、`cache_miss_concurrency: 8`、`local_cache: 32768/30s/10s`、`clicks: 16384/1000/4分片/异步提交`、JSON 日志、1% 跳转访问日志采样、CIDR 可信代理、5s 摘流窗口） |
| [deploy/prod/.env.prod.example](prod/.env.prod.example) | 生产密钥与连接串环境变量模板（切勿提交填写真实密钥的 `.env.prod`） |
| [deploy/prod/prometheus.prod.yml](prod/prometheus.prod.yml) | 生产内网 Prometheus 配置（`dns_sd_configs` 自动发现水平扩容的全部副本，复用 `deploy/alerts.yml`，已默认对接 `alertmanager:9093`） |
| [deploy/alertmanager/](alertmanager/render-config.sh) | Alertmanager 环境变量动态渲染脚本（`auth_password_file` 隔离 SMTP 密码）与零依赖飞书交互卡片转发器（`feishu-relay.py`） |
| [deploy/loki.yml](loki.yml) | 单体 Loki 3.x 配置（TSDB v13、structured metadata 与 `360h` 15 天自动清理） |
| [deploy/config.alloy](config.alloy) | Grafana Alloy 容器日志采集配置（按 `ori.logs=true` 过滤容器，解析 JSON `level`/`env` 与 `request_id`/`trace_id`/`tenant_id`） |
| [deploy/k8s/](k8s/kustomization.yaml) | 轻量原生 Kustomize 清单（`Namespace` 受限 Pod 安全策略、`ConfigMap`、`Deployment`/`Service`/`PDB`/`HPA`、`Ingress` + `cert-manager` 自动 TLS、独立迁移 `Job` 与可选 `ServiceMonitor`） |
| [deploy/alerts.yml](alerts.yml) | 29 条 Prometheus 告警规则（含 `OriOverviewHighLatency`、`OriDBPoolSaturated`、`OriLowTraffic5xxSpike`、`OriPGBackupFailed`/`Stale` 与宿主机磁盘/内存告警，唯一事实来源，本地/Compose/K8s 共用） |
| [deploy/grafana/](grafana/dashboards/ori-overview.json) | 开箱即用 Grafana Provisioning（Prometheus + Loki + Alertmanager 只读数据源）、**Ori Production Overview** 与 [Ori Logs Explorer](grafana/dashboards/ori-logs.json) 日志看板 |
| [deploy/prod/systemd/](prod/systemd/ori-pg-backup.timer) | 单机 `--profile local-db` 每日自动备份定时器与配套脚本（[scripts/backup-pg.sh](../scripts/backup-pg.sh)、[scripts/restore-pg.sh](../scripts/restore-pg.sh)） |
| [scripts/uptime-probe.py](../scripts/uptime-probe.py) | 外部黑盒拨测与 TLS 证书到期检测脚本（由 [.github/workflows/uptime-probe.yml](../.github/workflows/uptime-probe.yml) 每 15 分钟异地调度） |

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

1. **填写告警推送凭据并开启外部拨测**：`deploy/alerts.yml`（29 条规则）与 `alertmanager` / `alertmanager-feishu` 已默认接入 `observability` Profile（`critical` 双推飞书 + 邮件，`warning` 推飞书，`info` 静默）；上线前在 `.env.prod` 填入 `FEISHU_WEBHOOK_URL`（可选加签 `FEISHU_WEBHOOK_SECRET` 与 `ALERT_SMTP_*`），并在 GitHub `production` Environment 配置 `PROBE_CONSOLE_URL` / `PROBE_PUBLIC_URL` 激活外部异地拨测。
2. **启用数据库自动备份与无损恢复演练**：生产优先使用托管 PostgreSQL 自动快照；若使用 `--profile local-db` 单机卷 `pgdata`，上线前务必启用 `ori-pg-backup.timer`（调用 `scripts/backup-pg.sh`，建议同时配置 `BACKUP_RCLONE_REMOTE` 异地同步）并跑通一次 `scripts/restore-pg.sh --drill`。
3. **域名、认证方式与 GeoIP**：替换 `deploy/prod/config.prod.yaml` / `deploy/k8s/configmap.yaml` / `deploy/k8s/ingress.yaml` 中的 `example.com` 域名，至少配置一种 `console.auth` 登录方式（OIDC / GitHub / Email OTP / Phone OTP），并按需挂载 MaxMind MMDB 或可信代理国家头。
4. **最小权限账号与 TLS 匹配**：托管库按 `docs/runbook.md` 创建非属主且带 `BYPASSRLS` + `GRANT ori_tenant` 的 `ori_app` 账号与 `ori_migrate` 账号，保证 `sslmode=require`；若测试 `--profile local-db` 内置 PG（默认无 TLS），注意连接串对应调整。
5. **前置 CDN/SLB 与 Compose 摘流边界**：若 `Caddy` 前方还套有 Cloudflare / 云 SLB，勿直接覆盖 `X-Forwarded-For {remote_host}`（会丢失真实客户端 IP），应改写 `Caddyfile` 透传可信代理头并在 `trusted_proxies` 填入 CDN/SLB 网段；另注意 Compose 模式下 `caddy` 仅接入 `edge` 网络（不直通数据库、Redis 与 `worker`；公网 `@ops` 路由被拦截，仅在按需 TLS 校验时内网调用 `http://redirector:9090/internal/tls-ask`），且 `Caddyfile` 未对 `:9090/readyz` 配置主动健康探活（仅依赖 `dynamic a` 与被动熔断），因此 Compose 滚动升级存在短暂摘流窗口（K8s 走 Pod Terminating + EndpointSlice 零丢包）。
6. **Caddy 直管 80/443 与自定义域名按需 TLS**：[deploy/prod/Caddyfile](prod/Caddyfile) 本身即为生产边缘反代网关，单机仅部署 Ori 时应由 Caddy 直接监听公网 `80/tcp`、`443/tcp`（及 `443/udp` HTTP/3），**切勿在 Caddy 前再套一层写死 `server_name` + Certbot 的宿主机 Nginx**——否则租户自助绑定的自定义品牌域名会在 Nginx 侧被拦截，无法触发 `on_demand_tls`（调用内网 `http://redirector:9090/internal/tls-ask` 核验后自动签发 ACME 证书）。若宿主机必须与非 Ori 站点共享 443，需通过 Nginx `stream` + `ssl_preread` 按 SNI 做 4 层透传给 Caddy。

---

## 方式一：单机云主机生产 Compose（自动 HTTPS）

1. **准备配置与强密钥**：
   ```bash
   cp deploy/prod/.env.prod.example deploy/prod/.env.prod
   chmod 600 deploy/prod/.env.prod
   # 编辑 deploy/prod/.env.prod（填入域名、ACME 邮箱、DATABASE_URL / MIGRATE_DATABASE_URL、REDIS_URL、VISITOR_SALT 等）
   # 编辑 deploy/prod/config.prod.yaml（更新 console.public_url 与 console.public_base_url 为你的 HTTPS 域名）
   ```
   > 若希望单域名同时承载短链与控制台，可将 `deploy/prod/Caddyfile` 的两个站点块合并到同一域名下（保持 `/r/*` 转 `redirector:8080`、`/api/*` 与 `/` 转 `console:8081`、`/metrics|/healthz|/readyz` 返回 `404`）。生产环境推荐由 Caddy 直接监听宿主机 `80`/`443`（防火墙放通 `80/tcp`、`443/tcp`、`443/udp`）以支持自动 HTTPS 与自定义域名按需签发；仅在宿主机端口确被占用且改由外部网关终止 TLS 时，再在 `.env.prod` 中覆盖 `CADDY_HTTP_PORT`、`CADDY_HTTPS_PORT`（`PROMETHEUS_PORT`、`GRAFANA_PORT` 可按需覆盖）。

2. **启动服务**：
   ```bash
   # 场景 A：使用云厂商托管 PostgreSQL + Redis（推荐）并同时开启内网 Prometheus + Grafana
   docker compose -f deploy/prod/docker-compose.prod.yml --env-file deploy/prod/.env.prod \
     --profile observability up -d

   # 场景 B：单台云主机一体化部署（启用内置 PG 17 + Redis 7 + 监控栈）
   docker compose -f deploy/prod/docker-compose.prod.yml --env-file deploy/prod/.env.prod \
     --profile local-db --profile observability up -d
   ```
   > **内置 PostgreSQL 共享内存加固**：`--profile local-db` 的 `postgres` 服务已默认配置 `shm_size: 512m`（覆盖 Docker 默认的 `64 MB /dev/shm`），防止百万级统计查询执行 Parallel Hash Join 时触发 `could not resize shared memory segment: No space left on device`（实证见 [2026-12-04 容量复盘](../docs/postmortems/2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md)）。

3. **水平扩缩容与查看监控**：
   ```bash
   # 在线扩容 redirector 至 4 副本（Caddy 自动轮询、Prometheus 通过 DNS SD 自动抓取全部新副本）
   docker compose -f deploy/prod/docker-compose.prod.yml --env-file deploy/prod/.env.prod \
     up -d --scale redirector=4 --no-recreate

   # 通过 SSH 端口转发安全访问仅绑在 127.0.0.1 的 Grafana、Prometheus 与 Alertmanager
   ssh -L 3000:127.0.0.1:3000 -L 9090:127.0.0.1:9090 -L 9093:127.0.0.1:9093 ops@your-server
   ```

---

## 公网 Demo 演示站上线核对清单

基于现有 `deploy/prod/` 编排可直接拉起公网在线体验站，上线前逐项核对：

1. **严格环境隔离**：必须使用**独立域名、独立数据库与独立 Redis**，严禁与真实生产租户混用（启用演示模式后 `/api/v1/auth/demo/login` 允许免密一键登录）。
2. **开启演示模式与定期自动重置（`deploy/prod/.env.prod`）**：
   ```bash
   DEMO_MODE=true
   ALLOW_DEMO_IN_PRODUCTION=true   # ORI_ENV=production 下的双保险显式确认，未设将拒绝启动
   DEMO_RESET_INTERVAL=6h          # worker 定期执行 demo.reset 重置演示数据并清理对应短链缓存
   ```
   - `console serve` 启动时会自动幂等种入演示数据，无需手工跑 `console demo seed`；未配置 OIDC / GitHub / SMTP 时留空对应密钥即可（仍需设置强随机 `VISITOR_SALT`；若希望体验预置 Webhook，同时填 64 位十六进制 `WEBHOOK_SECRET_KEY`）。
3. **域名、Caddy 自动 HTTPS 与内置库连接串对齐**：
   - 将 `ORI_PUBLIC_HOST` 与 `ORI_CONSOLE_HOST` DNS A 记录指向宿主机，放通 `80/TCP`、`443/TCP`（及 `443/UDP` HTTP/3）并填写 `ACME_EMAIL`，由 [deploy/prod/Caddyfile](prod/Caddyfile) 自动签发并续期 TLS 证书；
   - 同步把 [deploy/prod/config.prod.yaml](prod/config.prod.yaml) 中 `console.public_url` 与 `console.public_base_url` 改为真实 `https://` 域名（保证 HTTPS `Secure` Cookie 与短链预览前缀正确）；
   - 使用 `--profile local-db` 内置 PG（无 TLS）时，`.env.prod` 中 `DATABASE_URL` / `MIGRATE_DATABASE_URL` 使用主机名 `postgres` 且设 `sslmode=disable`，`REDIS_URL` 密码与 `REDIS_PASSWORD` 对齐。
4. **入门机型内存预算提示（2 核 2G vs 4 核 4G）**：
   - **2 核 2G**：仅启 `--profile local-db`（**不建议同时开 `--profile observability`**，Prometheus + Loki + Alloy + Grafana 额外占用约 `600~900 MiB`）；Go 应用默认 4 容器稳态 RSS 约 `250~350 MiB`（可追加 `--scale redirector=1` 再省约 `60~100 MiB`），叠加 PG（`shared_buffers=256MB` + `shm_size=512m` 按需分配）与 Redis（`128MB`），整机稳态约 `0.8~1.2 GiB`，建议宿主机保留 `1~2 GiB` Swap 防突发峰值。
   - **4 核 4G**：可完整启用 `--profile local-db --profile observability` 全家桶（2 副本 `redirector` + 监控日志告警闭环），稳态仍留有充足 OS PageCache 余量。
5. **上线后 3 步快速验收**：
   - `curl -fsS https://<console域名>/api/v1/capabilities` 返回 `200` 且包含 `demo` 登录方式；
   - 浏览器登录演示账号并访问一条预置短链，确认 `302` 跳转与实时看板刷新正常；
   - `curl -i https://<console域名>/metrics` 与 `https://<public域名>/metrics` 均返回 `404`（确认运维端点未暴露公网）。

---

## 告警推送配置（飞书 + 邮件）

告警路由与凭据全部留在监控基础设施层（不污染业务进程与镜像）：

1. **创建飞书群自定义机器人**：在飞书运维群添加「自定义机器人」，建议勾选「签名校验」，将 Webhook 地址与密钥分别填入 `deploy/prod/.env.prod` 的 `FEISHU_WEBHOOK_URL` 与 `FEISHU_WEBHOOK_SECRET`。
2. **（可选）配置 `critical` 邮件双通道**：在 `.env.prod` 填写 `ALERT_SMTP_SMARTHOST`（如 `smtp.qq.com:587` 或 `smtp.qq.com:465`）、`ALERT_SMTP_FROM`、`ALERT_SMTP_TO`、`ALERT_SMTP_USERNAME`、`ALERT_SMTP_PASSWORD`（`465` 端口由 Alertmanager 走隐式 TLS 且渲染脚本自动置 `require_tls: false` 跳过不兼容的 STARTTLS 检查；`587` 端口默认强制 STARTTLS）。未填全 SMTP 时自动安全降级为仅飞书，不阻塞 Alertmanager 启动。
3. **分级路由与抑制防风暴**：
   - `critical` → `critical-dual`（飞书红卡 + 邮件，`group_wait: 15s`，恢复时自动发绿卡与 `[RESOLVED]` 邮件）；
   - `warning` → `feishu-only`（飞书橙卡，`group_wait: 30s`，恢复自动发绿卡）；
   - `info` → `null`（静默，可在 Grafana Alerting / Prometheus 查看）；
   - 已内置 4 条抑制规则：`Ori*Down` 抑制同 `job` 的 `warning`、`OriRedirectorDown` 抑制 `OriRedirectHighLatency`、`OriHigh5xxRate` 抑制 `OriLowTraffic5xxSpike`、`OriClickRecorderStopped` 抑制 `OriClicksLost`。
4. **维护静默与测试**：通过 SSH 隧道打开 `http://127.0.0.1:9093`（或 Grafana → Alerting → Alertmanager 数据源）可随时创建 Silence；验证推送链路可直接往本地回环 Alertmanager 注入一条临时测试告警（演练步骤见下文）。

---

## PostgreSQL 自动备份与无损恢复演练（`--profile local-db`）

1. **安装每日定时备份（03:15 自动执行）**：
   ```bash
   sudo cp deploy/prod/systemd/ori-pg-backup.{service,timer} /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable --now ori-pg-backup.timer
   sudo systemctl start ori-pg-backup.service   # 立即手工跑一次验证
   ```
   - 默认保留 `14` 天且至少保留最新 `3` 份归档（`BACKUP_RETENTION_DAYS` / `BACKUP_MIN_KEEP`）；强烈建议在 `.env.prod` 配置 `BACKUP_RCLONE_REMOTE`（如 Cloudflare R2 / 阿里云 OSS / S3）防止单机磁盘损坏丢库。
   - 脚本每次运行都会向 `deploy/prod/metrics/ori_pg_backup.prom` 原子写出备份状态指标（`chmod 644` 供 `node-exporter` textfile collector 抓取），失败时触发 `OriPGBackupFailed`（`critical`），超过 28 小时未成功触发 `OriPGBackupStale`（`warning`）。
2. **定期无损恢复演练（推荐每月或大迁移前执行）**：
   ```bash
   ./scripts/restore-pg.sh --file deploy/prod/backups/pg/ori-YYYYMMDDTHHMMSSZ.dump --drill
   ```
   - `--drill` 会在隔离临时库 `ori_restore_drill_<pid>` 恢复并校验 SHA-256、`schema_migrations`、核心表行数以及 `SET LOCAL ROLE ori_tenant` RLS 权限，完成后自动删除临时库，零影响线上业务。
3. **生产全量恢复（需显式 `--yes`）**：
   ```bash
   ./scripts/restore-pg.sh --file deploy/prod/backups/pg/ori-YYYYMMDDTHHMMSSZ.dump --yes
   ```
   - 自动按顺序停写 `redirector`/`console`/`worker` → 生成恢复前安全快照 → 幂等重建 `ori_tenant` 角色 → 重建目标库并 `pg_restore --no-owner --exit-on-error`（保留 `ori_tenant` 授权）→ 校验 RLS → 拉起并等待应用健康。

---

## 外部异地拨测（防整机宕机与 TLS 过期）

- **GitHub Actions 每 15 分钟自动拨测**：工作流 [.github/workflows/uptime-probe.yml](../.github/workflows/uptime-probe.yml) 运行 [scripts/uptime-probe.py](../scripts/uptime-probe.py)，在 `production` GitHub Environment 配置即可生效：
  - **Variables**：`PROBE_CONSOLE_URL`（如 `https://console.example.com`）、`PROBE_PUBLIC_URL`（如 `https://s.example.com`）、可选 `PROBE_SHORT_CODE`（用于真 `302` 探测；不填则探测 `/r/00000000` 期望 `404`）、可选 `PROBE_CERT_MIN_DAYS`（默认 `14` 天）；
  - **Secrets**：`FEISHU_WEBHOOK_URL`、`FEISHU_WEBHOOK_SECRET`，以及可选 `ALERT_SMTP_*`（与 `.env.prod` 同名）。
- **高频第三方补充（推荐免费组合）**：GitHub Actions `cron` 最低调度间隔约 15 分钟且存在几分钟队列漂移；若需要 **1~5 分钟级** 实时探测，推荐同时在 **UptimeRobot**（免费 50 个 5 分钟监控）或 **Better Stack** 添加两条 HTTPS 监控：
  - `https://<console域名>/api/v1/capabilities`（期望 HTTP `200` 且响应关键字包含 `"features"`）
  - `https://<public域名>/r/<固定探针短码>`（关闭跟随重定向期望 `302`，或探 `/r/00000000` 期望 `404`）并勾选 SSL 证书到期提醒。

---

## 15 分钟上线前 GameDay 演练 SOP

正式导流前建议按以下 4 步实测整条应急闭环（总耗时约 15 分钟）：

1. **验证飞书 + 邮件双通道送达**：通过 SSH 隧道映射 `9093` 后向 Alertmanager 注入一条临时 `critical` 测试告警（`endsAt` 设为 2 分钟后），确认飞书群收到红卡、邮箱收到 `[Ori FIRING] CRITICAL`，2 分钟后均收到恢复通知：
   ```bash
   curl -s -XPOST http://127.0.0.1:9093/api/v2/alerts \
     -H 'Content-Type: application/json' \
     -d '[{"labels":{"alertname":"OriGameDayTest","severity":"critical","job":"gameday"},"annotations":{"summary":"GameDay 告警链路演练","description":"测试飞书与邮件双通道触达及自动恢复"},"endsAt":"'"$(date -u -d '+2 minutes' +%Y-%m-%dT%H:%M:%SZ)"'"}]'
   ```
2. **模拟进程挂起**：临时执行 `docker compose ... stop worker`，等待 ~90 秒确认收到 `OriWorkerDown`（`critical`）且 Grafana **Production Overview** 标红，再 `start worker` 确认收到 `✅ [已恢复]`。
3. **验证外部拨测**：在 GitHub Actions 手动运行一次 **Uptime Probe**（`workflow_dispatch`），确认全部探测项 `[PASS]` 与 TLS 剩余天数正常。
4. **实测备份与无损恢复演练**：执行一次 `scripts/backup-pg.sh` 后紧接执行 `scripts/restore-pg.sh --file ... --drill`，确认 Grafana/Prometheus 中 `ori_pg_backup_last_success == 1` 且演练库 RLS 校验通过。

---

## 方式二：Kubernetes Kustomize 部署

1. **准备密钥与域名**：
   - 将 `deploy/k8s/configmap.yaml` 与 `deploy/k8s/ingress.yaml` 中的 `s.example.com` / `console.example.com` 替换为真实域名（建议用 Kustomize overlay 覆盖）；
   - 参考 `deploy/k8s/secret.example.yaml`，在 `ori` 命名空间通过 External Secrets / Sealed Secrets 创建 `Secret/ori-secrets`。
2. **版本解耦发布（不要手工改 Base YAML 版本号）**：
   - `redirector` / `console` / `worker` 的 K8s 基线清单仅声明无 tag 规范镜像名 `ghcr.io/by-allen/ori`（与 Compose 强制注入 `${ORI_IMAGE:?ORI_IMAGE is required}` 一致），发版时通过环境 Overlay 或 CI/CD 动态注入不可变 Tag / Digest（`kustomize edit set image`），并先用同一镜像渲染迁移任务；
   ```bash
   kubectl apply -f deploy/k8s/namespace.yaml
   # 先确保 ori-secrets 已就绪，再在发布目录/Overlay 动态锁定不可变镜像并先运行一次性迁移 Job
   (cd deploy/k8s && kustomize edit set image ghcr.io/by-allen/ori=ghcr.io/by-allen/ori:v1.0.1)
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
- **生产集中日志采集（Loki + Alloy）**：启用 `--profile observability` 时，`alloy` 自动发现带 `ori.logs=true` 标签的 Ori 容器（`redirector` / `console` / `worker` / `migrate` / `caddy`），解析 `stdout` JSON 日志并提取 `service`/`level`/`env` 低基数标签与 `request_id`/`client_request_id`/`trace_id`/`source_trace_id`/`tenant_id`/`actor`/`action`/`job_id`/`job_kind`/`result`/`err_code` 结构化元数据，推送到内网 `loki`（保留 `15` 天，按 `24h` 分块自动清理）。在 Grafana 的 **Logs Explorer** 或 **Explore → Loki** 可直接筛选，常用 LogQL 示例：
  - 查某服务的错误日志：`{service="console", level="error"}`
  - 按响应头 `X-Request-Id` 或 `trace_id` 精确串联单次请求：`{service=~"redirector|console|worker"} | request_id="你的RequestID"`
  - 按 `tenant_id` 或关键词排查：`{service="console"} | tenant_id="1" |= "WEBHOOK"`
- **静态校验全部生产清单与看板**：
  ```bash
  make deploy-check
  ```
  自动校验生产 Compose 配置、Kustomize 渲染、Grafana Dashboard JSON 结构以及 `deploy/prod/config.prod.yaml` 字段合法性。

---

## 自动发布 CD（CNB 国内云原生构建 + GitHub Actions）与一键回滚

项目以 GitHub 为唯一源码事实源，结合 [.cnb.yml](../.cnb.yml)、[.github/workflows/release.yml](../.github/workflows/release.yml)、[.github/workflows/deploy.yml](../.github/workflows/deploy.yml) 与 [scripts/deploy-prod.sh](../scripts/deploy-prod.sh) 实现**国内零成本同云构建与不可变镜像滚动发布**（目标服务器无需安装 Jenkins 或 Go/Node 环境）：

1. **推荐主路径（腾讯云 CNB `cnb.cool` 国内同云构建，零跨国传包）**：
   - 本地正常推送语义化标签（如 `git push origin main v1.5.0`）→ GitHub Actions 并行执行两条流水线：
     - `docker-release`：构建 `linux/amd64` 镜像推送 GHCR 并签发 SLSA provenance 留底；
     - `sync-cnb`：约 2~5 秒内仅将轻量 Git 源码增量与 `v*` 标签同步到 CNB（不跨国传输镜像包），自动跳过 GitHub 侧 `deploy-prod` 避免双重部署。
   - CNB 收到 `v*` 标签后触发 [.cnb.yml](../.cnb.yml)：在 16 核同云环境使用国内依赖源（`goproxy.cn` + `npmmirror.com`）并复用依赖层远程缓存（`:cache-go-deps` / `:cache-web-deps`）快速构建 `linux/amd64` 标准镜像 → 优先仅推送部署目标主标签（密钥仓库配置了 `MIRROR_IMAGE` 腾讯云 TCR 时直推 TCR，留空回退 CNB 内置制品库 `docker.cnb.cool`）→ SSH 触发 `scripts/deploy-prod.sh --pull`（国内同云秒级拉镜像 → 先执行 `migrate up` → 原子更新 `.env.prod` 中 `ORI_IMAGE` → `--no-deps` 仅重建 `redirector`/`console`/`worker` 并等 `/readyz` 就绪 → HTTPS 公网冒烟 → **任意一步失败自动回滚到上一版本并打印诊断输出**）→ 线上生效后再后置同步别名标签、CNB 备份仓与依赖层缓存（避免回写编译产物层拖慢发版）。
   > 注意：`scripts/deploy-prod.sh` 只替换 `.env.prod` 中的 `ORI_IMAGE`，不会覆盖服务器手工维护的 `docker-compose.prod.yml`、`Caddyfile` 与 `config.prod.yaml`。若版本包含编排探活或配置变更，需先同步服务器对应文件再触发自动部署。

2. **CNB 一次性接入（3 步，零额外费用）**：
   - **步骤 A（建代码镜像仓与密钥仓）**：登录 `https://cnb.cool`，在你的组织 `<org>` 下创建两个仓库：镜像代码仓库 `ori` 与私有**密钥仓库** `ori-secrets`（`.cnb.yml` 通过 `${CNB_GROUP_SLUG}` 自动指向同组织下的 `ori-secrets/deploy.yml`，无需修改 `.cnb.yml`）。
   - **步骤 B（写入 `ori-secrets` 根目录的 `deploy.yml`）**：
     ```yaml
     allow_slugs:
       - <你的CNB组织名>/ori
     allow_events:
       - tag_push

     # 生产服务器 SSH 部署凭据（必填；与 GitHub production Environment Secrets 同名）
     DEPLOY_HOST: "你的服务器公网IP"
     DEPLOY_USER: "ubuntu"
     DEPLOY_PORT: "22"
     DEPLOY_DIR: "/opt/ori/deploy/prod"
     DEPLOY_SSH_KNOWN_HOSTS: ""
     DEPLOY_SSH_KEY: |
       -----BEGIN OPENSSH PRIVATE KEY-----
       ...
       -----END OPENSSH PRIVATE KEY-----

     # 可选：腾讯云 TCR 个人版仓库（推荐填写，便于后续手工秒级回滚；留空则自动使用 CNB 内置制品库 docker.cnb.cool）
     MIRROR_REGISTRY: "ccr.ccs.tencentyun.com"
     MIRROR_IMAGE: "ccr.ccs.tencentyun.com/<命名空间>/ori"
     MIRROR_USERNAME: "你的TCR用户名"
     MIRROR_PASSWORD: "你的TCR密码"
     ```
   - **步骤 C（配置 GitHub Repository Secrets）**：在 `cnb.cool` 个人设置生成具备代码库读写权限的访问令牌（Token），在 GitHub 仓库级 Secrets 添加：
     - `CNB_REPO_URL`：`https://cnb.cool/<你的CNB组织名>/ori.git`
     - `CNB_TOKEN`：刚生成的 CNB 访问令牌

3. **未接入 CNB 时的回退路径与一键回滚**：
   - **未配置 `CNB_REPO_URL` / `CNB_TOKEN` 时**：GitHub Actions 在 `docker-release` 完成后自动回退 `deploy-prod`（`.github/workflows/deploy.yml`），从 GHCR 拉取 `linux/amd64` 镜像切为 `1 MiB` 分块并开 **8 路并发独立 SSH 传包**（单块独立 SHA-256 校验与重试），部署到 `production` Environment 配置的服务器（需配置 `DEPLOY_HOST`、`DEPLOY_USER`、`DEPLOY_SSH_KEY`，可选 `DEPLOY_PORT`、`DEPLOY_DIR`、`DEPLOY_SSH_KNOWN_HOSTS`）。
   - **手动发布或一键回滚**：在 GitHub Actions 运行 **Deploy Production**（`workflow_dispatch`），填入历史版本号（如 `v1.4.5`）即可复用同一套迁移/切流/冒烟流水线；默认 `use_mirror: true` 直接让国内服务器从腾讯云 TCR 秒级拉取（需仓库级配置 `MIRROR_*` Secrets；未配置或取消勾选则自动回退 8 路分块 GHCR → SSH 直传）。也可直接在 CNB 对应历史 Tag 的流水线点击重跑。

4. **回滚数据库兼容提醒**：数据库迁移请严格遵循 **Expand & Contract（先扩后缩）**——新增字段先允许为空或设默认值、先发新版本再清理旧列/旧枚举，确保回滚到前一版本镜像时旧代码仍可兼容当前库表结构。
