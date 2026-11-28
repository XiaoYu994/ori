# 0038. 点击分析存储边界：UV 唯一事实源、Bot 去噪与零 I/O GeoIP

- 状态：Accepted
- 日期：2026-11-27
- 相关：`0006`, `0007`, `0024`, `0026`, `0029`, `0035`；完整维度与统计能力见 [analytics.md](../domains/analytics.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| UV 持久存储边界 | 继续使用 **PostgreSQL `link_visitors_daily` 作为 UV 唯一事实源**，不以 Redis HyperLogLog / Bitmap 替代数据库 |
| 不落原始流水表 | 不在 PostgreSQL 建立单次访问事件流水表（`link_click_events`），仅扩展窄表 `link_clicks_hourly`（只记总点击与 Bot 点击，不拆维度与访客） |
| Bot 去噪与 302 对账 | `bot` 点击累加 `links.clicks`（保持 `302 = clicks + dropped + write_error` 对账）及日/小时 `bot_clicks`、仅写 `device = 'bot'`，**不写入 `link_visitors_daily` 与人类 5 维** |
| 维度演进与枚举治理 | 淘汰低熵 `client` 维度并同步迁移接口与前端（DB `CHECK` 仅暂留 `'client'` 供 90 天存量自然过期）；新增 `country`、`os`、`browser`（**数据库不为 `browser` 设枚举约束**）、`trigger`（`click`/`qr`） |
| 零 I/O 地域与热路径保护 | `redirector` 支持可信代理国家头（强绑定 `trusted_proxies` 验真，空代理配置即启动报错）+ 本地只读 mmap MMDB（启动 fail-fast）；`links.last_clicked_at` 严禁建索引以保 HOT Update |

## 背景与关键权衡

1. **为什么不用 Redis HyperLogLog 替代 PostgreSQL `link_visitors_daily`**：
   - Redis 在本仓定位为可丢失纯读缓存（[ADR 0006](0006-redis-cache-design.md)）且支持无 Redis 极简模式（[ADR 0029](0029-modular-feature-plugins.md)），用它存 90 天统计会破坏故障与配置边界；
   - 按天盐哈希出于隐私本就跨天不可关联，换 HLL 无法在不破坏隐私的前提下实现跨天去重，且真实写入开销大头在 `link_dimension_daily` 而非访客表（`RecordClicks` 长尾压测仍达 3,772 clicks/s，稳超 [ADR 0007](0007-async-click-recording.md) 的 1,500 clicks/s 目标）。
2. **为什么不落原始事件表也不建小时维度表**：10k+ QPS 下单次事件与 24 倍维度写放大会迅速击穿单 OLTP PostgreSQL 吞吐与磁盘；任意交叉下钻与流水导出属于独立 OLAP 问题，待真实需要时再旁路接 ClickHouse。

## 不做什么

1. **不在 PostgreSQL 落单次点击明细流水表，也不在当前阶段引入 ClickHouse / Kafka**。
2. **不用 Redis HLL 替代 `link_visitors_daily`**（仅当未来实测访客表成为瓶颈时，再评估 48h 热写缓冲归档或独立 OLAP）。
3. **不建小时维度/小时访客表、不采集自由 UTM 参数、不记录 404/失效链点击**；不给 `links.last_clicked_at` 建索引，也不对 `browser` 值设库级 `CHECK` 约束。

## 后果

- 消除预览爬虫对 UV 和渠道的污染，补齐社交 App WebView / 地域 / 扫码 / 24h 曲线与本地时区对齐，同时守住单 PG 极简边界与 HOT Update 性能底线。
