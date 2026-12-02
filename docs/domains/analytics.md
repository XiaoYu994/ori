<!-- last-reviewed: 2026-12-02 -->

# 点击采集、多维分析与分区治理域

本域覆盖 `redirector` 异步点击采集、Bot 去噪、6 维分类与零 I/O 地域解析、按天盐访客 UV、日/小时月分区表与保留期治理、单链统计与组织级宏观数据看板。API 契约以 [api/openapi.yaml](../../api/openapi.yaml) 为准，表与分区定义以 [migrations/](../../migrations) 为准。

- 关联核心 ADR：[ADR 0007](../adr/0007-async-click-recording.md)（异步单写入者）、[ADR 0026](../adr/0026-timeseries-partitioning-and-retention.md)（按月分区与保留期）、[ADR 0029](../adr/0029-modular-feature-plugins.md)（`FEATURE_ANALYTICS` 裁剪）、[ADR 0038](../adr/0038-click-analytics-v2-dimensions-hourly-and-bot-filtering.md)（UV 持久边界与 Bot/GeoIP 决策）

## 1. 异步采集与单写入者写入链（`analytics/click` + `link/redirect`）

- **非阻塞热路径**：仅 `GET /r/{code}` 在返回 `302` 前且客户端未断开时调用 `click.NewClick` 并将事件投入有界缓冲（默认 `8192`，生产模板 `16384`，可通过 `redirector.clicks.buffer` 配置）；`HEAD`、404/失效链接不计点击；缓冲满立即返回并递增 `ori_clicks_dropped_total`（不重试、不阻塞跳转）。
- **单写入者批量落库与容量边界**：后台单协程按 `1000` 条或 `1s`（`redirector.clicks.batch_size` / `flush_interval`）聚合成批（运行期写库超时 `5s`），复用 `RecordClicks` Go 侧 5-map 去重后在单个 PostgreSQL 事务内按 **`link_id ASC` 先锁 `links FOR UPDATE`**（与删链清理保持同一锁序防死锁），依次写入：
  1. `link_clicks_daily`（`clicks`、`bot_clicks`）；
  2. `link_clicks_hourly`（`clicks`、`bot_clicks`，UTC 整点）；
  3. `link_dimension_daily`（`referrer`/`country`/`os`/`browser`/`device`/`trigger`）；
  4. `link_visitors_daily`（仅人类流量写 16 字节 `visitor_hash`；通过 `ON CONFLICT DO NOTHING RETURNING link_id, day` 统计本次真正新增的非爬虫访客日记录，并在同一语句原子累加 `link_clicks_daily.unique_visitors`）；
  5. `links.clicks` 累加、`links.unique_visitors` 原子累加（由迁移 [030_link_unique_visitors.up.sql](../../migrations/030_link_unique_visitors.up.sql) 初始化回填并建立 `idx_links_tenant_uv_id`）与 `links.last_clicked_at = GREATEST(...)`（严禁对 `last_clicked_at` 建索引）。
  - **实测边界与演进路线**：升级至 `batch=1000` 后，真实 PG `BenchmarkRecordClicksBatchSizes`（`count=3`）实测单写入者吞吐达 50 热链 **`27,292 clicks/s`**（`36.64 ms/op`，较 `batch=100` 提速 **5.1x**）、80/20 混流 **`12,290 clicks/s`**（`81.37 ms/op`，**2.86x**）、500 条长尾 **`6,701 clicks/s`**（`149.23 ms/op`，**1.87x**）；生产 `16384` 缓冲（约 `2.6 MiB`）可兜住万级短时突发约 `1.6s`。刻意不做常驻 `2–5s` 内存时间窗 5-map 双缓冲（`visitor_hash` 与长尾 `link_id` 无法折叠，拉长窗口反放大 `FOR UPDATE` 持锁阻塞控制面并扩大崩溃丢数窗，仅极端单热链且禁 MQ 场景例外）；后续若真实非压测持续掉数或触及商业计费拐点，按 [ADR 0007](../adr/0007-async-click-recording.md) 直接演进至 OLTP/OLAP 彻底分离（本地顺序日志/Kafka + 流式聚合 + ClickHouse/Doris）。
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

- **4 张按月范围分区统计表**（均含 `*_default` 兜底分区）：
  - 日表 `link_clicks_daily`、`link_dimension_daily`、`link_visitors_daily`：按 UTC `day` 分区，默认保留 `worker.retention.stats_days = 90`。
  - 小时表 `link_clicks_hourly`：只记 UTC 整点汇总（不拆维度和访客，避免 24 倍体积放大），默认保留 `worker.retention.hourly_stats_days = 30`。
- **维护与删除清理**：`analyticsWorkerModule` 负责 `EnsureStatsPartitions`（预建未来 2 个月分区）、按整月边界 `DROP TABLE` 淘汰超期分区（DDL 强制 `SET LOCAL lock_timeout = '3s'`，**永不删除 `*_default`**），以及响应 `link.purge_stats` 任务基于各表**完整主键元组**分批清理由彻底删链残留的统计行（禁止跨分区不唯一的 `ctid`）。

## 4. 单链统计与组织级宏观数据看板

- **单链详情（`GET /api/v1/links/{code}/stats`）**：在 `REPEATABLE READ` + `ori_tenant` RLS 只读事务内读取；支持 `granularity=day`（默认 8 个 UTC 日、支持任意 `from <= to` 闭区间含单日、最大跨度 90 天）与 `granularity=hour`（默认 24 小时、支持 `from <= to` 含单小时、最大 168 小时；小时模式下维度与 UV 按覆盖的 UTC 自然日返回）；前端提供快捷窗口（`24h`/`7d`/`30d`/`90d`）、自定义 UTC 日期区间选择（URL 同步 `?range=custom&from=...&to=...`）与「隐藏机器人流量」实时减法切换。
- **组织级宏观看板（`GET /api/v1/analytics/overview?days=7|30|90`）**：
  - 由 `analytics.NewOverviewModule` 挂载（鉴权 `stats:read`，支持会话与 API Key），在 `console serve` 入口经 `analytics.NewCachedOverviewReader` 包装；
  - **短 TTL Redis 缓存 + 进程内 `singleflight`**：按 `ori:analytics:overview:v1:<tenant_id>:<days>:<utc_day>` 缓存 `30s`（显式编入 UTC 自然日防跨零点脏读），fail-open 降级（Redis 不可达时不回写，指标记入 `ori_overview_cache_lookups_total{result}`），无 Redis 模式下仍保留进程内 `singleflight` 合并并发回源；
  - **零预聚合表实时聚合**：回源时在单一 `REPEATABLE READ` + RLS 事务内执行 5 条 SQL（配额与 4 态分布、`generate_series` 日历补零 + `LAG` 环比 + `MA7` 7 日移动平均、`GROUPING SETS + FILTER` 单次扫描产出维度明细与真实分母、Top 10 热门短链 + 批量回填标签、多对多标签聚合与 `untagged` 汇总，标签点击允许自然重叠不做拆半）；
  - **已知升级门槛**：10 万链 / 184 万点击实测加短 TTL 缓存后 `c=16` 稳态达 `2,142 QPS`（P50 `5.8ms` / 零 `504`），冷 16 并发击穿 `690ms` 合并回源；仅当单租户单次回源 P95 持续超过数秒或单季 `link_clicks_daily` 超 `100 万` 行时，再另立 ADR 与迁移引入增量汇总表 `tenant_clicks_daily`。

## 5. 关键源码

- 点击分类与采集：[internal/analytics/click/click.go](../../internal/analytics/click/click.go)、[internal/analytics/click/uamatcher.go](../../internal/analytics/click/uamatcher.go)、[internal/analytics/click/recorder.go](../../internal/analytics/click/recorder.go)、[internal/redirector/geoip.go](../../internal/redirector/geoip.go)
- 写库、缓存与查询：[internal/link/redirect/clicks.go](../../internal/link/redirect/clicks.go)、[internal/analytics/store.go](../../internal/analytics/store.go)、[internal/analytics/store_overview.go](../../internal/analytics/store_overview.go)、[internal/analytics/overview_cache.go](../../internal/analytics/overview_cache.go)、[internal/analytics/hook.go](../../internal/analytics/hook.go)
- 接口与前端：[internal/analytics/api.go](../../internal/analytics/api.go)、[internal/analytics/api_overview.go](../../internal/analytics/api_overview.go)、[web/src/features/overview/](../../web/src/features/overview)
