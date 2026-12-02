# 跳转读路径 L1 近端缓存、Pub/Sub 毫秒级失效与并发防脏回填实证

- 日期：2026-12-02
- 来源：百倍性能推演、风险审计与端到端基准对拍
- 关联：[ADR 0008](../adr/0008-redis-cache-ratelimit-and-pubsub.md)、[ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)、[links.md](../domains/links.md)

## 现象与架构风险筛查

在点击写路径通过按链分片与租户预聚合压榨出 `40k~86k clicks/s` 后，进一步面向读路径与大数据基数展开“百倍性能跃迁”推演与后果审查。经过实测与源码级核查，我们对三项候选改造做了严格的分流：

1. **为什么否决“进程内 Bloom / Cuckoo Filter 防穿透”**：
   - Redis Pub/Sub 属于 at-most-once 通知，一旦漏收任一新创链广播便会产生 **False Negative（合法新短链永久返回 404）** 确定性 P0 故障；同时每个 `redirector` 启动或 HPA 扩容都需全表扫描 PostgreSQL 千万行预热，破坏无状态秒级扩容；现有 `missSlots` 并发舱壁 + Redis `volatile-lru` + 有界 L1 已可稳健隔离穿透冲击。
2. **为什么否决“在 PostgreSQL 用 `BYTEA` 存 HyperLogLog 替换 `link_visitors_daily`”**：
   - 当前 `visitor_hash` 依隐私口径绑定 UTC 自然日（跨天不可关联，见 [ADR 0009](../adr/0009-click-recording-and-analytics-storage.md)）；在无第三方 PG C 扩展前提下，每批点击都要 `SELECT 16KB -> Go Merge -> UPDATE 16KB TOAST`，产生严重 WAL 写放大；且 HLL 不可减法无法兼容删链回收扣减，100% 独立访客下 `+0.8%` 估算误差还可能出现 `UV > clicks` 的反直觉指标。该能力保留到未来迁移 ClickHouse 原生 `uniqCombined` 阶段再落地。
3. **为什么否决 `go-redis/v9` 实验性内置 CSC 而选用 `maypok86/otter/v2` + Pub/Sub 广播失效**：
   - 查证本仓 `go-redis v9.23.0` 源码 `csc_integration.go` 发现其内置 `ClientSideCacheConfig` 仍标注 `Experimental`、严格限制仅支持 `DB == 0`（在 `DB=1` 测试库静默禁用），且仅缓存原始 JSON 字节，每次命中仍需执行 `json.Unmarshal`。

## 设计方案与防脏数据护栏

在 [internal/link/linkcache/local.go](../../internal/link/linkcache/local.go) 与 [internal/link/linkcache/store.go](../../internal/link/linkcache/store.go) 引入基于 `github.com/maypok86/otter/v2`（W-TinyLFU / S3-FIFO）的有界进程内 L1 近端缓存（直接缓存只读 `*link.Link` 结构体，热命中跳过网络 RTT、跳过 `"ori:link:" + code` 字符串拼接、跳过 JSON 反序列化）：

1. **零额外网络 RTT 的跨副本失效广播**：`console` / `worker` / CLI 的所有缓存覆盖与删除入口（`writeCache(writeOverwrite)`、`writePipeline`、`DeleteCodes`）在同一条 Redis Pipeline 中附带 `PUBLISH ori:link:inv <code|codes>`；多码批量操作合并为单条空格分隔载荷。
2. **Pub/Sub 健康门控 + 断连自动旁路清零**：`redirector` 维护单条 `*redis.PubSub` 订阅（复用 `ReceiveTimeout` + `15s` 空闲 `PING` / `3s` `PONG` 探测半开死连接）。仅当订阅健康确认（`ori_cache_l1_active = 1`）时开放 L1；断连或重连瞬间立即置 `active = 0`、递增全部分片序列号并 `InvalidateAll()` 清空 L1，无损退化回 L2 Redis（或直连 PG）。
3. **64 分片无锁 `invSeq` 双检防并发脏回填**：L1 未命中回查 L2/源库前读取 `beforeSeq := invSeq[shard].Load()`；收到失效通知时先 `invSeq[shard].Add(1)` 再 `Invalidate(code)`；回查完成写 L1 时采用**写前校验 + 写后二次校验**，确保与 `Ban` / `Update` 并发交错的在途旧 L2 快照绝不会滞留 L1；99.9% 的 L1 命中热路径完全不碰 `invSeq`。
4. **严格内存与 TTL 双重封顶**：默认 `max_entries = 32768`（约 `8~12 MiB`，远低于 `210 MiB GOMEMLIMIT`）、正缓存上限 `30s`（且 `min(30s, 剩余寿命)`）、负缓存上限 `10s`，每次命中仍校验 `Servable(now)`；无 `REDIS_URL` 极简单 PG 模式不启动 L1，且支持通过 `redirector.local_cache.enabled: false` 一键回退。

## 真实环境验证对比

在本机 8 核（Intel i5-14400）+ 真实本地 Redis 7 环境下运行仓库内置基准与端到端 HTTP 302 压测：

| 验证场景（仓库可复现基准命令） | 关闭 L1（纯 L2 Redis） | 开启 L1（`otter/v2` + Pub/Sub） | 实测收益 |
| --- | --- | --- | :---: |
| **缓存层串行热读**（`BenchmarkReadCacheLiveRedis_L2vsL1/Serial`） | `262,410 ns/op` (`3,811 ops/s`)<br>`809 B/op` · `11 allocs/op` · `1.000 redis_cmds/op` | **`155.4 ns/op` (`6,434,359 ops/s`)**<br>**`0 B/op` · `0 allocs/op` · `0 redis_cmds/op`** | **提速 `1,688x` / 零分配** |
| **缓存层 8 核并发热读**（`BenchmarkReadCacheLiveRedis_L2vsL1/Parallel`） | `57,795 ns/op` (`17,303 ops/s`)<br>`811 B/op` · `11 allocs/op` · `1.000 redis_cmds/op` | **`87.14 ns/op` (`11,475,550 ops/s`)**<br>**`0 B/op` · `0 allocs/op` · `0 redis_cmds/op`** | **吞吐 `663x` / 零分配** |
| **全栈真实 HTTP 302（64 并发同机回环）**（`BenchmarkRedirectLiveRedis_L2vsL1`） | `29,686 req/s` · P50 `1.88ms` · P95 `4.26ms` · P99 `7.48ms`<br>3s 消耗 `89,109` 次 Redis 命令 | **`71,956 ~ 72,985 req/s`** · P50 **`0.69ms`** · P95 **`2.01ms`** · P99 **`5.04ms`**<br>3s 21.6 万请求仅 **`0~1` 次 Redis 命令** | **HTTP `2.42x+` / P50 `-63.3%` / Redis 负载 `-99.999%`** |

> 复现命令：`go test -run=^$ -bench=BenchmarkReadCacheLiveRedis_L2vsL1 -benchmem -count=3 ./internal/link/linkcache` 与 `go test -v -run=^$ -bench=BenchmarkRedirectLiveRedis_L2vsL1 -benchtime=2x ./cmd/redirector`（需配置 `TEST_REDIS_URL`）。

## 防再犯护栏

- **跨副本与竞态回归**：[internal/link/linkcache/local_test.go](../../internal/link/linkcache/local_test.go) 覆盖双副本真实 Redis 热读零查询 + `Update`/`Ban`/`Unban`/`BulkAction`/`DeleteCodes` 毫秒级失效、确定性通道栅栏验证 `invSeq` 拒绝并发 `Ban` 期间旧快照回填、主动断开底层 `*redis.PubSub` 验证 `ori_cache_l1_active` 归零清空并自动重连自愈，以及 4,000 个随机穿透码下 `EstimatedSize` 严格封顶断言。
- **监控与平滑停机**：新增 `ori_cache_gets_total{result="l1_hit"}`、`ori_cache_l1_invalidations_total{reason}` 与 `ori_cache_l1_active`，同步更新 Grafana `ori-overview.json` 命中率公式为 `result=~"hit|l1_hit"`；`cmd/redirector/main.go` 将 `defer cacheReader.Close()` 注册在 `defer rdb.Close()` 之后，确保停机先停 Pub/Sub 协程再关 Redis 连接池。
