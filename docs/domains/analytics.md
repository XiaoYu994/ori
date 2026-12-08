<!-- last-reviewed: 2026-12-08 -->

# 点击采集、多维分析与分区治理域

本域负责公开跳转异步点击采集、爬虫（Bot）去噪、6 维访客画像与离线 GeoIP 解析、按天去重访客（UV）、月分区生命周期治理，以及单链与组织级数据看板（含可选 Kafka + ClickHouse OLAP 扩展管线）。HTTP Schema 以 [api/openapi.yaml](../../api/openapi.yaml) 为准，表与分区定义以 [migrations/](../../migrations) 为准。

- 关联决策：[ADR 0001](../adr/0001-modular-monolith-and-package-boundaries.md)（`FEATURE_ANALYTICS` 模块裁剪）、[ADR 0007](../adr/0007-timeseries-partitioning-and-retention.md)（按月分区与保留期）、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)（异步分片批写与统计存储边界）、[ADR 0012](../adr/0012-optional-kafka-clickhouse-olap-pipeline.md)（可选 Kafka + ClickHouse OLAP 管线）

---

## 1. 异步点击采集与双轨写入链路

### 采集边界与数据流向

```txt
GET /r/{code} 或 <verified-custom-host>/{slug} (未断连) -> click.NewClick (Bot/6维/GeoIP/UV) -> 有界内存缓冲 (非阻塞，满即丢弃)
  ├─ 默认单 PG 模式：按 LinkID % Shards 分片聚合 (1000条 或 1s) -> 单事务批量写入 PostgreSQL 统计表
  └─ 可选 OLAP 模式（配 KAFKA_BROKERS）：clickkafka.Producer 按 link_id 分区异步发 Kafka -> worker 攒批写 ClickHouse
```

- **采集触发与模块裁剪**：仅未断开连接的 `GET` 跳转且 `FEATURE_ANALYTICS=true` 时采集点击；`HEAD` 请求与 `404` 失效链接不计点击。设 `FEATURE_ANALYTICS=false` 时，`redirector` 免配 `VISITOR_SALT` 且不启动采集器，`console` 不挂载统计路由，按点击/UV 排序返回 `400 ANALYTICS_DISABLED`。

### 默认单 PG 分片批写与锁序约束

- **按链确定性分片**：缓冲（默认总容量 `8192`，生产模板 `16384`）按 `redirector.clicks.shards`（默认 `4`）均分为独立通道与协程，按 `uint64(LinkID) % Shards` 路由——同一短链恒落入同一分片，兼得**多核零行锁冲突并行落库**与**单批键空间收敛带来的 ~4x 内存折叠率**（分片满即丢弃并计 `ori_clicks_dropped_total`，绝不阻塞跳转）。
- **事务级异步提交与异常时钟收敛**：各分片按 `1000` 条或 `1s` 聚合成批（写库超时 `5s`），默认仅在当前点击批写事务内设 `SET LOCAL synchronous_commit = off` 免除磁盘 `fsync` 等待（绝不波及控制面强持久性事务）；写库时以数据库 `now()` 为准，将超过 `dbNow + 5m` 的未来异常时间戳收敛为 `dbNow`，防止溢出到默认分区或同批 `unnest` 主键冲突。
- **7 步严格写库锁序（防死锁红线）**：Go 侧完成 5-map 折叠去重后，在单事务内严格按序执行：
  1. 按 **`link_id ASC` 先锁 `links FOR UPDATE`** 并一次取出活跃 `link_id -> tenant_id`（与删链清理同序防死锁，省去子表冗余 `JOIN`）；
  2. 写入 `link_clicks_daily`（`clicks`、`bot_clicks`）；
  3. 写入 `link_clicks_hourly`（UTC 整点 `clicks`、`bot_clicks`）；
  4. 写入 `link_dimension_daily`（6 类维度计数）；
  5. 写入 `link_visitors_daily`（仅人类流量写 16 字节 `visitor_hash`，借 `ON CONFLICT DO NOTHING RETURNING link_id, day` 统计当日新增访客并同语句原子累加 `link_clicks_daily.unique_visitors`）；
  6. 原子累加 `links.clicks`、`links.unique_visitors` 并更新 `links.last_clicked_at = GREATEST(...)`（**`last_clicked_at` 严禁建索引**）；
  7. 事务最末尾按 `(tenant_id, day, dimension, value) ASC` 写入 `tenant_dimension_daily`（紧邻 `COMMIT` 将持锁压至 `< 0.5ms`，与删链扣减锁序严格对齐）。
- **刻意不做什么**：不引入共用 Redis 队列缓冲点击（写入瓶颈在 PG 落库而非内存入队，积压会挤占跳转读缓存且崩溃重放会导致非幂等累加翻倍）。

---

## 2. Bot 去噪、6 维画像、GeoIP 与每日 UV 口径

- **Bot 双口径隔离**：`click.NewClick` 结合只读扁平 Aho-Corasick 状态机（`uamatcher.go` 单遍零分配提取特征掩码）与 `go-useragent` 判定 `IsBot`。爬虫点击照常计入总 `clicks`（保证 `302 = clicks + dropped + write_error` 运维对账）、`bot_clicks` 及 `device = 'bot'`，**绝不写入 `link_visitors_daily` 与人类 5 维**，防止污染 UV 与渠道分布。
- **6 维分析口径**（旧 `client` 维度已淘汰，数据库 `CHECK` 仅暂留供存量分区自然过期）：

| 维度 | 取值与归一化规则 |
| --- | --- |
| `referrer` | 提取小写 host 并剥离前导 `www.`（常规 URL 走零分配切片快路径）；空记 `direct`，非法或超长记 `other` |
| `device` | 固定 5 类：`desktop` / `mobile` / `tablet` / `bot` / `other` |
| `os` | 固定 7 类：`ios` / `android` / `windows` / `macos` / `linux` / `chromeos` / `other` |
| `browser` | 分层识别 CLI（`cli`）→ 社交/办公 App WebView（`wecom`/`wechat`/`dingtalk`/`lark`/`qq`/`weibo`/`facebook`/`instagram`/`telegram`）→ 常规浏览器家族 |
| `country` | ISO 3166-1 alpha-2 两位大写国家码，未知记 `unknown` |
| `trigger` | 携带内部二维码标记 `?qr=1` 记 `qr`（**`302 Location` 始终输出原始目标 URL，绝不透传 `?qr=1`**），否则记 `click` |

- **零外部 I/O GeoIP（启动期 fail-fast）**：优先读取可信代理注入的国家头（`redirector.geoip.country_header`；若配置了该头但 `trusted_proxies` 为空，**`redirector` 启动直接报错退出**防伪造）；其次回退本地 mmap 离线 MMDB（文件缺失或损坏同样启动 fail-fast）。
- **按天盐隐私 UV**：`HMAC-SHA256(VISITOR_SALT, "v2\x00" + UTC日期 + "\x00" + IP + "\x00" + device + "\x00" + os + "\x00" + browser)` 取前 16 字节（热路径经 `sync.Pool` 复用 HMAC 状态与缓冲，拷贝至独立 16 字节切片后归还以杜绝切片别名；跨天不可关联，多日区间 `unique_visitors` 为每日去重数之和）。

---

## 3. 月分区治理与数据保留期

- **5 张按月范围分区表**（均含 `*_default` 兜底分区）：
  - **4 张日表**（`link_clicks_daily`、`link_dimension_daily`、`link_visitors_daily` 及开 RLS 的 `tenant_dimension_daily`）：按 UTC `day` 分区，默认保留 `worker.retention.stats_days = 90` 天。
  - **1 张小时表**（`link_clicks_hourly`）：仅记 UTC 整点汇总（不拆维度与访客，避免 24 倍存储膨胀），默认保留 `worker.retention.hourly_stats_days = 30` 天。
- **分区维护与删链清理约束**：
  - `EnsureStatsPartitions` 提前预建未来 2 个月分区，超期整月分区直接 `DROP TABLE`（DDL 事务强制 `SET LOCAL lock_timeout = '3s'`，**严禁删除 `*_default` 分区**）。
  - `link.purge_stats` 异步清理由彻底删链残留的统计行时，必须依据各表**完整主键元组**带 `LIMIT` 分批删除（禁止使用跨分区不唯一的 `ctid`）；其中 `link_clicks_daily` 留到最后清理，确保分批删除 `link_dimension_daily` 时能在同事务内按 `(tenant_id, day, dimension, value)` 升序锁原子扣减并清零 `tenant_dimension_daily`。

---

## 4. 单链统计、组织看板与可选 OLAP 管线

### 单链统计与组织宏观看板

- **单链统计（`GET /api/v1/links/{code}/stats`）**：在 `REPEATABLE READ` + `ori_tenant` RLS 只读事务内查询；支持 `granularity=day`（最大跨度 90 天）与 `granularity=hour`（最大跨度 168 小时，小时模式下维度与 UV 按覆盖的 UTC 自然日返回）。每日 UV 直读 `link_clicks_daily.unique_visitors`（零 `link_visitors_daily` 扫描），6 维分布经单条 `ROW_NUMBER() OVER (PARTITION BY dimension ...)` 窗口 SQL 单遍扫描产出。
- **组织宏观看板（`GET /api/v1/analytics/overview?days=7|30|90`）**：
  - **缓存与合并回源**：外层经 `analytics.NewCachedOverviewReader` 包装，按 `ori:analytics:overview:v1:<tenant_id>:<days>:<utc_day>` 缓存 `30s`（编入 UTC 自然日防跨零点脏读，Redis 故障 fail-open），无 Redis 模式仍保留进程内 `singleflight` 合并并发查询。
  - **单 PG 回源查询**：在单一 `REPEATABLE READ` + RLS 事务内执行 5 条 SQL（配额与 4 态分布、命中覆盖索引的 `generate_series` 补零趋势 + 环比 + `MA7` 均线、直查 `tenant_dimension_daily` 的 `GROUPING SETS + FILTER` 零 Join 汇总、Top 10 热门短链 + 标签回填、按标签/未打标汇总）。口径上 `Summary`/`Daily`/`Dimensions` 包含保留期内已进回收站短链的历史真实流量，`TopLinks`/`Tags` 仅面向当前未软删短链。

### 可选 Kafka + ClickHouse OLAP 扩展管线（[ADR 0012](../adr/0012-optional-kafka-clickhouse-olap-pipeline.md)）

单 PG 架构稳健覆盖中小规模流量，但在单租户 90 天达百万级 `link_clicks_daily` 行 / 500 万级访客行时会触及外排超时拐点（详见 [1 亿行容量实测](../postmortems/2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md)）。配置 `KAFKA_BROKERS` 与 `CLICKHOUSE_URL` 后可零改代码切换至混合 OLAP 管线（未配置时 100% 沿用单 PG）：

- **写链路（`redirector`）**：检测到 `KAFKA_BROKERS` 时切换为 `clickkafka.Producer`（按 `link_id` 分区发 Kafka，不再回写 PG `links.clicks` 消除 `0%` HOT 写放大）。
- **消费、DDL 独占归属与清理（`console worker`）**：
  - 须同时配置 `KAFKA_BROKERS` 与 `CLICKHOUSE_URL`（仅配其一启动期 fail-fast 退出），并**独占执行 `olap.EnsureSchema`** 应用自定义保留期 TTL；
  - 禁用自动提交，按 `OLAP_BATCH_SIZE` / `OLAP_FLUSH_INTERVAL` 攒批写入 `ori_clicks` 驱动物化视图（写盘成功即清缓冲，提交位点瞬态失败仅重试提交不重复写库，畸形消息经 `logx.Throttler` 节流）；`link.purge_stats` 异步触发 ClickHouse 轻量删除与聚合清理。
- **混合事实源只读查询（`console serve`）**：检测到 `CLICKHOUSE_URL` 时以只读 `olap.Reader` 接入（**严禁在 `serve` 执行 `EnsureSchema` DDL**，防止默认 TTL 覆盖 `worker` 配置）；租户 RLS 校验、配额与短链/标签元数据走 PG 只读事务，重型趋势、`uniqCombined` UV、6 维与 TopLinks 聚合查 ClickHouse（**严禁跨 ClickHouse RPC 持有 PG 事务连接**）。

---

## 5. 核心源码地图

- **点击解析与异步分片采集**：[internal/analytics/click/click.go](../../internal/analytics/click/click.go)、[internal/analytics/click/uamatcher.go](../../internal/analytics/click/uamatcher.go)、[internal/analytics/click/recorder.go](../../internal/analytics/click/recorder.go)、[internal/redirector/geoip.go](../../internal/redirector/geoip.go)
- **PG 批写、统计查询与看板缓存**：[internal/link/redirect/clicks.go](../../internal/link/redirect/clicks.go)、[internal/analytics/store.go](../../internal/analytics/store.go)、[internal/analytics/store_overview.go](../../internal/analytics/store_overview.go)、[internal/analytics/overview_cache.go](../../internal/analytics/overview_cache.go)、[internal/analytics/hook.go](../../internal/analytics/hook.go)
- **可选 Kafka + ClickHouse 管线**：[internal/analytics/clickkafka/producer.go](../../internal/analytics/clickkafka/producer.go)、[internal/analytics/olap/](../../internal/analytics/olap)
- **HTTP 接口与前端看板**：[internal/analytics/api.go](../../internal/analytics/api.go)、[internal/analytics/api_overview.go](../../internal/analytics/api_overview.go)、[web/src/features/overview/](../../web/src/features/overview)
