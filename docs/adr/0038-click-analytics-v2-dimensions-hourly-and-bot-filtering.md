# 0038. 点击分析详情升级：维度扩展、Bot 去噪、小时趋势与 UV 存储边界

- 状态：Accepted
- 日期：2026-11-27
- 相关：`0006`, `0007`, `0010`, `0012`, `0017`, `0024`, `0025`, `0026`, `0028`, `0029`, `0035`

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| Bot 流量去噪与统一口径 | 扩充社交链接预览与现代自动化抓取器识别；`bot` 仍累加 `links.clicks`（保障 302 总数对账），在日/小时表以 `bot_clicks` 独立计数，**不再写入 `link_visitors_daily` 与人类分析维度（`referrer`/`country`/`os`/`browser`/`trigger`）**，仅在 `device = 'bot'` 保留占比展示 |
| 高价值维度扩展与淘汰 `client` | 扩展 `link_dimension_daily` 新增 `country`、`os`、`browser`（`github.com/medama-io/go-useragent@v1.2.5` 叠加 App WebView/CLI 前置规则，**数据库不为 `browser` 值设枚举约束**）、`trigger`（`click` / `qr`）；淘汰信息熵过低的粗粒度 `client` 维度，全仓同步迁移 API/前端/测试，不留伪兼容壳；数据库 `CHECK` 约束在滚动升级与 90 天存量保留窗口内暂允许历史 `client` 行自然淘汰 |
| 地理位置零 I/O 解析 | `redirector` 支持可信代理注入的国家头（`redirector.geoip.country_header`，如 `CF-IPCountry`，**强绑定 `trusted_proxies` 验真**）与本地离线 MMDB 内存映射（`redirector.geoip.mmdb_path`，基于 `github.com/oschwald/maxminddb-golang/v2@v2.9.1`），跳转热路径零外部网络 I/O；未配置或内网 IP 记 `unknown`，继续不存明文 IP |
| 小时级点击趋势表 | 新增按月范围分区的 `link_clicks_hourly (link_id, hour, clicks, bot_clicks)`（**只记小时点击汇总，不拆维度**），默认保留 30 天（`worker.retention.hourly_stats_days: 30`），复用现有分区维护与 `link.purge_stats` 异步清理底座 |
| 二维码扫码归因与最后点击时间 | 控制台二维码 URL 附加内部参数 `?qr=1`，`redirector` 识别记 `trigger = 'qr'` 且 302 仍跳 `l.URL` 原值不透传该标记；`links` 新增可空 `last_clicked_at TIMESTAMPTZ`（**严禁建索引**以保护 HOT Update） |
| UV 持久存储边界 | 明确继续以 PostgreSQL `link_visitors_daily` 作为 UV 唯一事实源，**不以 Redis HyperLogLog 替代数据库**，守住 Redis「可丢失纯读缓存」（[ADR 0006](0006-redis-cache-design.md)）与无 Redis 极简单 PG 模式（[ADR 0029](0029-modular-feature-plugins.md)）边界 |

---

## 背景

在阶段 7（[ADR 0012](0012-click-analytics.md)）与架构加固第 4 批（[ADR 0026](0026-timeseries-partitioning-and-retention.md)）落地后，系统已经建立起「纯 CPU 元数据解析 → 异步 `ClickRecorder` 批处理 → PostgreSQL 按月分区日聚合表」的点击统计骨架，具备零跳转路径阻塞与低运维成本的优点。但对照真实短链 SaaS 产品的看板诉求及当前代码现状（[`internal/click/click.go`](../../internal/click/click.go)、[`internal/pgredirect/clicks.go`](../../internal/pgredirect/clicks.go)、[`internal/postgres/stats.go`](../../internal/postgres/stats.go)），存在五类具体不足与两个待明确的架构边界问题：

1. **Bot 与链接预览抓取器污染全部核心口径**：当前 `NewClick` 在判出 `bot == true` 后，仍照常计入 `links.clicks`、`link_clicks_daily`、`referrer` 与 `link_visitors_daily`（生成 `VisitorHash`），导致爬虫虚增 `unique_visitors` 并占满最重的访客明细表；同时 `botTokens` 缺少聊天软件的链接预览抓取器（如 `WhatsApp`、`Slack-ImgProxy`、`TelegramBot`、`Discordbot` 等），短链发进群聊尚未被真人点击就产生假点击，且统计接口与前端无法按“隐藏机器人”口径切换。
2. **维度过粗与社交 IM 分享黑洞**：
   - `device` 仅区分散点屏幕形态，分不出 `ios` 与 `android`（以及桌面端 `windows`/`macos`/`linux`）；
   - `client`（`browser`/`bot`/`cli`/`other`）在真实人类流量下 95% 以上落入 `browser`，信息熵极低，还需在每次写入多占 1 行 `link_dimension_daily` upsert（[ADR 0017](0017-defer-click-write-optimization.md) 实测该表占写入服务端耗时 38%）；
   - 通过微信、企业微信、钉钉、飞书、Telegram 等社交/IM App 内点击短链时，HTTP `Referer` 经常为空，流量全部掉进 `referrer=direct + device=mobile + client=browser` 黑洞，真实传播渠道彻底丢失；
   - [ADR 0012](0012-click-analytics.md) 预留的 `country` 地域维度尚未落地。
3. **二维码产品功能与统计断层**：前端 [`QRCodeDialog.tsx`](../../web/src/components/QRCodeDialog.tsx) 与 [`LinkStatsPage.tsx`](../../web/src/features/links/LinkStatsPage.tsx) 已支持生成并下载短链 PNG 二维码，但二维码编码的就是裸 `/r/{code}`，导致线下海报扫码与线上点击无法区分。
4. **缺少小时级趋势、时区对齐与僵尸链治理字段**：当前最小统计粒度为 UTC 自然日，既无法观察活动发出后 24 小时内的爆发曲线，也使东八区（UTC+8）等非 UTC 用户在凌晨 `00:00–08:00` 遭遇跨日统计错位；此外 `links` 只有累计 `clicks`，90 天月分区 `DROP TABLE` 淘汰后无法辨别旧短链最后一次被访问的时间。
5. **需要明确的两项存储架构边界**：
   - **是否需要在 PG 落单次访问明细流水表（`link_click_events`）**：即是否为了「最近访问日志」和任意多维交叉筛选而在 OLTP 库记录单次事件；
   - **是否应该用 Redis HyperLogLog 替代 `link_visitors_daily`**：即是否将每日 UV 去重迁出 PostgreSQL。

---

## 决策

### 1. Bot 去噪与双口径统计

- **扩充预览与爬虫识别范围**：在 [`internal/click/click.go`](../../internal/click/click.go) 扩充 `botTokens`，纳入主流社交预览与自动化抓取特征（如 `whatsapp`、`slack-imgproxy`、`slackbot`、`skypeuripreview`、`telegrambot`、`discordbot`、`linkedinbot`、`bingpreview`、`applebot`、`bytespider`、`gptbot`、`claudebot`、`ahrefsbot`、`semrushbot` 等）。保持 `cliTokens`（`curl/`、`wget/`、`go-http-client/` 等）作为独立非爬虫类别，确保接口调试、`smoke.sh` 与开发者脚本行为清晰可预期。
- **隔离写入规则**：当 `Click.IsBot == true` 时：
  1. `VisitorHash` 强制置为 `nil`，**不再写入 `link_visitors_daily`**，消除爬虫对 UV 的污染与访客表行膨胀；
  2. `links.clicks`、`link_clicks_daily.clicks` 与 `link_clicks_hourly.clicks` 照常加 1（保持「跳转 302 总数 = 累计点击 + dropped + write_error」的运维对账口径，见 [ADR 0017](0017-defer-click-write-optimization.md)），同时在 `link_clicks_daily.bot_clicks` 与 `link_clicks_hourly.bot_clicks` 同步加 1；
  3. `link_dimension_daily` 仅记录 `dimension = 'device', value = 'bot'`，**不再写入** `referrer`、`country`、`os`、`browser`、`trigger`，避免大量随机爬虫污染人类渠道/地域/环境分布，并减少高基数 `referrer` 行写入。
- **日表列扩展（迁移 `022`）**：`link_clicks_daily` 新增 `bot_clicks BIGINT NOT NULL DEFAULT 0`（PostgreSQL 11+ 元数据级瞬时变更，无全表重写），并增加约束 `CHECK (bot_clicks >= 0 AND bot_clicks <= clicks)`。

---

### 2. 维度体系升级与淘汰 `client`

- **扩展通用维度表与兼容窗口策略**：
  - 迁移 `022` 将 `link_dimension_daily` 的 `ck_link_dimension_daily_dimension` 更新为：
    ```sql
    CHECK (dimension IN ('referrer', 'device', 'client', 'country', 'os', 'browser', 'trigger'))
    ```
  - **真兼容 vs 伪兼容边界**：数据库 `CHECK` 约束暂保留 `'client'` 作为合法值，仅为了兼容既有存量数据与新旧二进制滚动发布窗口（90 天分区保留期过后可随新迁移清理）；应用层（`internal/click`、`internal/pgredirect`、`internal/postgres`、`internal/console`）、HTTP 契约、`web/` 与全部测试**一次性同步淘汰 `client` 维度并移除响应中的 `clients` 字段**，不在非测试代码里留双写或兼容壳。
- **全维度值域治理与纯 CPU 分层解析**（基于截断至 512 字节的 `User-Agent`，零网络 I/O）：
  1. **`device`（固定 5 类）**：`desktop`、`mobile`、`tablet`、`bot`、`other`（由 `go-useragent` 解析叠加平板/桌面系统启发式回退，修正部分 Android 平板与标准桌面 UA 识别）。
  2. **`os`（固定 7 类）**：`ios`、`android`、`windows`、`macos`、`linux`、`chromeos`、`other`（`go-useragent` 优先，保留 `ipad`/`iphone`/`ipod` → `ios` 早于 `mac os x`、`android` 早于 `linux` 的兜底）。
  3. **`browser`（应用层解析、数据库无枚举约束）**：
     - **不建库级枚举约束**：`link_dimension_daily.value` 保留既有 `1..255` 字节通用长度检查，**不为 `browser` 建 `CHECK IN (...)` 枚举约束**，允许随 UA 解析库版本升级平滑新增浏览器标识而无需再次跑表 DDL。
     - **分层解析优先级（避免库误判 Bot 或吞并 WebView）**：
       - **CLI 工具**（`curl/`、`wget/`、`httpie/`、`go-http-client/`、`python-requests/` 等）→ 独立归为 `cli`（不落入 `bot`）；
       - **In-App WebView** → 明确优先于底层内核识别：`wecom`（`wxwork`，先于 `wechat`）、`wechat`（`micromessenger`）、`dingtalk`、`lark`（`lark`/`feishu`）、`qq`（`qq/`/`mqqbrowser`）、`weibo`、`facebook`（`fban`/`fbav`）、`instagram`、`telegram`；
       - **成熟 Go UA 解析库** → 交由只读并发安全前缀树 `github.com/medama-io/go-useragent@v1.2.5` 提取主流浏览器（`chrome`、`safari`、`firefox`、`edge`、`opera`、`samsung`、`vivaldi`、`ie`、`android_browser`、`silk`、`yandex`、`huawei` 等），未列名浏览器规范化为小写 `[a-z0-9_]` 截断 64 字节，无法识别回退 `other`。
     - 仅当非 CLI 且未命中上述宿主 App WebView 时，再叠加显式 Bot 令牌表与 `parsed.IsBot()` 判定 `IsBot = true`。
  4. **`country`**：标准化 ISO 3166-1 alpha-2 大写两位代码（严格校验 `^[A-Z]{2}$` 且排除 `XX`、`T1` 等未知/Tor 保留码）或 `unknown`（由第 3 节解析）。
  5. **`trigger`**：`click`（默认普通点击）或 `qr`（扫码标记，见第 5 节）。

---

### 3. 地理位置零 I/O 解析与可信代理边界

遵循 [ADR 0024](0024-process-boundary-and-ops-isolation.md) 与 [ADR 0035](0035-layered-config-and-secret-separation.md) 的“单一事实来源”原则，在 `config.example.yaml` 的 `redirector` 节新增非敏感配置项（不涉及密钥，允许 YAML 配置，亦可按 `REDIRECTOR_*` 规则或保持仅 YAML/默认）：

```yaml
redirector:
  geoip:
    country_header: ""   # 如 "CF-IPCountry" 或 "X-Country-Code"，留空禁用头部读取
    mmdb_path: ""        # 本地离线 Country MMDB 路径（如 GeoLite2-Country.mmdb），留空禁用
```

安全与性能不变量：

1. **代理头验真单一事实来源**：严禁在 `redirector` 业务 handler 中复制解析 `trusted_proxies` 配置。由 `internal/httpx` 在入口观察中间件（`observe`）统一完成代理链路判定（复用 [`ClientIPWithTrustedProxies`](../../internal/httpx/clientip.go#L48) 的同源逻辑，校验 `RemoteAddr` 落在 `trusted_proxies` 内且代理配置有效），并将“请求是否来自可信代理”或已通过校验的代理上下文传递给下游。
2. **禁止裸信国家头**：若配置了 `redirector.geoip.country_header` 但全局 `trusted_proxies` 为空，**`redirector` 启动期直接报错退出**，防止公网直连客户端通过伪造 `CF-IPCountry` 污染地域统计；运行期遇到直连对端不在 `trusted_proxies` 内的请求时，无条件忽略 `country_header`。
3. **离线 MMDB 内存映射与启动期 fail-fast**：若配置了 `redirector.geoip.mmdb_path` 但文件不存在、不可读或非合法 Country MMDB 格式，**启动期直接失败退出**（与 `VISITOR_SALT` 一致，不静默降级为全 `unknown`）；由 `internal/redirector` 引入 `github.com/oschwald/maxminddb-golang/v2@v2.9.1` 以只读 mmap 打开，进程退出前统一 `Close`，单次查询耗时微秒级且无外网 I/O。
4. **解析优先级**：可信代理校验通过时优先读 `country_header` 并校验合法两位 ISO 码；缺失或无效时回退使用本地 MMDB 查询 `httpx.ClientIPFrom(ctx)`；内网/保留 IP（如 `127.0.0.1`、`10.0.0.0/8`）或两者均未启用时记 `unknown`。全程继续遵守“不存明文 IP”。

---

### 4. 小时级趋势表 `link_clicks_hourly` 与生命周期治理

为补齐 24 小时爆发曲线与本地时区跨日聚合能力，同时严格控制写放大与表膨胀，新增**只记小时总量、不拆维度和访客**的窄表：

1. **迁移 `022` 建表与分区**：
   ```sql
   CREATE TABLE link_clicks_hourly (
       link_id    BIGINT      NOT NULL,
       hour       TIMESTAMPTZ NOT NULL, -- UTC 整点
       clicks     BIGINT      NOT NULL,
       bot_clicks BIGINT      NOT NULL DEFAULT 0,
       CONSTRAINT link_clicks_hourly_pkey PRIMARY KEY (link_id, hour),
       CONSTRAINT ck_link_clicks_hourly_utc_hour CHECK (hour = date_trunc('hour', hour, 'UTC')),
       CONSTRAINT ck_link_clicks_hourly_positive CHECK (clicks > 0),
       CONSTRAINT ck_link_clicks_hourly_bot_bounds CHECK (bot_clicks >= 0 AND bot_clicks <= clicks)
   ) PARTITION BY RANGE (hour);
   ```
   - 迁移同步初始化 `[now_utc - 1m .. now_utc + 2m]` 按月范围分区（命名 `link_clicks_hourly_YYYY_MM`，边界使用 `+00` 显式 UTC `TIMESTAMPTZ`，复用 `audit_logs` 在 [ADR 0026](0026-timeseries-partitioning-and-retention.md) 的模式）及 `link_clicks_hourly_default` 兜底分区；
   - 执行 `GRANT SELECT ON link_clicks_hourly TO shortlink_tenant;`（与 `link_dimension_daily`、`link_visitors_daily` 一致；该表不含 `tenant_id`，租户隔离由 `Stats` 同事务内先查受 RLS 保护的 `links` 表获取 `link_id` 兜底）。
2. **写入合并**：在 [`internal/pgredirect/clicks.go`](../../internal/pgredirect/clicks.go) 的 `aggregateClicks` 同步按 `(link_id, hour_utc)` 聚合 `clicks` 与 `bot_clicks`，在 `RecordClicks` 同一锁序与事务内增加 `insertHourlyClicks`（同样通过 `JOIN links` 过滤已删除链接）。
3. **分区维护、独立保留期与删链异步清理**：
   - [`internal/postgres/partition.go`](../../internal/postgres/partition.go)：将 `link_clicks_hourly`（`partitionKeyTimestamptz`）纳入 `EnsureStatsPartitions` 自动预建未来月分区；由于小时表体积约为日表 24 倍且仅服务近 24h–7d 实时看板，新增独立保留期配置 **`worker.retention.hourly_stats_days`**（默认 `30`，[ADR 0035](0035-layered-config-and-secret-separation.md)），由 `DropExpiredHourlyStatsPartitions` 按 30 天整月 `DROP TABLE` 淘汰（严禁删除 `*_default`）；
   - [`internal/postgres/admin.go`](../../internal/postgres/admin.go)：`PurgeLinkStatsBatch` 新增 `purgeClicksHourlyBatchSQL`，严格按完整主键元组 `(link_id, hour)` 分批删除（禁止使用跨分区不唯一的 `ctid`）；
   - `FEATURE_ANALYTICS=false` 时遵循 [ADR 0029](0029-modular-feature-plugins.md) 一同停用小时写入与查询，`analyticsWorkerModule` 仍对存量 `link.purge_stats` 保持兼容跳过策略。

---

### 5. 二维码扫码归因与 `links.last_clicked_at`

- **扫码归因（`trigger`）**：
  - 前端 [`QRCodeDialog.tsx`](../../web/src/components/QRCodeDialog.tsx) 与 [`LinkFormDialog.tsx`](../../web/src/features/links/LinkFormDialog.tsx) 共用 [`short-url.ts`](../../web/src/lib/short-url.ts) 的 `appendQRMarker` 生成二维码矩阵 URL（附加内部参数 `?qr=1`），复制文本框与界面展示的短链字符串仍保持干净的 `/r/{code}`，不误导用户；
  - [`internal/redirector/redirect.go`](../../internal/redirector/redirect.go) 读取 `r.URL.Query().Get("qr") == "1"` 判定 `trigger = "qr"`，否则为 `"click"`；**302 `Location` 响应头仍输出 `l.URL` 原值**，不把 `?qr=1` 透传给目标站点。
- **最后点击时间（`links.last_clicked_at`）**：
  - 迁移 `022` 为 `links` 新增可空列 `last_clicked_at TIMESTAMPTZ`（**明确不建任何索引**，避免进一步破坏 `links` 的 HOT Update，沿用 [ADR 0017](0017-defer-click-write-optimization.md) 与 [internal/postgres/AGENTS.md](../../internal/postgres/AGENTS.md) 约束）；
  - [`internal/pgredirect/clicks.go`](../../internal/pgredirect/clicks.go) 的 `addClicksSQL` 扩展一列 `last_at`，按 `GREATEST(links.last_clicked_at, data.last_at)` 在既有的批量 `UPDATE` 里顺手更新，零额外语句与往返；
  - 管理列表与详情响应（`linkResponse`）在 `FEATURE_ANALYTICS=true` 时增加可选字段 `last_clicked_at,omitempty`（无点击记录时省略）；关闭统计时不查不返。

---

### 6. 统计接口与前端契约演进

`GET /api/v1/links/{code}/stats` 同步升级（契约变更时同步更新 [`docs/api.md`](../api.md) 与前端 [`web/src/features/links/api.ts`](../../web/src/features/links/api.ts)）：

- **新增查询参数 `granularity`**：支持 `day`（默认）与 `hour`，非法值返回 `400`。
  - `granularity=day`：保留默认 7 天、最大 90 天窗口；趋势数组 `clicks` 每项结构为 `{"day": "YYYY-MM-DD", "clicks": N, "bot_clicks": M}`（全量补零）。
  - `granularity=hour`：默认 `to` 为当前 UTC 整点、`from` 为 `to - 23h`（共 24 个整点小时桶），要求 `from < to` 且最大跨度不超过 `168h`（7 天）；趋势数组 `hourly_clicks` 每项结构为 `{"hour": "2026-11-27T14:00:00Z", "clicks": N, "bot_clicks": M}`（连续 UTC 整点补零，前端直接按用户浏览器本地时区格式化显示）；`range_clicks` 与 `range_bot_clicks` 与该精确小时窗口对齐。
  - **维度与 UV 对齐规则**：在 `granularity=hour` 下，由于维度表和访客表仍保持日粒度，服务端按覆盖的 UTC 日范围 `[DayStart(from), DayStart(to)]` 读取 `referrers`、`countries`、`devices`、`os`、`browsers`、`triggers` 与 `daily_visitors`，并在响应体及前端 UI 明确提示维度与 UV 为“覆盖自然日口径”。
- **响应结构演进（无伪兼容壳）**：
  - 保留并扩展：`code`、`granularity`、`total_clicks`、`range_clicks`、`range_bot_clicks`、`from`、`to`、`clicks`（按日模式返回） / `hourly_clicks`（按小时模式返回）、`daily_visitors`、`unique_visitors`；
  - 维度字段调整：保留 `referrers`（Top 10）、`devices`（固定 5 类补零）；**新增** `countries`（Top 10）、`os`（固定 7 类补零）、`browsers`（按点击降序返回 Top 12）、`triggers`（固定 `click` / `qr` 补零）；**移除**旧 `clients` 字段。
- **前端控制台同步升级（[`LinkStatsPage.tsx`](../../web/src/features/links/LinkStatsPage.tsx)）**：
  - 时间窗控件升级为 `24 小时 | 近 7 天 | 近 30 天 | 近 90 天`（选中 `24 小时` 时自动传 `granularity=hour`）；
  - 顶部或趋势卡增加“隐藏机器人流量”开关（直接基于 `clicks - bot_clicks` 纯前端切换趋势曲线与区间点击 KPI，无需二次请求）；
  - 新增“主要国家/地区”排行卡片，访问环境卡片切换器升级为 `设备 | 系统 | 浏览器 | 访问方式（点击/扫码）`。

---

### 7. UV 存储边界：保留 PostgreSQL `link_visitors_daily`，不以 Redis HyperLogLog 替代

对照当前系统设计与常见 Redis 替代方案（HyperLogLog / Set / Bitmap），明确决定**继续使用 PostgreSQL `link_visitors_daily` 作为 UV 唯一持久事实源**：

1. **Redis 在本仓定位是“可丢失读缓存”，而非持久化数据库（[ADR 0006](0006-redis-cache-design.md)）**：生产缓存 Redis 应配 `maxmemory` 与 LRU/LFU 淘汰，重启或内存驱逐只会降低缓存命中率。若拿它存 90 天历史 UV，淘汰或故障会永久丢失统计；若为此单独运维一套开 AOF/RDB 且 `noeviction` 的持久化 Redis，运维成本远高于现状。
2. **守住极简单 PG 运行模式（[ADR 0029](0029-modular-feature-plugins.md)）**：系统支持 `REDIS_URL=""` 零 Redis 启动跳转、统计与管理闭环；强行把 UV 迁入 Redis 会破坏该模块化退化边界。
3. **保持单事务写入原子性与快照一致性**：目前 `RecordClicks` 在一个事务内原子写入总点击、日/小时点击、维度和访客哈希，`Stats` 在一个只读 `REPEATABLE READ` 事务内读出一致快照，删链由 `link.purge_stats` 一并清理。拆成“点击在 PG、UV 在 Redis”会引入双写漂移（如事务回滚但 Redis `PFADD` 已落库导致 `UV > clicks`）和跨库扫描清理 90 天 Key 的复杂度。
4. **当前按天盐口径下 HLL 无法带来跨天精确去重，且真实瓶颈不在访客表**：
   - 本项目出于隐私保护在 `visitorHash` 中混入了 UTC 日期（[ADR 0012](0012-click-analytics.md)），跨天哈希天然不可关联；因此即使换用 Redis `PFMERGE`，也无法在不改变隐私策略的前提下得到跨天真去重 UV；
   - [ADR 0017](0017-defer-click-write-optimization.md) 已实测点击写入最贵环节是 `link_dimension_daily` upsert（占服务端时间 38%），而非 `link_visitors_daily`；本次通过 Bot 不写入访客表，将进一步降低 `link_visitors_daily` 膨胀速度。
5. **未来触发重估的清晰演进路径**（不在此刻过度设计）：仅当线上实测出现 `link_visitors_daily` 体积暴涨或写瓶颈时，再立新 ADR 走两条正途之一——① **Redis HLL 仅作为当日热写入缓冲（48h TTL），由 Worker 定期将每日基数或 HLL 状态归档落盘 PG**；② 在独立 OLAP 阶段迁移至 **ClickHouse**（原生 `uniqCombined`）或引入 PostgreSQL `postgresql-hll` 扩展。

---

## 不做什么

1. **不在 PostgreSQL 落单次原始访问明细表（`link_click_events`），也不在当前阶段引入 ClickHouse / Kafka**：任意多维交叉筛选、最近访问流水列表与跨天去重 UV 属于 OLAP 问题，在当前单 PG 底座硬存原始事件会直接打破 [ADR 0012](0012-click-analytics.md) 与 [ADR 0017](0017-defer-click-write-optimization.md) 的吞吐和磁盘边界，留作后续独立 OLAP 演进专题。
2. **不建小时级维度表与小时级访客表**：避免使维度写入与表体积膨胀 24 倍，严格将小时粒度收敛在 `link_clicks_hourly` 一张窄表内。
3. **不用 Redis HyperLogLog / Set / Bitmap 替代 `link_visitors_daily` 持久化存储**：原因见决策第 7 节。
4. **不采集自由 UTM 参数入 `link_dimension_daily`**：客户端可控任意字符串会引入高基数膨胀与垃圾数据风险；未建立白名单/长度治理需求前不收。
5. **不记录 404、已过期、已停用或已封禁短链的业务访问明细**：避免破坏负缓存防穿透语义与把公网扫库放大成数据库写压力。
6. **继续严禁明文 IP、完整原始 User-Agent、完整 Referer URL（path/query）落统计库**，也不给 `links.last_clicked_at` 建索引。
7. **不在无基准测试实证前改写 `ClickRecorder` 单写入者模型**：先按 [ADR 0017](0017-defer-click-write-optimization.md) 的门槛用实测 benchmark 评估新增小时表和维度后的耗时，再决定是否按其既定顺序调优。

---

## 怎么验证

后续进入实现阶段时，按以下门禁验收（动工前锁定标准）：

1. **迁移可逆、权限与查询计划验证（`make test-db`）**：
   - 验证迁移 `022` 全程 `up -> down -> up` 无损可逆；
   - 核验 `link_clicks_hourly` 为声明式月范围分区表、挂有 `_default` 兜底分区、约束完整且 `shortlink_tenant` 具备 `SELECT` 权限；
   - 在跨月合成数据上执行 `EXPLAIN (ANALYZE, BUFFERS)`，确认 `link_clicks_hourly` 小时区间查询触发分区裁剪且 `PurgeLinkStatsBatch` 对小时表走完整主键索引而非全表扫描或 `ctid`。
2. **核心单测与边界覆盖**：
   - `internal/click`：表驱动覆盖现代爬虫与聊天软件预览器识别、OS/In-App WebView/浏览器匹配优先级（重点覆盖微信/钉钉/飞书/Edge/Safari 令牌交叉）、`qr=1` 触发标记，以及 `bot` 点击不生成 `VisitorHash`；
   - `internal/httpx` & `cmd/redirector`：验证配置 `country_header` 但 `trusted_proxies` 为空时启动快速失败；直连非可信代理时伪造国家头被忽略；可信代理下合法国家头优先且非法值回退 MMDB；非法 `mmdb_path` 启动报错；
   - `internal/pgredirect` & `internal/postgres`：验证同事务写 `links`（含 `last_clicked_at` 推进）+ 4 张统计表（日、小时、维度、访客）；`bot` 点击只增 `bot_clicks` 与 `device='bot'` 不写其他维度与访客；`TestRecordClicksAndDeleteDoNotDeadlock` 并发零死锁；`Stats` 的 `granularity=hour` 补零、默认 24h、最大 168h 拒绝 `400`；`DropExpiredHourlyStatsPartitions` 按 30 天整月淘汰且不删 `_default`。
3. **写入性能基线守门与实测结论（[ADR 0017](0017-defer-click-write-optimization.md) 护栏）**：
   - 运行 `go test -bench=BenchmarkRecordClicks -benchmem -run=^$ ./internal/postgres`（本机 AMD Ryzen 7 5700U + PostgreSQL 17 实测，每批 100 次点击）：
     - `BenchmarkRecordClicks-16`（50 条活跃链接、100 点击/批）：`19,846,947 ns/op`（约 **5,039 clicks/s**），`463,630 B/op`，`2,163 allocs/op`；
     - `BenchmarkRecordClicksLongTail-16`（100 条互异长尾链接、100 点击/批）：`26,510,634 ns/op`（约 **3,772 clicks/s**），`730,536 B/op`，`3,085 allocs/op`。
   - 即使在 100% 互异长尾最坏工况下，单批仍稳定达到 ADR 0017 约定的 **1,500 次/秒持续写入目标** 的 2.5 倍以上，留有充分安全余量，无需改写 `ClickRecorder` 单写入者模型。
4. **全仓工程门禁与端到端冒烟**：
   - `make verify`（含 `arch-check`、`go mod tidy -diff`、`golangci-lint` 与 `config.example.yaml` 默认值一致性单测）：全部通过；
   - `make web-check`（Prettier、`tsc --noEmit`、ESLint、77 项 Vitest 与生产构建）：全部通过；
   - `make selfcheck`（含 `022` `up -> down -> up`、`TestPartitionedQueriesExplainAnalyze`、`scripts/smoke.sh` 真实进程扫码/`?qr=1` 隐私剥离/WhatsApp 预览爬虫去噪/`granularity=hour` 与极简模式降级）：全部通过。

---

## 后果

- **收益**：消除聊天软件预览与爬虫造成的假点击和虚高 UV；打通微信/钉钉/飞书等社交 IM 流量与地域分布；将前端已有二维码功能纳入数据闭环；补齐 24 小时实时爆发曲线、本地时区跨日聚合以及 `last_clicked_at` 运维可见性；同时明确划清 PG 预聚合与 Redis 纯缓存的边界，避免过度设计与双写一致性陷阱。
- **写入代价**：每次 `RecordClicks` 批量事务增加 1 次 `link_clicks_hourly` upsert 往返，且单次人类点击在 `link_dimension_daily` 最多写入 5 维（`referrer`/`country`/`os`/`browser`/`trigger`，外加 `device` 共 6 行，原为 3 行）；但同时淘汰了 `client` 1 行，且对 `bot` 流量不再写 `referrer` 等 5 个维度及 `link_visitors_daily` 行。实测 `BenchmarkRecordClicksLongTail`（100% 互异长尾）单批 100 点击仅耗时约 `26.5ms`（约 3,772 clicks/s），稳超 ADR 0017 基线。
- **历史数据断层**：迁移上线前已落库的 `link_clicks_daily` 记录 `bot_clicks = 0`；`country`、`os`、`browser`、`trigger` 与 `link_clicks_hourly` 仅从上线日起开始累积；历史长期未再被点击的短链 `last_clicked_at` 为 `NULL`（不可与「从未点击」混同，前端可结合 `clicks > 0 && !last_clicked_at` 做温和提示）。
- **运维新增项**：若启用离线 GeoIP（`mmdb_path`），运维侧需自行挂载并定期更新 `.mmdb` 文件，确保容器重启即可热加载最新库；使用 Cloudflare / Nginx 注入国家头时必须同步维护 `trusted_proxies`。
- **架构对照（Java 视角）**：当前方案等价于「请求线程纯内存富化 + 有界缓冲队列异步批写单 OLTP 库的预聚合视图」。待日后真正出现“单次访问流水导出 / 任意维度交叉下钻 / 跨天精确去重”诉求时，直接演进为「OLTP（PG）管控制面 + 异步事件流落 OLAP（ClickHouse）」即可，与本次边界完全平滑衔接。

---

## 参考

- [`internal/click/click.go`](../../internal/click/click.go)、[`internal/redirector/redirect.go`](../../internal/redirector/redirect.go)、[`internal/redirector/geoip.go`](../../internal/redirector/geoip.go)、[`internal/httpx/clientip.go`](../../internal/httpx/clientip.go)
- [`internal/pgredirect/clicks.go`](../../internal/pgredirect/clicks.go)、[`internal/postgres/stats.go`](../../internal/postgres/stats.go)、[`internal/postgres/partition.go`](../../internal/postgres/partition.go)、[`internal/postgres/admin.go`](../../internal/postgres/admin.go)
- [`cmd/redirector/config.go`](../../cmd/redirector/config.go)、[`cmd/console/config_worker.go`](../../cmd/console/config_worker.go)、[`cmd/console/feature_analytics.go`](../../cmd/console/feature_analytics.go)、[`config.example.yaml`](../../config.example.yaml)
- [`web/src/lib/short-url.ts`](../../web/src/lib/short-url.ts)、[`web/src/components/QRCodeDialog.tsx`](../../web/src/components/QRCodeDialog.tsx)、[`web/src/features/links/AreaTrendChart.tsx`](../../web/src/features/links/AreaTrendChart.tsx)、[`web/src/features/links/LinkStatsPage.tsx`](../../web/src/features/links/LinkStatsPage.tsx)
- [`ADR 0006`](0006-redis-cache-design.md)、[`ADR 0007`](0007-async-click-recording.md)、[`ADR 0012`](0012-click-analytics.md)、[`ADR 0017`](0017-defer-click-write-optimization.md)、[`ADR 0024`](0024-process-boundary-and-ops-isolation.md)、[`ADR 0025`](0025-reconcile-cache-async-purge-and-audit-hardening.md)、[`ADR 0026`](0026-timeseries-partitioning-and-retention.md)、[`ADR 0028`](0028-postgres-rls-tenant-isolation.md)、[`ADR 0029`](0029-modular-feature-plugins.md)、[`ADR 0035`](0035-layered-config-and-secret-separation.md)
