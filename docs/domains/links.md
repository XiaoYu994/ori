<!-- last-reviewed: 2026-12-10 -->

# 短链、标签、自定义域名与跳转缓存域

本域负责短链从创建、跳转、多域名绑定、分类检索到回收清理的全生命周期。HTTP 字段与错误码以 [api/openapi.yaml](../../api/openapi.yaml) 为唯一契约源，表结构与索引以 [migrations/](../../migrations) 为准。

- 关联决策：[ADR 0003](../adr/0003-http-api-contract-error-model-and-idempotency.md)（路由命名与幂等）、[ADR 0004](../adr/0004-random-short-codes.md)（随机短码）、[ADR 0005](../adr/0005-app-level-referential-integrity.md)（应用层参照完整性）、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)（RLS 租户隔离）、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)（两级读缓存）

---

## 1. 公开跳转与多域名路由（`redirector`）

### 路由与响应规则

- **随机短码与自定义短码**：默认生成 8 位大小写敏感 Base62 随机短码（`link.GenerateCode`）；创建时也可指定 `3..64` 位自定义短码（`link.ValidSlug`：首尾 Base62、中间允许 `-`/`_`，拦截 `r`/`api`/`healthz`/`login` 等保留路径并与 `ck_links_code_slug_format` 对齐，冲突返回 `409 LINK_CODE_CONFLICT`）。
- **按 `Host` 分流**：
  - **平台默认域名**（`redirector.public_hosts` / `PUBLIC_HOSTS`）：仅响应 `GET|HEAD /r/{code}`。
  - **已验证自定义品牌域名**（`domains.status = 'verified'`）：同时支持根路径 `GET|HEAD /{slug}` 与 `/r/{slug}`；未验证或未知域名一律返回 `404`，防止 Host Header 注入。
- **低开销 `302` 与 `HEAD` 语义**：`HEAD` 请求只做校验与返回响应头，不记点击。纯 ASCII `http/https` 目标地址直写 `Location` 与 `302 Found` 头（跳过 `http.Redirect` 的 URL 解析与冗余 HTML 响应体）；含非 ASCII 字符的地址回退标准 `http.Redirect` 保留百分号转义。
- **不可跳转态统一 `404`**：不存在、域名未验证、已过期、已停用、已封禁或已进回收站的短链，在公开跳转面一律返回 `404`，不对外暴露具体内部状态。浏览器导航（显式 `Accept: text/html`）返回零脚本 CSP 静态 `404` 页面（带 `Vary: Accept` 与 `Cache-Control: no-store`），其他客户端返回 `LINK_NOT_FOUND` JSON。
- **网关按需 TLS 签发校验（`/internal/tls-ask`）**：仅挂载于 `redirector` 独立运维端口（`OPS_ADDR`，公网严禁暴露），供 Caddy `on_demand_tls` 查询：默认域名或已验证自定义域名返回 `200`，未验证/不存在返回 `403`，非法主机名返回 `400`。

---

## 2. 两级跳转读缓存（L1 近端 + L2 Redis，`link/linkcache`）

### 读取链路与缓存分层

```txt
跳转请求 -> [自定义域先验域名状态] -> L1 进程内 otter (零 RTT / 默认域命中零分配) -> L2 Redis -> singleflight + 舱壁 -> PostgreSQL
```

| 层级 | 存储形态与键规则 | TTL（均带 10% 随机抖动） | 启用与降级条件 |
| --- | --- | --- | --- |
| **L1 近端缓存** | `otter/v2`（默认 `max_entries=32768`，约 `8~12 MiB`），直接存只读 `*link.Link` 与域名验证态 | 正缓存 `min(30s, 剩余寿命)`<br>负缓存 `10s` | 仅在 `REDIS_URL` 非空且 `ori:link:inv` Pub/Sub 订阅健康（`ori_cache_l1_active = 1`）时启用；断连或重连瞬间自动清空并旁路至 L2，支持 `enabled: false` 关闭 |
| **L2 集中缓存** | 短链键 `ori:v2:link:<host>:<code>`（默认域 `<host>` 用 `_` 占位）<br>域名键 `ori:v2:domain:verified:<host>`（`"1"` / `"0"`） | 正缓存 `min(5m, 剩余寿命)`<br>负缓存 `1m`（JSON `null`） | `REDIS_URL` 为空时整体不启用；Redis 瞬态故障时走独立 `fallback` 舱壁回源 PG |

- **缓存载荷瘦身与二次校验**：点击计数与 `tags` 通过 `json:"-"` 排除在缓存外，避免高频点击或改标签引发缓存失效风暴。L1/L2 命中正缓存后均二次校验 `Servable(now)`；自定义域名跳转在查短链前先经 `IsVerifiedDomain` 校验（L1 命中零 RTT）。

### 实现与防坑约束

- **回源写 vs 管理写防覆盖**：读未命中回源写 L2 使用 `SET NX`；管理端写操作在 DB 提交后，用 `context.WithoutCancel` + `1s` 超时经单次 Pipeline 无条件 `SET` 覆盖 L2，并同步 `PUBLISH ori:link:inv`（载荷为 `code`、`host/code` 或 `domain:<host>`）。
- **64 分片 `invSeq` 防在途旧快照脏回填 L1**：`singleflight` leader 在回源读库前采样分片序列号并随结果返回给等待者双检，拦截并发变更期间的陈旧快照写入 L1；域名级失效仅递增 `invShard(host)` 并驱逐该域名验证态，不清空全量 32k 短链缓存。
- **缓存键收口与防脏键污染**：归属已软删或非 `verified` 自定义域名（`DomainHost == ""` 或 `Cacheable == false`）的链接跳过写缓存；仅 `verified` 域在验证失效、删除或组织解散时**先置 `domain:verified="0"` 并广播 `domain:<host>`，再批删关联短链缓存**，批量删键统一走 `linkcache.DeleteTargets`。
- **并发舱壁、热路径零分配与容错边界**：回源经 `singleflight` 合并（`cache.fetch_timeout` 默认 `1s`），普通未命中与 Redis 故障 `fallback` 各受独立舱壁保护（默认并发均为 `8`，满载直接返 `503`）。热命中在未采样时跳过空 OTel Span 并经 `sync.Once` 懒绑定 Prometheus 指标。常规写操作遇 Redis 失败不阻断主流程（由 `5m` TTL 兜底），唯独 `Ban`/`Unban` 写缓存失败返回 `cache.ErrNotUpdated` 提示重跑。

---

## 3. 创建配额、状态机与生命周期

### 核心业务规则

- **UTC 自然月创建配额（删除不返还）**：
  - `tenants.link_quota`（默认 `1000`，收口于 `tenant.DefaultEntitlements().MonthlyLinkQuota`）统计每个 UTC 自然月内的**创建成功次数**，超限返 `403 LINK_QUOTA_EXCEEDED`；过期、停用、封禁、软删或彻底删除均不退回配额。
  - 单条创建（`ReserveOne`）与 CSV 批量导入（`LockSnapshot` + `ConsumeBatch`）统一经 `pgtx.LinkQuotaAllocator` 按 `link_usage_month` 跨月懒重置，并校验 `tenants.deleted_at IS NULL`。
- **四态优先级与封禁互斥**：
  - 派生状态优先级严格为：**`banned` > `disabled` > `expired` > `active`**。停用（`disabled_at`）与过期（`expires_at`）独立存储、互不覆盖，解封后仍保留原停用/过期状态。
  - **封禁与回收站严格互斥**（`ck_links_not_both_banned_and_deleted`）：已封禁链接对租户完全只读（`PATCH` / `DELETE` / `POST /restore` / `DELETE /permanent` 一律返 `403 LINK_BANNED`）；若平台 `Ban` / `BanIfURL`（含异步风控）命中回收站中的软删链接，会自动清零 `deleted_at`、递增 `version` 并拉回主列表只读封禁态留证。
- **协作字段、乐观锁与自动抓标题**：
  - `links` 维护可选 `title`（`<= 200` 字节无控制字符）、`created_by`（会话创建记 `users.id`，API Key 为 `NULL`）、`unique_visitors` 与乐观锁 `version`（创建为 `1`，每次状态/内容变更原子 `+1`）。
  - `GET /api/v1/links/{code}` 返回 `ETag: "v<N>"`；`PATCH` 经 `httpx.PatchField[T]` 区分“未传 / 显式 `null` / 新值”，传 `expected_version` 不匹配时返 `409 LINK_VERSION_CONFLICT`（未传则保留最后写入生效）；仅当 `url` 真实变化时重入队 `link.risk_scan` 并在审计记 `previous_url`。
  - `POST /api/v1/links/fetch-title`（`PermLinksWrite` + 限流）经 [internal/platform/webmeta/](../../internal/platform/webmeta)（复用 `safehttp` 防 SSRF，`2500ms` 超时、最多 `3` 跳、流式读上限 `64 KiB` 或至 `</head>`）按 `og:title > twitter:title > <title>` 提取标题；URL 语法非法返 `400`，目标不可达或被拦截时温和降级返 `200 {"title": ""}`，不阻断建链。
- **30 天软删回收站**：
  - `DELETE /api/v1/links/{code}` 写 `deleted_at = now()`（**软删不释放短码**，保留 `link_tags` 与历史统计、写负缓存、触发 `link.deleted` Webhook）。
  - `POST /restore` 清空 `deleted_at`、回填缓存并重入队 `link.risk_scan`。
  - `DELETE /permanent` 与后台 `links.cleanup_trashed`（默认保留 `30d`）物理删除主行与 `link_tags`，并经 `TxHook` 入队 `link.purge_stats` 异步清理统计表。

### 实现与防坑约束

- **按域名唯一与跨域名消歧**：全库受 `(COALESCE(domain_id, 0), code)` 唯一索引 `uq_links_domain_code` 约束。未传 `?domain_id=` 时仅在同生命周期集合（活跃 vs 回收站）内做消歧，避免回收站历史短码与活跃短码互相误触发 `409 LINK_CODE_AMBIGUOUS`。
- **RLS 下的双索引分工（防全表扫描）**：非 RLS 跨租户点查（`redirector` 与运维 `Ban`/`Unban`）使用 `COALESCE(l.domain_id, 0)` 命中 `uq_links_domain_code`；但 PG 17 在 `ori_tenant` RLS 下将 `CoalesceExpr` 视作非 `LEAKPROOF`，因此租户内按 `code` 点查、加锁与 `BulkAction` 依赖普通复合索引 `idx_links_tenant_code (tenant_id, code)` 实现 `O(log N)` 检索。
- **关联域名的写操作锁序**：租户内 `PATCH`、`POST /restore`、`BulkAction(restore|enable)` 按 **`domains FOR SHARE -> links FOR UPDATE`** 核验域名有效；运维 `Unban` 按 **`tenants FOR SHARE -> domains FOR SHARE -> links FOR UPDATE`** 同步拒绝已软删组织与失效域名。

---

## 4. 自定义品牌域名与 DNS 验证（`domains`）

### 绑定、异步核验与下线

- **准入、防抢注与配额**：`domains` 受 `ori_tenant` RLS 隔离，通过双部分唯一索引隔离跨租户抢注：
  - `uq_domains_verified_host (host) WHERE status = 'verified' AND deleted_at IS NULL`：全局只允许一个租户持有已验证域名，未验证记录不会阻断合法域名持有人通过 DNS TXT 验证接管；
  - `uq_domains_tenant_active_host (tenant_id, host) WHERE deleted_at IS NULL`：同一租户不可重复添加同一域名，软删即释放。
  - 域名上限收窄至 `241` 字节（预留 `_ori-verify.` DNS 前缀）；单组织最多 `10` 个活跃域名（`tenant.DefaultEntitlements().MaxDomains`），禁止平台保留域、IP 与泛域名，仅开放给 `owner`/`admin` 浏览器会话。
- **DNS TXT 异步核验（`domain.verify`）**：创建域名生成 `ori-verify=...` 令牌并同事务入队核验；`POST /api/v1/domains/{id}/verify` 刷新 `updated_at` 并以 `dedup_key = NULL` 入队（避免被在途/退避旧任务静默吞掉）。`worker` 以 `5s` 超时查 `_ori-verify.<host>` TXT：
  - 匹配成功：核验无跨租户已验证冲突后置 `verified`（遇 `uq_domains_verified_host` 冲突则优雅转 `failed` 且不驱逐他租户缓存），写域缓存并推送 SSE `domain.verified`；
  - 重试耗尽失败：按 `updated_at` 条件回写脱敏 `last_error` 并置 `failed`（旧退避任务不得覆盖更新后的验证态）；仅 `verified -> failed` 转换时失效关联短链缓存并推送 `domain.verify_failed`。
- **删除与级联进回收站**：域名下存在活跃短链时，普通 `DELETE /api/v1/domains/{id}` 返回 `409 DOMAIN_IN_USE`；传 `?force=true` 则同事务软删域名并将活跃短链移入 30 天回收站。仅删除前为 `verified` 的域名在提交后调 `linkcache.InvalidateDomain` 驱逐缓存，非 `verified` 域不触发缓存失效。

### 实现与防坑约束

- **防超限与防死锁锁序**：创建域名须锁 `tenants` 父行防并发超配额；强制删除域名与租户级批量清理 SQL 必须统一按 **`domains (id ASC) -> links (id ASC) FOR UPDATE`** 升序加锁，杜绝 AB-BA 死锁。
- **防已删域名回显污染**：`links` 联查 `domains`（`domainJoin`）必须附带 `AND dm.deleted_at IS NULL`，防止软删域名回显或污染缓存键。

---

## 5. 多对多标签（`tags` + `link_tags`）

- **约束与配额**：同租户标签名大小写不敏感唯一（`uq_tags_tenant_lower_name`），长度 `1..50` UTF-8 字节，配色固定 7 选 1（`slate`/`yellow`/`mint`/`peach`/`sky`/`rose`/`violet`）。每租户上限 `100` 个标签，单条短链最多绑定 `10` 个标签；由 `linkapi.NewTagsModule` 挂载（同时支持会话与 API Key）。
- **交并集筛选与零 N+1 回填**：列表支持 `tag_id`（最多 10 个）与 `tag_mode=all|any`（交集走 `GROUP BY link_id HAVING COUNT(*) = $M`，并集走 `EXISTS`）；所有列表与详情在同一事务内按 `WHERE lt.tenant_id = $1 AND lt.link_id = ANY($2)` 单次批量回填标签。
- **实现约束（无外键防孤儿行锁序）**：创建标签须锁活跃 `tenants` 父行（`AND deleted_at IS NULL`）防并发超限；绑标签（`syncLinkTagsTx`）前必须将去重后的 `tag_ids` 按 **`id ASC` 排序并执行 `FOR SHARE`**，与 `DeleteTag` 的 `FOR UPDATE` 互斥；任何越权或不存在的 `tag_id` 返回 `400 INVALID_TAG_IDS` 并回滚。

---

## 6. 列表筛选、排序与模糊检索

- **主列表 vs 回收站分页**：
  - 统一支持 `?domain_id=` 按默认域（`0`）或指定自定义域筛选（同样覆盖 CSV 导出与批量操作）。
  - **回收站（`trashed=true`）**：仅按 `deleted_at DESC, id DESC` 游标翻页（命中 `idx_links_tenant_deleted`），不支持 `status` 与点击排序。
  - **活跃列表**：支持 `status=active|expired|disabled|banned` 筛选与 `sort=id|clicks|clicks_today|unique_visitors` Keyset 游标分页（当 `FEATURE_ANALYTICS=false` 时按点击或 UV 排序返回 `400 ANALYTICS_DISABLED`）。
- **`pg_trgm` 三列统一检索**：搜索词同时匹配 `code`、`url`、`title`（单表达式 GIN 索引 `idx_links_search_trgm` 配合三列 `ILIKE` 复核防跨列拼接误命中；刻意不做精确短码短路，避免漏掉 URL 或标题中含同名短码的其他链接）。
- **实现与索引约束**：
  - **RLS 下的 GIN 检索探针**：因 PG 17 RLS 下 `||` 与 `~~*` 非 `LEAKPROOF` 阻止直推 GIN 索引，搜索通过窄只读、无 `tenant_id` 入参的 `SECURITY DEFINER` 函数 `ori_search_link_ids` 提取最多 `1000` 条候选 ID，超限自动回退外层租户索引截断。
  - **状态与今日点击防退化**：`status=expired` 命中覆盖部分索引 `idx_links_tenant_expiring (tenant_id, id DESC, expires_at)`；`clicks_today` 采用两段式有序索引扫描替代全表 `LEFT JOIN`。
  - **HOT Update 索引红线**：`links.clicks` 与 `links.unique_visitors` 为支撑管理端 `0.3ms` Keyset 翻页建有部分索引（有意接受点击更新 `0%` HOT Update）；但 **`links.last_clicked_at` 与 `tenants.link_usage` 严禁建索引**，防写放大并保护创链配额更新的 HOT Update。

---

## 7. 批量操作与 CSV 导入导出

- **单事务批量操作（`POST /api/v1/links/bulk`）**：
  - 单次最多处理 `100` 个短码，支持 `enable`、`disable`、`delete`、`restore`、`permanent_delete`、`add_tags`、`remove_tags`（可选 `domain_id` 消歧）。
  - 采用**部分成功语义**（返回 `succeeded_codes` + `failed[]`）：遇 `LINK_BANNED` 或状态不匹配仅记入 `failed` 不回滚其余合法项；成功项递增 `version`、记审计（`metadata` 标 `"bulk": true`）、按需入队 `link.risk_scan` / `link.purge_stats` 并同步刷缓存。
- **流式 CSV 导出（`GET /api/v1/links/export`）**：复用列表筛选条件按 Keyset 游标分批读取（禁 `OFFSET`），经 [internal/platform/csvx/](../../internal/platform/csvx) 的 `io.Pipe` 边查边写（开启统计时包含 `domain_host` 与 `unique_visitors` 列）；挂载 `StreamRouteProvider` 豁免全局 `5s` 短超时，响应客户端断连取消 DB 查询，并对 `=`、`+`、`-`、`@` 等公式前缀执行 CSV 注入转义。
- **异步 CSV 批量导入（`/api/v1/link-imports*`）**：
  - **独立路由挂载**：为避开 Go `net/http.ServeMux` 中 `/api/v1/links/imports/{id}` 与 `/api/v1/links/{code}/stats` 的路径模式冲突，独立挂载于 `/api/v1/link-imports`（支持 `Idempotency-Key`）。
  - **分块 `unnest` 落库**：上传 `text/csv`（上限 `2 MiB` / `5000` 行）同事务写入 `import_jobs`（开 RLS）与 `jobs`（`link.bulk_import`）即返 `202`；`worker` 按每块 `200` 行用 `unnest` 单往返落库（绕开 PG RLS `SQLSTATE 0A000` 对直接 `COPY` 的禁用，固定写默认域名并 `ON CONFLICT (COALESCE(domain_id, 0), code) DO NOTHING`）且按批触发 `link.BulkCreatedEvent`，支持错误明细查询与 `/errors.csv` 下载。

---

## 8. 核心源码地图

- **领域模型与校验**：[internal/link/link.go](../../internal/link/link.go)、[internal/link/code.go](../../internal/link/code.go)、[internal/link/domain.go](../../internal/link/domain.go)、[internal/link/tag.go](../../internal/link/tag.go)
- **PostgreSQL 仓储**：[internal/link/linkpg/store.go](../../internal/link/linkpg/store.go)、[internal/link/linkpg/admin.go](../../internal/link/linkpg/admin.go)、[internal/link/linkpg/domains.go](../../internal/link/linkpg/domains.go)、[internal/link/linkpg/tags.go](../../internal/link/linkpg/tags.go)
- **两级缓存与按需 TLS**：[internal/link/linkcache/store.go](../../internal/link/linkcache/store.go)、[internal/link/linkcache/local.go](../../internal/link/linkcache/local.go)、[internal/redirector/tls_ask.go](../../internal/redirector/tls_ask.go)
- **控制面 HTTP 与抓标题**：[internal/link/linkapi/module.go](../../internal/link/linkapi/module.go)、[internal/link/linkapi/domains.go](../../internal/link/linkapi/domains.go)、[internal/link/linkapi/fetch_title.go](../../internal/link/linkapi/fetch_title.go)、[internal/link/linkapi/bulk.go](../../internal/link/linkapi/bulk.go)、[internal/link/linkapi/export.go](../../internal/link/linkapi/export.go)、[internal/platform/webmeta/](../../internal/platform/webmeta)
- **异步域名核验与批量导入**：[internal/link/domainjob/](../../internal/link/domainjob)、[internal/bulkimport/](../../internal/bulkimport)
