# 0040. RLS 全覆盖兜底与短链团队协作（标题、创建者、乐观锁与软删回收站 · 闭环 A3-1）

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0006`, `0010`, `0011`, `0015`, `0016`, `0020`, `0023`, `0025`, `0028`, `0038`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| RLS 全覆盖兜底 | 迁移 `024` 为已有 `tenant_id` 并已授权给 `shortlink_tenant` 的 `tenants` 与 `link_clicks_daily` 开启 `ENABLE ROW LEVEL SECURITY`（不加 `FORCE`）及零 `OR` fail-closed 策略 |
| 封禁与回收站互斥 | 数据库约束 `CHECK (NOT (banned_at IS NOT NULL AND deleted_at IS NOT NULL))`；已封禁链接对租户只读禁止软删/彻底删（`403`）；`Ban` / `BanIfURL` 命中回收站行时同步清 `deleted_at = NULL` 拉回只读封禁态留证；`Restore` 同步经 `TxHook` 重入队 `link.risk_scan` |
| 并发编辑乐观锁 | `links` 新增 `version INT NOT NULL DEFAULT 1`，每次 `Update` / `Restore` / `Ban` / `Unban` 递增；`PATCH /api/v1/links/{code}` 新增可选 `expected_version`（保外部 API Key 真兼容），前端与同仓调用方必传，版本冲突返回 `409 Conflict`（`link version conflict`） |
| 团队协作属性 | `links` 新增 `title`（`<= 200` 字节）与可空 `created_by`（无外键，符合 ADR 0010）；`GET /api/v1/links/{code}` 返回 `ETag: "v<N>"` 及创建者摘要 |
| 软删与 30 天清理 | 保留全库 `UNIQUE (code)`；`DELETE /api/v1/links/{code}` 改为软删（写负缓存、不返还配额、发 `link.deleted` Webhook、写审计、**不清理统计**）；新增 `POST /restore`、`DELETE /permanent` 与回收站列表 `?trashed=true`；`worker` 新增 `links.cleanup_trashed` 复用 `worker.retention.long`（默认 30 天）分批物理清理并入队 `link.purge_stats` |

---

## 背景

1. **RLS 第二道防线存在不对称盲区**：[ADR 0028](0028-postgres-rls-tenant-isolation.md)（迁移 `016`）已对 7 张租户表开启 RLS，但同批授予 `shortlink_tenant` 读写权的 `tenants` 与 `link_clicks_daily` 仍仅靠应用 `WHERE` 条件隔离，漏写条件时仍存在越权隐患。
2. **团队协作与并发编辑缺口**：多人协同管理短链时缺少人类可读标题 `title` 与创建者 `created_by` 追溯；两位成员同时打开同一短链编辑弹窗提交时，后提交者会静默覆盖先提交者的修改。
3. **硬删除无缓冲且与封禁留证存在语义冲突**：此前 `DELETE /api/v1/links/{code}` 立即物理删除主行并异步销毁统计表，误删无法找回。而引入回收站后，必须明确回答“被封禁的链接能不能进回收站，以及尚未完成风控的短链被秒删进回收站后如何处理”。

---

## 决策

### 1. 补齐 `tenants` 与 `link_clicks_daily` 引擎级 RLS

- 迁移 `024`（`SET lock_timeout = '3s'`）为两张表开启 `ENABLE ROW LEVEL SECURITY`（不加 `FORCE`，保障 `CreateOrgForUser` 与登录态跨租户白名单路径不中断）：
  - `tenants`：`USING (id = NULLIF(current_setting('app.tenant_id', true), '')::bigint) WITH CHECK (...)`
  - `link_clicks_daily`：`USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::bigint) WITH CHECK (...)`
- 不在策略表达式内使用 `OR` 分支，漏设 `app.tenant_id` 时按 fail-closed 语义读返回 0 行、越权写抛出 SQLSTATE `42501`。

### 2. 被封禁链接与回收站的互斥边界

- **禁止已封禁链接进入回收站**：沿用并强化 [ADR 0016](0016-link-states-and-takedown.md)——在没有独立 `takedown_records` 表之前，`links` 行本身即是违规证据、原因与归属租户的唯一事实来源；若允许封禁链接进入 30 天自动清理的回收站，要么销毁合规证据，要么让回收站永存僵尸行。因此对已封禁链接调用 `DELETE` 或 `DELETE /permanent` 一律返回 `403 {"error":"link is banned"}`。
- **数据库约束兜底**：在 `links` 上强制添加 `CONSTRAINT ck_links_not_both_banned_and_deleted CHECK (NOT (banned_at IS NOT NULL AND deleted_at IS NOT NULL))`。
- **先删后封竞态闭合**：若租户创建短链后在 `link.risk_scan` 执行前立刻将其软删进回收站，当后台 `BanIfURL` 或运维 `Ban` 命中该行时，在写入 `banned_at`/`ban_reason`/`ban_source` 的同时清零 `deleted_at = NULL` 并递增 `version`，把违规行强制拉回主列表只读封禁态留证；而当正常短链从回收站 `Restore` 恢复时，同事务经 `TxHook`（`LinkRestoredEvent` -> `RiskScanHook`）重新入队一次 URL 风控扫描，防止回收站静置期间落地页被篡改。

### 3. `title`、`created_by` 与乐观锁 `version`

- **`title`**：`TEXT NOT NULL DEFAULT ''`，允许空串，非空时经 `link.ValidateTitle` 去除首尾空白、禁止控制字符且 UTF-8 `<= 200` 字节（数据库 `CHECK` 兜底）；列表搜索 `q` 同步扩展为匹配 `code`、`url` 或 `title`。
- **`created_by`**：可空 `BIGINT`（无外键，符合 [ADR 0010](0010-app-level-referential-integrity.md)），仅登录会话创建（`ActorUser`）时记录 `user_id`，API Key 创建为 `NULL`；详情与列表经 `LEFT JOIN users u ON u.id = l.created_by` 返回创建者 ID、名称与邮箱摘要。
- **`version` CAS**：`links.version INT NOT NULL DEFAULT 1`，每次 `Update` / `Restore` / `Ban` / `Unban` 原子 `version = version + 1`。
  - `GET /api/v1/links/{code}` 同时在响应 JSON 返回 `version` 并输出响应头 `ETag: "v<N>"`；
  - `PATCH /api/v1/links/{code}` 接受可选字段 `expected_version`（必须为正整数，传错返回 `400`）；事务内锁行后先判 `ErrNotFound` -> `ErrBanned` -> 版本不一致则返回 `link.ErrVersionConflict`（HTTP `409 Conflict` `{"error":"link version conflict"}`），并在 `UPDATE ... WHERE` 再次叠加 CAS 条件防御。
  - 前端编辑提交必传 `expected_version`；命中 `409` 时在弹窗内引导一键拉取最新数据并可选择直接以新版本覆盖。

### 4. 软删、恢复、彻底删除与 30 天自动清理

- **保留全局 `UNIQUE (code)`**：短链留在回收站期间继续占用短码，避免恢复冲突与旧海报短码被他人重用串链。
- **路由与缓存 / 审计 / Webhook 分工**：
  - `DELETE /api/v1/links/{code}`：在锁住 `deleted_at IS NULL` 行后设为 `deleted_at = now()`（不加 `version` 门槛，视为明确丢弃），立即写 Redis 负缓存、不返还本月配额、记 `audit.ActionLinkDelete`（`metadata` 含 `"soft": true`）并触发 `LinkDeletedEvent` Webhook，**不再入队 `link.purge_stats`**。
  - `GET /api/v1/links?trashed=true`：独立查询已软删记录，固定按 `deleted_at DESC, id DESC` 游标分页（命中 `idx_links_tenant_deleted`），不支持再传 `status` 或按点击排序，支持按 `q` 搜索。
  - `POST /api/v1/links/{code}/restore`：锁住 `deleted_at IS NOT NULL` 行（封禁返回 `403`），清空 `deleted_at = NULL` 并 `version = version + 1`，按 `Servable` 同步回填正/负缓存，写 `audit.ActionLinkRestore` 并触发 `LinkRestoredEvent`（按开关重扫风控）。
  - `DELETE /api/v1/links/{code}/permanent`：仅允许彻底删除已在回收站（`deleted_at IS NOT NULL`）的短链（封禁返回 `403`），执行物理 `DELETE`、写 `audit.ActionLinkPurge`，并通过 `LinkPurgedEvent` 触发 `StatsPurgeHook` 异步分批清空四张统计表残留行。
  - 公开跳转 `pgredirect.GetByCode` 与异步点击汇总 `RecordClicks`（`lockLinks` 及 4 条写入语句的 `JOIN links`）全部加上 `deleted_at IS NULL` 条件；被移入回收站的短链执行 `PATCH` 或 `GET /r/{code}` 均返回 `404`。
- **索引重构与生命周期闭环**：
  - 原 `links` 上 5 个列表/状态部分索引全部重建为携带 `deleted_at IS NULL` 过滤条件；
  - 新增 `idx_links_tenant_deleted ON links (tenant_id, deleted_at DESC, id DESC) WHERE deleted_at IS NOT NULL` 与 `idx_links_deleted_at ON links (deleted_at) WHERE deleted_at IS NOT NULL`；
  - `worker` 新增 `links.cleanup_trashed` 周期任务，复用 `worker.retention.long`（默认 `720h` / 30 天）在事务内用 `FOR UPDATE SKIP LOCKED` 分批物理删除超时回收站行（`LIMIT 500`）并同事务入队 `link.purge_stats`。

---

## 不做什么

1. **不为无 `tenant_id` 的三张高频统计分区表强加冗余 `tenant_id` 列**：`link_dimension_daily`、`link_visitors_daily` 与 `link_clicks_hourly` 本身只有 `link_id`（见 [ADR 0038](0038-click-analytics-v2-dimensions-hourly-and-bot-filtering.md)），所有读取均在 `links` RLS 校验通过后按 `link_id` 访问；强行加列会放大高频聚合写入体积并违背按需建模原则，明确接受本边界。
2. **不新增 `link.restored` Webhook 订阅事件枚举**：维持既有 5 类订阅事件（`link.created`/`updated`/`deleted`/`banned`/`unbanned`），避免破坏已有订阅过滤与文档契约。
3. **不开放 `expected_version` 强制必填拒绝外部旧客户端**：`expected_version` 缺失时保持最后写入生效，保障外部 API Key 集成真兼容；同仓前端与冒烟脚本则统一必传。
4. **不在本闭环做多对多标签、路由 `React.lazy` 拆包与 Playwright**：留给后续独立的 **闭环 A3-2** 完成，保持本次变更垂直可控。

---

## 怎么验证

1. **迁移与 RLS 实证**：`make test-db` 验证迁移 `024` `up -> down -> up` 可逆；`rls_test.go` 验证 `tenants`、`link_clicks_daily` 与原有 7 张受保护表共 9 张表的正反隔离与 fail-closed，以及重构后的部分索引在 `EXPLAIN (ANALYZE, BUFFERS)` 下全部命中索引不退化全表扫。
2. **存储与并发测试（`internal/postgres`）**：覆盖 `title` / `created_by`、乐观锁 `ErrVersionConflict`、`Delete` 软删不清统计 + `RecordClicks` 跳过软删行、`Restore` 恢复与重入队 `link.risk_scan`、`PermanentDelete` 仅删回收站行与触发 `link.purge_stats`、`Ban` / `BanIfURL` 将回收站行拉回封禁态及数据库 `CHECK` 互斥拒绝、`CleanupTrashedLinks` 分批清理与 `EXPLAIN (ANALYZE, BUFFERS)` 验证 `idx_links_tenant_deleted`。
3. **HTTP / 缓存 / 指标 / 前端 / 冒烟**：`make web-check` 覆盖 `LinksPage` 标题、回收站切换（`?trashed=1`）、409 冲突拉新对比、乐观更新与回滚；`make selfcheck` 跑通完整 `verify`、`test-integration` 与 `scripts/smoke.sh` 新增的协同编辑/回收站冒烟段。

---

## 后果

1. 团队成员在同一短链上并发修改不再静默互相覆盖，误删短链可在 30 天内无损恢复历史统计且保留原有短码。
2. 封禁取证链路闭合：租户既无法把被封禁链接推进回收站逃避留证，也无法靠“秒建秒软删”绕过异步风控。
3. 本闭环完成后，紧接的 **闭环 A3-2** 将在零迁移冲突的前提下叠加 `tags` / `link_tags`、路由 `React.lazy` 拆包与 Playwright 真实浏览器 E2E。
