# 0044. 短链双路检索（精确命中 + `pg_trgm` GIN）与审计日志分区裁剪检索闭环（闭环 B2）

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0002`, `0011`, `0022`, `0023`, `0026`, `0028`, `0040`, `0041`, `0043`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 短链检索双路策略 | `Store.List` 在首屏（`Cursor == nil`）且 `opts.Query` 符合 `idgen.ValidCode`（8 位 Base62）时，先在同一读事务内执行 `l.code = $2` 精确探针命中唯一索引 `links_code_key`；命中即回填标签并直接返回，未命中（如 8 字母英文词）自动回退到 `pg_trgm` 模糊检索 |
| 短链模糊索引设计 | 启用 `pg_trgm` 扩展并在 `links` 上创建单表达式 GIN 索引 `idx_links_search_trgm ON links USING gin ((code || ' ' || url || ' ' || title) gin_trgm_ops)`；针对 PG 17 RLS（`ori_tenant`）下 `||` / `~~*` 非 `LEAKPROOF` 无法下推 GIN 的引擎限制，在迁移 `027` 补充窄只读、无 `tenant_id` 入参、默认拒绝的 `SECURITY DEFINER` 候选 ID 探针 `ori_search_link_ids`（上限 `1000` 行，超上限回退外层检索），同时保住 `clicks` HOT Update |
| 审计日志复合游标与分区裁剪 | `audit_logs` 分页排序从 `id DESC` 升级为 `(created_at DESC, id DESC)`；游标格式从单一整数升级为 `<created_at_unix_nano>:<id>`，**直接拒绝旧单整数游标（400）不留伪兼容壳**；HTTP 层默认注入近 30 天 `from` 窗口（最大跨度 366 天），SQL 携带游标时显式收紧独立上界 `a.created_at <= $upper` 以确保 PostgreSQL 触发月分区裁剪与零 `Sort` 扫描 |
| 审计追溯、元数据变更留痕与 JSONB 检索 | `GET /api/v1/audit-logs` 新增 `from`、`to`、`target_type`、`target_id`（须配 `target_type`）、`request_id`、`meta_key` + `meta_value`（成对校验，受控白名单走 `@>`）；针对 PG 17 RLS（`ori_tenant`）下 `@>` 非 `LEAKPROOF` 阻止直击 GIN 的限制，通过 `ori_search_audit_log_ids` 先按时间窗 + `metadata @>` 取回最多 `1000` 条 `(id, created_at)` 候选键并回表过滤；`Store.Update` 在 URL 真实变化时补写 `previous_url`；迁移 `027` 替换为 5 条对齐 `(created_at DESC, id DESC)` 的审计索引与 `jsonb_path_ops` GIN 索引 |
| 迁移执行与大表零停机上线 | 迁移 `027` 内使用 `SET lock_timeout = '3s'` + `CREATE INDEX IF NOT EXISTS`（适配 `golang-migrate` 默认事务执行与分区父表语法），并在迁移注释与 [runbook.md](../runbook.md) 固化生产大表在跑迁移前先用 `CREATE INDEX CONCURRENTLY IF NOT EXISTS` 及分区逐表 `CONCURRENTLY` + `ATTACH PARTITION` 预建的零停机手册 |
| 前端闭环与权限隔离 | 抽离 `audit/audit-display.ts` 与 `<AuditTimeline />`，在 `web/eslint.config.js` 放行 `links -> audit/{api,audit-display,AuditTimeline}` 单向只读引用；`LinkStatsPage` 新增「操作历史」Tab（对 `member`/`viewer` 显示无权提示且不发请求）；`AuditLogsPage` 新增时间窗、目标对象、请求编号及元数据键值筛选并同步 URL Query |

---

## 背景

随着租户短链数量增长与审计保留期按月分区运行，系统在查询与追溯链路暴露三类真实瓶颈（对应 [docs/saas-evolution-plan.md](../saas-evolution-plan.md) 闭环 B2）：

1. **短链关键词搜索在大租户下退化全表/全租户扫表**：`Store.List` 原先对所有 `q` 统一走 `(l.code ILIKE $N OR l.url ILIKE $N OR l.title ILIKE $N)`，无 `pg_trgm` GIN 索引支撑，且当用户输入精确 8 位 Base62 短码时也无法直接走主键/唯一索引 `links_code_key`。
2. **`audit_logs` 月分区裁剪失效**：[013 迁移](../../migrations/013_partition_timeseries_tables.up.sql) 按 `created_at` 做声明式月分区，但 [audit.go](../../internal/postgres/audit.go) 仍仅按 `(tenant_id, id DESC)` 游标与过滤条件查询，未携带分区键 `created_at` 上下界，导致每次列表查询不得不扫描全部历史与未来月分区，索引与缓冲页放大。
3. **缺少单链操作追溯与 JSONB 检索闭环**：`audit_logs.metadata` 已有 `url`、`reason`、`source`、`delivery_id` 等丰富字段，但 `Store.Update` 修改 URL 时未留存 `previous_url`，后端不支持按 `target_type`/`target_id`/`request_id`/JSONB 筛选，短链详情页也看不到围绕该短链发生过的创建、改址、停用与风控封禁轨迹。

---

## 决策

### 1. 短链双路检索与单表达式 `pg_trgm` GIN 索引

1. **8 位 Base62 精确探针优先**：
   - 当 `opts.Cursor == nil` 且 `opts.Query != ""` 满足 `idgen.ValidCode(opts.Query)`（恰好 8 字节 `[0-9A-Za-z]`）时，在当前租户读事务内优先执行单条 `l.code = $2` 查询（叠加 `deleted_at IS NULL/NOT NULL`、`status` 与 `tag_ids` 过滤），直接命中全表唯一索引 `links_code_key`。
   - 若精确探针命中（1 行），补全标签后立即返回，毫秒级 `O(1)` 结束；若 0 行命中（例如用户搜索 8 字母英文单词 `campaign` 或小写短码，恰好匹配某条 URL 或标题的子串），自动回落到同一事务内的 `pg_trgm` 模糊查询，**不丢失模糊召回**。
2. **三列组合 GIN 索引 + 二次精确列过滤**：
   - 相比为 `code`、`url`、`title` 分别维护 3 个 GIN 索引（写入放大 3 倍、内存与磁盘占用翻倍），迁移 `027` 只建一个组合表达式 GIN 索引：`ON links USING gin ((code || ' ' || url || ' ' || title) gin_trgm_ops)`；
   - 查询条件同时覆盖核心子句 `AND (l.code || ' ' || l.url || ' ' || l.title) ILIKE $idx AND (l.code ILIKE $idx OR l.url ILIKE $idx OR l.title ILIKE $idx)`（`likeEscaper` 转义 `\`、`%`、`_` 并依赖 PG 默认反斜杠转义，不附加冗余 `ESCAPE`）：前半句命中 GIN 表达式索引收窄候选集，后半句在少量候选行上做精确列校验，杜绝“短码尾 + 空格 + URL 头”跨列误匹配；
   - **PG 17 RLS `LEAKPROOF` 约束实证与窄探针方案**：在 10 万行 `ori_tenant` RLS 事务下实测发现，PostgreSQL 将 `tenant_isolation` 策略置于 `security_level = 0`，阻止 `proleakproof = f` 的 `||`、`~~*`（`ILIKE`）先于策略评估使用 `idx_links_search_trgm`，导致直查退化为 `Bitmap Index Scan on idx_links_tenant_id`（`98.374 ms` / `1203` bufs）。因此迁移 `027` 增设窄只读函数 `ori_search_link_ids(p_pattern, p_trashed, p_limit)`（`STABLE SECURITY DEFINER SET search_path = public, pg_temp`，**无 `tenant_id` 入参**，严格读取 `current_setting('app.tenant_id', true)` 对未设置场景返回 `0` 行；`REVOKE ALL FROM PUBLIC; GRANT EXECUTE TO ori_tenant`）。`Store.List` 最多取回 `1001` 条候选 ID：命中 `<= 1000` 条时外层以 `l.id = ANY($N::bigint[])` 在 `ori_tenant` RLS 下完成其余过滤与排序（`6.8 ms`）；若超过 `1000` 条（例如 `%https%` 过宽词）则自动跳过候选集过滤，回退外层既有顺序索引早期 `LIMIT 21` 截断；
   - 该索引覆盖活跃列表与回收站，且刻意不索引高频递增的 `clicks` 列（保留 `RecordClicks` 的 HOT Update 路径）。

### 2. `audit_logs` 分区裁剪、复合游标与受控 JSONB 检索

1. **复合游标 `(created_at DESC, id DESC)`**：
   - `audit.ListCursor` 升级为 `{CreatedAt time.Time, ID int64}`；HTTP 游标格式为 `<created_at_unix_nano>:<id>`（与同包 `listlinks.go` 回收站游标保持一致，同仓 `web/` 与 `scripts/smoke.sh` 同步迁移，不保留单整数兼容壳）。
   - SQL 翻页时在 `WHERE` 中同时输出独立上界 `a.created_at <= $upper` 与元组比较 `(a.created_at, a.id) < ($c_at, $c_id)`（若客户端 `to` 早于游标时间，则直接以 `to` 作为上界），确保 PostgreSQL 既能按分区键剪除游标之后的整月分区，又能沿索引倒序扫描零 `Sort` 吐出。
2. **默认 30 天时间窗与上限保护**：
   - `GET /api/v1/audit-logs` 未传 `from` 时，以 `to`（若传）或当前 UTC 时刻为锚点自动回推 `30` 天作为 `from`；允许传入 `from`/`to`（RFC3339），但拒绝 `from > to` 或跨度超过 `366` 天的请求（400）。
3. **目标对象、请求编号与受控 JSONB 检索**：
   - 支持 `target_type` + `target_id`（`target_id` 必须配 `target_type`，`<= 128` 字节）、`request_id`（`<= 128` 字节）及成对的 `meta_key` + `meta_value`（`meta_value` 非空且 `<= 2048` 字节）。
   - `meta_key` 严格限定为 `url`、`previous_url`、`reason`、`source`、`email`、`role`、`delivery_id`、`disabled_reason` 8 个常用可追溯字符串键，后端在 Go 侧组装单键 JSON 对象后通过 `a.metadata @> $N::jsonb` 命中 `idx_audit_logs_metadata_gin`（`jsonb_path_ops`）。
   - 同样受 PostgreSQL RLS 下 `@>` 非 `LEAKPROOF` 限制，直接作为 `ori_tenant` 查询会被降级为分区 `Seq Scan`。迁移 `027` 对称提供窄只读函数 `ori_search_audit_log_ids(p_from, p_to, p_meta, p_limit)`（同样严格读取 `app.tenant_id`、无 `tenant_id` 入参、未设置直接返回 `0` 行），在触发月分区裁剪的前提下取回最多 `1001` 条 `(id, created_at)` 候选键；命中 `<= 1000` 条时外层在 `ori_tenant` RLS 事务内按 `(a.id, a.created_at)` 精确回表并叠加 `action` / `target_type` / `target_id` / `request_id` 与游标分页，超 `1000` 条则回退外层分区索引截断；
   - `Store.Update` 在锁行校验时同步读取当前 `url`，仅当传入新 `URL` 且与旧值不同时，在 `link.update` 审计 `metadata` 中额外记录 `previous_url`（旧 URL 仅在真实变更时写入，避免无关编辑冗余存储）。
4. **索引对齐与清理**：
   - 迁移 `027` 删除旧的 `idx_audit_logs_tenant_id` 与 `idx_audit_logs_tenant_action_id`，在 `audit_logs` 分区父表重建 5 条索引（全部包含 `created_at DESC, id DESC` 尾部或 `jsonb_path_ops`），由 PostgreSQL 自动下发到全部历史与未来月分区。

### 3. 迁移与生产在线 DDL 协同

`cmd/migrate`（`golang-migrate`）执行单份 `.up.sql` 时不自动剥离事务包裹，而 PostgreSQL 禁止在事务块内及分区父表上直接运行 `CREATE INDEX CONCURRENTLY`。因此迁移 `027` 使用 `SET lock_timeout = '3s'` 与 `IF NOT EXISTS` 保证开发/测试/自动化流水线可重放与快速失败；同时在 [docs/runbook.md](../runbook.md) 明确大表生产发布顺序：**先在维护脚本/人工事务外用 `CREATE INDEX CONCURRENTLY IF NOT EXISTS` 预建非分区表索引与逐分区索引并 `ATTACH PARTITION`，再运行 `migrate up` 秒级跳过**。

### 4. 前端单向边界、URL 同步与详情页「操作历史」Tab

1. **零跨领域循环依赖**：在 `web/src/features/audit/` 内提取无 UI 壳依赖的纯展示映射 `audit-display.ts` 与可复用时间线 `<AuditTimeline />`，仅在 `web/eslint.config.js` 对 `links -> audit/{api,audit-display,AuditTimeline}` 开启窄只读白名单（沿用 `api-keys -> members/api` 既有模式），保持 `audit` 零反向依赖。
2. **短链详情页「操作历史」Tab 与权限降级**：`LinkStatsPage` 新增 `?tab=stats|history`（默认 `stats` 省略）；切换到 `history` 时，仅当 `canReadAuditLogs(org.role)`（`owner`/`admin`）才请求 `/api/v1/audit-logs?target_type=link&target_id=<code>`，对 `member`/`viewer` 直接展示无权 `<EmptyState>` 且零网络请求；支持近 30/90/180 天切换、短链动作筛选、站内 edit/disable 后自动失效刷新及一键跳转完整审计页。
3. **审计日志页全筛选同步 URL Query**：`AuditLogsPage` 将 `range`（默认 `30d` 省略）、`from`/`to`（仅 `custom`）、`action`、`target_type`、`target_id`、`request_id`、`meta_key`、`meta_value` 全部同步到 `useSearchParams`，确保刷新或从短链详情跳转后筛选状态完整保留。

---

## 不做什么

1. **8 位 Base62 精确命中后不再二次全表/全租户模糊扫描**：当 `opts.Query` 为合法 8 位 Base62 短码且当前租户存在该精确短码的记录时直接返回，不再额外扫 URL 或标题中恰好包含同一 8 位字符的其他短链（避免为极罕见场景放弃 `O(1)` 唯一索引收益）。
2. **短于 3 个字符的极短模糊词不引入外部搜索引擎**：`pg_trgm` 对 1–2 个字符无法提取完整 3-gram，PostgreSQL 会自动退化走 `idx_links_tenant_id` 扫描当前租户局部行，本仓库明确不引入 Elasticsearch / Meilisearch 等重型外部索引组件。
3. **不保留 `audit_logs` 旧单整数游标兼容壳**：遵守全局反模式红线第 2 条，前后端与 `scripts/smoke.sh` 同仓同步升级到 `<unix_nano>:<id>` 复合游标，单整数游标一律返回 `400 INVALID_REQUEST`。
4. **不开放任意 JSONPath、正则或全字段 `ILIKE` 检索 `audit_logs.metadata`**：仅支持受控 `MetaFilterKey` 枚举的顶层精确 `@>` 匹配，防止慢查与索引失效攻击，也避免维护多套 B-tree 表达式索引造成写放大。
5. **不新增 `/api/v1/links/{code}/audit-logs` 冗余路由，也不放宽 `audit:read` 权限**：复用 `GET /api/v1/audit-logs?target_type=link&target_id={code}` 单一端点，保持 `owner`/`admin` 会话专属审计边界（`member`/`viewer`/API Key 仍返回 403）。
6. **不引入 `btree_gin` 复合扩展**：只启用标准内置 `pg_trgm` 扩展，不把 `tenant_id` 硬拼进 `idx_links_search_trgm`；单 GIN 索引即可覆盖全平台百万级以下短链检索（以 10 万行合成数据实测护航）。
7. **不暴露带 `tenant_id` 入参或直接返回整行数据的 `SECURITY DEFINER` 函数**：`ori_search_link_ids` / `ori_search_audit_log_ids` 仅读取 `app.tenant_id`、仅返回主键/分区键且限制单次最多 `1000` 候选行，仍由外层 `ori_tenant` RLS 事务兜底行级权限。

---

## 怎么验证

1. **10 万行合成数据 `EXPLAIN (ANALYZE, BUFFERS)` 实证对比**：在迁移 `027` 前后各运行一轮 10 万行 `links` + 10 万行跨 6 月分区 `audit_logs` 的查询计划采集（含 `ori_tenant` RLS 事务下），对比报告留存到 [docs/postmortems/2026-11-28-link-search-trgm-and-audit-partition-tuning.md](../postmortems/2026-11-28-link-search-trgm-and-audit-partition-tuning.md)。
2. **迁移与集成测试**：`./scripts/prepare-test-db.sh` 验证 `001`–`027` `up -> down -> up` 可逆性；`make verify && make test-integration` 验证精确/模糊双路检索、复合游标防漏行、分区裁剪、RLS 全覆盖与 OpenAPI 契约测试全绿。
3. **前端与全链路冒烟**：`NODE_OPTIONS='--no-experimental-webstorage' make web-check`、`make shellcheck` 与 `make smoke`（验证精确搜索、复合游标、旧游标 400、按目标与 `previous_url` 元数据追溯）。

---

## 后果

- **收益**：消除大租户下短链搜索全表扫描，8 位精确短码直达 `links_code_key`；`audit_logs` 按月范围分区真正触发分区裁剪，支持按时间窗、短链/目标对象、`request_id` 与变更前 URL 等关键元数据毫秒级逆向追溯。
- **代价**：新增 `pg_trgm` 扩展与 `links` / `audit_logs` 上的 GIN 与复合 B-tree 索引会带来可控的写放大与索引磁盘占用；`audit_logs` 客户端如传入旧单整数游标将被 `400` 拒绝，须统一使用响应返回的 `next_cursor`。
