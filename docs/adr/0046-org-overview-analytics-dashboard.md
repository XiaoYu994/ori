# 0046. 组织级宏观数据看板与标签维度聚合分析（闭环 C1）

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0012`, `0015`, `0026`, `0028`, `0029`, `0038`, `0040`, `0041`, `0042`, `0043`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 宏观概览 API 契约 | 新增 `GET /api/v1/analytics/overview?days=7\|30\|90`（默认 `7`），由独立插件 `console.NewOverviewModule`（`ModuleOverview = "overview"`）注册，鉴权复用 `identity.PermStatsRead`（`stats:read`，同时支持会话 Cookie + `X-Org-ID` 与 API Key） |
| 能力开关收敛 | `cmd/console/feature_analytics.go` 随 `FEATURE_ANALYTICS` 同步开关 `NewStatsModule` 与 `NewOverviewModule`，`/api/v1/capabilities` 的 `features.analytics` 推导为 `hasModule(ModuleAnalytics) \|\| hasModule(ModuleOverview)`，保持单一开关体验 |
| 零迁移实时聚合 | 不新增 `migrations/` 与 `tenant_clicks_daily` 汇总表；在单一 `REPEATABLE READ` 只读租户事务（`SET LOCAL ROLE ori_tenant` + `app.tenant_id` RLS）内执行 5 条分析型 SQL，基于现有按月分区日统计表与 `tags`/`link_tags` 完成聚合 |
| 高级 SQL 实战覆盖 | 覆盖 `generate_series()` 连续日历补零、`LAG(col, $days)` 环比对齐、`AVG(...) OVER (ROWS BETWEEN 6 PRECEDING AND CURRENT ROW)` 7 日移动平均、`ROW_NUMBER()` 组内/Top N 排名、`GROUPING SETS` + `FILTER (WHERE ...)` 单次扫描多维小计 |
| 前端独立领域与交互 | 新增隔离域 `web/src/features/overview/`（登记至 `web/eslint.config.js` 的 `FEATURE_DOMAINS`），路由 `/orgs/:orgId/overview`（懒加载）同步 `?range=7d\|30d\|90d` 到 URL Query；侧边栏「核心」首位按 `useAnalyticsEnabled()` 显隐「数据概览」；零新增前端图表库，采用自研 Ink & Highlighter 手绘风 SVG 对比趋势图 |

---

## 背景

目前系统已在单链维度提供完善的日/小时趋势、Bot 过滤、6 维环境拆解与按天去重访客（`GET /api/v1/links/{code}/stats`，ADR 0012、ADR 0038），并具备短链多对多标签（`tags` / `link_tags`，ADR 0041）与 OpenAPI 3.1 单一契约校验体系（ADR 0043）。但团队负责人或运营人员仍缺少组织级别的宏观视角：

1. 无法在一屏内查看组织近 7/30/90 天的总点击、人类净点击、日去重访客、环比涨跌幅、活跃短链状态分布与本月创建配额水位；
2. 无法直接对比组织当期与上一周期的每日走势及 7 日移动平均趋势，也缺少组织级 Top 热门短链、Top 来源域名与访问环境分布；
3. 标签资产停留在管理筛选层面，缺少“按标签聚合点击表现与环比变化”的分析闭环；
4. 为避免与并行演进分支在 `migrations/` 序号上冲突，且遵循“先实测举证、不提前引入冗余汇总表”的工程原则，应优先验证在现有分区与索引基础上实时聚合的实际查询成本。

---

## 决策

### 1. 窗口口径与指标语义

- **可选窗口**：仅允许 `days` 取 `7`（默认）、`30`、`90`，非法值在 HTTP 入口通过 `link.ValidateOverviewDays` 拦截并返回 `400 INVALID_REQUEST`（`details.field = "days"`），不查数据库。
- **UTC 自然日边界**：记当前 UTC 日期零点为 `to = DayStart(now)`，则：
  - 当期闭区间：`[from, to]`，其中 `from = to - (days - 1)`，共 `days` 个 UTC 自然日；
  - 对比上期闭区间：`[previous_from, previous_to]`，其中 `previous_to = from - 1`、`previous_from = to - (2*days - 1)`，同样严格为 `days` 个 UTC 自然日；
  - 前置预热窗口：7 日移动平均直接基于连续日历 `[previous_from, to]` 计算，因此在当期第 1 天即能利用上期末尾 6 天的真实点击算出平滑 7 日均线（`MA7`）。
- **环比涨跌幅**：`ComputeChangePct(current, previous)` 在 `previous <= 0` 时返回 `nil`（JSON 省略字段，前端展示“暂无对比基线”）；其余保留 1 位小数且规避 `-0.0`。
- **组织日去重访客（UV）**：在单日粒度上对组织下所有短链的 `link_visitors_daily` 执行 `COUNT(DISTINCT visitor_hash)`（同一访客同日点击多条同组织短链只计 1 次），再对窗口内每日 UV 求和；与单链统计一致，不做跨天去重（见 ADR 0012 / 0038）。
- **活跃短链与配额水位**：对 `links`（`deleted_at IS NULL`）按 `banned > disabled > expired > active` 优先级做单次 `FILTER (WHERE ...)` 统计，并与 `tenants` 的 `effectiveUsageSQL` / `link_quota` 在同一只读快照事务返回。

### 2. PostgreSQL `REPEATABLE READ` 实时聚合架构（零迁移）

所有查询运行在单次 `s.withTenantTx(ctx, tenantID, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, ...)` 中（强制 `SET LOCAL ROLE ori_tenant` 与 `app.tenant_id` 租户 RLS 隔离）：

1. **概要与配额（`overviewSummaryAndQuotaSQL`）**：读取 `tenants` 有效配额并 `LEFT JOIN LATERAL` 单次扫描 `links` 得到 4 态短链计数，区分“租户不存在（`identity.ErrOrgNotFound`）”与“0 条短链的空组织”。
2. **连续日趋势、环比与 7 日移动平均（`overviewDailyTrendSQL`）**：用 `generate_series($prev_from, $to, '1 day')` 生成完整日期骨架，单次扫描 `link_clicks_daily` 复用于日点击汇总与驱动 `link_visitors_daily` 去重 UV，再经 `LAG(..., $days)` 对齐当期/上期与 `AVG(...) OVER (ORDER BY day ROWS BETWEEN 6 PRECEDING AND CURRENT ROW)` 计算总点击与人类点击 7 日均线，最后切片输出 `[from, to]`。
3. **多维分布与真实分母小计（`overviewDimensionsSQL`）**：由 `link_clicks_daily` 过滤出当期及上期有点击的 `(link_id, day)` 驱动关联 `link_dimension_daily`（利用分区裁剪与复合主键 `(link_id, day, dimension, value)`），通过 `GROUPING SETS ((dimension, value), (dimension))` + `FILTER (WHERE ...)` 在单次扫描内同时产出每个维度取值明细与维度真实总计（`GROUPING(...) = 1`），再用 `ROW_NUMBER()` 对高基数维度（`referrer` / `country` / `browser`）截断 Top 10，确保前端占比分母不受 Top N 截断失真影响。
4. **Top 热门短链（`overviewTopLinksSQL`）**：基于 `link_clicks_daily` 按 `link_id` 聚合并 `FILTER` 拆出当期与上期点击，关联未进回收站的 `links` 后用 `ROW_NUMBER()` 取 Top 10，再复用 `loadLinkTagsBatchTx` 批量回填标签避免 N+1。
5. **按标签维度聚合（`overviewTagBreakdownSQL`）**：汇总租户下各标签关联的非回收站短链数、活跃数、当期/上期点击与 Bot 点击（`ROW_NUMBER()` 取 Top 12），并用 `UNION ALL` 合并 `NOT EXISTS (link_tags)` 的未打标短链汇总（`untagged`）。

### 3. 前端隔离领域、路由与能力降级

- 在 `web/src/features/overview/` 独立实现 `OverviewPage`、`ComparisonTrendChart`、`TopLinksCard`、`TagAnalyticsCard`、`DimensionBreakdownCard`，并将 `'overview'` 注册到 `web/eslint.config.js` 的 `FEATURE_DOMAINS`，保证只依赖 `features/auth`、`components/` 与 `lib/`。
- `web/src/lib/openapi.generated.ts` 由 `api/openapi.yaml` 通过 `make web-gen-api` 生成，`features/overview/api.ts` 直接消费生成类型，避免前后端 DTO 漂移。
- 路由 `/orgs/:orgId/overview` 使用 `React.lazy` 懒加载，时间窗口 `?range=7d|30d|90d` 双向同步到 URL SearchParams（默认 `7d` 省略保持 URL 干净）。
- `ConsoleLayout` 侧边栏「核心」分组首位在 `useAnalyticsEnabled()` 为真时展示「数据概览」，关闭时隐藏且页面直接渲染停用提示并跳过接口请求。

---

## 不做什么

1. **暂不新增 `tenant_clicks_daily` 增量汇总表或 `migrations/` 迁移**：先以现有分区表 + 索引在 `REPEATABLE READ` 下实时聚合，避免与并行分支迁移号冲突及引入双写/对账复杂度。**升级触发门槛**：若后续生产或压测出现单租户 90 天窗口 P95 耗时 > 500ms 或单季活跃租户 `link_clicks_daily` 行数超过 100 万行，再单立 ADR 与迁移引入 `tenant_clicks_daily`。
2. **不做后端 Redis 结果缓存**：组织概览属于管理台低频查询，跳过缓存可避免多租户写后主动失效与统计短周期陈旧窗口。
3. **不做跨天唯一访客去重**：`link_visitors_daily.visitor_hash` 基于 UTC 日期盐计算（ADR 0012 / 0038），跨天不可关联属于刻意保留的隐私边界。
4. **不拉长默认日统计分区保留期**：保留 `worker.retention.stats_days = 90`；在查询 90 天窗口时，90 天前的上期对比分区若已被淘汰，上期数值自然计为 `0` 并在界面脚注向用户说明。
5. **不对多对多标签做点击归因分摊**：一条短链可绑定多个标签，标签维度的点击汇总允许自然重叠（各标签之和可能大于组织总点击），不在查询层强行拆半；前端附口径说明并独立展示 `未打标短链（untagged）`。
6. **不更改 `/` 与 `/orgs/:orgId` 默认落点到概览页**：保持默认仍落入 `/orgs/:orgId/links`，避免在 `FEATURE_ANALYTICS=false` 部署模式下新老用户登录后首屏看到停用空状态页。
7. **不引入 Playwright E2E 框架或外部图表库（ECharts / Recharts）**：前端保持轻量 SVG 手绘风格实现与严格 CSP（`script-src 'self'`），零新增运行时依赖。

---

## 怎么验证与性能实证基线

1. **PostgreSQL 集成测试与合成数据 `EXPLAIN (ANALYZE, BUFFERS)`**：
   - `internal/postgres/overview_test.go` 覆盖：窗口对比与环比、Bot 剥离、组织日去重 UV 跨链合并、`GROUPING SETS` 真实分母、7 日移动平均前置预热、多对多标签 + 未打标汇总 + 回收站排除、多租户严格隔离、`WithAnalytics(false)`、参数校验，以及合成数据集全 5 条 SQL 的执行计划验证。
2. **合成规模实测基线（`ori_c1_test` 实测）**：
   - **测试数据集规模**：通过 PostgreSQL 17 实测构造多租户合成数据集（补齐 `2026_05`–`2026_07` 历史月分区使库内共有 10 个月分区含 `_default`）：`tenants = 30`、`links = 6,000`（目标租户 1 占 `200` 条含停用/过期/封禁/回收站，选择性 ~3.3%）、`tags = 160`、`link_tags = 6,100`、`link_clicks_daily = 134,000`（目标租户 `18,000` 行，跨 180 天）、`link_dimension_daily = 456,000`（6 维完整分布含高基数取值）、`link_visitors_daily = 170,000`（含同日跨链共享访客）。执行 `ANALYZE` 后在 `REPEATABLE READ READ ONLY` + `SET LOCAL ROLE ori_tenant`（`app.tenant_id = '1'`）事务内用 `PREPARE`/`EXECUTE` 实测（排除容器内 `TIMING ON` 逐行 `clock_gettime` 探针插桩开销，`EXPLAIN (ANALYZE, TIMING OFF, BUFFERS)`）：
     | 查询语句 | 7 天窗口 | 30 天窗口 | 90 天（180d 含对比） | 核心执行路径与缓冲区命中 |
     | --- | --- | --- | --- | --- |
     | `overviewSummaryAndQuotaSQL` | `0.41 ms` | `0.41 ms` | `0.41 ms` | `7` shared hits；`idx_links_tenant_id` Bitmap 扫描（裁剪回收站） |
     | `overviewDailyTrendSQL` | `17.96 ms`（`225` hits） | `47.75 ms`（`695` hits） | `55.41 ms`（`752` hits） | `Subplans Removed` 裁剪 9/7/4 个分区；`link_clicks_daily_*` 索引 + `link_visitors_daily_*_pkey` `Index Only Scan (Heap Fetches: 0)` |
     | `overviewDimensionsSQL` | `30.49 ms`（`687` hits） | `81.27 ms`（`1,871` hits） | `172.76 ms`（`3,985` hits） | `Subplans Removed` 裁剪分区；`Parallel Index Only Scan` 驱动 `link_dimension_daily` + 内存单批 `HashAggregate GROUPING SETS` |
     | `overviewTopLinksSQL` | `2.42 ms`（`35` hits） | `7.27 ms`（`121` hits） | `20.16 ms`（`345` hits） | 分区裁剪 + 租户索引扫描聚合后回表 Top 10 `links` |
     | `overviewTagBreakdownSQL` | `4.34 ms`（`945` hits） | `8.14 ms`（`1,031` hits） | `21.27 ms`（`1,255` hits） | 分区裁剪 + `idx_link_tags_tenant_link_tag` `Index Only Scan (Heap Fetches: 0)` + `Hash Anti Join` 计算未打标短链 |
     | **5 条 SQL 串行总耗时** | **`~55.6 ms`** | **`~144.8 ms`** | **`~270.0 ms`** | 全窗口所有分区 `_default` 均被裁剪；全部 SQL 单条 `<= 173 ms`，远低于 500 ms 阈值，实证无需新增 `migrations/` 汇总表 |
3. **契约、后端、前端与真实进程验收**：
   - `make verify && make test-integration && make shellcheck && NODE_OPTIONS='--no-experimental-webstorage' make web-check`
   - `scripts/smoke.sh` 覆盖 `GET /api/v1/analytics/overview` 正常聚合、`?days=30`、非法 `?days=14` 返回 `400` 及 `FEATURE_ANALYTICS=false` 返回 `404`。

---

## 后果

- **收益**：在不新增表与迁移的前提下补齐组织级宏观数据看板、当期/上期对比与标签维度分析闭环；`REPEATABLE READ` 单事务保证多区块指标与排名口径完全一致；`GROUPING SETS` 与 `FILTER` 等分析 SQL 一次扫描产出精确分母与环比字段。
- **代价与后续注意**：90 天窗口的对比周期依赖最多 180 天内的历史数据（超 90 天默认保留期后上期将自然归零）；当单个大租户单季 `link_clicks_daily` 达到百万行量级时，应依据上文门槛评估引入 `tenant_clicks_daily` 预聚合表。
