# 点击按链分片并行落库、PostgreSQL HOT 盲区与租户维度预聚合调优实证

- 日期：2026-12-02
- 来源：架构审查与性能压测实证
- 关联：[ADR 0007](../adr/0007-async-click-recording.md)、[ADR 0026](../adr/0026-timeseries-partitioning-and-retention.md)、[ADR 0028](../adr/0028-postgres-rls-tenant-isolation.md)、[ADR 0038](../adr/0038-click-analytics-v2-dimensions-hourly-and-bot-filtering.md)、迁移 `033`

## 现象与影响

在 v1.0.2 落地 `batch=1000` 单写入者批聚合后，进一步围绕「能否引入 Redis 消息队列提升点击上限」与「全库 23 张表 / 86 个索引是否存在结构性查询瓶颈」展开深度实测审查，定位出五项真实瓶颈与认知偏差：

1. **单写入者串行瓶颈与长尾低折叠率**：`click.Recorder` 仅运行单一后台协程，在 PostgreSQL 执行多表 B-Tree 更新的 `40~150ms` 窗口内完全串行；500 条均匀长尾分布下单批混杂全部短链，内存去重折叠率极低，吞吐跌至 `5,539 clicks/s`。
2. **组织看板维度聚合（`OV_3`）跨表大扫描**：因 `link_dimension_daily` 不含 `tenant_id`（遵循 [ADR 0028](../adr/0028-postgres-rls-tenant-isolation.md) 不在高基数单链子表冗余租户列），`GET /api/v1/analytics/overview` 被迫将 `link_clicks_daily` 与 `link_dimension_daily` 全月分区做大表 Join，3 万链 / 36 万维度行下耗时 **`199.61 ms`**、读取 **`4,622` 页**（10 万链标杆压测下更高达 `407.3 ms` / `388,829` 逻辑页读）。
3. **单链统计详情（`Stats`）冗余扫描**：迁移 `030` 已在 `link_clicks_daily` 原子维护 `unique_visitors`，但单链详情仍额外扫描 `link_visitors_daily` 分区表执行 `COUNT(*) GROUP BY day`，且对同一时间窗连发 4 条维度 SQL 重复扫描分区。
4. **部分索引 `idx_links_tenant_expiring` 漏列退化全表扫描**：原索引仅建在 `(tenant_id, id DESC) WHERE ... expires_at IS NOT NULL`。当租户存在大量带未来有效期的活跃短链时，管理端筛选 `status=expired`（`expires_at <= now()`）会放弃索引退化为全表 `Seq Scan` + `Sort`。
5. **`links` 主表“伪 HOT Update”认知盲区**：旧注释认为“不给 `last_clicked_at` 建索引即可保护 `links` 的 HOT Update”，实测证明由于 `clicks` 与 `unique_visitors` 持有排序部分索引，`links` 在点击更新下的 HOT 比例恒为 **`0.00%`**。

## 复现与证据

在 PostgreSQL 17 隔离测试库（30% 新增独立访客 + 70% 回访访客，`batch=1000`，每组 32,000 次点击取 3 轮中位数；查询侧灌注 3 万短链、18 万日统计、36 万维度行并执行 `VACUUM ANALYZE`）实测原始证据如下：

1. **`links` 表 HOT Update 内核统计**：
   ```txt
   SELECT n_tup_upd, n_tup_hot_upd FROM pg_stat_user_tables WHERE relname = 'links';
   -> n_tup_upd = 1250, n_tup_hot_upd = 0 (HOT ratio = 0.00%)
   ```
2. **组织看板 `OV_3` 修前执行计划（跨表 Hash Join）**：
   ```txt
   HashAggregate (actual time=198.925..198.956 rows=92 loops=1)
     Buffers: shared hit=4205 read=417 written=246
     -> Hash Join (actual time=28.830..146.921 rows=182400 loops=1)
          -> Seq Scan on link_dimension_daily_2026_11 (rows=338400, Buffers: shared hit=2722)
          -> Hash -> Seq Scan on link_clicks_daily_2026_11 (rows=84000, Rows Removed by Filter: 84000)
   Execution Time: 199.607 ms
   ```
3. **列表筛选 `status=expired` 修前执行计划（1.2 万条未到期短链，0 条已到期）**：
   ```txt
   Sort (actual time=2.626..2.627 rows=0 loops=1)
     -> Seq Scan on links l (actual time=2.611..2.612 rows=0 loops=1)
          Rows Removed by Filter: 30000
          Buffers: shared hit=657
   Execution Time: 2.688 ms
   ```

## 根因

1. **为什么加 Redis 消息队列不能提升稳态点击上限**：队列本质是蓄水池而非排水管。上游 `chan Click` 内存入队仅 `~50 ns`，Go 5-map 聚合占 `< 1%`，真实上限卡在下游单协程串行等待 PostgreSQL 多表 B-Tree 更新与 WAL 刷盘。引入共用 Redis Streams 不仅无法提高 PG 落库速率，还会在下游积压时挤占 `/r/{code}` 读缓存内存，并在消费者崩溃重放 PEL 时因 `clicks = clicks + EXCLUDED.clicks` 非幂等导致计数翻倍。
2. **PostgreSQL 堆表 MVCC 与 InnoDB 聚簇索引差异**：PostgreSQL 所有索引均指向物理堆页 `ctid`。只要 `UPDATE` 触碰任意一个被索引列（`idx_links_tenant_clicks`、`idx_links_tenant_uv_id`），整行就无法走页内 HOT 链，必须向全表所有索引（含 `idx_links_search_trgm` GIN 索引）追加新项。
3. **明细基数爆炸 vs 租户基数有界**：`link_dimension_daily` 行数按 `O(短链数 × 天数 × 维度值)` 线性膨胀，而组织看板查询粒度是 `O(租户 × 天数 × 维度值)`（单租户 60 天恒定仅约 `2,500` 行）。
4. **部分索引谓词与过滤列错位**：`WHERE expires_at IS NOT NULL` 仅过滤掉永不过期短链；一旦大量活跃链带有未来 `expires_at`，索引键缺失 `expires_at` 迫使优化器估算回表成本过高而退化全表扫描。

## 修复方案

1. **按 `LinkID` 分片并行写入 + 事务级异步提交（零新中间件）**：
   - `click.Recorder` 支持 `Shards`（默认 `4`，总 `Buffer` 按分片均分），按 `uint64(LinkID) % Shards` 路由：同一短链恒进同一分片，同时获得**多核零行锁冲突并行写**与**单批键空间收敛带来的高折叠率**；
   - `redirect.Store` 支持 `WithAsyncCommit(true)`（默认开启），仅在点击事务内执行 `SET LOCAL synchronous_commit = off` 省去等待磁盘 `fsync`，不影响任何控制面事务的强持久性；
   - `lockLinks` 一次 `SELECT id, tenant_id ... FOR UPDATE` 返回活跃映射，消除后续 4 张子表冗余 `JOIN links`。
2. **新增 `tenant_dimension_daily` 按月范围分区预聚合表（迁移 `033`）**：
   - 主键 `(tenant_id, day, dimension, value)`，开启零 `OR` fail-closed RLS（全仓第 16 张 RLS 受保护表），纳入 `dailyStatsPartitionSpecs` 自动预建与 90 天整月 `DROP TABLE`；
   - **锁序与持锁窗口控制**：实测证明将该表按 `(tenant_id, day, dimension, value)` 升序排在 `RecordClicks` 事务末尾写入（持锁 `< 0.5 ms`），比 16 路条带化（Striped）表还快 `16%` 且零死锁，无需额外冗余 `shard` 列；
   - `PurgeLinkStatsBatch` 调整为最后清理 `link_clicks_daily`，在清理 `link_dimension_daily` 时同事务按升序锁扣减并清理归零的 `tenant_dimension_daily` 行。
3. **查询瘦身、索引补列与事实源收口**：
   - `Stats` 直接从 `link_clicks_daily.unique_visitors` 读取每日访客，彻底砍掉 `link_visitors_daily` 查询；将 4 条单链维度 SQL 合并为 1 条 `ROW_NUMBER() OVER (PARTITION BY dimension ...)` 单遍扫描；
   - 迁移 `033` 重建 `idx_links_tenant_expiring` 为 `(tenant_id, id DESC, expires_at)`，并为 `idx_link_clicks_daily_tenant_day_clicks` 增加 `INCLUDE (bot_clicks, unique_visitors)`；
   - 抽离 `linkcache.DeleteCodes` 收口 `cmd/console/feature_demo.go` 硬编码缓存前缀；修正 `docs/domains/links.md` 中关于 `links` HOT Update 的不准确表述（保留 `links` 上的点击/UV 索引以换取管理列表 `0.3ms` 单表 Keyset 分页，明确记录 `S3` 与 `S5` 权衡）。

## 验证对比

| 验证项 | 优化前实测 | 优化后实测 | 提升幅度 |
| --- | --- | --- | :---: |
| **点击写入 · 50 热链（30% 新 UV）** | `23,432 clicks/s` | **`86,836 clicks/s`**（8 分片达 `113,160`） | **`3.71x`**（`4.83x`） |
| **点击写入 · 80/20 混流（500 链）** | `9,960 clicks/s` | **`40,414 clicks/s`**（8 分片达 `65,114`） | **`4.06x`**（`6.54x`） |
| **点击写入 · 500 均匀长尾** | `5,539 clicks/s` | **`45,898 clicks/s`**（8 分片达 `89,910`） | **`8.29x`**（`16.23x`） |
| **仓库基准 `BenchmarkRecordClicksShardsAndAsyncCommit`** | `15,601 clicks/s`（`16.16 MB/op`） | **`59,744 clicks/s`**（`10.90 MB/op`） | **`3.83x` / 分配 `-32.5%`** |
| **组织看板维度 `OV_3`（36 万维度行）** | `199.61 ms` / `4,622` 页 | **`1.11 ms` / `29` 页** | **耗时 `180.5x` / I/O `-99.4%`** |
| **单链详情维度查询（60d，5,100 行）** | 4 次查询 `6.00 ms` + 扫访客表 | **1 次查询 `3.94 ms` + 零访客表扫描** | **`1.52x` + 省 4 次 SQL 往返** |
| **列表筛选 `status=expired`（含大量未到期链）** | 全表 `Seq Scan` `2.69 ms` / `657` 页 | **`Index Scan` `0.42 ms` / `61` 页** | **`6.40x`** |

## 防再犯护栏

- **单测与竞态门禁**：`recorder_test.go` 新增 4 分片背压隔离、并发刷盘与单分片 `panic` 全局安全停机测试；`clicks_test.go` 新增 `BenchmarkRecordClicksShardsAndAsyncCommit` 与删链部分回收对账断言。
- **执行计划与 RLS 门禁**：`admin_test.go` 注入大量未来到期活跃短链守护 `idx_links_tenant_expiring` 不退化 `Seq Scan`；`store_overview_test.go` 守护 `OV_3` 直击 `tenant_dimension_daily`；`rls_test.go` 扩展至全部 16 张受保护表的跨租户读写与无 GUC fail-closed 校验。
