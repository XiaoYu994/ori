# 0041. 多对多短链标签与路由级懒加载（闭环 A3-2）

- 状态：Accepted
- 日期：2026-11-28
- 相关：`0010`, `0011`, `0021`, `0028`, `0029`, `0040`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 标签表建模 | 新增 `tags` 与 `link_tags`（无外键，符合 [ADR 0010](0010-app-level-referential-integrity.md)）；`tags` 同租户大小写不敏感唯一（`UNIQUE (tenant_id, lower(name))`）、7 色枚举、每租户上限 `100`、每链上限 `10` |
| RLS 与权限 | 双表均授予 `shortlink_tenant` `SELECT, INSERT, UPDATE, DELETE` 并开启 `ENABLE ROW LEVEL SECURITY`（不加 `FORCE`）及零 `OR` fail-closed 策略（符合 [ADR 0028](0028-postgres-rls-tenant-isolation.md)） |
| 并发锁序与生命周期 | 绑标签前对目标 `tags` 行按 `id ASC` 加 `FOR SHARE` 锁防并发删标签遗留孤儿行；`DeleteTag` / `PermanentDelete` / `CleanupTrashedLinks` 同事务清理 `link_tags`；软删保留 `link_tags` 保证恢复无损 |
| 多标签检索与防 N+1 | 交集筛选采用 `GROUP BY link_id HAVING COUNT(*) = $N`（依靠主键 `(link_id, tag_id)` 唯一性免 `DISTINCT`），并集采用 `EXISTS ... tag_id = ANY(...)`；列表/详情/恢复一律批量 `WHERE lt.tenant_id = $1 AND lt.link_id = ANY($2)` 一次回填标签，零 N+1 查询 |
| 路由级拆包与恢复 | `web/src/app/router.tsx` 全量切换 `React.lazy` + `Suspense` 骨架屏；`ErrorBoundary` 与 `vite:preloadError` 配合 30 秒冷却一次性自动刷新处理发布期 Chunk 404 |

---

## 背景

1. **多对多分类筛选需求**：[ADR 0040](0040-rls-hardening-and-link-collaboration.md)（「不做什么」#4）已完成 RLS 补盲、标题、创建者、乐观锁与回收站，但租户仍无法给短链打多维度标签（如活动/渠道/归属组），也无法按多标签做交集/并集筛选。
2. **前端工程体验短板**：此前 [router.tsx](../../web/src/app/router.tsx) 全部页面同步 `import`，首屏加载把未访问页面一起打包，且发布新版本时旧页面跳转可能撞到已失效 chunk Hash。

---

## 决策

### 1. `tags` 与 `link_tags` 表结构、约束与索引

- **`tags`**：`tenant_id BIGINT NOT NULL`、`name TEXT NOT NULL`（去首尾空白 `1..50` UTF-8 字节，禁止控制字符）、`color TEXT NOT NULL DEFAULT 'slate'`（允许 `slate` / `yellow` / `mint` / `peach` / `sky` / `rose` / `violet`）、`created_at` / `updated_at`。
  - 唯一索引 `uq_tags_tenant_lower_name ON tags (tenant_id, lower(name))`，防止大小写差异造成的视觉重复标签；
  - 列表索引 `idx_tags_tenant_id ON tags (tenant_id, id DESC)`。
- **`link_tags`**：`(tenant_id, link_id, tag_id, created_at)`，联合主键 `PRIMARY KEY (link_id, tag_id)`（每条链接属于唯一租户，联合主键自动保障查询与去重）。
  - `idx_link_tags_tenant_tag_link ON link_tags (tenant_id, tag_id, link_id DESC)` 支撑按标签过滤链接并倒序扫描；
  - `idx_link_tags_tenant_link_tag ON link_tags (tenant_id, link_id, tag_id)` 覆盖批量回填标签与删链/改链清理关联。
- **双表均授予 `shortlink_tenant` 并开启 `ENABLE ROW LEVEL SECURITY`（不加 `FORCE`）**，漏设 `app.tenant_id` 时严格 fail-closed。

### 2. 并发锁序、原子配额校验与关联清理闭环

- **租户标签配额上限（`MaxTagsPerTenant = 100`）**：`CreateTag` 在租户事务内先锁 `tenants` 父行（`SELECT id FROM tenants WHERE id = $1 FOR UPDATE`）再计数，杜绝并发请求同时通过上限检查。
- **绑标签与删标签并发互斥（`FOR SHARE`）**：[ADR 0010](0010-app-level-referential-integrity.md) 下没有数据库外键。若请求 A 在给短链绑定标签的同时，请求 B 执行 `DeleteTag` 删除该标签，没有行锁协调就可能在 `link_tags` 留下指向已删除 `tag_id` 的孤儿行。
  - 因此 `syncLinkTagsTx` 对去重升序排序后的 `tag_ids` 执行 `SELECT id, name, color FROM tags WHERE tenant_id = $1 AND id = ANY($2::bigint[]) ORDER BY id FOR SHARE`（写锁持有共享读锁），而 `DeleteTag` 执行 `FOR UPDATE`（排他锁）；任何未命中数量（含越权传其他租户 `tag_id`）立即返回 `link.ErrInvalidTagIDs`（HTTP `400`），且在 `Create` 内会整事务回滚、不扣本月创建配额。
- **生命周期清理闭合**：
  - **删除标签（`DeleteTag`）**：同事务删除 `link_tags` 关联行与 `tags` 行，**绝不影响已关联短链的跳转与状态**，写 `audit.ActionTagDelete`。
  - **软删除短链（`Delete`）**：**保留 `link_tags` 关联**；若用户在 30 天内从回收站 `Restore`，原标签自动完整保留；而 `ListTags` 统计 `link_count` 时只计 `l.deleted_at IS NULL` 的未软删短链，避免回收站记录虚增标签数量。
  - **彻底删除（`PermanentDelete`）与过期清理（`CleanupTrashedLinks`）**：物理删除 `links` 行后同事务清理 `link_tags`，绝不积累只增不减的孤儿关联行。

### 3. 多对多筛选 SQL 与批量回填（消除 N+1）

- **单标签或并集（`tag_mode=any`）**：使用 `EXISTS (SELECT 1 FROM link_tags lt WHERE lt.tenant_id = $1 AND lt.link_id = l.id AND ...)` 半连接，命中 `idx_link_tags_tenant_link_tag` / `idx_link_tags_tenant_tag_link` 与主列表有序扫描协同。
- **多标签交集（默认 `tag_mode=all`）**：使用 `l.id IN (SELECT lt.link_id FROM link_tags lt WHERE lt.tenant_id = $1 AND lt.tag_id = ANY($N::bigint[]) GROUP BY lt.link_id HAVING COUNT(*) = $M)`（由 `PRIMARY KEY (link_id, tag_id)` 保障去重）；`link_tags` 内层仅需按 `(tenant_id, tag_id)` 范围聚合，支持与 `status`、`q`、`sort=id|clicks|clicks_today` 及 `trashed=1` 任意正交组合。
- **两步批量回填替代 N+1**：无论是主列表、回收站列表、按今日点击两段拼接还是单条详情/更新/恢复，均在同一个 PG 事务内用一次 `WHERE lt.tenant_id = $1 AND lt.link_id = ANY($2::bigint[])` 取出全部标签并按 `lower(name), id` 排序装配进 `[]AdminLink`，完全杜绝按条查标签的 N+1。

### 4. HTTP 契约与前端 `React.lazy` 拆包

- **API 模块化挂载**：新增 `console.NewTagsModule(pgStore)` 注册 `GET /api/v1/tags`（`links:read`）及 `POST/PATCH/DELETE /api/v1/tags*`（`links:write`），**与核心短链一样支持会话 Cookie 与 API Key 双鉴权**，可在无登录插件模式下继续使用。
- **`React.lazy` + Chunk 404 自愈**：[router.tsx](../../web/src/app/router.tsx) 全量页面改为按需动态 `import` 配合 `<Suspense>` 骨架屏；封装单次冷却自刷新机制（30 秒内最多自动 `reload` 一次）并在 `ErrorBoundary` 对 chunk 加载失败给出明确中文提示与刷新入口，严守 `webhandler.go` 严格同源 CSP。

---

## 不做什么

1. **不把标签序列化进 Redis 公开跳转缓存**：公开 `GET /r/{code}` 仅关心目标 URL、过期、停用与封禁状态；标签信息通过 Go struct Tag `json:"-"` 隔离在缓存载荷之外，改标签名/删标签也无需批量驱逐 Redis。
2. **不新增 `tag.*` Webhook 订阅事件枚举**：沿用 [ADR 0040](0040-rls-hardening-and-link-collaboration.md) 边界，维持既有 5 类短链事件，仅补充组织内 `audit_logs`（`tag.create`/`tag.update`/`tag.delete`）。
3. **不在本闭环引入层级/嵌套标签文件夹**：保持扁平多对多标签 + 7 色胶囊视觉体系，简洁高效且避免树形查询开销。
4. **不在仓内引入 Playwright 自动化框架与 E2E 测试脚本**：遵照开发者决策，端到端真实浏览器回归直接通过 Vitest、`scripts/smoke.sh` 与内置侧边栏浏览器真实操作验收。

---

## 怎么验证

1. **迁移与 RLS 实证**：`make test-db` 验证迁移 `025` `up -> down -> up` 可逆；`rls_test.go` 验证全部 11 张受保护表（含 `tags` 与 `link_tags`）正反隔离与 fail-closed；`tags_test.go` 在 10000 行合成短链与标签关联数据集上用 `EXPLAIN (ANALYZE, BUFFERS)` 实证多标签交集、并集与批量回填全部命中索引且无全表扫描。
2. **后端与冒烟验证**：`make selfcheck` 跑通 Go 单测、静态检查、架构边界检查、`internal/postgres` / `internal/console` 标签与联动集成测试以及 `scripts/smoke.sh`。
3. **前端与真实浏览器验收**：`make web-check` 验证 Prettier、TS、`eslint`（零跨领域违例）、Vitest、`vite build` 拆出各页面独立 chunk；并在本机启动 `console serve` + 本地 SMTP 桩，直接通过内置侧边栏浏览器完整走通“邮箱 OTP 登录 → 建组织 → 建标签打标签与交/并集筛选（含刷新保 URL） → 回收站软删/恢复/彻删 → 409 并发编辑拉新覆盖”。

---

## 后果

1. 团队成员可建立受限、颜色可辨识的组织标签体系，并对短链按多标签做精准交集/并集组合检索，刷新浏览器或分享 URL 均可复现筛选条件。
2. 控制台首屏仅按需加载当前路由代码，发布期旧会话命中过期 chunk 也能给出可恢复引导，同时保持零额外前端 E2E 运行时依赖。
