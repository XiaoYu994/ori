<!-- last-reviewed: 2026-12-10 -->

# 运行与排障手册（Runbook）

本手册只覆盖**怎么启动、本地联调、管理员 CLI、线上诊断 SOP 与测试命令**；历史压测基线与剖析记录已归档至 [问题复盘库](postmortems/README.md)。

---

## 1. 本地快速准备与启动

### 环境准备

1. **配置 `.env`**：复制 `.env.example` 为 `.env`（已被 gitignore）。最小只需填 `DATABASE_URL` 与 `VISITOR_SALT`；可选复制 [config.example.yaml](../config.example.yaml) 为 `config.yaml` 并设 `ORI_CONFIG=config.yaml`（或传 `--config`）。
   - **极简单 PG 模式**：不传 `config.yaml`，设 `REDIS_URL="" FEATURE_ANALYTICS=false FEATURE_RISK_SCAN=false`，仅凭 PostgreSQL 即可启动全部核心功能（跨进程保持开关一致）。
2. **启动依赖与迁移**：
   - 使用项目 Compose 时：`make deps-up`（启动 PostgreSQL、Redis、本地 Dex OIDC）；**本机已有实例时跳过此步**，直接把 `.env` 指向已有实例。
   - 执行数据库迁移：`make migrate`（仅允许库名 `ori` 或 `ori_*`，HTTP 进程启动不自动迁移；`cmd/migrate` 已通过 `go:embed` 内嵌 SQL 不再依赖工作目录，按 `-database > MIGRATE_DATABASE_URL > DATABASE_URL` 解析连接串，并默认注入会话级 `lock_timeout=3s` 与 `statement_timeout=30s`；支持 `go run ./cmd/migrate version` 与 `steps -n N`，`down` 及负数 `steps` 仅限 `*_test` 库）。
   - 迁移若中途失败导致 `schema_migrations` 标 `dirty`，核实无半截表或残余索引后可运行 `go run ./cmd/migrate force -v <上一版本或已确认版本> -yes` 清除脏状态（`-v -1` 重置为 `none`）；测试库重跑 `make test-db` 即可。

### 启动进程（默认 `air` 热更新）

首次启动建议执行 `make install-air`，随后在独立终端按需启动（传 `HOT_RELOAD=0` 可切普通 `go run`；需演练摘流等待时传 `DEV_DRAIN_DELAY=5s`）：

```bash
make run-redirector   # 公开跳转（默认 ADDR=:8080）
make run-console      # 管理 API（默认 CONSOLE_ADDR=:8081）
make run-worker       # 可选后台任务：风控 / Webhook / 邮件 / 分区与过期清理（设 WORKER_ADDR=:8082 开运维端口）
```

验证存活与生效配置：

```bash
curl -i localhost:8080/healthz && curl -i localhost:8080/readyz
curl -i localhost:8081/healthz && curl -i localhost:8081/readyz
make console ARGS="config dump --config config.yaml"   # 校验配置并脱敏输出生效值
```

### 容器全栈、生产部署与反向代理

- 宿主机运行进程 + Nginx 入口（`http://127.0.0.1:8088`）：`docker compose --profile edge up -d nginx`
- 完整容器应用栈（`http://127.0.0.1:28088`，内网运维端口隔离）：`make stack`（勿与宿主机 `make run-*` 混用同一个 Redis DB）
- 生产级单机 Compose（Caddy 自动 TLS、多副本 `redirector`、GC 基线）与轻量 Kubernetes Kustomize 清单：详参 [生产部署与云原生运维指南](../deploy/README.md)（校验清单运行 `make deploy-check`）
- 停止 Compose 依赖：`make down`（加 `-v` 清空卷）

---

## 2. 前端控制台（`web/`）

独立 Vite + React 19 + TypeScript 工程（详参 [web/README.md](../web/README.md)），Go `make verify` 不依赖 Node.js：

```bash
make web-install && make web-check   # 格式化校验 + tsc + eslint + vitest + vite build
```

- **单端口同源托管**：本地运行先执行 `make web-build`，在 `config.yaml` 设 `console.web_dist_dir: "web/dist"`、`console.public_base_url: "http://127.0.0.1:8080"`，启动 `console` 访问 `http://127.0.0.1:8081`；容器镜像已内置构建产物至 `/srv/web`（生产清单默认开启）。
- **前端热更新开发**：设 `console.public_url: "http://127.0.0.1:5173"`（`deploy/dex.yaml` 已允许该回调），启动 `redirector`、`console` 后运行 `make web-dev` 访问 `http://127.0.0.1:5173`（Vite 同源代理 `/api` 与 `/r`，无需 CORS）。

---

## 3. 本地外部依赖联调

### 本地 OIDC（Dex）

`make deps-up` 后自带 Dex（`127.0.0.1:5556/dex`，测试账号 `alice@example.com` / `bob@example.com`，密码 `password`）：

```yaml
# config.yaml
console:
  public_url: "http://127.0.0.1:8081"
  auth:
    oidc:
      issuer: "http://127.0.0.1:5556/dex"
      client_id: "ori-console"
```

`.env` 补上 `OIDC_CLIENT_SECRET=ori-console-secret`（并先用 `member invite` 预登记 `alice@example.com`，或登录后在页面新建组织）。浏览器打开 `http://127.0.0.1:8081/api/v1/auth/oidc/login` 完成登录，或在 `curl` 携带 `-b cookies.txt -H 'X-Org-ID: 1'` 调试。

### 本地 GitHub OAuth 2.0 / OTP 开发模式

- **GitHub**：在 GitHub OAuth App 设置回调 `{console.public_url}/api/v1/auth/github/callback`，配置 `console.auth.github.client_id` 与环境变量 `GITHUB_CLIENT_SECRET`。
- **Phone / Email OTP 本地免网关联调**：在 `config.yaml` 设 `console.auth.phone_otp.provider: "log"` 或 `console.auth.email_otp.provider: "log"`，验证码会直接脱敏目标后打印在 `console` 终端日志中（仅限本地开发，启动时输出 `WARN`）。
- **风控 / Webhook 本地测试放行**：`--allow-test-host 127.0.0.1:<port>` 仅在 `//go:build devtest` 下可用，正式构建不存在旁路。

### Prometheus、Grafana & Jaeger 链路追踪

- **Prometheus（http://localhost:9090）与 Alertmanager（http://localhost:9093）**：运行 `make prometheus` 按 `.env` 中端口生成 `deploy/prometheus.local.yml` 并加载 `deploy/alerts.yml`（29 条告警，含 `OriClicksLost`、`OriClickRecorderStopped`、`OriOverviewHighLatency`、`OriDBPoolSaturated`、`OriLowTraffic5xxSpike`、`OriPGBackupFailed`/`Stale`、`OriWorkerStartupDegraded`、`OriPeriodicTaskFailed`、`OriRateLimitFallback`、`OriHostDiskHigh`、`OriHostMemoryHigh` 等）。常用指标抓取检查（完整指标目录见 [api.md](api.md)）：
  ```bash
  curl -s localhost:8080/metrics | grep -E '^(ori_http_|ori_cache_|ori_clicks_|go_sql_)'
  curl -s localhost:8081/metrics | grep -E '^(ori_http_|ori_rate_|ori_ratelimit_|ori_sse_|ori_store_|go_sql_)'
  ```
- **Grafana 看板、Alertmanager 推送与集中日志（http://localhost:3000）**：运行 `make grafana` 一键拉起预置 Prometheus + Loki + Alertmanager 数据源、**Alertmanager**（含 `feishu-relay.py` 飞书交互卡片与 `critical` 邮件双通道路由）、**Alloy** 容器日志采集器（采集带 `ori.logs=true` 标签的容器 `stdout` 日志，配合 `make stack` 或生产 Compose 使用）、**Ori Production Overview**（[deploy/grafana/dashboards/ori-overview.json](../deploy/grafana/dashboards/ori-overview.json)）与 **Ori Logs Explorer**（[deploy/grafana/dashboards/ori-logs.json](../deploy/grafana/dashboards/ori-logs.json)），在浏览器即可联动指标曲线、`request_id`/`trace_id`/`tenant_id` 结构化日志与活跃告警/静默排障。
- **备份、无损恢复演练与外部拨测**：单机 `--profile local-db` 备份与恢复使用 `scripts/backup-pg.sh` 与 `scripts/restore-pg.sh --drill`（含 `ori_tenant` RLS 校验）；外部公网与 TLS 证书拨测见 `scripts/uptime-probe.py` 与 `.github/workflows/uptime-probe.yml`，详细上线与 GameDay 演练步骤见 [生产部署与云原生运维指南](../deploy/README.md)。
- **Nginx SSE 代理**：[deploy/nginx.conf](../deploy/nginx.conf) 与 [deploy/nginx.stack.conf](../deploy/nginx.stack.conf) 已为 `location = /api/v1/events` 关闭 `proxy_buffering`/`proxy_cache` 并将 `proxy_read_timeout` 设为 `1h`；若自建上游反代，必须保留 `proxy_buffering off` 与 `X-Accel-Buffering: no`。
- **Jaeger（http://localhost:16686）**：执行 `make tracing` 启动本地 OTLP/HTTP 接收器，配置 `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318` 与 `LOG_FORMAT=json` 后重启三进程，可凭请求响应头 `X-Request-ID`、`trace_id` 与 `audit_logs.request_id` 联动排查。

---

## 4. 运维 CLI 速查（`cmd/console`）

`key`、`tenant`、`member` 命令只连 PostgreSQL；`link ban/unban` 需同步读 `REDIS_URL`（若启用 Webhook 则建议注入 `WEBHOOK_SECRET_KEY` 以触发事件扇出）。

```bash
# 1. 租户与 API Key（明文仅打印一次，务必保留输出中的 key_id 用于吊销）
make console ARGS="key issue --name acme"
make console ARGS="key issue --tenant 1 --scope links:read,stats:read --expires 2026-12-01T00:00:00Z"
make console ARGS="key list --tenant 1"
make console ARGS="key revoke --id 1"

# 2. 查看与调整租户配额 / 每秒限流（0 表示不能建链 / 不限流；修改后下一次请求立即生效）
make console ARGS="tenant show --tenant 1"
make console ARGS="tenant set --tenant 1 --link-quota 500 --rate-limit 20"

# 3. 预登记组织成员邀请（省略 --email 生成不限身份的直兑链接令牌 orii_...）
make console ARGS="member invite --tenant 1 --email alice@example.com --role owner"
make console ARGS="member invite --tenant 1 --role member"

# 4. 平台级封禁 / 解封短链（--reason: phishing|malware|adult|gambling|drugs|spam|other）
make console ARGS="link ban --code abc12345 --reason phishing"
make console ARGS="link unban --code abc12345"
```

- **缓存写失败兜底**：若 `link ban`/`unban` 退出码为 `1` 并提示库写成功但 Redis 写失败，旧缓存最长仍可生效 `5` 分钟（正缓存 TTL）；直接幂等重跑同一命令即可立即覆盖。
- **月配额禁止手工重算**：`tenants.link_usage` 计创建成功数且删除不返还，不可用 `COUNT(*) FROM links` 重算。

---

## 5. 数据库排查、在线 DDL 与线上诊断 SOP

### 连接数据库与模拟租户 RLS

```bash
make psql   # Compose 数据库（本机库直接用 psql "$DATABASE_URL"）
```

在事务内模拟控制面 17 张受保护表（`tenants`/`links`/`domains`/`link_clicks_daily`/`tenant_dimension_daily`/`tags`/`link_tags`/`api_keys`/`memberships`/`invitations`/`audit_logs`/`webhooks`/`webhook_deliveries`/`idempotency_keys`/`import_jobs`/`import_job_errors`/`jobs`）的 RLS 视角（事务结束自动还原，绝不污染连接池）：

```sql
BEGIN;
SET LOCAL ROLE ori_tenant;
SELECT set_config('app.tenant_id', '1', true);
SELECT id, code, tenant_id FROM links ORDER BY id DESC LIMIT 5;
ROLLBACK;
```

> 生产账号收敛建议：业务 `DATABASE_URL` 可使用非超管、非表属主且具备 `BYPASSRLS` + `GRANT ori_tenant` 的最小 DML 账号（如 `ori_app`，仅 `MIGRATE_DATABASE_URL` 持有 DDL 属主权限），这样白名单跨租户路径正常工作，同时 `withTenantTx` 事务通过 `SET LOCAL ROLE ori_tenant` 自动剥夺 `BYPASSRLS` 强制执行 RLS。若在运行迁移 `042` 之后才创建运行角色，请为其授予月分区维护助手执行权限：`GRANT EXECUTE ON FUNCTION ori_ensure_monthly_partition(TEXT, INT, INT), ori_drop_monthly_partition(TEXT, INT, INT) TO ori_app;`。

### 生产大表迁移在线建索引说明（`027` / `033`）

`cmd/migrate` 在单事务内运行 `.up.sql`，而 PostgreSQL 禁止在事务块内或分区父表直接运行 `CREATE INDEX CONCURRENTLY`：

- **新增索引零停机预建（如迁移 `027`）**：百万级存量表升级前，先在事务外以 DBA 角色预建同名索引，随后运行 `make migrate` 时 `IF NOT EXISTS` 将秒级跳过：
  ```sql
  CREATE EXTENSION IF NOT EXISTS pg_trgm;
  CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_links_search_trgm
      ON links USING gin ((code || ' ' || url || ' ' || title) gin_trgm_ops);
  ```
  分区表（如 `audit_logs`）逐个现有月分区在事务外 `CREATE INDEX CONCURRENTLY` 创建子索引后，在父表执行 `CREATE INDEX ... ON ONLY audit_logs ...` 并逐月 `ALTER INDEX ... ATTACH PARTITION`。
- **同名索引原地重建窗口（如迁移 `033`）**：`idx_links_tenant_expiring`（仅覆盖设过期时间的活跃子集）与 `idx_link_clicks_daily_tenant_day_clicks` 因沿用原名采用 `DROP INDEX` + `CREATE INDEX`（受 `SET lock_timeout = '3s'` 保护，避免长时间堵死读写），千万级大库应在低峰窗口执行；后续若需对千万级非分区全表做零锁替换索引，迁移应改用新索引名（`*_v2` + `IF NOT EXISTS`）配合事务外 `CONCURRENTLY` 预建。

### 线上 PostgreSQL 与慢依赖诊断（B3 沉淀）

1. **`pg_stat_statements` Top SQL 排查**：
   ```sql
   SELECT calls, round(total_exec_time::numeric, 2) AS total_ms, round(mean_exec_time::numeric, 2) AS mean_ms,
          shared_blks_hit, shared_blks_read, left(regexp_replace(query, '\s+', ' ', 'g'), 100) AS sample
   FROM pg_stat_statements ORDER BY total_exec_time DESC LIMIT 10;
   ```
2. **`pg_locks` 阻塞链定位与止血**：
   ```sql
   SELECT blocked.pid AS blocked_pid, now() - blocked.query_start AS wait_dur,
          blocked.wait_event_type || '/' || blocked.wait_event AS wait_info,
          blocker.pid AS blocker_pid, blocker.state AS blocker_state, left(blocker.query, 80) AS blocker_query
   FROM pg_stat_activity blocked
   CROSS JOIN LATERAL unnest(pg_blocking_pids(blocked.pid)) AS blocker_pid
   JOIN pg_stat_activity blocker ON blocker.pid = blocker_pid ORDER BY wait_dur DESC;
   ```
   - 应用层 DDL 必须设 `SET LOCAL lock_timeout = '3s'` 防堵死普通读写；确认长 `idle in transaction` 阻塞时用 `SELECT pg_terminate_backend(<blocker_pid>);` 止血。
3. **`pgx` Prepared Statement（`Generic Plan` vs `Custom Plan`）检查**：
   ```sql
   SELECT name, custom_plans, generic_plans, left(statement, 100) FROM pg_prepared_statements ORDER BY (custom_plans + generic_plans) DESC;
   ```
   若数据严重偏斜的租户查在 `generic_plans > 0` 后出现误选计划，优先优化索引选择性或拆分查询，勿盲目全局改 `plan_cache_mode`。
4. **容器化 PG 并行查询报 `could not resize shared memory segment: No space left on device`**：
   - **定位**：Docker 默认只给容器挂载 `64 MB` 的 `/dev/shm`；PostgreSQL 对百万级数据执行 Parallel Hash Join 或并行聚合时，动态共享内存段扩张会直接撞穿上限（实证见 [2026-12-04 容量复盘](postmortems/2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md)）。进入容器核对挂载上限与使用率：
     ```bash
     docker compose -f deploy/prod/docker-compose.prod.yml exec postgres df -h /dev/shm
     ```
   - **处置**：在 Compose 的 `postgres` 服务显式配置 `shm_size >= 512m`（如 `shm_size: 512m`；K8s StatefulSet 需将 `medium: Memory`、`sizeLimit: 512Mi` 的 `emptyDir` 挂载至 `/dev/shm`）并重建 PG 容器；若在变更窗口前需紧急临时止血，可在慢查询会话内执行 `SET LOCAL max_parallel_workers_per_gather = 0;` 临时关闭并行计划。
5. **三进程回环剖析、Execution Trace 与动态日志调级**（`redirector.pprof_addr` / `console.pprof_addr` / `worker.pprof_addr`，如 `"127.0.0.1:6060"` / `"6061"` / `"6062"`）：
   ```bash
   go tool pprof -http :0 'http://127.0.0.1:6060/debug/pprof/profile?seconds=10'
   curl -s 'http://127.0.0.1:6060/debug/pprof/trace?seconds=2' -o run.trace && go tool trace -pprof=sched run.trace | go tool pprof -top -
   curl -X PUT http://127.0.0.1:6060/debug/log/level -d '{"level":"debug"}'
   ```
   - **生产容器 GC 调优基线**：推荐显式设置 `GOGC=100~200` 与 `GOMEMLIMIT`（容器内存上限的 `80%~85%`），兼顾防 OOM、低 GC 频率与 CPU L2/L3 缓存局部性（实测对比见 [Go 运行时优化复盘](postmortems/2026-11-30-go-runtime-escape-analysis-and-hotpath-optimization.md)）。

---

## 6. 账号安全日志（`slog`）速查

用户级账号变更刻意不写入强租户 `audit_logs`，而是输出结构化 `slog`（固定含 `event`、`user_id`、`session_id`、`client_ip`、`request_id`、`trace_id`/`span_id`）：

- `account.profile_updated`、`account.identity_bound`、`account.identity_unlinked`、`account.session_revoked`、`account.other_sessions_revoked`（`INFO`）
- `account.identity_bind_conflict`（409 禁止静默并户）、`account.identity_link_session_mismatch`（拦截 Link CSRF）、`account.identity_unlink_blocked`（拦截删最后一个身份）（`WARN`）

---

## 7. 测试、CI 与停止

```bash
make test-unit        # 不依赖 PG/Redis 的快速单测
make verify           # fmt-check + vet + test-unit + arch-check + doc-check + mod-check + docker-version-check + lint + build
make shellcheck       # scripts/*.sh 检查
make vulncheck        # govulncheck 漏洞扫描
make test-integration # 清空重建 TEST_DATABASE_URL (ori_test / ori_*_test)，执行 up->down->up 迁移并跑全部集成测试
make smoke            # 启动真实进程做全链路冒烟（完整模式 + 无 YAML 极简 PG 模式）
make selfcheck        # verify + test-integration + smoke（AI 改动 Go 行为必跑）
```

> 本地安装工具链与 Hooks：`make install-lint`、`make install-hooks`（`lefthook` 校验提交格式与格式检查）。CI/CD 与拨测配置见 `.github/workflows/ci.yml` / `security.yml` / `release.yml` / `deploy.yml` / `uptime-probe.yml`。

**停止进程**：前后台进程响应 `SIGINT`/`SIGTERM` 先切 `/readyz` 为 `503` 等 `DRAIN_DELAY`（默认 `5s`），再进入 `SHUTDOWN_TIMEOUT`（默认 `10s`）并排空点击缓冲 / 在途任务；再按一次 `Ctrl+C` 立即强退。

---

## 8. 常见问题

| 现象 | 处理 |
| --- | --- |
| `DATABASE_URL is required` | `.env` 缺失或未通过 `make run-*` / `make console` 启动 |
| 新短码立即跳转 `404` / `PATCH` 后仍跳旧址 | 确认读写同配一致的 `REDIS_URL`；写缓存失败时旧值最多留存至正缓存 TTL（`5m`），`console` 查 `ori_cache_writes_total{result="error"}` |
| `VISITOR_SALT is required` | `FEATURE_ANALYTICS=true` 时 `redirector` 启动必填；不需要统计设 `FEATURE_ANALYTICS=false` |
| 统计 `unique_visitors` 偏低或 `country` 全 `unknown` | 代理后面需配置 `trusted_proxies` / `TRUSTED_PROXIES`（配了 `country_header` 但代理为空会启动报错） |
| `OIDC 服务不可达` | 用 Compose 时先 `make deps-up`；前端 `make web-dev` 需使 `console.public_url` 对齐 `:5173` |
| `OAuth` 绑定回调 `?bind_error=conflict` / `session_mismatch` | 目标第三方身份已绑定到另一 `users`（平台禁自动并户）；或授权期间会话已登出/切换 |
| 跳转大量 `503` | 回源并发舱壁满载：看 `ori_cache_shed_total{path}`（`fallback` 查 Redis，`miss` 查长尾或 `cache_miss_concurrency`） |
| `make up` 报端口占用 / `refusing to migrate` | 本机已有 PG 时不要跑 `make up`；迁移库名必须为 `ori` 或 `ori_*`，测试库必须为 `ori_test` 或 `ori_*_test` |
| `sessions.last_seen_at` 未随请求立即变化 | 为保护 HOT Update 采取 `5m` 节流尽力更新且不建索引，属预期设计 |
| SSE 实时通知收不到或频繁重连 | 检查 `REDIS_URL` 在 `worker` 与 `console` 是否一致、上游反代是否关 `proxy_buffering off`、`ori_sse_connections_total{result=...}` 与 `ori_events_published_total` |
