# 容量边界全景评估、24 表设计审查、亿级演进推演与 1 亿行 ClickHouse vs PostgreSQL 17 实测对比

- 日期：2026-12-04
- 来源：容量规划审查与 OLTP/OLAP 实证压测
- 关联：[ADR 0004](../adr/0004-random-short-codes.md)、[ADR 0005](../adr/0005-app-level-referential-integrity.md)、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)、[ADR 0007](../adr/0007-timeseries-partitioning-and-retention.md)、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)、[ADR 0010](../adr/0010-postgres-outbox-jobs-and-worker-isolation.md)、[analytics.md](../domains/analytics.md)、[v1.0 标杆压测报告](2026-11-30-v1-release-boundary-and-load-benchmark.md)、[分片写入与预聚合调优复盘](2026-12-02-sharded-click-recorder-and-analytics-schema-optimization.md)

## 一、背景与结论摘要

本报告回答四个架构容量核心问题：

1. **当前系统（单 PG + 可丢失 Redis）到底能承载多少数据与流量，最先撞墙的瓶颈在哪里？**
2. **截至迁移 `037` 的全库 24 张表各自职责是什么，是否存在结构冗余？**
3. **面向亿级短链与亿级点击，为何坚持「Redis 严格可丢失」原则、分四步如何平滑演进，以及不同硬件规格（含 4 核 4G）的真实水位是多少？**
4. **实证对比**：在同一台开发机上、同样严格限制为 **4 vCPU / 2 GiB RAM** 的隔离容器内，实测 **PostgreSQL 17（Ori 现行生产分区表与 SQL，115 万日行 / 515 万 UV 行 ≈ 1/10 点击量）** 对阵 **ClickHouse 24.8（1 亿行原始点击事件 + `AggregatingMergeTree` 物化视图）**，拿实测数据精确标定 [analytics.md](../domains/analytics.md) 预判的「单季 100 万行」OLAP 升级拐点。

> **核心实测结论**：
> - **当前单 PG 舒适区**：外部托管 PG + Redis 下稳健承载 **1,000 万级总短链**（单大租户建议 `< 30 万` 链）、**90 天内数亿行统计/访客**、**数万 clicks/s 写入** 与 **十万级 req/s 跳转**；单台 **4 核 4G 全家桶**舒适上限为 **100 万 ~ 300 万条短链**（全库 `2 ~ 5 GB`）。
> - **OLAP 拐点实证命中**：当单租户 90 天数据达到 **`115.6 万` 日统计行 + `515 万` UV 行**（仅约 ClickHouse 1 亿原始行的 1/10），Ori 生产 SQL `OV_2`（日趋势 + 跨短链 `COUNT(DISTINCT visitor_hash)`）在 PG 17 触发 **`156 MB` 磁盘外排**，耗时由 `264 ms` 暴涨至 **`6,387 ms`**（直接击穿 `5s` 超时触发 `504`；即便将 `work_mem` 提至 `64MB` 仍需 **`6,218 ms`**）。
> - **ClickHouse 1 亿行表现**：同规格 **4 vCPU / 2 GiB** 容器内，**1 亿行原始点击写入仅耗时 `81.7 s`（`122.4 万行/秒`）**，12 列落盘压缩仅 **`2.41 GiB`**（剔除不可压缩的 16B 随机 MD5 `visitor_hash` 后其余 11 列仅 **`0.92 GiB` ≈ `9.9 B/行`**）；裸扫大租户 **5,000 万行** 跑 90 天日趋势 + `uniqCombined` UV 仅 **`550 ms` / `48.8 MiB` RAM**（精度误差 `0.159%~0.524%`），叠加 `AggregatingMergeTree` 物化视图降至 **`36 ms`（比 PG 快 `177x`）**，90 天跨天全局 1,300 万 UV 去重仅 **`21 ms`**。
> - **反面验证（防盲目吹嘘）**：ClickHouse 在 2 GiB 内存下对 5,000 万行跑精确去重 `uniqExact` 同样直接 `Code 241 OOM (>1.84 GiB)`；而 PG 17 在小/中规模下（S1 15 万 UV 行）`OV_2` 仅 `264 ms`、靠 `tenant_dimension_daily` 预聚合的 `OV_3` 仅 **`1.46 ms`**——**双向印证了「千万级以内守住单 PG 极简运维，触及单租户百万日行/千万 UV 拐点再切 ClickHouse `uniqCombined` + 物化视图」的演进纪律。**

---

## 二、当前项目承载水位与 4 个最先触顶的瓶颈

### 2.1 三档承载水位总览

| 部署档位 | 基础设施口径 | 建议稳健承载规模 | 对应流量水位 |
| --- | --- | --- | --- |
| **1. 默认单机模板（开箱即用）** | [docker-compose.prod.yml](../../deploy/prod/docker-compose.prod.yml) 内置 PG（`shared_buffers=256MB`, `max_connections=150`）+ Redis（`128MB`） | **数十万 ~ 100 万短链**；热活跃链 `20~30 万`；90 天统计千万行级 | 日均千万~亿级跳转、数千 clicks/s |
| **2. 单台 4 核 4G 全家桶** | Go 三进程（`~250 MB`）+ Redis（`256~512 MB`）+ PG 可用内存仅 **`~2.5 GB`** | **舒适区：100 万 ~ 300 万短链**（全库 `2~5 GB`）；硬撑极限 `500 万 ~ 800 万`（仅限冷数据极少写/搜） | 缓存命中 `>=85%` 时热链 **`3,000 ~ 6,000 req/s`**；点击写入 **`3,000 ~ 8,000 clicks/s`** |
| **3. 零改代码升级托管设施（单 PG 甜点区）** | 外部 SSD 托管 PG（8~16C / 32~64G）+ PgBouncer 事务池 + 2~4 GB Redis + 多副本 `redirector`（4 核 4G 专跑 Go 即可） | **1,000 万 ~ 3,000 万总短链**（单大租户 `< 30 万` 链）；90 天 UV 行 **1~3 亿**；180 天审计数千万条 | 公开跳转 **十万级 req/s**（水平扩容），稳态写入 **2~4 万 clicks/s** |
| **4. 单机 OLTP 硬天花板（需拆架构）** | 超过单 PG 物理极限 | 全库短链 **> 5,000 万 ~ 1 亿**；单租户 90 天日行 **> 100 万**；90 天 UV 行 **近十亿级（百 GB+）** | 持续点击写 **> 5~10 万 clicks/s** 或需计费级零丢失 |

> **编码与主键无短板**：8 位 Base62 空间 $62^8 \approx 2.18 \times 10^{14}$（1 亿存量连续 5 次碰撞率约 $2 \times 10^{-32}$，且按 `(COALESCE(domain_id, 0), code)` 分域名唯一）；全库核心主键与点击/UV/配额计数器均为 64 位 `BIGINT`。

### 2.2 最先撞墙的 4 个真实瓶颈（按触发先后）

1. **单大租户宏观看板冷回源超时（`GET /api/v1/analytics/overview?days=30|90`）**：虽然 `OV_3` 已用 `tenant_dimension_daily` 压到 `1.5 ms` 且外层有 30s Redis 缓存 + `singleflight`，但 [store_overview.go](../../internal/analytics/store_overview.go) 的 `OV_2` 仍需 Join `link_clicks_daily` 与 `link_visitors_daily` 做精确 `COUNT(DISTINCT visitor_hash)`，单租户达百万日行 / 数百万 UV 行时冷回源即击穿 `5s` 超时（见第四节实测）。
2. **单大租户宽泛词模糊检索（`GET /api/v1/links?q=...`）**：受限于 PG 17 RLS 非 `LEAKPROOF` 探针 `ori_search_link_ids` 硬截断 1,000 行，命中超千条时回退全租户扫描排序（5 万链/租户已耗时 `~467 ms`，单租户达 50 万~100 万链时逼近 `5s` 超时）。
3. **千万~亿级 `links` 主表的 0% HOT Update + GIN 写放大**：因 `links` 同时持有点击/UV 排序索引（`idx_links_tenant_clicks`、`idx_links_tenant_uv_id`）和 `idx_links_search_trgm` GIN（1 亿行约 `10~15 GB`），PG 堆表基于物理地址 `ctid` 索引导致点击批量 `UPDATE` 的 HOT 比例为 **`0.00%`**，被迫重插全表所有索引项，在亿级规模下引发严重 WAL 膨胀与 `autovacuum` 滞后。
4. **单库连接数与单表物理运维**：默认每实例 `max_open_conns=10` 在 `max_connections=150` 下支撑约 14 副本（前置 PgBouncer 事务池即可解除）；但单表 `links` 达 `50 GB+` 后，在线 `CONCURRENTLY` 建索引与逻辑备份恢复均需以小时计。

---

## 三、全库 24 张表设计盘点与冗余度审查

截至迁移 `037`（`phone_otp_challenges` 已于 `021` 统一重命名为 `otp_challenges`），全库共有 **24 张逻辑业务表**（不含 `golang-migrate` 的 `schema_migrations`；其中 **6 张**原生按月范围分区父表，**17 张**开启租户 fail-closed RLS，全库无数据库外键）。

### 3.1 24 张表完整职责地图

| 业务域 | # | 表名 | 特性 | 核心设计目的 |
| --- | :-: | --- | --- | --- |
| **短链核心（4）** | 1 | `links` | RLS | 短链主表：短码、目标 URL、标题、域名归属、4 态字段、乐观锁 `version`、累计点击与 UV |
| | 2 | `domains` | RLS | 自定义品牌域名与 DNS TXT 验证状态，支撑品牌跳转与 Caddy 按需 TLS |
| | 3 | `tags` | RLS | 租户标签字典（大小写不敏感唯一、7 色、每租户上限 100） |
| | 4 | `link_tags` | RLS | 短链-标签多对多关联（每链最多 10 个，支持交/并集筛选与标签看板聚合） |
| **多租户与认证（8）** | 5 | `tenants` | RLS | 租户（组织）主表：名称、UTC 月创建配额/用量（不建索引保 HOT）、API 限流速率、软删 |
| | 6 | `users` | 全局 | 全局用户主档（跨组织独立，支持多身份绑定） |
| | 7 | `user_identities` | 全局 | 外部身份映射 `(issuer, subject)`：隔离 OIDC/GitHub/Phone/Email 凭证防越权并户 |
| | 8 | `memberships` | RLS | 用户-组织多对多关系与 RBAC 角色（`owner`/`admin`/`member`/`viewer`） |
| | 9 | `sessions` | 全局 | 浏览器多设备会话哈希与设备元数据（`last_seen_at` 不建索引保 HOT） |
| | 10 | `api_keys` | RLS | 租户编程访问密钥（SHA-256 哈希、精细 `scopes`、过期/吊销） |
| | 11 | `invitations` | RLS | 指定邮箱与无邮箱直兑组织邀请（`orii_` 令牌哈希、并发防多兑） |
| | 12 | `otp_challenges` | 全局 | 短信/邮箱一次性验证码状态机（发码冷却、小时限流、5 次错试作废，留 24h） |
| **点击分析（5）** | 13 | `link_clicks_daily` | RLS · 月分区 | 单链按日汇总（总点击、Bot 点击、单日去重 UV，留 90d） |
| | 14 | `link_clicks_hourly` | 月分区 | 单链按 UTC 整点汇总（仅总点击与 Bot 点击防 24x 膨胀，留 30d） |
| | 15 | `link_dimension_daily` | 月分区 | 单链按日 6 维分布（刻意不冗余 `tenant_id` 降体积，留 90d） |
| | 16 | `link_visitors_daily` | 月分区 | 单链按日 16B 加盐访客哈希（仅人类流量，UV 唯一事实源，留 90d） |
| | 17 | `tenant_dimension_daily` | RLS · 月分区 | 租户级按日 6 维预聚合表（消除组织看板大 Join，留 90d） |
| **异步与导入（3）** | 18 | `jobs` | RLS | PG Outbox 通用任务表（`SKIP LOCKED` + Fencing Token，驱动 7 类后台任务） |
| | 19 | `import_jobs` | RLS | CSV 批量导入任务主表（暂存原始 CSV、终态清空、记录断点进度，留 30d） |
| | 20 | `import_job_errors` | RLS | CSV 导入行级失败明细（供分页查看与导出修正 CSV） |
| **集成与底座（4）** | 21 | `webhooks` | RLS | Webhook 订阅、AES-256-GCM 加密密钥、连续失败计数与自动熔断 |
| | 22 | `webhook_deliveries` | RLS | Webhook 投递明细（`ori_tenant` 仅 `SELECT/INSERT`，留 7d） |
| | 23 | `audit_logs` | RLS · 月分区 | 不可变组织审计日志（32 类写操作同事务强制落库，留 180d） |
| | 24 | `idempotency_keys` | RLS | HTTP 写幂等状态机（按租户/用户作用域存 24h `2xx` 响应快照） |

### 3.2 表设计是否冗余？（客观审查结论）

- **无僵尸废表，但有三类刻意权衡**：
  1. **以预聚合换 OLTP 查询性能**：统计域 5 表 + `links.clicks/unique_visitors` 避免了单 PG 落原始流水表爆炸；代价是 `links` 失去 HOT Update（亿级时必须剥离）。
  2. **以数据库表替代独立中间件**：`jobs`、`idempotency_keys`、`import_jobs` 将 MQ / 幂等状态 / 临时文件收口进唯一有状态存储 PG，换取强事务一致性与单依赖极简运维。
  3. **极轻微的字段与历史妥协**：`import_jobs` 中当 `actor_kind = 'user'` 时 `created_by` 与 `actor_id` 同值，`processed_rows = succeeded_rows + failed_rows` 为冗余进度字段（受 `CHECK` 约束守门）；统计表 `CHECK` 暂留已废弃的 `'client'` 枚举供 90 天老分区自然淘汰。

---

## 四、实测对比：1 亿行 ClickHouse 24.8 vs PostgreSQL 17

### 4.1 隔离实验口径（公平同规格：4 vCPU / 2 GiB RAM）

为模拟 **4 核 4G 服务器中分配给数据库的真实资源配额**（并避免两个引擎争抢 CPU 与 OS PageCache），两套实验在同台宿主机（Intel i5-14400 / 8 vCPU / 5.8 GiB / Linux WSL2）上**依次独立启动隔离容器**，测完即毁：

| 参数 | ClickHouse 24.8.14 | PostgreSQL 17.12 |
| --- | --- | --- |
| **容器资源硬上限** | `--cpus=4 --memory=2g --memory-swap=3g` | `--cpus=4 --memory=2g --memory-swap=3g` |
| **引擎参数** | `max_threads=4`, `index_granularity=8192` | 复用生产模板 `shared_buffers=256MB`, `effective_cache_size=768MB`, `max_parallel_workers_per_gather=2`, 分别测 `work_mem=16MB` 与 `64MB` |
| **表结构与索引** | 1 张原始事件表 `ori_clicks`（`MergeTree`, 月分区, `ORDER BY (tenant_id, day, link_id, ts)`）+ 1 张增量物化视图 `ori_tenant_daily_agg`（`AggregatingMergeTree`, `sumState` + `uniqCombinedStateIf`） | 100% 复用 Ori 生产迁移 `013`/`030`/`033` 分区表（`link_clicks_daily` 含 `INCLUDE (bot_clicks, unique_visitors)` 覆盖索引、`link_visitors_daily`、`tenant_dimension_daily`）与 [store_overview.go](../../internal/analytics/store_overview.go) 原始生产 SQL |
| **数据规模（90 天跨 4 个月分区）** | **100,000,000（1 亿）原始点击事件**<br>· Tenant 1：**50,000,000 行**（5 万链、10% Bot、4,500 万人类点击、**13,000,950 个** 16B `visitor_hash`）<br>· Tenant 2–100 噪音：50,000,000 行 | **两档梯度对照（仅为 CH 数据量的 ~1/50 与 ~1/10）**：<br>· **PG-S1（Ori v1.0 级）**：T1 20 万日行 + 15 万 UV 行（+20 万噪音）<br>· **PG-S2（百万行拐点级）**：T1 **115.6 万日行** + **515 万 UV 行** |

### 4.2 写入速度与磁盘压缩实测

#### ClickHouse 1 亿行写入与落盘体积
- **写入吞吐**：10 批 × 1,000 万行（写入同时实时触发 `ori_tenant_daily_mv` 物化视图聚合），总耗时 **`81.72 s`**（每批 `7.0s ~ 10.7s`），稳态吞吐 **`1,223,660 rows/sec`（122.4 万行/秒）**；容器运行内存峰值 `1.27 GiB / 2 GiB`。
- **落盘空间与逐列压缩比**（`system.parts` & `system.parts_columns` 实测）：

| 对象 / 列 | 类型 | 行数 | 原始未压缩大小 | 实际落盘大小 | 压缩比 |
| --- | --- | --- | :---: | :---: | :---: |
| **`ori_clicks`（全表 12 列）** | `MergeTree` | **100,000,000** | `4.19 GiB` | **`2.41 GiB`** | **`1.74x`** |
| ├ `visitor_hash`（高熵随机 16B MD5） | `FixedString(16)` | 1 亿 | `1.49 GiB` | **`1.49 GiB`** | `1.00x` |
| ├ 其余 11 列合计（`ts`/`link_id`/6 维/`tenant_id`/`day`/`is_bot`） | — | 1 亿 | `2.70 GiB` | **`~0.92 GiB`**（`~9.9 B/行`） | **`~2.93x`** |
| │ ├ `tenant_id`（排序前缀） | `UInt64` | 1 亿 | `762.19 MiB` | **`3.46 MiB`** | **`220.46x`** |
| │ ├ `day`（排序前缀） | `Date` | 1 亿 | `190.55 MiB` | **`1.09 MiB`** | **`174.45x`** |
| │ └ `link_id` / `ts` | `UInt64` / `Delta+ZSTD` | 1 亿 | `762 / 381 MiB` | `222 / 226 MiB` | `3.43x / 1.69x` |
| **`ori_tenant_daily_agg`（物化视图）** | `AggregatingMergeTree` | `9,000` | `845.70 MiB` | **`171.68 MiB`** | **`4.93x`** |

#### PostgreSQL 17 落盘体积对照（行存 + B-Tree 索引放大）
- **PG-S1（20 万 T1 日行 + 15 万 UV 行）**：`link_clicks_daily` `76 MB`（表 29 + 索引 46）+ `link_visitors_daily` `17 MB` + `tenant_dimension_daily` `640 kB` = **`93.6 MB`**。
- **PG-S2（115.6 万 T1 日行 + 515 万 UV 行）**：500 万 UV 行插入 + `VACUUM ANALYZE` 耗时 **`101.0 s`**（约 `4.95 万行/秒`）；落盘体积 `link_clicks_daily` **`280 MB`**（表 99 + 索引 181）+ `link_visitors_daily` **`653 MB`**（表 297 + 索引 355）= **`933 MB`**——**仅 515 万条 UV 行平均每行就吃掉 `133 B`（16B 有效载荷被元组头与复合主键 B-Tree 放大 `8.3x`）**；若按此单价存到 1 亿条 UV 行将膨胀至 `~13 GB`，存 1 亿原始流水更会突破 `30~50 GB`。

### 4.3 核心分析查询耗时与内存实测对比（热运行中位数）

| 查询场景（全部针对大租户 Tenant 1 · 90 天窗口） | PG 17 · S1<br>（20 万日行 / 15 万 UV） | PG 17 · S2（`work_mem=16MB` / `64MB`）<br>（115 万日行 / 515 万 UV） | ClickHouse · 裸扫 **5,000 万原始行**<br>（全库 1 亿行 / 1,300 万 UV） | ClickHouse · 物化视图<br>（`AggregatingMergeTree`） |
| --- | --- | --- | --- | --- |
| **`OV_2` 90 天日趋势 + 每日跨链去重 UV + MA7** | **`264.2 ms`**<br>（全内存 `12 MB`） | `16MB`: **`6,387 ms`**（`6,193~7,048 ms`，**击穿 5s 超时 `504`**，触发 **`156 MB + 25 MB` 磁盘外排**）<br>`64MB`: **`6,218 ms`**（`6,185~6,370 ms`，外层 `156 MB` 排序依旧溢盘！） | `uniqCombined`: **`550 ms`**（冷 `771 ms` / 热 `528~560 ms`），峰存仅 **`48.8 MiB`**（**数据量 10x、耗时快 `11.6x`**）<br>`uniqExact`: **`Code 241 OOM (>1.84 GiB)`** | **`36 ms`**（冷 `59 ms` / 热 `34~39 ms`），读盘 `86.7 KiB`，峰存 **`24.3 MiB`**（**比 PG S2 快 `177x`**） |
| **90 天跨天全局去重 UV** | `90.7 ms`（按天盐口径不可合并） | **`ERROR: could not resize shared memory segment to 16MB: No space left on device`**（打爆容器默认 `64 MB /dev/shm`） | `uniqCombined`: **`269 ms`**（冷 `398 ms`），1,300 万键峰存仅 **`1.14 MiB`** | **`21 ms`**，峰存 **`12.3 MiB`** |
| **`OV_3` 90 天 6 维分布** | **`1.46 ms`**（查 `tenant_dimension_daily` 3,510 行） | **`~1.5 ms`**（租户预聚合与点击量彻底解耦） | 裸扫 5,000 万行 × 6 路（读 3 亿行）：**`726 ms`**，峰存 `21.7 MiB` | （建维度 MV 同为 `< 10 ms`） |
| **`OV_4` 90 天 Top 10 热门短链** | **`120.1 ms`** | `16MB`: **`280.8 ms`**<br>`64MB`: **`283.2 ms`**（仅算 clicks，不含每链 UV） | 裸扫 5,000 万行按 5 万短链分组 **且算每链 UV**：**`1,612 ms`**，峰存 `673.5 MiB` | （按链预聚合后为毫秒级） |
| **单条热链 90 天详情** | `~4 ms`（主键范围扫 90 行） | `~4 ms` | 1 亿原始行稀疏索引跳读：**`32 ms`**，峰存 `2.0 MiB` | — |

### 4.4 `uniqExact` vs `uniqCombined` 精度与内存实证

在 ClickHouse 同容器上另测 **7 天窗口**（Tenant 1 396 万原始行 / 101 万独立访客，使 `uniqExact` 不至于 OOM）：

| 算法 | 7 天耗时（热中位） | 7 天峰值内存 | 90 天（1,300 万 UV）结果 | 实测相对误差（vs 精确值） |
| --- | :---: | :---: | --- | :---: |
| **`uniqExact`**（精确 HashSet，对标 PG `COUNT(DISTINCT)`） | `146 ms` | **`215.8 MiB`** | **`MEMORY_LIMIT_EXCEEDED (>1.84 GiB)`** | `0%` |
| **`uniqCombined`**（HLL + 小集合混合） | **`46 ms`**（`3.2x` 快） | **`8.1 MiB`**（**省 `26.5x`**） | **`550 ms` / `48.8 MiB`**（全局仅 `1.14 MiB`） | 1 天 **`0.159%`**（`144,468` vs `144,698`）<br>7 天 **`0.524%`**（`1,007,359` vs `1,012,667`） |

### 4.5 实验暴露的 4 条关键架构洞察

1. **PG 17 的真正死穴被精准复现**：在 S1（Ori v1.0 水位），PG 表现非常健康（`OV_2` `264 ms`、`OV_3` `1.46 ms`）；但一旦单租户触及 [analytics.md](../domains/analytics.md) 预判的「单季 100 万行 `link_clicks_daily` + 500 万 `link_visitors_daily`」，`OV_2` 的 `COUNT(DISTINCT)` 排序缓冲立刻高达 **`156 MB`**，即便生产配 `work_mem=64MB` 也挡不住溢盘外排，单次冷回源 `6.2s` 直接击穿 `5s` 请求超时。
2. **容器化 PostgreSQL 隐蔽雷区（`/dev/shm`）**：Docker 默认给容器挂载的 `/dev/shm` 仅 `64 MB`；PG 17 对百万~五百万行执行 Parallel Hash Join 时，动态共享内存段扩张会直接报错 `No space left on device`。生产部署 PG 容器（如 `local-db` 或自建 StatefulSet）必须调大 `shm_size`（如 `>= 512m`）。
3. **ClickHouse 不是“裸扫就能解决一切”**：
   - 跑 `uniqExact` 同样会被 1,300 万个 16B Key 撑爆 2 GiB 内存；必须结合产品可接受误差（`< 0.6%`）使用 **`uniqCombined`**；
   - 对 5 万个 `link_id` 同时做 `GROUP BY link_id` + 每链 `uniqCombined`（`CH_Q4`）也吃掉 `673 MiB` 内存耗时 `1.6s`，高并发大盘仍应搭配 `AggregatingMergeTree` 物化视图（压至 `21~36 ms`）。
4. **本地低成本验证大系统的方法论**：无需花万元租集群，通过 **① Docker `--memory` / IOPS 缩尺风洞**（按“表索引 > 内存 3~5x”比例复现溢出）、**② 单机 ClickHouse 80 秒灌真 1 亿列存行**、**③ PG 梯度斜率实测（10 万 → 100 万 → 500 万）**，即可在普通开发机上零成本拿到高置信度容量证据。

---

## 五、亿级短链演进路线与「单 PG + 可丢失 Redis」取舍辨析

### 5.1 为什么“Redis 最多丢 1 秒”不能推导出“可以拿 Redis 当可靠存储”？

- **单机 `appendfsync everysec` 的现实边界**：磁盘 I/O 繁忙时实际可延迟至 2 秒；主从异步复制 + 网络分区脑裂时可能丢失十几秒写操作；改为 `always` 则吞吐暴跌丧失 Redis 价值。
- **淘汰策略天然冲突**：跳转缓存必须 `allkeys-lru` / `volatile-lru`（内存满驱逐老键），而可靠队列/幂等/UV 必须 `noeviction`（严禁静默删数），塞入同一实例必然互相反噬。
- **跨库事务原子性缺失**：PG 创建短链成功 + Redis `XADD` 闪断丢 1 秒，会造成风控永久漏扫或 Webhook 永久漏发且无从对账；同库 PG Outbox 事务发件箱则天然保证 100% 原子一致。
- **内存成本扛不住下游积压**：5 万/s 点击在下游抖动 10 分钟即积压 3,000 万条，放 Redis 内存瞬间 OOM，放 Kafka 磁盘顺序写则毫无压力。
- **结论**：演进到亿级时，**改变的是「不再只依赖 PG 一个有状态存储」（拆出 OLAP / 搜索 / MQ），不变的是「Redis 依然严格定位为可丢失纯加速层」**。

### 5.2 亿级规模四步平滑演进（对齐本仓既有接口边界）

```mermaid
flowchart LR
    R["redirector × N<br/>(L1 + Edge CDN)"] --> RD["Redis Cluster<br/>(严格可丢失缓存 + 限流)"]
    R -->|"回源"| PG[("短链分片库<br/>按基因短码/双库分片")]
    R -->|"替换 click.Store"| MQ["Kafka / Redpanda"]
    MQ --> CH[("ClickHouse / Doris<br/>1亿+原始点击 + MV + uniqCombined")]
    C["console serve"] --> PG
    C -->|"模糊搜索"| ES[("Elasticsearch / Meilisearch")]
    C -->|"统计/看板"| CH
    PG -->|"CDC / Outbox Relay"| MQ
    PG -->|"CDC 索引同步"| ES
    MQ --> W["console worker × N"]
```

1. **Step 1 · 剥离点击分析至 Kafka + ClickHouse（最先做、收益最大）**：替换 [internal/analytics/click/recorder.go](../../internal/analytics/click/recorder.go) 的 `click.Store` 实现为 Kafka/Redpanda Producer，分析落 ClickHouse + `AggregatingMergeTree` 物化视图，彻底停止高频 `UPDATE links.clicks`，消除 0% HOT 写放大。
2. **Step 2 · 剥离全文搜索至 ES / Meilisearch**：删掉 `links` 上 `10~15 GB` 的 `idx_links_search_trgm` GIN，由 PG CDC 异步同步至搜索引擎，消除 1,000 行探针截断与宽泛词慢查。
3. **Step 3 · `links` 主表分库分表解决双维度查询矛盾**：公开跳转只知 `(domain_id, code)` 而管理列表按 `tenant_id` 查询——可采用**短码基因法**（在新生成的 9 位短码固定位嵌入 `tenant_id` 虚拟分片号，自定义域名按 `domain_id -> shard` 路由，实现双路径 100% 单片命中），或拆为“按 `code` 分片的极简 KV 路由库 + 按 `tenant_id` 分片的控制面库”。
4. **Step 4 · 缓存与 Outbox 水平扩容**：Redis 升 Cluster（L1 失效广播切 Redis 7+ `SPUBLISH`/`SSUBSCRIBE` 防全集群广播风暴），`jobs` 保留 PG Outbox 事务入队但通过 Debezium/Relay 转发至 Kafka 由无状态 Worker 集群消费。

### 5.3 亿级演进后的服务器硬件测算

- **Go 应用层（极省内存，4 核 4G 即可胜任）**：单实例实测 RSS `< 65 MB`、生产限 `256 MiB`；亿级中高流量（峰值 1~2 万 QPS）仅需 **4~5 台 4 核 4G** 跑无状态三进程（超高并发 10~30 万 QPS 时叠边缘 CDN 并扩至 6~10 台）。
- **有状态存储层（真正吃预算的地方，以 1 亿瘦身短链 `~35 GB` + 日均 1 亿点击为基准）**：
  - **OLTP 主库**：主从 `2 × 8核32G`（剥离 GIN 与实时点击后 35 GB 主表可整表驻留内存）或 4 组分片 `4 × 4核16G` 主从；
  - **Redis**：`8~16 GB` 集群（兜住 1%~5% 活跃工作集）；
  - **Kafka**：`3 × 4核8G` + 500 GB SSD；
  - **ClickHouse**：`2 × 8核32G` + 1 TB NVMe SSD（1 分片 2 副本，90 天 90 亿次点击压缩约 `200~300 GB`）；
  - **Elasticsearch（可选）**：`3 × 4核16G`（若亿级只保留精确短码与标签筛选，可直接省掉约 30% 成本）。

---

## 六、可复现核心实验命令摘录

1. **启动隔离 ClickHouse 24.8（4 vCPU / 2 GiB）并建表与物化视图**：
   ```bash
   docker run -d --name ori-bench-ch --cpus=4 --memory=2g --memory-swap=3g \
     -e CLICKHOUSE_DB=ori_olap -e CLICKHOUSE_USER=default \
     -e CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT=1 clickhouse/clickhouse-server:24.8-alpine
   ```
   按 10 批 × 1,000 万行向 `ori_clicks`（`ORDER BY (tenant_id, day, link_id, ts)`）灌入 1 亿行（`Tenant 1` 占 5,000 万行 / 1,300 万独立访客），自动同步写入 `ori_tenant_daily_agg`（`AggregatingMergeTree`），通过 `system.parts_columns` 与 `system.query_log` 精确读取落盘体积、读取行数、耗时与峰值内存。
2. **启动隔离 PostgreSQL 17（4 vCPU / 2 GiB，复用生产参数）对照**：
   ```bash
   docker run -d --name ori-bench-pg --cpus=4 --memory=2g --memory-swap=3g \
     -e POSTGRES_USER=ori -e POSTGRES_PASSWORD=ori -e POSTGRES_DB=ori_bench \
     postgres:17-alpine postgres -c shared_buffers=256MB -c work_mem=16MB \
     -c effective_cache_size=768MB -c maintenance_work_mem=256MB \
     -c max_parallel_workers_per_gather=2 -c max_connections=100
   ```
   建齐 `migrations/013` + `030` + `033` 分区表与覆盖索引，分 S1（20 万日行 / 15 万 UV 行）与 S2（115.6 万日行 / 515 万 UV 行）两档运行 `internal/analytics/store_overview.go` 同款 `OV_2`/`OV_3`/`OV_4` SQL 并采集 `EXPLAIN (ANALYZE, BUFFERS)`。

## 七、沉淀与行动结论

- **架构现状维持不变**：当前单 PG + 可丢失 Redis 仍完全覆盖千万级甜点区，**不在当前阶段引入 ClickHouse/Kafka/ES 破坏极简部署优势**。
- **生产部署提醒**：若采用容器化自建 PostgreSQL（如 `--profile local-db`），建议配置 `shm_size: 512m`（或按需调高）以防大查询并行 Hash Join 撞穿 Docker 默认 `64 MB /dev/shm`。
- **升级触发阈值已实证锁定**：单租户 90 天 `link_clicks_daily` 逼近 **100 万行** 或 `link_visitors_daily` 逼近 **500 万行**、`OV_2` 冷回源 P95 持续超过数秒时，按第五节 Step 1 沿 `click.Store` 接口平滑迁出点击分析至 Kafka + ClickHouse。
