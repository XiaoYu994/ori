# 复盘：10 万行合成数据验证短链 `pg_trgm` 检索、RLS 下推阻断与审计分区裁剪（2026-11-28）

## 背景

在实施闭环 B2（迁移 `027`，设计见 [links.md](../domains/links.md)、[jobs-integrations.md](../domains/jobs-integrations.md) 与 [ADR 0028](../adr/0028-postgres-rls-tenant-isolation.md)）时，按本仓库「性能/索引改动先用实测举证」红线，在 PostgreSQL 17（`postgres:17-alpine`）独立测试库 `ori_b2_test` 灌入 **100,000 行 `links`**（Tenant 1 占 50,000 行，Tenant 2–20 均分其余 50,000 行）与 **100,000 行跨 6 个历史/当月分区的 `audit_logs`**（`2026-06` 至 `2026-11`，加 2 个预建未来分区与 `default` 共 9 个子表），对比迁移 `027` 前后、及真实运行时 `SET LOCAL ROLE ori_tenant` RLS 事务下的 `EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)`。

## 基准环境与数据集

- **数据库**：PostgreSQL 17（`postgres:17-alpine`），`ANALYZE links; ANALYZE audit_logs;` 后执行。
- **样本特征**：
  - 精确 8 位 Base62 短码：`B2ExAc01`（Tenant 1，1 行）
  - URL 模糊词：`summer-promo-2026`（Tenant 1 专有，5 行）
  - 中文标题：`新品发布活动`（Tenant 1 专有，5 行）
  - 高频宽泛词：`https`（Tenant 1 命中 `49,998` 行，验证候选上限截断与回退行为）
  - 审计追踪样本：Tenant 1 近 3 天 `target_type='link', target_id='B2ExAc01'`（3 行）、`request_id='req-b2-trace-001'`（1 行）、`metadata @> '{"previous_url":"https://legacy.example.com/old-campaign-2026"}'`（1 行）、`metadata @> '{"reason":"phishing"}'`（1 行）。

## 迁移 027 前基线（026 Schema）

| 场景 | 实际执行计划 | 执行耗时 | 共享缓冲页 (`Buffers hit`) | 痛点 |
| --- | --- | --- | --- | --- |
| 1. 8 位短码精确搜索 (`ILIKE`) | `Seq Scan on links` + `Sort` | `102.819 ms` | `2033` | 扫描并过滤 99,999 行，无法利用唯一索引 `links_code_key` |
| 2. 模糊 URL 搜索 (`summer-promo-2026`) | `Seq Scan on links` + `Sort` | `92.885 ms` | `2030` | 扫描 99,995 行无关记录 |
| 3. 中文标题模糊搜索 (`新品发布活动`) | `Seq Scan on links` + `Sort` | `87.041 ms` | `2030` | 无 `pg_trgm` GIN，退化全表顺序扫描 |
| 4. 审计日志默认首页（无 `created_at`） | `Merge Append` 9 个全部分区 | `0.486 ms`（Planning `7.758 ms`） | `28` | 每次翻页规划/打开所有历史与未来分区 |
| 5. `target_type + target_id` 追溯 | 全 9 分区 `Seq Scan` + `Sort` | `14.195 ms` | `2130` | 缺目标对象复合索引与时间界，全分区扫表 |
| 6a. JSONB `previous_url` 检索 | 全 9 分区 `Seq Scan` + `Sort` | `19.032 ms` | `2130` | 无 GIN，逐行解包 `metadata` |
| 6b. JSONB `reason=phishing` 检索 | 全 9 分区 `Seq Scan` + `Sort` | `19.621 ms` | `2130` | 无 GIN，逐行解包 `metadata` |
| 7. `request_id` 追溯 | 全 9 分区 `Seq Scan` + `Sort` | `11.051 ms` | `2130` | 无部分索引，全分区扫表 |

## 实测暴露的关键根因（Why `ori_tenant` RLS 曾阻止 GIN 下推）

在迁移 `027` 初版建好 `idx_links_search_trgm`（`CREATE INDEX CONCURRENTLY` 实测耗时 `2192.191 ms`，大小 `8320 kB`）与 `idx_audit_logs_metadata_gin` 后，以超级用户跑 `EXPLAIN` 一切命中 GIN（URL 模糊 `0.422 ms`、JSONB `0.173 ms`）；但切换到业务运行时真实角色 `SET LOCAL ROLE ori_tenant; SET LOCAL app.tenant_id = '1'` 后，查询计划瞬间退化：

1. **PG 17 行级安全与 `LEAKPROOF` 限制**：`links` / `audit_logs` 的 `tenant_isolation` 策略在 `pg_policy` 下赋予谓词 `security_level = 0`，PostgreSQL 严禁 `proleakproof = f` 的运算符（`||` 字符串拼接、`~~*` / `ILIKE`、JSONB `@>`）先于 RLS 条件执行，导致优化器拒绝进入 `idx_links_search_trgm` 与 `idx_audit_logs_metadata_gin`：
   - 短链直查退化为 `Bitmap Index Scan on idx_links_tenant_id`（扫出该租户全量 `49,998` 行后再过滤，`98.374 ms` / `1203` 缓冲页；即使测试启用 `btree_gin` 将 `tenant_id` 编入 GIN 同样因 `~~*` 非 `LEAKPROOF` 被阻断，实测 `87.313 ms`）。
   - 审计 JSONB 直查同样退化为月分区 `Seq Scan`。
2. **多键 JSONB 索引选型实证**：对比单键 B-tree 表达式索引 `ON audit_logs ((metadata->>'previous_url'))`（`840 kB`、`0.242 ms`，仅服务 1 个键）与单一 `GIN (metadata jsonb_path_ops)`（跨 9 分区总计 `4080 kB`，`0.173–0.279 ms` 服务全部 8 个 `MetaFilterKey` 键），最终选择单个 `jsonb_path_ops` GIN 兼顾写入放大与全白名单通用性。
3. **最终方案（Option A）**：在迁移 `027` 内提供两条窄只读、无 `tenant_id` 入参、对未设置 `app.tenant_id` 默认拒绝（返回 `0` 行）的 `SECURITY DEFINER SET search_path = public, pg_temp` 候选键探针 `ori_search_link_ids` 与 `ori_search_audit_log_ids`（`REVOKE ALL FROM PUBLIC; GRANT EXECUTE TO ori_tenant`），单次上限 `1000` 行；命中 `<= 1000` 行时由外层 `ori_tenant` RLS 事务按 `links_pkey` / `(audit_logs.id, audit_logs.created_at)` 回表叠加状态、标签与分页排序；超过 `1000` 行则安全回退外层顺序扫描。

## 迁移 027 后实测对比（均在 `ori_tenant` RLS 会话 `app.tenant_id='1'` 下实测）

| 场景 | 迁移 027 后实际计划（`ori_tenant` RLS） | 执行耗时 | 共享缓冲页 (`hit`) | 对比变化 |
| --- | --- | --- | --- | --- |
| 1. 8 位短码精确探针 (`B2ExAc01`) | `Index Scan using links_code_key` (`One-Time Filter`) | `0.127 ms` | `4` | 耗时 **809x↓**，缓冲页 **508x↓** |
| 2. 模糊 URL (`summer-promo-2026`) | `ori_search_link_ids` 命中 `idx_links_search_trgm`（内层 `3.130 ms` / `250` bufs，`Function Scan` `4.216 ms`）+ 外层 `Index Scan Backward using links_pkey`（`0.297 ms` / `4` bufs） | `~4.51 ms`（两段合计） | `258`（`254+4`） | 耗时 **20.6x↓**，缓冲页 **7.9x↓** |
| 3. 中文标题 (`新品发布活动`) | `ori_search_link_ids` 探针 + 外层主键回表 | `2.543 ms`（探针） | `227`（探针） | 耗时 **~30x↓**，缓冲页 **~8.9x↓** |
| 3b. 极端宽泛词 (`%https%` 占租户 99.9%) | `ori_search_link_ids` 触发 `1001` 上限截断（`23.172 ms`）→ 安全回退外层 `Bitmap Heap Scan on idx_links_tenant_id` + `top-N heapsort` | `23.172 ms + 476.678 ms` | `1328 + 1206` | 显式接受该边界：不回传 5 万 ID 撑爆参数包，高选择性检索保持 `<5 ms` |
| 4a. 审计默认 30 天窗口首页 | `Index Scan using audit_logs_2026_11_tenant_id_created_at_id_idx`（`2026_06`–`09`/`12`/`2027_01`/`default` 全部裁剪，`2026_10` `(never executed)`），零 `Sort` | `0.560 ms`（Planning `1.009 ms`） | `14` | Planning **7.7x↓**，缓冲页 **2x↓**，跨全部分区剪除 7/9 分区 |
| 4b. 审计复合游标第 2 页 (`created_at <= $upper`) | 单分区 `Index Scan using audit_logs_2026_10_tenant_id_created_at_id_idx` + `ROW(created_at, id) < ROW(...)`，零 `Sort` | `0.437 ms` | `13` | 仅挂载并扫描目标单月分区 |
| 5. `target_type='link' + target_id='B2ExAc01'` | `Index Scan using audit_logs_2026_11_tenant_id_target_type_target_id_created__idx`（仅访问近 30 天 2 个分区），零 `Sort` | `0.306 ms` | `5` | 耗时 **46.4x↓**，缓冲页 **426x↓** |
| 6. `request_id = 'req-b2-trace-001'` | `Index Scan using audit_logs_2026_11_tenant_id_request_id_created_at_id_idx`（部分索引 + 30 天裁剪），零 `Sort` | `0.259 ms` | `5` | 耗时 **42.7x↓**，缓冲页 **426x↓** |
| 7. JSONB `previous_url` / `reason` | `ori_search_audit_log_ids` 命中 `audit_logs_2026_11_metadata_idx`（内层 `1.556 ms` / `87` bufs，探针 `2.635 ms`）+ 外层 `unnest` 分区主键回表（`0.799 ms` / `16` bufs） | `~3.43 ms`（两段合计） | `106`（`90+16`） | 耗时 **5.5x↓**，缓冲页 **20.1x↓** |

## 安全隔离与索引空间实测

- **Fail-Closed 与跨租户零泄漏验证**：
  - 未设置 `app.tenant_id` 以 `ori_tenant` 调用 `ori_search_link_ids('%summer-promo-2026%', false, 1001)` 与 `ori_search_audit_log_ids(...)` 均返回 `0` 行；
  - 设置 `app.tenant_id = '2'` 查询 Tenant 1 独有关键词 `summer-promo-2026` 与 `previous_url` 均返回 `0` 行；
  - 该行为同时固化到 `internal/postgres/rls_test.go` 自动化集成测试长期守护。
- **10 万行合成数据集新增索引占用**：
  - `idx_links_search_trgm`：`8320 kB`（并发重建后）/ `13 MB`（含写入膨胀基线）
  - `idx_audit_logs_tenant_created_id`：`5496 kB`
  - `idx_audit_logs_tenant_target_created_id`：`9336 kB`
  - `idx_audit_logs_tenant_request_id`：`192 kB`（`WHERE request_id <> ''` 部分索引效果显著）
  - `idx_audit_logs_metadata_gin`：`4080 kB`

## 后续运维要点

1. 生产百万级大表升级时，`cmd/migrate` 在单事务内运行 `.up.sql` 且 PG 禁止分区父表直接 `CREATE INDEX CONCURRENTLY`，因此需严格按 [runbook.md](../runbook.md) 预建命令在事务外先用 `CONCURRENTLY` 备好 `idx_links_search_trgm` 与各历史分区索引再跑 `migrate up`。
2. `audit_logs` 分页排序已从单一 `id` 彻底切换到 `(created_at DESC, id DESC)`，若调用方未传 `from` 则默认锁近 30 天并允许最多回溯 366 天；同时在 `ori_search_link_ids` 上线后继续依赖极短词（`< 3` 字节）或超千行宽泛词回退行为，属已知并显式接受的查询边界（见 [links.md](../domains/links.md) 与 [jobs-integrations.md](../domains/jobs-integrations.md)）。
