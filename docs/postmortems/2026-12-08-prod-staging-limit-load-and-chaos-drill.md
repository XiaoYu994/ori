# Ori v1.2.2 生产真机极限压测、安全防护与故障演练报告

- 日期：2026-12-08
- 来源：线上真机验收、独立发压机千兆内网压测与混沌演练
- 被测版本：`v1.2.2`（`ccr.ccs.tencentyun.com/orilink/ori:v1.2.2`，含提交 `468e117`）
- 关联文档：[v1.0 本地封版压测报告](2026-11-30-v1-release-boundary-and-load-benchmark.md)、[容量边界评估](2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md)、[L1 缓存与失效实证](2026-12-02-l1-local-cache-and-pubsub-invalidation.md)、[分片点击落库调优](2026-12-02-sharded-click-recorder-and-analytics-schema-optimization.md)、[架构总览](../architecture.md)、[运维手册](../runbook.md)
- 关联决策：[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)、[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)

---

## 一页纸看懂核心结论（TL;DR）

本次测试没有在开发机上“自嗨”，而是针对真实跑在腾讯云上海五区的 **4 vCPU / 3.6 GiB 轻量应用服务器（`ori-prod`）**，额外开通了一台同城同区 **8 vCPU / 16 GiB 独立发压机**，通过同地域千兆云联网（内网 RTT `0.33~0.48 ms`）与公网双路径，在发压端 CPU 空闲率高达 `94.8%` 的前提下，完整摸清了这台单机部署的真实承载边界、故障底线与扩容拐点。

| 你最关心的问题 | 实测答案（结论先行） | 关键数据支撑 |
| :--- | :--- | :--- |
| **1. 这台 4 核机器软件本身能扛多大流量？** | 内网全链路长连接稳态 **`~8,500 req/s`**（单副本冲至 **`10,834 req/s`**）；真实单次冷 TLS 新访客 **`~1,830 人/秒`** | 折合日承载 **~1.58 亿次冷访客跳转** 或 **~7.3 亿次长连接跳转**，全程 `0` 错误、`0` 条 `5xx` |
| **2. 当前线上真正的第一道上限在哪里？** | **不在代码、不在数据库，在轻量云 `4 Mbps` 公网出网带宽** | 公网直压实测 `eth0` 出向硬限速 **`3.67~3.72 Mbps`**，公网纯 302 上限约 **`707 req/s`**（约 6,100 万次/天），比软件能力小 12 倍 |
| **3. 放开带宽后，4 核机器谁先顶不住？** | **`Caddy`（TLS 加密 + 反代）吃掉 65% CPU**，Ori Go 进程非常轻松 | `8,500 req/s` 时 Caddy 占 `214%~258%` CPU；两副本 `redirector` 合计仅 `~1.2` 核、内存 `34~42 MiB / 256 MiB`；PG 仅 `5%~12%` CPU |
| **4. 实时记录点击会不会丢数据或拖垮 PG？** | **不会**。双重异步点击管线零丢弃、零漂移 | 连续写入 **128 万次热链点击** + **32.4 万次高基数混合点击**，`ori_clicks_dropped_total = 0`，PG 3 张聚合表与指标精确到个位数完全一致 |
| **5. 遭随机 404 攻击 / 副本宕机 / Redis 挂了会怎样？** | **全项 0 业务中断通过** | 3.4 万次随机 404 穿透期间正常热链 **100% `302` 成功**；停 `redirector-2` 全程 **27.9 万请求 0 报错**；停 `redis` 10 秒全程 **15.7 万请求 0 报错**，重启后 **1 秒回血** |
| **6. 这次验收顺带查清/修了什么线上问题？** | 定位 1 个外部合规阻断 + 修复 1 个线上 P1 + 确认 1 个网络配置 | ① `oril.ink` 偶发打不开为腾讯云未备案域名 SNI 阻断（非 Ori 问题）；② `v1.2.2` 修复了静态托管下 `GET`/`DELETE /api/v1/mcp` 误返 `404`（现正确返 `405`）；③ 轻量云防火墙未放行 `UDP 443`，HTTP/3 自动回退 HTTP/2 |

---

## 一、测试环境与压测拓扑

为消除本机回环竞争与公网带宽干扰，本次构建了“高配独立发压机 + 生产真机全栈容器”的双路径隔离拓扑，并在测试后完整清理临时租户、缓存与临时云资源：

```mermaid
flowchart LR
    LG["独立发压机 SA9.2XLARGE16 (8 vCPU / 16 GiB, 压测期 94.8% CPU 空闲)"]

    LG -->|"路径 A: 同地域云联网内网 (RTT 0.33~0.48 ms, 测软件真实上限)"| Caddy
    LG -->|"路径 B: 公网直连 (测轻量云实际公网带宽天花板)"| Caddy

    subgraph Prod["生产真机 ori-prod (腾讯云上海五区轻量 4 vCPU / 3.6 GiB)"]
        Caddy["prod-caddy-1 (TLS 1.3 + 动态 DNS 轮询 + 2s 失败重试)"]
        R1["prod-redirector-1 (v1.2.2, 256 MiB 上限, L1 32k)"]
        R2["prod-redirector-2 (v1.2.2, 256 MiB 上限, L1 32k)"]
        Con["prod-console-1 (v1.2.2, REST / Web SPA / Remote MCP / SSE)"]
        W["prod-worker-1 (v1.2.2, 后台任务与风控)"]
        PG["prod-postgres-1 (PostgreSQL 17, max_open_conns=20)"]
        RD["prod-redis-1 (Redis 7, L2 缓存 + Pub/Sub + Lua 限流)"]
        Mon["Prometheus + Alertmanager + Grafana"]

        Caddy --> R1
        Caddy --> R2
        Caddy --> Con
        R1 --> RD
        R2 --> RD
        R1 --> PG
        R2 --> PG
        Con --> PG
        Con --> RD
        W --> PG
        W --> RD
    end
```

### 线上生效核心参数（`/opt/ori/deploy/prod/config.prod.yaml`）

- **数据面跳转**：`redirector` 2 副本，每副本 `mem_limit: 256m`（`GOMEMLIMIT=210MiB`、`GOGC=150`）；进程内 L1 缓存 `32,768` 条（正缓存 `30s` / 负缓存 `10s`）+ Redis Pub/Sub 毫秒级跨副本失效；防穿透回源信号量 `cache_miss_concurrency: 16`。
- **双重异步点击管线**：
  1. **进程内异步攒批**：`buffer: 16384` 按 `LinkID` 哈希均分到 `shards: 4` 个有界队列，HTTP 302 仅非阻塞入队；后台按 `batch_size: 1000` 或 `flush_interval: 1s` 做内存聚合去重 + `UNNEST` 批量 UPSERT。
  2. **数据库事务级异步提交**：`async_commit: true`，点击落库事务内执行 `SET LOCAL synchronous_commit = off`（仅作用于点击统计，短链 CRUD 等管理写保持默认强同步持久化）。
- **控制面保护**：鉴权前单 IP 限流 `ip_rate_limit: 60 RPS`（`burst: 120`）；SSE 单主体并发上限 `5` 连接。
- **压测隔离与防污染**：全部流量仅打向临时创建的隔离租户与少量测试短链（5~10 条，避免误触发 DeepSeek 风控扫描产生费用），真实租户数据与历史点击零污染。

---

## 二、短链跳转极限：内网软件上限 vs 公网真实天花板

### 2.1 四种真实访问模式横评

短链服务在不同访问形态下表现差异极大——不能只看理想化的长连接压测，必须同时看**新访客冷握手**和**公网实际出网**：

| 访问模式 | 协议 / 并发 | 实测吞吐 | P50 延迟 | P95 延迟 | P99 延迟 | 错误率 | 面向业务的解读 |
| :--- | :--- | ---: | ---: | ---: | ---: | ---: | :--- |
| **1. 自定义域名 `oril.ink` (`HEAD` 无写库)** | H1 Keep-Alive / `c=64` | **9,221.4 req/s** | 5.60 ms | 17.10 ms | 25.86 ms | 0% | 命中 Caddy On-Demand TLS 缓存证书，无额外回源开销 |
| **2. 单热链内网峰值（含实时异步写点击）** | H1 Keep-Alive / `c=32` | **8,695.1 req/s** | **3.00 ms** | **8.74 ms** | **14.29 ms** | 0% | 4 核整机长连接最佳甜点；`c=64` 为 `8,520 req/s`，`c=128` 为 `8,460 req/s` |
| **3. 10 链轮询 30s 稳态（4 分片持续写库）** | H1 Keep-Alive / `c=64` | **8,460.7 req/s** | 6.09 ms | 18.72 ms | 28.64 ms | 0% | 30 秒持续写入 25.4 万次点击，吞吐零衰减、内存零上涨 |
| **4. HTTP/2 多连接甜点（16 / 32 TCP）** | H2 / `c=32` / `c=64` | **7,915 / 7,948 req/s** | 3.37 / 6.67 ms | 9.24 / 18.85 ms | 13.81 / 27.41 ms | 0% | `c=128→512` 过载时因 H2 帧复用锁竞争略降至 `7,521→6,354 req/s`，仍 `0` 报错 |
| **5. 真实新访客冷握手（无 Keep-Alive / 无 Ticket）** | H1 短连接 / `c=32`→`128` | **1,750 → 1,829 CPS** | 17.6 → 64.9 ms | 29.3 → 123.4 ms | 36.8 → 157.2 ms | 0% | 微信/短信单次点击最真实底线：单机可扛 **~1,830 新访客/秒（~1.58 亿/天）** |
| **6. 复访客短连接（带 TLS 1.3 Session Resumption）** | H1 短连接 / `c=64` | **2,965.7 CPS** | 20.55 ms | 38.08 ms | 48.95 ms | 0% | 启用 TLS Session Ticket 复连后，短连接上限提升 **+64%** |
| **7. 公网真实链路（302 跳转）** | 公网 H1 / `c=64` | **706.7 req/s** | 1.88 ms | 415.73 ms | 827.98 ms | 0% | 宿主机 `eth0` 出向被轻量云硬卡在 **`3.67 Mbps`**，打满后 TCP 排队拉高长尾 |
| **8. 公网真实链路（404 HTML 页）** | 公网 H1 / `c=32` | **61.1 req/s** | 224.0 ms | 1,321 ms | 3,135 ms | 0% | 压缩后线速 **`3.72 Mbps`**（响应体解压前 5.96 Mbps），404 页比 302 快 11 倍打满公网管道 |

> **HTTP/3 (QUIC) 顺带核验**：容器内 `prod-caddy-1` 已监听 `0.0.0.0:443/udp` 并下发 `alt-svc: h3=":443"`，但从内外网向 `443/udp` 发送原始 QUIC 探测包均超时，说明腾讯云轻量防火墙默认仅放行了 `TCP 80/443`、未放行 `UDP 443`（浏览器会自动平滑回退到 HTTP/2，无业务报错）。

### 2.2 瓶颈在哪？看满载时的实时资源账单

在 `~8,500 req/s` 满载稳态下，4 vCPU（400% 总预算）几乎全部花在了网关层：

| 容器 | 满载 CPU 占比 | 满载内存 / 上限 | 说明 |
| :--- | ---: | ---: | :--- |
| **`prod-caddy-1`（瓶颈点）** | **`214% ~ 258%`** | `46 ~ 89 MiB / 3.63 GiB` | 吃掉整机 **~60%–65%** 算力（TLS 加密 + HTTP 代理 + 压缩） |
| `prod-redirector-1` | `56% ~ 65%` | `34 ~ 42 MiB / 256 MiB` | 两副本严格 50/50 均衡，内存只用了 `GOMEMLIMIT=210MiB` 的 ~20% |
| `prod-redirector-2` | `56% ~ 65%` | `33 ~ 42 MiB / 256 MiB` | 同上，冷 TLS 握手压测时每副本 CPU 更是低至 **22%** |
| `prod-postgres-1` | `5% ~ 12.5%` | `117 ~ 138 MiB` | 双重异步攒批下非常清闲，redirector DB 连接数仅用 `4 / 20`，零等待 |
| `prod-redis-1` | `0.5%` | `12.1 MiB` | 99.99% 请求命中 L1 进程内缓存，Redis 几乎零负载 |

**一个很有意思的实证发现**：在故障演练中停掉 `prod-redirector-2` 只留单副本时，整机跳转吞吐反而从双副本的 `8,600~9,266 req/s` 飙升到了 **`10,145~10,834 req/s`**，P50 从 `2.9 ms` 降到 `1.88~2.31 ms`！原因很直观：在 4 vCPU 同机混布且 Caddy 已占 2.5 核的前提下，单副本减少了进程间上下文切换与 Caddy 上游连接池分散。但考虑到**双副本换来了发布/单进程宕机 0 报错无感切换**，生产环境依然建议维持 2 副本。

---

## 三、缓存架构实证：三级延迟拆解与穿透风暴舱壁隔离

### 3.1 L1 / L2 / L3 精确耗时拆解

通过精确清空 L1（`PUBLISH ori:link:inv "*"`）与同时清空 L1+L2，并核对两副本 `ori_cache_gets_total` 的 `l1_hit` / `hit` / `miss` 增量与样本数完全吻合后，测得含 `0.4 ms` 内网 RTT 与 Caddy TLS 代理的端到端延迟：

| 缓存层级 | 实测样本 | Min | P50 | P95 | P99 | Max | 相对 L1 增量 |
| :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **L1 进程内缓存** | 30 | 0.99 ms | **1.10 ms** | 1.34 ms | **1.35 ms** | 1.44 ms | 基准 |
| **L2 Redis 命中** | 25 | 1.24 ms | **1.46 ms** | 1.68 ms | **1.86 ms** | 2.27 ms | **+0.36 ms** |
| **L3 PostgreSQL 冷查询** | 25 | 1.93 ms | **2.44 ms** | 3.75 ms | **4.44 ms** | 4.54 ms | **+1.34 ms** |

### 3.2 恶意 404 缓存穿透风暴 vs 正常热链伴跑（舱壁隔离实战）

很多短链服务正常压测很漂亮，但遇到恶意扫描随机短码立刻把数据库打死。本次实测了两类攻击：

1. **单码重复 404 风暴（`c=64`, 10s）**：
   - 吞吐 **`8,796.4 req/s`**（`87,969` 次 `404`），P50 `5.93 ms` / P99 `26.09 ms`。
   - 核对指标：**穿透到 PostgreSQL 的查询数为 `0`**，99.997% 被 L1 负缓存（`negative_ttl: 10s`）挡在进程内。
2. **100% 随机唯一不存在短码穿透攻击（`c=64`, 15s）+ 正常热链伴跑（`c=16`, 15s）**：
   - **攻击流**（共发送 `34,393` 个互不重复的合法 8 位 Base62 不存在短码，约 `2,293 req/s`）：
     - `cache_miss_concurrency: 16` 信号量第一时间接管削峰，快速返回 `503` 拒掉 **`4,760`** 次溢出穿透（`ori_cache_shed_total{path="miss"} = 4,766`）；
     - 放行的 `29,633` 次冷查询（约 `1,975 次/秒`）把 PG CPU 推到 `135.9%`，但两副本 `go_sql_open_connections` 稳在 `10 / 20`、**`go_sql_wait_count_total = 0`**，数据库连接池从未排队或耗尽。
   - **同时伴跑的正常热链流（模拟真实正常用户）**：
     - **`18,894 / 18,894` 全部返回 `302`（100.00% 成功、0 错误、0 削峰）**，稳定维持 `1,259.6 req/s`，P50 **`8.49 ms`** / P99 **`59.84 ms`**。
   - **顺带验证告警链路**：本次穿透削峰按预期触发了 Alertmanager 的 `OriCacheShedding` 与 `OriLowTraffic5xxSpike` 警告并推送至 `email-alert` 接收器，说明线上监控告警处于真实激活状态。

---

## 四、异步点击落库对账、高基数写放大与控制面能力

### 4.1 128 万次热链点击精确对账（0 丢失、0 漂移）

第一轮全量热链压测结束后、清理测试租户前，四方计数**精确到个位数完全相等**：

- Prometheus `ori_clicks_written_total{result="success"}`：`640,152 + 640,156` = **`1,280,308`**
- PostgreSQL `links.clicks` 汇总：**`1,280,308`**
- PostgreSQL `link_clicks_daily.clicks` 汇总：**`1,280,308`**
- PostgreSQL `link_clicks_hourly.clicks` 汇总：**`1,280,308`**
- 全程 `ori_clicks_dropped_total = 0`、`ori_clicks_written_total{result="error"} = 0`。

### 4.2 高基数维度混合写放大（400 Referer + 10 类 UA/Bot + 20% `?qr=1`）

由于单一固定 UA 会被内存批量去重折叠，第二轮专门用 5 条测试链跑了 20 秒混合流（400 个随机 Referer 域名 + 桌面/移动/平板/Googlebot/curl 等 10 种 UA + 20% 二维码扫码标记 `?qr=1`）：

- **写入吞吐几乎零折损**：**`8,528.6 req/s`**（`170,582` 次 `302`，0 错误），P50 `6.01 ms` / P99 `28.43 ms`。
- **PG 压力极小**：CPU 仅从单 UA 的 ~8% 微升至 **`12.24%`**，`ori_clicks_dropped_total = 0`。
- **维度与去噪精确性**：落盘总点击 `323,928` = 人类常规点击 `270,529` + 人类扫码 `35,600` + 爬虫去噪 `17,799`（单台发压机 IP 经 Caddy 覆写源 IP 后，因 `visitorHash` 按 `IP + 归一化(设备/系统/浏览器)` 计算，单 IP 正确收敛为十余个 UV，避免小版本号造成 UV 膨胀）。

### 4.3 控制台 REST、Remote MCP、重统计查询与 SSE 治理

| 能力 | 测试条件 | 实测表现 | 说明 |
| :--- | :--- | :--- | :--- |
| **REST 列表查询** `GET /api/v1/links?limit=10` | `c=4, n=100`（限额内） | P50 **`4.35 ms`** / P95 `7.56 ms` | `100/100` `200 OK` |
| **Remote MCP** `POST /api/v1/mcp` (`list_links`) | `c=4, n=100`（限额内） | P50 **`4.29 ms`** / P99 `19.04 ms` | 相对 REST 几乎零协议开销 |
| **30 天重统计查询**（含 32.4 万点击 + 302 维度行） | 冷查 / 热查 `/overview` / `/stats` / MCP `get_overview` | 冷查 `48.5 ms`；热查 Overview P50 **`2.58 ms`**（`499 req/s`）；单链 `/stats` P50 **`6.56 ms`**；MCP `get_overview` P50 **`1.98 ms`**（`922 req/s`） | Overview 缓存命中率 `24/25 = 96%` |
| **鉴权前单 IP 防刷限流**（MCP `POST`） | `c=32, d=5s`（`4,132 req/s` 猛冲） | `200: 418` / `429: 20,241` / **`5xx: 0`** | 精准吻合理论值 `burst 120 + 5s×60 = 420`，P99 仅 `24.5 ms` |
| **SSE 实时事件流并发限额** `GET /api/v1/events` | 单 Key 连开 6 条长连接 | 第 1~5 条 `200 OK`（`x-accel-buffering: no`）；**第 6 条立刻 `429` + `Retry-After: 5`** | 客户端断连后 `ori_sse_active_connections` 立刻归 `0`，零泄漏 |

---

## 五、高可用与故障降级实战演练

两项故障演练均在持续高并发发压下直接操作线上生产容器，并做逐秒延迟与状态码采样：

### 5.1 Redirector 单副本突然宕机与恢复（`c=32`, 30s 连续发压）

- **演练动作**：`t=8s` 执行 `docker stop -t 2 prod-redirector-2`，维持单副本运行 10 秒后于 `t=18s` 执行 `docker start prod-redirector-2`。
- **实测结果**：
  - 全程 30 秒 **`279,056 / 279,056` 全部 `302` 成功，客户端 `0` 报错、`0` 条 `5xx`**（得益于 Caddy `lb_try_duration 2s` + `max_fails 3` 失败透明重试与被动摘流）。
  - 停机瞬间 P99 仅轻微波动至 `15.4 ms`，随后单副本满血维持 `10,145~10,834 req/s`；副本拉起后无感重新接管流量，未触发人工介入。

### 5.2 Redis 整机断连降级与自动自愈（`c=16`, 32s 连续发压）

- **演练动作**：`t=8s` 直接停掉 `prod-redis-1`，断连 10+ 秒后于 `t=22s` 拉起 `prod-redis-1`。
- **逐秒表现**：
  - **`t=01s~08s`（正常态）**：`8,067~9,097 req/s`，P50 `1.5 ms` / P99 `6~7 ms`。
  - **`t=09s~22s`（Redis 彻底停机）**：双副本 Pub/Sub 瞬间感知断连，**`ori_cache_l1_active` 自动置 `0`** 并触发 `reconnect_clear` 清空 L1（宁可回源也不给用户返回可能已过期的脏缓存），流量自动转入 PG `fallback` 路径（累计 `10,361` 次）。**期间依然 `0` 报错、`0` 条 `5xx`**，稳定维持 **`~740 req/s`**（P50 `21.6 ms` / P99 `31.6 ms`，PG CPU 仅 `11.5%`，连接池零排队）。
  - **`t=23s`（Redis 启动后仅 1 秒！）**：吞吐立刻弹回 **`5,340 req/s`**（P50 `2.01 ms`），`t=24s~31s` 满速恢复 **`7,443~8,553 req/s`**，双副本 `ori_cache_l1_active` 无需重启自动恢复为 `1`。
  - **总计**：全程 `157,317 / 157,317` 请求 **100.00% `302`**，真正做到缓存层全挂不停服、恢复免重启。

---

## 六、本次验收同步查清与收口的 2 个线上问题

1. **自定义品牌域名 `oril.ink` 偶发无法访问（已定位根因，非 Ori 代码问题）**：
   - 机内直连 Caddy 访问 `https://oril.ink/KsWnC7aj` 稳定秒回 `HTTP/2 302` 且已持有有效 Let's Encrypt 证书；
   - 从外网直连 `http://oril.ink/KsWnC7aj` 在到达 Caddy 之前即被腾讯云拦截并 `302` 重定向至 `dnspod.qcloud.com/static/webblock.html?d=oril.ink`，`https://` 则在发送 `ClientHello (SNI=oril.ink)` 后约 `10 ms` 收到腾讯云侧 TCP `RST`；同 IP 上已备案的 `su.smallfish.cloud` 与 `hub.smallfish.cloud` 完全正常。
   - **结论与处置**：中国大陆机房绑定自定义域名必须完成 ICP 备案（或将未备案品牌域名解析至中国香港/海外节点或合规接入层）。
2. **启用前端静态托管时 `GET`/`DELETE /api/v1/mcp` 误返 `404`（真实 P1，已修复上线）**：
   - **根因**：启用 `console.web_dist_dir` 后，Go `ServeMux` 上的通配路由 `"/"` 遮蔽了仅注册 `"POST /api/v1/mcp"` 的方法不匹配检测，导致 MCP Streamable HTTP 规范要求的 `GET`/`DELETE` 探测拿到 `404` 而非 `405` + `Allow: POST`。
   - **修复与复测**：提交 `468e117` 通过 `wrapWebWithAPIMethodCheck` 收口并在 `v1.2.2` 发版上线，已补齐单测、模块测与 `smoke.sh` 回归守门；外网实测 `GET`/`DELETE https://hub.smallfish.cloud/api/v1/mcp` 均已正确返回 `HTTP/2 405` + `allow: POST` + `cache-control: no-store`。

---

## 七、面向业务的容量评估与演进建议

无需在现阶段做任何过度设计，按真实业务增长阶梯对号入座即可：

| 业务量级（日跳转量 / 峰值 RPS） | 当前 4 核轻量机是否够用 | 真正需要做的唯一动作 |
| :--- | :---: | :--- |
| **日均 `< 5,000 万` / 峰值 `< 600 RPS`** | **完全够用** | 保持现状即可（连 4 Mbps 公网带宽都没打满） |
| **日均 `5,000 万 ~ 1.5 亿` / 峰值 `700 ~ 1,800 RPS`** | **算力够，带宽不够** | **只升公网带宽 / 套餐流量包**（比如升至 `15~30 Mbps`），或在前端套 CDN / 云 SLB；**无需改代码、无需升 CPU** |
| **日均 `1.5 亿 ~ 5 亿` / 峰值 `1,800 ~ 8,000 RPS`** | **Caddy TLS 会先成瓶颈** | 把 **TLS 终结前移至云 SLB / 边缘网关**，卸掉 Caddy 2.5 核 CPU 后，现有 2 副本 Go `redirector` + 单 PG 可直接再翻倍；同时按需放行 `UDP 443` 开启 HTTP/3 |
| **日均 `> 5 亿` 或单日千万级独立 UV** | 需横向拆分 | 按 [容量边界评估](2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md) 拆分独立 PostgreSQL 与多机 `redirector`，分析明细接入可选 ClickHouse 旁路（见 [ADR 0012](../adr/0012-optional-kafka-clickhouse-olap-pipeline.md)） |

---

## 八、测试口径局限与错误收集边界（避免误读报告）

为确保后续容量规划不出现误判，以下把本次压测的前提局限与系统自身监控收集边界一并摊开说明：

### 8.1 本次压测方法与数据的 4 项前提局限

1. **带响应体接口的延迟为 TTFB 口径（对 302 跳转无影响）**：
   - 发压工具在 `http.Client.Do` 返回时（收到响应头即 TTFB）记录耗时，随后再执行 `io.Copy(io.Discard, resp.Body)`。
   - **纯 ASCII URL 的 `302` 跳转响应体为 0 字节**，因此本文所有跳转压测的 P50/P95/P99 与 RPS 均是完整端到端值；但**公网 404 HTML 页（4 KB）与 30 天 Overview JSON（5 KB）**的延迟列为 TTFB（公网 4 Mbps 下读完 4 KB 响应体还需额外 `~3~8 ms`，内网 5 KB 差值 `< 0.1 ms`；两者的 RPS 吞吐则是在读完响应体后计数的，吞吐值准确）。
2. **闭环发压（Closed-Loop）存在协调遗漏**：
   - 发压协程按“收到响应后再发下一请求”循环运行，因此测得的**极限吞吐（RPS / CPS）与瓶颈归因真实有效**，但在过载区间（如公网打满 4 Mbps 或 `c=512`），真实开环突发流量的 P99 尾部延迟会比表中数字更陡峭。
3. **单台发压机未覆盖“海量不同公网 IP”的 UV 写放大**：
   - 单台发压机仅有 1 个内网源 IP，Caddy 覆写 `X-Forwarded-For` 后，`visitorHash` 按 `客户端 IP + 归一化(设备/系统/浏览器)` 计算，单 IP 仅产生 16 行 `link_visitors_daily` 记录（尽管 `Referer` 维度表已放大至 300+ 行）。因此 PG 仅占 `12%` CPU 的结论适用于常规聚合点击与维度写入；若出现单分钟十万级不同公网 IP 涌入同一短链，`link_visitors_daily` 的 B-Tree 写入与 WAL 压力会高于本次实测。
4. **当前线上表规模为小表基线**：
   - `ori-prod` 当前仅存数十条短链，L3 冷查询 `2.44 ms` 与 30 天统计 `2.58~6.56 ms` 代表小表水位；十万链/亿行级大表的查询耗时应结合 [v1.0 10 万链压测报告](2026-11-30-v1-release-boundary-and-load-benchmark.md) 与 [1 亿行容量评估](2026-12-04-capacity-ceiling-and-clickhouse-100m-olap-benchmark.md) 综合评估。

### 8.2 错误与指标收集反核结果及已知边界

压测后已反向核查 `ori-prod` 全部容器最近 50 分钟原始日志与各进程 `/metrics` 状态码明细：
- **无隐藏服务端报错**：两副本 `redirector` 的 `ERROR:request` 日志总条数（`2,283 + 2,483 = 4,766`）与 `ori_cache_shed_total{path="miss"}` 精确一致，全量 `/metrics` 中 `500` / `502` / `504` 均为 `0`，应用 SQL 错误与 `panic` 均为 `0`；服务端记录的 `status="499"` 共 `31` 条（`redirector-1: 29`、`redirector-2: 1`、`console: 1`），对应每轮时长压测收尾瞬间发压端主动取消的在途请求。
- **两项架构级收集边界（正常取舍，排查时须知晓）**：
  - **流式响应发头后中途异常**：SSE 或流式 CSV 导出一旦写出 `200` 响应头，若中途发生写失败或 `panic`，日志会全量输出 `ERROR` 与堆栈，但受 HTTP 协议限制 Prometheus `ori_http_requests_total` 仍锁定首次状态码 `200`（线上需同时关注日志 `level=ERROR` / `panic=true` 告警，而非只看 `5xx` 指标）。
  - **异步点击提交窗口**：`async_commit: true`（`SET LOCAL synchronous_commit = off`）下，`ori_clicks_written_total{result="success"}` 在事务提交返回后递增；若宿主机在此刻突然断电，尚未 `fsync` 落盘的最后几百毫秒点击可能丢失。此外，若某条短链在“点击入队 → 1 秒内刷库”窗口被删除，刷库事务会正常跳过该链并仍记为 `success`。
