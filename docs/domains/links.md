<!-- last-reviewed: 2026-12-02 -->

# 短链、标签、检索与跳转缓存域

本域覆盖短链全生命周期：公开跳转 `/r/{code}`、Redis 读缓存、短链 CRUD、月创建配额、状态机与封禁下架、团队协作乐观锁、30 天回收站、多对多标签与双路检索。HTTP 请求/响应字段与错误码以 [api/openapi.yaml](../../api/openapi.yaml) 为准，表结构与索引以 [migrations/](../../migrations) 为准。

- 关联核心 ADR：[ADR 0003](../adr/0003-http-api-contract-error-model-and-idempotency.md)（命名空间与写幂等）、[ADR 0004](../adr/0004-random-short-codes.md)（随机短码）、[ADR 0005](../adr/0005-app-level-referential-integrity.md)（无外键）、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)（RLS）、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)（Redis 缓存）

## 1. 公开跳转与两级缓存（L1 近端 + L2 Redis，`redirector` + `link/linkcache`）

- **不可变命名空间与低分配 302 响应**：短码为 8 位大小写敏感 Base62 随机码（`link.GenerateCode` / `link.ValidCode`），公开跳转固定在 `GET /r/{code}`（同配 `HEAD`，但不记点击）。常规已校验的纯 ASCII `http/https` 绝对目标地址直写 `Location` 与 `302 Found` 响应头，省略 `http.Redirect` 内部的 `url.Parse`、HTML 转义与 81 字节冗余响应体；含非 ASCII 字符的地址自动回退 `http.Redirect` 保留百分号转义。
- **不可跳转态统一 404**：不存在、已过期（`expires_at <= now()`）、已停用（`disabled_at IS NOT NULL`）、已封禁（`banned_at IS NOT NULL`）或已软删（`deleted_at IS NOT NULL`）在公开跳转一律返回 `404`，不透漏具体状态差异；对显式偏好 `Accept: text/html` 的浏览器导航返回自包含纸墨 404 页面（`Vary: Accept`、`Cache-Control: no-store`、严格零脚本 CSP），其他客户端继续返回 `LINK_NOT_FOUND` JSON。
- **L1 近端 + L2 Redis 两级读缓存协议**（L2 键 `ori:link:<code>`，存储精简 `link.Link` JSON；计数与 `tags` 经 `json:"-"` 隔离在缓存外）：
  - **L1 进程内近端缓存（`redirector.local_cache`）**：基于 `otter/v2`（默认 `max_entries=32768`，约 `8~12 MiB`；正缓存上限 `30s` 且不超过剩余寿命，负缓存上限 `10s`，均带 10% 抖动），直接缓存只读 `*link.Link` 实现热命中零网络 RTT、零 JSON 反序列化与零分配（`0 B/op`）。仅在 `REDIS_URL` 非空且单连接 `ori:link:inv` Pub/Sub 订阅健康确认（`ori_cache_l1_active = 1`）时启用；管理写在同一 Pipeline 附带 `PUBLISH` 毫秒级失效，64 分片无锁 `invSeq` 写后双检阻止在途旧 L2 快照脏回填，断连或重连瞬间自动清空并旁路退化回 L2，可一键 `enabled: false` 关闭。
  - **L2 TTL 与兜底**：正缓存 TTL 为 `min(5m, 剩余寿命)`（10% 随机抖动）；负缓存写 JSON `null`，TTL `1m`（10% 抖动）。L1/L2 命中正缓存时均二次校验 `Servable(now)`。
  - **并发写防覆盖与键规则收口**：查找回源写 L2 使用 `SET NX`；管理写（`Create` / `Update` / `Delete` / `Restore` / `Ban` / `Unban` / `BulkAction`）在数据库提交后使用 `context.WithoutCancel` + `1s` 超时通过单次 Pipeline 执行无条件 `SET` 并同步广播 `ori:link:inv`；演示重置等批量清缓存场景统一调用 `linkcache.DeleteCodes` 清理键并广播失效（不写负缓存），严禁跨包硬编码 `ori:link:` 前缀。
  - **读路径舱壁、热路径指标与 fail-open**：回源使用 `singleflight` 合并（独立 `context.WithoutCancel` + `cache.fetch_timeout` 默认 `1s`）；普通未命中与 Redis 故障 `fallback` 各受独立并发舱壁保护（`redirector.cache_miss_concurrency` 默认 `8`，`fallbackConcurrency = 8`），满载直接返回 `503`。热命中路径按 `noop.TracerProvider` / `span.IsRecording()` 零分配跳过空 OTel Span，并在首次命中时通过 `sync.Once` 懒绑定 Prometheus Counter/Observer（避免提前创建零值时间序列）。Redis 读/写失败不阻断 `Update`/`Delete`/`Create`（最长陈旧窗受 `5m` 正缓存兜底），但 `Ban`/`Unban` 遇写缓存失败返回 `cache.ErrNotUpdated` 提醒重跑。

## 2. 创建配额、状态机与生命周期

- **UTC 自然月配额**：`tenants.link_quota`（默认 `1000`）计每个 UTC 自然月内的**创建成功动作**；在 `Create` 事务内原子锁 `tenants` 行并按 `link_usage_month < date_trunc('month', now() AT TIME ZONE 'UTC')::date` 懒重置后加 1。过期、停用、封禁、软删或彻底删除均**不返还本月配额**。配额满返回 `403 LINK_QUOTA_EXCEEDED`。
- **四态优先级与互斥边界**：
  - 派生状态优先级严格为 **`banned > disabled > expired > active`**；停用（`disabled_at`）与过期（`expires_at`）互不覆盖，解封（`unban`）后仍保留停用/过期事实。
  - **封禁与回收站严格互斥**：数据库 `ck_links_not_both_banned_and_deleted` 禁止同时非空；已封禁链接对租户只读（`PATCH` / `DELETE` / `POST /restore` / `DELETE /permanent` 一律返回 `403 LINK_BANNED`）；若 `Ban` / `BanIfURL`（含异步风控）命中已软删行，会清零 `deleted_at = NULL`、递增 `version` 并拉回主列表只读封禁态留证。
- **短链协作、标题自动抓取、乐观锁与软删回收站**：
  - `links` 含可选 `title`（`<= 200` 字节，无控制字符）、可空 `created_by`（仅浏览器会话创建记录 `users.id`，API Key 为 `NULL`）、`unique_visitors`（由点击写入链路原子累加的非爬虫去重访客之和）与 `version`（`Create` 为 `1`，`Update`/`Restore`/`Ban`/`Unban` 原子 `+1`）。
  - `POST /api/v1/links/fetch-title`（`PermLinksWrite`，限流保护）经纯技术底座 [internal/platform/webmeta/](../../internal/platform/webmeta)（复用 `safehttp` 防 SSRF，超时 `2500ms`、最多 `3` 跳、流式读取上限 `64 KiB` 或至 `</head>`）提取 `og:title > twitter:title > <title>`；URL 语法非法返回 `400`，目标站不可达、超时、非 HTML 或被 SSRF 拦截时温和降级返回 `200 {"title": ""}` 确保创链不被阻断。前端 `LinkFormDialog` 在输入合法 URL 时防抖自动抓取（使用 `AbortController` 取消过时请求，不覆盖用户手动输入，并提供手动重新抓取按钮）；`QuickShortenBar` 保留 `Idempotency-Key` 防重提交保护（`useDraftIdempotencyKey`）且不触发自动抓取保持零额外延迟。
  - `GET /api/v1/links/{code}` 返回 `ETag: "v<N>"`；`PATCH` 使用 `json.RawMessage` 区分未传与显式 `null`，支持可选 `expected_version`（缺失时为外部 API Key 保留最后写入生效；不匹配返回 `409 LINK_VERSION_CONFLICT`）；仅当 `url` 真实变化时入队 `link.risk_scan` 并在审计写 `previous_url`。前端 `LinkCard` 在开启统计或具备 `audit:read` 权限时均提供详情入口（关闭统计且有 `audit:read` 时自动直达 `/links/{code}?tab=history`）。
  - **保留全库 `UNIQUE (code)`**：软删不释放短码，防止恢复冲突或旧地址串链。`DELETE /api/v1/links/{code}` 写 `deleted_at = now()`（保留 `link_tags` 与统计、写负缓存、触发 `link.deleted` Webhook）；`POST /restore` 清空 `deleted_at`、回填缓存并重入队 `link.risk_scan`；`DELETE /permanent` 与 `worker` `links.cleanup_trashed`（复用 `worker.retention.long` 默认 `30d`）物理删除主行、同事务清理 `link_tags` 并经 `TxHook` 入队 `link.purge_stats` 异步清理统计表。

## 3. 多对多标签（`tags` + `link_tags`）

- **约束与配额**：`tags` 同租户大小写不敏感唯一（`uq_tags_tenant_lower_name`），名长 `1..50` UTF-8 字节，配色 7 选 1（`slate`/`yellow`/`mint`/`peach`/`sky`/`rose`/`violet`）；每租户上限 `100` 个标签（`CreateTag` 锁 `tenants` 父行防并发超限），每条短链最多绑定 `10` 个标签。模块由 `linkapi.NewTagsModule` 挂载（同时支持会话 Cookie 与 API Key）。
- **并发防孤儿行锁序**：应用层无外键，绑标签（`syncLinkTagsTx`）前必须将去重后的 `tag_ids` 按 `id ASC` 排序并执行 `SELECT ... FROM tags WHERE tenant_id = $1 AND id = ANY($2) ORDER BY id FOR SHARE`，与 `DeleteTag` 的 `FOR UPDATE` 互斥；任何越权或不存在的 `tag_id` 返回 `400 INVALID_TAG_IDS` 并回滚。
- **筛选与零 N+1**：列表支持 `tag_id`（最多 10 个）与 `tag_mode=all|any`（交集走 `GROUP BY link_id HAVING COUNT(*) = $M`，并集走 `EXISTS`）；所有列表/详情/恢复都在同一事务内按 `WHERE lt.tenant_id = $1 AND lt.link_id = ANY($2)` 一次批量回填标签。

## 4. 列表排序、回收站分页与双路检索

- **主列表 vs 回收站**：`trashed=true` 仅按 `deleted_at DESC, id DESC` 游标翻页（不支持 `status` 与点击排序，命中 `idx_links_tenant_deleted`）；活跃列表支持 `status=active|expired|disabled|banned` 筛选（其中 `status=expired` 命中覆盖 `expires_at` 的部分索引 `idx_links_tenant_expiring (tenant_id, id DESC, expires_at)`，防止租户存在大量未来到期活跃链时退化全表扫描）与 `sort=id|clicks|clicks_today|unique_visitors`（`clicks_today` 与 `unique_visitors` 在 `FEATURE_ANALYTICS=false` 时均返回 `400 ANALYTICS_DISABLED`；`clicks_today` 以两段式有序索引扫描替代全表 `LEFT JOIN`，`unique_visitors` 命中部分索引 `idx_links_tenant_uv_id` 做 Keyset 分页；开启统计时 CSV 导出同步包含 `unique_visitors` 列）。
- **双路搜索（精确短码 + `pg_trgm` GIN）**：
  - 首屏（`cursor == nil`）且 `q` 符合 8 位 Base62（`link.ValidCode`）时，优先在同一事务内精确查 `l.code = $2` 直击 `links_code_key`；命中 1 条直接返回，未命中则回落模糊查询（避免漏召回 8 字母英文词）。
  - 模糊检索使用单表达式 GIN 索引 `idx_links_search_trgm`（`code || ' ' || url || ' ' || title`）并叠加精确三列 `ILIKE` 复核防跨列误匹配；因 PG 17 `ori_tenant` RLS 下 `||` / `~~*` 非 `LEAKPROOF` 阻止直推 GIN，迁移 `027` 提供窄只读、无 `tenant_id` 入参、默认拒绝的 `SECURITY DEFINER` 探针 `ori_search_link_ids`（最多返回 `1000` 条候选 ID，超限回退外层租户索引截断）。

## 5. 批量操作、流式 CSV 导出与异步批量导入（闭环 C3）

- **单事务批量操作（`POST /api/v1/links/bulk`）**：支持对单次最多 `100` 个短码执行 `enable`、`disable`、`delete`、`restore`、`permanent_delete`、`add_tags`、`remove_tags`，返回逐条部分成功摘要（`succeeded_codes` + `failed[]`），对合规成功项递增 `version`、沿用 `link.update` / `link.delete` / `link.restore` / `link.permanent_delete` 审计（`metadata` 标明 `"bulk": true`）、按需入队 `link.risk_scan` / `link.purge_stats` 并触发同步覆盖缓存，遇到已封禁（`LINK_BANNED`）或状态不匹配行记录失败而不回滚其余合法项。
- **流式导出（`GET /api/v1/links/export`）**：按活跃/回收站状态、标签组合与搜索筛选使用 Keyset 游标分批读取（禁用 `OFFSET`），经 [internal/platform/csvx/](../../internal/platform/csvx) 通过 `io.Pipe` 边查边写，响应客户端断连取消 DB 查询，并对 `=`、`+`、`-`、`@` 等公式触发前缀执行 CSV 注入转义；挂载 `StreamRouteProvider` 豁免全局 `5s` 短超时。
- **异步 CSV 批量导入（`/api/v1/link-imports*`，`internal/bulkimport`）**：因 `GET /api/v1/links/imports/{id}` 与 `GET /api/v1/links/{code}/stats` 在 Go `net/http.ServeMux` 中存在路径模式冲突，导入集合独立挂载于 `/api/v1/link-imports`（支持 `Idempotency-Key`）。上传 `text/csv`（上限 `2 MiB` / `5000` 行）后同事务写入 `import_jobs`（开 RLS）与 `jobs`（`link.bulk_import`）即返 `202`；后台 `worker` 以每块 `200` 行通过 `unnest` 单往返批量落库（规避 PG RLS `SQLSTATE 0A000` 对直接 `COPY` 的禁用并实证优于 `TEMP TABLE`），支持错误明细查询与 `/errors.csv` 下载修正导回；控制台前端集成 `@tanstack/react-virtual`（`useWindowVirtualizer`）大列表虚拟滚动、邮票即选框（支持 `Shift` 连选与居中悬浮批量操作岛）、页头 `[⋯]` 更多菜单收口导入/导出及可逆操作 Toast 撤销。

## 6. 关键源码与不可踩的坑

- 领域校验、短码与状态机：[internal/link/link.go](../../internal/link/link.go)、[internal/link/code.go](../../internal/link/code.go)、[internal/link/tag.go](../../internal/link/tag.go)
- 存储、缓存、HTTP 模块与批量导入：[internal/link/linkpg/store.go](../../internal/link/linkpg/store.go)、[internal/link/linkpg/admin.go](../../internal/link/linkpg/admin.go)、[internal/link/linkpg/tags.go](../../internal/link/linkpg/tags.go)、[internal/link/linkcache/store.go](../../internal/link/linkcache/store.go)、[internal/link/linkapi/module.go](../../internal/link/linkapi/module.go)、[internal/link/linkapi/fetch_title.go](../../internal/link/linkapi/fetch_title.go)、[internal/link/linkapi/bulk.go](../../internal/link/linkapi/bulk.go)、[internal/link/linkapi/export.go](../../internal/link/linkapi/export.go)、[internal/platform/webmeta/](../../internal/platform/webmeta)、[internal/bulkimport/](../../internal/bulkimport)
- 常见雷区：
  - 不要把 `tags` 或点击计数放进公开跳转缓存，否则改标签/高频点击会制造大量 Redis 失效风暴；
  - `links.clicks` 与 `links.unique_visitors` 因承载管理列表单表 Keyset 排序部分索引（`idx_links_tenant_clicks`、`idx_links_tenant_uv_id`），点击更新在 `links` 上并不走 HOT Update（实测 `0%`，为换取管理端 `0.3ms` 单表游标翻页的有意取舍）；`links.last_clicked_at` 仍严禁建索引避免额外写放大，`tenants.link_usage` 严禁建索引以保护创链配额更新的真实 HOT Update；
  - 绑标签改锁序或删 `FOR SHARE` 会立即制造 `link_tags` 孤儿行或并发死锁。
