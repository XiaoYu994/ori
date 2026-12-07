<!-- last-reviewed: 2026-12-07 -->

# 点击采集、多维分析与分区治理域

本域覆盖 `redirector` 异步点击采集、Bot 去噪、6 维分类与零 I/O 地域解析、按天盐访客 UV、日/小时月分区表与保留期治理、单链统计与组织级宏观数据看板。API 契约以 [api/openapi.yaml](../../api/openapi.yaml) 为准，表与分区定义以 [migrations/](../../migrations) 为准。

- 关联核心 ADR：[ADR 0001](../adr/0001-modular-monolith-and-package-boundaries.md)（`FEATURE_ANALYTICS` 模块裁剪）、[ADR 0007](../adr/0007-timeseries-partitioning-and-retention.md)（按月分区与保留期）、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)（按链分片异步写入与统计存储边界）、[ADR 0012](../adr/0012-optional-kafka-clickhouse-olap-pipeline.md)（可选 Kafka + ClickHouse OLAP 扩展管线）

## 1. 异步采集与按链分片并行写入链（`analytics/click` + `link/redirect`）

- **非阻塞热路径与按链分片路由**：仅 `GET /r/{code}` 在返回 `302` 前且客户端未断开时调用 `click.NewClick` 并将事件投入有界缓冲（默认总容量 `8192`，生产模板 `16384`，可通过 `redirector.clicks.buffer` 配置）；缓冲按 `redirector.clicks.shards`（默认 `4`）均分为独立通道与后台协程，按 `uint64(LinkID) % Shards` 确定性路由（同一短链恒落入同一分片，兼得**多核零行锁冲突并行落库**与**单批键空间收敛带来的 ~4x 内存折叠率**）；`HEAD`、404/失效链接不计点击；任一分片缓冲满立即返回并递增 `ori_clicks_dropped_total`（不重试、不阻塞跳转）。
- **分片批量落库、事务级异步提交与锁序**：各分片协程按 `1000` 条或 `1s`（`redirector.clicks.batch_size` / `flush_interval`）聚合成批（运行期写库超时 `5s`），复用 `RecordClicks` Go 侧 5-map 去重后在单个 PostgreSQL 事务内执行（当 `redirector.clicks.async_commit = true` 默认开启时，仅在本事务内设置 `SET LOCAL synchronous_commit = off` 免除等待磁盘 `fsync` 延迟，绝不波及控制面强持久性事务）：
  1. 按 **`link_id ASC` 先锁 `links FOR UPDATE`** 并一次性读取活跃 `link_id -> tenant_id` 映射（与删链清理保持同一锁序防死锁，并消除后续 4 张子表冗余 `JOIN links`）；
  2. `link_clicks_daily`（`clicks`、`bot_clicks`）；
  3. `link_clicks_hourly`（`clicks`、`bot_clicks`，UTC 整点）；
  4. `link_dimension_daily`（`referrer`/`country`/`os`/`browser`/`device`/`trigger`）；
  5. `link_visitors_daily`（仅人类流量写 16 字节 `visitor_hash`；通过 `ON CONFLICT DO NOTHING RETURNING link_id, day` 统计本次真正新增的非爬虫访客日记录，并在同一语句原子累加 `link_clicks_daily.unique_visitors`）；
  6. `links.clicks` 累加、`links.unique_visitors` 原子累加（由迁移 [030_link_unique_visitors.up.sql](../../migrations/030_link_unique_visitors.up.sql) 初始化回填并建立 `idx_links_tenant_uv_id`）与 `links.last_clicked_at = GREATEST(...)`（严禁对 `last_clicked_at` 建索引）；
  7. `tenant_dimension_daily`（SQL 内经 `SELECT ... FROM unnest(...) ORDER BY 1 ASC, 2 ASC, 3 ASC, 4 ASC` 与 PG 排序规则对齐后再写入，排在事务最末尾紧邻 `COMMIT` 持锁 `< 0.5ms`，与 `analytics.lockTenantDimensionBatchSQL` 锁序严格一致，实测吞吐优于 16 路条带化表 `16%` 且跨分片/清理零死锁）。
  - **实测边界与演进路线**：升级至 4 分片 + 事务级异步提交后，真实 PG 17（含 30% 新增独立访客）实测吞吐达 50 热链 **`86,836 clicks/s`**（较单协程提速 **`3.71x`**，8 分片达 `113,160`）、80/20 混流 **`40,414 clicks/s`**（**`4.06x`**）、500 条均匀长尾 **`45,898 clicks/s`**（**`8.29x`**）；仓库内置 `BenchmarkRecordClicksShardsAndAsyncCommit` 实测 `15,601 -> 59,744 clicks/s`（**`3.83x`**，单批堆分配字节降 **`-32.5%`**），详见 [分片并行与预聚合调优复盘](../postmortems/2026-12-02-sharded-click-recorder-and-analytics-schema-optimization.md)。刻意不引入共用 Redis 消息队列（瓶颈在 PG 落库而非上游入队，积压会挤占 `/r/{code}` 读缓存且 PEL 崩溃重放会导致非幂等累加翻倍），也不做常驻 `2–5s` 时间窗双缓冲；后续若触及商业计费或数十万级稳态写拐点，按 [ADR 0009](../adr/0009-click-recording-and-analytics-storage.md) 直接演进至 OLTP/OLAP 彻底分离（Kafka + 流式聚合 + ClickHouse/Doris）。
- **可裁剪边界**：配置 `FEATURE_ANALYTICS=false` 时，`redirector` 不要求 `VISITOR_SALT` 且传 `nil` `ClickRecorder`，`console` 不挂载单链统计与组织概览路由、列表忽略点击统计表、`sort=clicks*` 返回 `400 ANALYTICS_DISABLED`。

## 2. Bot 去噪、6 维解析、地域与 UV 隐私口径

- **Bot 双口径隔离**：`click.NewClick` 结合只读扁平 Aho-Corasick 状态机（`uamatcher.go` 单遍 ASCII 折叠提取 CLI / Bot / App WebView / 词界 `bot` / 设备与 OS 特征掩码，零 `strings.ToLower` 分配）与 `go-useragent` 判定 `IsBot`。`bot` 点击照常计入 `links.clicks`（保证 `302 = clicks + dropped + write_error` 运维对账）及日/小时 `bot_clicks`、仅写一条 `device = 'bot'` 维度，**不写入 `link_visitors_daily` 与人类 5 维**，彻底阻止爬虫污染 UV 与渠道分布。
- **6 维分析体系**（已彻底淘汰粗粒度的旧 `client` 维度，数据库 `CHECK` 仅暂留 `'client'` 供 90 天存量平滑淘汰）：
  - `referrer`：提取小写 host 并剥离前导 `www.`（常规 `http://`/`https://`/`//` 走零分配切片快路径，异常/IPv6/转义回退 `url.Parse`）；空记 `direct`，非法/超长记 `other`；
  - `device`：固定 5 类（`desktop`/`mobile`/`tablet`/`bot`/`other`）；
  - `os`：固定 7 类（`ios`/`android`/`windows`/`macos`/`linux`/`chromeos`/`other`）；
  - `browser`：分层识别 CLI（`cli`）→ 国内/社交 App WebView（`wecom`/`wechat`/`dingtalk`/`lark`/`qq`/`weibo`/`facebook`/`instagram`/`telegram`）→ `go-useragent` 前缀树（数据库不设枚举约束，便于随解析库升级）；
  - `country`：ISO 3166-1 alpha-2 大写两位代码或 `unknown`；
  - `trigger`：控制台二维码带内部 `?qr=1` 标记触发 `trigger = 'qr'`（**302 `Location` 始终输出原始 `l.URL`，绝不透传 `?qr=1`**；常规空 `RawQuery` 与 `qr=1` 走零分配快路径跳过 `url.ParseQuery`），否则为 `click`。
- **零外部 I/O 地理定位（GeoIP）**：优先读取可信代理注入的国家头（`redirector.geoip.country_header`），若配置该项但 `trusted_proxies` 为空则 **`redirector` 启动期直接报错退出**；其次回退本地 mmap 离线 MMDB（`redirector.geoip.mmdb_path`，损坏或缺失同样启动期 fail-fast）。
- **每日去重访客（UV）**：`HMAC-SHA256(VISITOR_SALT, "v2\x00" + UTC 日期 + "\x00" + IP + "\x00" + device + "\x00" + os + "\x00" + browser)` 取前 16 字节存入 `link_visitors_daily`（基于归一化客户端三元组防小版本号基数膨胀；热路径经 `sync.Pool` 复用 HMAC 状态与拼装缓冲，拷贝至独立 16 字节切片后归还以杜绝别名共享；跨天不可关联，区间 `unique_visitors` 为每日去重数之和）。
- **未来点击时间收敛**：`RecordClicks` 写库事务内以数据库 `now()` 为准，仅将超过 `dbNow + 5m` 的未来异常时间戳收敛为 `dbNow`，防止溢出到未来月表/默认分区或触发同批 `unnest` 主键冲突；历史回溯测试时间不受影响。

## 3. 分区治理与保留期

- **5 张按月范围分区统计表**（均含 `*_default` 兜底分区）：
  - 日表 `link_clicks_daily`、`link_dimension_daily`、`link_visitors_daily`、`tenant_dimension_daily`（迁移 [033_tenant_dimension_daily_and_index_tuning.up.sql](../../migrations/033_tenant_dimension_daily_and_index_tuning.up.sql)，开启零 `OR` fail-closed RLS）：按 UTC `day` 分区，默认保留 `worker.retention.stats_days = 90`。
  - 小时表 `link_clicks_hourly`：只记 UTC 整点汇总（不拆维度和访客，避免 24 倍体积放大），默认保留 `worker.retention.hourly_stats_days = 30`。
- **维护与删除清理**：`analyticsWorkerModule` 负责 `EnsureStatsPartitions`（预建未来 2 个月分区）、按整月边界 `DROP TABLE` 淘汰超期分区（DDL 强制 `SET LOCAL lock_timeout = '3s'`，**永不删除 `*_default`**），以及响应 `link.purge_stats` 任务基于各表**完整主键元组**分批清理由彻底删链残留的统计行（禁止跨分区不唯一的 `ctid`；`PurgeLinkStatsBatch` 将 `link_clicks_daily` 留到最后清理，以便在分批删除 `link_dimension_daily` 时同事务按 `(tenant_id, day, dimension, value)` 升序锁原子扣减并清理归零的 `tenant_dimension_daily` 行）。

## 4. 单链统计与组织级宏观数据看板

- **单链详情（`GET /api/v1/links/{code}/stats`）**：在 `REPEATABLE READ` + `ori_tenant` RLS 只读事务内读取；支持 `granularity=day`（默认 8 个 UTC 日、支持任意 `from <= to` 闭区间含单日、最大跨度 90 天）与 `granularity=hour`（默认 24 小时、支持 `from <= to` 含单小时、最大 168 小时；小时模式下维度与 UV 按覆盖的 UTC 自然日返回）；每日 UV 直接读取 `link_clicks_daily.unique_visitors`（零 `link_visitors_daily` 表扫描），6 个维度分布通过单条 `ROW_NUMBER() OVER (PARTITION BY dimension ...)` 窗口 SQL 单遍扫描 `link_dimension_daily` 产出；前端提供快捷窗口（`24h`/`7d`/`30d`/`90d`）、自定义 UTC 日期区间选择（URL 同步 `?range=custom&from=...&to=...`）与「隐藏机器人流量」实时减法切换。
- **组织级宏观看板（`GET /api/v1/analytics/overview?days=7|30|90`）**：
  - 由 `analytics.NewOverviewModule` 挂载（鉴权 `stats:read`，支持会话与 API Key），在 `console serve` 入口经 `analytics.NewCachedOverviewReader` 包装；
  - **短 TTL Redis 缓存 + 进程内 `singleflight`**：按 `ori:analytics:overview:v1:<tenant_id>:<days>:<utc_day>` 缓存 `30s`（显式编入 UTC 自然日防跨零点脏读），fail-open 降级（Redis 不可达时不回写，指标记入 `ori_overview_cache_lookups_total{result}`），无 Redis 模式下仍保留进程内 `singleflight` 合并并发回源；
  - **租户维度预聚合 + 覆盖索引实时汇总**：回源时在单一 `REPEATABLE READ` + RLS 事务内执行 5 条 SQL（配额与 4 态分布、命中 `INCLUDE (bot_clicks, unique_visitors)` 覆盖索引的 `generate_series` 日历补零 + `LAG` 环比 + `MA7` 7 日移动平均、直查 `tenant_dimension_daily` 的 `GROUPING SETS + FILTER` 零 Join 单遍维度汇总［36 万维度行下从 `199.61ms` 降至 `1.11ms`，提速 **`180.5x`**］、Top 10 热门短链 + 批量回填标签、多对多标签聚合与 `untagged` 汇总）；口径上 `Summary`/`Daily`/`Dimensions` 反映保留期内租户真实历史流量（含已进回收站的短链），`TopLinks`/`Tags` 聚焦当前未软删短链；
  - **已知升级门槛与可选 OLAP 扩展线（[ADR 0012](../adr/0012-optional-kafka-clickhouse-olap-pipeline.md)）**：10 万链 / 184 万点击实测加短 TTL 缓存后 `c=16` 稳态达 `2,142 QPS`（P50 `5.8ms` / 零 `504`）；单租户 90 天实证达 `115 万` `link_clicks_daily` 行 + `515 万` `link_visitors_daily` 行时 `OV_2` 触发 `156 MB` 外排耗时 `6.2s~6.4s` 击穿 `5s` 超时，而同规格 ClickHouse 1 亿原始行裸扫 `uniqCombined` 仅 `550ms`、物化视图 `36ms`（详见 [1 亿行 ClickHouse vs PG 17 容量拐点实测](../postmortems/2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md)）。现已提供纯可选扩展管线（默认零外部依赖，未配 `KAFKA_BROKERS`/`CLICKHOUSE_URL` 时 100% 沿用单 PG；本地可用 `docker compose --profile olap up -d` 启动官方 Apache Kafka KRaft 与 ClickHouse 24.8）：
    - **写链路**：`redirector` 检测到 `KAFKA_BROKERS` 时切换 `click.Store` 为 `internal/analytics/clickkafka`（`franz-go` 按 `link_id` 分区发送标准 Kafka 协议消息，不再回写 PG `links.clicks` 消除 `0%` HOT 写放大）；
    - **消费、Schema 归属与异步清理**：`console worker` 检测到 `KAFKA_BROKERS` 与 `CLICKHOUSE_URL`（仅配其一启动期 fail-fast 报错）时独占执行 `olap.EnsureSchema`（应用自定义 `StatsRetentionDays`/`HourlyStatsRetentionDays` TTL）并启动 `internal/analytics/olap` `Consumer`（禁用自动提交、按 `OLAP_BATCH_SIZE`/`OLAP_FLUSH_INTERVAL` 攒批 `PrepareBatch` 写 `ori_clicks` 并触发 `ori_tenant_daily_agg`/`ori_tenant_dim_daily_agg`/`ori_link_hourly_agg` 物化视图，写盘成功后清空缓冲防重放、提交位点瞬态失败时仅重试提交位点不重复写库，畸形 JSON 告警经 `logx.Throttler` 节流；`link.purge_stats` 调用 `olap.PurgeLink(ctx, conn, tenantID, linkID)` 按 `(tenant_id, link_id)` 前缀命中排序键，其中 `ori_clicks` 轻量删除使用 `SETTINGS lightweight_deletes_sync = 0`，`ori_link_hourly_agg` 使用 `SETTINGS mutations_sync = 0`）；
    - **只读混合事实源读链路**：`console serve` 检测到 `CLICKHOUSE_URL` 时仅以只读方式接入 ClickHouse（**绝不执行 `olap.EnsureSchema` DDL**，避免用默认 TTL 覆盖 `worker` 自定义保留期）并用 `olap.Reader` 替代 `analytics.Store`（外层仍保留 `NewCachedOverviewReader`），租户 RLS 校验/配额/短链与标签元数据走 PG 只读事务，重型趋势/`uniqCombined` UV/6 维/TopLinks 聚合查 ClickHouse（绝不跨 ClickHouse RPC 持 PG 事务）。

## 5. 关键源码

- 点击分类与采集：[internal/analytics/click/click.go](../../internal/analytics/click/click.go)、[internal/analytics/click/uamatcher.go](../../internal/analytics/click/uamatcher.go)、[internal/analytics/click/recorder.go](../../internal/analytics/click/recorder.go)、[internal/analytics/clickkafka/producer.go](../../internal/analytics/clickkafka/producer.go)、[internal/redirector/geoip.go](../../internal/redirector/geoip.go)
- 写库、OLAP、缓存与查询：[internal/link/redirect/clicks.go](../../internal/link/redirect/clicks.go)、[internal/analytics/store.go](../../internal/analytics/store.go)、[internal/analytics/store_overview.go](../../internal/analytics/store_overview.go)、[internal/analytics/overview_cache.go](../../internal/analytics/overview_cache.go)、[internal/analytics/hook.go](../../internal/analytics/hook.go)、[internal/analytics/olap/](../../internal/analytics/olap)
- 接口与前端：[internal/analytics/api.go](../../internal/analytics/api.go)、[internal/analytics/api_overview.go](../../internal/analytics/api_overview.go)、[web/src/features/overview/](../../web/src/features/overview)
