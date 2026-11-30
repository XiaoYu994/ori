# Go 运行时剖析、逃逸分析与跳转热路径低分配优化实证

- **日期**：2026-11-30
- **环境**：Go `1.27.4`（`linux/amd64`，启用 Go 1.26+ 默认 Green Tea GC）、Intel Core i5-14400（8 vCPU / WSL2）、PostgreSQL 16 + Redis 7.4
- **范围**：`internal/platform/tracex`、`internal/platform/logx`、`internal/platform/httpx`、`internal/link/linkcache`、`internal/analytics/click`、`internal/redirector`
- **关联文档**：[v1.0 封版标杆压测报告](2026-11-30-v1-release-boundary-and-load-benchmark.md)、[架构总览](../architecture.md)、[Go 工程规范](../conventions.md)

---

## 一、背景与结论摘要

[v1.0 标杆压测报告](2026-11-30-v1-release-boundary-and-load-benchmark.md) 的 `pprof` 采样提示 `redirector` 在关闭 OTel 追踪时仍有显著堆分配（`WithContext` 与空 Span 合计超 30%）。本专题围绕 **编译期逃逸分析（`-gcflags='-m'`）、`pprof`（CPU / 堆 / 锁争用）、`go tool trace`（调度与同步延迟）与 `GOGC`/`GOMEMLIMIT` 运行时实验**，在不引入任何 `unsafe` 黑魔法、不破坏任何外部契约与 `arch-check` 边界的前提下，完成了两轮「实测定位 → 克制优化 → 复测纠偏」闭环。

**核心实测结果**：

| 指标维度 | 优化前基线 | 优化后最终版 | 变化 |
| --- | :---: | :---: | :---: |
| **`RedirectHotPath` 串行微基准**（生产默认关 OTel） | `9,418 ns/op` / `5,048 B` / `67 allocs` | **`4,086 ns/op` / `1,932 B` / `21 allocs`** | **耗时 -56.6% / 字节 -61.7% / 分配 -68.7%** |
| **`RedirectHotPath` 8 核并行微基准** | `2,981 ns/op` / `5,048 B` / `67 allocs` | **`1,279 ns/op` / `1,930 B` / `21 allocs`** | **吞吐 2.33x / 分配 -68.7%** |
| **`click.NewClick`（Chrome 桌面端）** | `3,097 ns/op` / `864 B` / `19 allocs` | **`948 ns/op` / `16 B` / `1 alloc`** | **耗时 -69.4% / 字节 -98.1% / 分配 -94.7%** |
| **`click.visitorHash`（访客 HMAC）** | `787 ns/op` / `608 B` / `17 allocs` | **`162 ns/op` / `16 B` / `1 alloc`** | **耗时 -79.4% / 字节 -97.4% / 分配 -94.1%** |
| **`linkcache` 正缓存命中** | `2,565 ns/op` / `1,233 B` / `19 allocs` | **`1,699 ns/op` / `424 B` / `7 allocs`** | **耗时 -33.8% / 字节 -65.6% / 分配 -63.2%** |
| **`httpx.ClientIP`（直连 / 单跳 / 多跳 CIDR）** | `56~219 ns` / `16~64 B` / `1~2 allocs` | **`48~161 ns` / `0 B` / `0 allocs`** | **全场景零分配（-100%）** |
| **OTel 关追踪全局锁争用**（`-mutexprofile`） | `246.45 ms`（占总锁争用 **66.05%**） | **`0.00 ms`** | **彻底清零（-100%）** |
| **真实 `redirector` 进程每请求分配**（含 `net/http`+Redis） | `9,399~9,443 B/req` / `117.2~117.7 allocs/req` | **`5,435~5,465 B/req` / `59.2~59.6 allocs/req`** | **总字节 -42.2% / 总对象数 -49.4%** |
| **真实 `redirector` 12s GC 次数与 STW**（`c=50`） | `249` 次 GC / `283.9 ms` STW | `158` 次（`GOGC=100`）→ **`16` 次 / `18.9 ms`（`GOGC=off+128MiB`）** | **GC -36.5% → -93.6%** |

---

## 二、优化前基线剖析（四维实证）

### 2.1 复现命令

```bash
# 1. 四层热路径微基准（6 轮取中位数）
go test -run='^$' -bench='^Benchmark(MiddlewareStack|ClientIP|ReadCacheHit|NewClick|VisitorHash|RedirectHotPath)' \
  -benchmem -count=6 ./internal/platform/httpx ./internal/link/linkcache ./internal/analytics/click ./internal/redirector

# 2. CPU / 堆分配 / 互斥锁争用 / Go Execution Trace 联合采集
go test -run='^$' -bench='^BenchmarkRedirectHotPath/DefaultGlobal_Parallel$' -benchtime=2s -benchmem \
  -cpuprofile=cpu.prof -memprofile=mem.prof -mutexprofile=mutex.prof -trace=run.trace ./internal/redirector

# 3. 编译器逃逸分析
go build -gcflags='-m' ./internal/platform/httpx ./internal/platform/logx ./internal/redirector ./internal/link/linkcache ./internal/analytics/click

# 4. 从 Trace 提取同步阻塞与调度延迟剖析
go tool trace -pprof=sync run.trace > sync.prof && go tool pprof -top sync.prof
go tool trace -pprof=sched run.trace > sched.prof && go tool pprof -top sched.prof
```

### 2.2 剖析暴露的五大根因

1. **最大隐藏陷阱：关闭追踪时 OTel 全局占位符占 66% 锁争用与 ~20% 堆分配**
   - `-mutexprofile` 揭露：`go.opentelemetry.io/otel/internal/global.(*tracerProvider).Tracer`（`179.54 ms`, **48.11%**）与 `(*textMapPropagator).Extract`（`66.95 ms`, **17.94%**）合计占并发锁等待的 **66.05%**。
   - 查证 `otel@v1.47.0/internal/global/trace.go`：`tracex.Init` 在未配置 `OTEL_EXPORTER_OTLP_ENDPOINT` 时直接返回、未显式调用 `otel.SetTracerProvider(noop.NewTracerProvider())`，导致全局 provider 停留在带全局 `sync.Mutex` 的延迟代理 `*global.tracerProvider` 上；且 `(*tracer).newSpan` 标有 `//go:noinline`（供 eBPF uprobe 挂载），强迫所有 `trace.WithAttributes`、`[]attribute.KeyValue` 与 `spanName` 在关闭追踪时照样逃逸到堆。
   - 实测真实进程 `c=200` 期间，OTel 空操作合计分配超 **1.1 GB**（约占全进程堆字节 **20%**），`linkcache.readCache` 单次命中 19 个对象里有约 12 个来自 OTel 空 Span 与 `defer` 闭包。

2. **`net/http.(*Request).WithContext` 成为全进程第一大单点分配源（13.6% 堆字节）**
   - 单次 `/r/{code}` 经过 `requestID` → `observe` → `startRequestSpan` → `timeout` 连续调用 **4 次** `r.WithContext(...)`（每次浅拷贝 ~336B 含数十指针字段的 `http.Request`）以及 6 次独立 `context.WithValue`，在真实进程中累计分配 `750.7 MB`。
   - 同时 `requestIDHeader = "X-Request-ID"` 非 Go 规范键名（规范形式为 `"X-Request-Id"`），导致每次 `Header.Get`/`Header.Set` 都在 `net/textproto.canonicalMIMEHeaderKey` 产生 2 次字符串堆分配（2.36M 对象，占 3.51%）。

3. **接口动态派发阻断逃逸分析：`click.visitorHash` 单次产生 17 次堆分配（608 B）**
   - `go build -gcflags='-m'` 直接证实：
     ```txt
     click.go:567: ([]byte)("v2\x00") escapes to heap
     click.go:568: ([]byte)(link.DayKey(at)) escapes to heap
     click.go:569: []byte{...} escapes to heap
     ...（共 10 处 mac.Write 参数全部逃逸）
     ```
   - 原因是 `hmac.New(sha256.New, salt)` 返回 `hash.Hash` 接口，Go 编译器在编译期无法做跨接口去虚化，只能保守判定传给 `mac.Write` 的每个切片都逃逸；叠加 `hmac.New` 每次构造双 `sha256.Digest` 与 `time.Time.Format`，单次访客哈希即消耗 17 次分配。

4. **User-Agent 分类重复扫描占微基准 15.75% CPU，`net/url.Parse` 重复调用 3 次**
   - `classifyUserAgent` 每次分配 `strings.ToLower(ua)` 并对正常 Chrome UA 依次执行 ~60 次线性 `strings.Contains`（13 个 CLI + 28 个 Bot + 11 个 App + 设备/OS 启发式），`internal/stringslite.Index` + `indexbytebody` 成为仅次于 GC 的用户态 CPU 热点。
   - 单次跳转分别在 `logx.URLHost`、`click.referrerHost` 与 `http.Redirect` 内调用 **3 次** `net/url.Parse`，且 `r.URL.Query().Get("qr")` 在 `RawQuery == ""` 时仍分配空 `url.Values` map。

5. **Green Tea GC 扫描与调度放大**
   - Go `1.27.4` 启用了 Span 级扫描的 Green Tea GC（CPU profile 可直接观测 `runtime.scanSpan`、`runtime.tryDeferToSpanScan`、`runtime.scanObjectsSmall` 合计占微基准 >25% CPU）。
   - `go tool trace -pprof=sched` 显示：`runtime.gcMarkDone`（25.10%）与 `runtime.gcStart`（17.74%）合计制造了 **42.84%** 的 goroutine 调度排队延迟；真实进程默认 `GOGC=100` 下活跃堆仅 `15~17 MB`、GC 目标仅 `33 MB`，导致每 ~60 ms 触发一次 GC（12 秒内 `249` 次）。

---

## 三、实施的优化与第二轮复测纠偏

全部改动坚持**零 `unsafe`、不破坏现有 HTTP/DB/缓存/OTel 语义与 `arch-check` 依赖方向**：

| 层级 | 文件与核心改动 | 解决的实证瓶颈 |
| --- | --- | --- |
| **OTel 底座** | [tracex.go](../../internal/platform/tracex/tracex.go)、[httpx/trace.go](../../internal/platform/httpx/trace.go)、[linkcache/store.go](../../internal/link/linkcache/store.go) | 关闭追踪时显式安装无锁 `noop.TracerProvider` 与空传播器；`httpx`/`linkcache` 检查 `noop.TracerProvider` 跳过空 Span 与 `Extract`，开启追踪时以 `span.IsRecording()` 守卫属性构建并改用栈数组 |
| **HTTP 中间件** | [server.go](../../internal/platform/httpx/server.go)、[requestid.go](../../internal/platform/httpx/requestid.go)、[clientip.go](../../internal/platform/httpx/clientip.go)、[logging.go](../../internal/platform/httpx/logging.go)、[metrics.go](../../internal/platform/httpx/metrics.go) | 合并 `requestID` 进 `observe`、聚合 `requestMeta`（`r.WithContext` 4→2 次，`WithValue` 6→3 次）；头名预规范化为 `"X-Request-Id"`；`newRequestID` 栈数组编码；`ClientIP` 单遍无 `Split`/`Join` 且规范 IP 复用原子串（0 allocs）；`httpMetrics` 写时复制原子表缓存（保留流式路由零直方图序列不变量）；`statusWriter` 严格同步 `sync.Pool`；`accessLogger.prepare` 在 `ev.Snapshot()` 之前短路采样 |
| **日志宽事件** | [event.go](../../internal/platform/logx/event.go)、[redact.go](../../internal/platform/logx/redact.go) | `SetResource` 存双字段延迟到 `Snapshot()` 拼接；`URLHost` 为常规 ASCII `http/https` URL 提供零分配切片快路径；`RequestEvent` 属性采用 **Small-Vector（`[2]slog.Attr` + 溢出切片）** |
| **缓存读路径** | [linkcache/store.go](../../internal/link/linkcache/store.go) | 消除 `readCache` 中 `defer func()` 闭包分配；`hitMetricsOnce` 在首次命中时懒绑定热路径 Counter/Observer（零提前建序列） |
| **点击分析** | [uamatcher.go](../../internal/analytics/click/uamatcher.go)、[click.go](../../internal/analytics/click/click.go) | 包初始化编译只读扁平 Aho-Corasick 状态机，单遍 ASCII 折叠提取 27 位特征掩码（零 `strings.ToLower`，~60 扫→1 扫）；`visitorHMACPool` 复用 HMAC 状态与拼装缓冲，仅返回独立 16B 切片（防别名）；`referrerHost` 零分配快路径与 `NormalizeCountry` 热路径直返 |
| **跳转响应** | [redirect.go](../../internal/redirector/redirect.go) | `r.URL.RawQuery == ""` / `"qr=1"` 快速路径跳过 `net/url.ParseQuery`；已校验纯 ASCII `http/https` 绝对 URL 直写 `Location` + `302`（省去 `url.Parse`、HTML 转义与 81B body），非 ASCII URL 自动回退 `http.Redirect` 保留百分号转义 |

### 复测纠偏案例：内联数组导致的 `RequestEvent` 结构体膨胀（Size Class 教训）

第一轮优化曾将 `RequestEvent.attrs` 改为 `[8]slog.Attr` 完整内联数组，期望彻底消除切片分配。但在真实进程二次复测 `allocs.prof` 中立刻发现反常：`logx.WithRequestEvent` 分配额反而从 `106 MB` 涨至 **`318.66 MB`**！

- **根因**：`slog.Attr` 单个占 `40 B`，`[8]slog.Attr` 直接把 `RequestEvent` 撑大 `320 B`，结构体总大小落入 Go 内存分配器的 **`512 B` size class**；由于 `RequestEvent` 挂载在 `context.Context` 上（可能被 `context.WithoutCancel` 带出请求生命周期，**绝不能放入 `sync.Pool`**），每次请求都白白多分配了 `224 B`。
- **纠偏**：改为 **Small-Vector** 布局——内联 `[2]slog.Attr`（覆盖 `redirector` 的 `link_id` + `dest_host` 与多数 handler）+ `extraAttrs []slog.Attr` 溢出切片，配合字段对齐收敛进 **`288 B` size class**。复测验证每请求立减 **`224 B/op`**（与理论档位差精确吻合），真实进程 `WithRequestEvent` 分配额回落至 `176.05 MB`（**-44.7%**），且高频跳转维持 0 切片分配。

---

## 四、优化前后全量实测对比

### 4.1 微基准对比（6 轮中位数）

| 基准项 | 优化前 (`ns/op` / `B/op` / `allocs`) | 优化后 (`ns/op` / `B/op` / `allocs`) | 提升幅度 |
| --- | --- | --- | --- |
| `MiddlewareStack/NoopProvider_Serial` | `3,381 ns` / `3,512 B` / `38` | **`2,121 ns` / `1,885 B` / `18`** | **-37.3% ns / -46.3% B / -52.6% allocs** |
| `MiddlewareStack/NoopProvider_Parallel` | `2,007 ns` / `3,515 B` / `38` | **`1,125 ns` / `1,888 B` / `18`** | **-44.0% ns / -46.3% B / -52.6% allocs** |
| `MiddlewareStack/SDKUnsampled_Serial` | `4,016 ns` / `3,818 B` / `41` | **`2,626 ns` / `2,094 B` / `24`** | **-34.6% ns / -45.2% B / -41.5% allocs** |
| `ClientIP/Direct` | `56.3 ns` / `16 B` / `1` | **`48.0 ns` / `0 B` / `0`** | **-14.7% ns / 零分配** |
| `ClientIP/SingleProxy` | `122.9 ns` / `32 B` / `2` | **`80.9 ns` / `0 B` / `0`** | **-34.2% ns / 零分配** |
| `ClientIP/MultiProxyCIDR` | `218.5 ns` / `64 B` / `2` | **`161.4 ns` / `0 B` / `0`** | **-26.2% ns / 零分配** |
| `ReadCacheHit/Positive`（生产默认） | `2,565 ns` / `1,233 B` / `19` | **`1,699 ns` / `424 B` / `7`** | **-33.8% ns / -65.6% B / -63.2% allocs** |
| `ReadCacheHit/Negative`（Noop） | `808.2 ns` / `632 B` / `13` | **`329.6 ns` / `208 B` / `5`** | **-59.2% ns / -67.1% B / -61.5% allocs** |
| `NewClick/ChromeDesktop` | `3,097 ns` / `864 B` / `19` | **`948 ns` / `16 B` / `1`** | **-69.4% ns / -98.1% B / -94.7% allocs** |
| `NewClick/SafariIOS` | `3,569 ns` / `896 B` / `20` | **`1,181 ns` / `24 B` / `2`** | **-66.9% ns / -97.3% B / -90.0% allocs** |
| `NewClick/WeChatInApp` | `2,726 ns` / `736 B` / `18` | **`993 ns` / `16 B` / `1`** | **-63.6% ns / -97.8% B / -94.4% allocs** |
| `NewClick/Bot` | `1,148 ns` / `80 B` / `1` | **`483 ns` / `0 B` / `0`** | **-58.0% ns / 零分配** |
| `VisitorHash` | `786.8 ns` / `608 B` / `17` | **`161.8 ns` / `16 B` / `1`** | **-79.4% ns / -97.4% B / -94.1% allocs** |
| `RedirectHotPath` 串行（生产默认） | `9,418 ns` / `5,048 B` / `67` | **`4,086 ns` / `1,932 B` / `21`** | **-56.6% ns / -61.7% B / -68.7% allocs** |
| `RedirectHotPath` 8 核并行（生产默认） | `2,981 ns` / `5,048 B` / `67` | **`1,279 ns` / `1,930 B` / `21`** | **-57.1% ns / -61.8% B / -68.7% allocs** |

### 4.2 真实 `redirector` 进程与 `GOGC`/`GOMEMLIMIT` 运行时实验

同机 `hey` 压测真实 `redirector`（连接真实 Redis 7.4 + PostgreSQL 16，启用 1% 采样访问日志、可信代理、GeoIP Header 与异步 `ClickRecorder`，每档先预热 3s 再各压 12s）：

| 压测档位与运行时配置 | 吞吐 (req/s) | P50 / P95 / P99 (ms) | `B/req` | `allocs/req` | 12s GC 次数 | 12s STW 总计 | 稳态 `HeapInuse` |
| --- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **优化前 · `c=50` · `GOGC=100`** | `21,369` | `2.1 / 4.3 / 6.2` | `9,398.6` | `117.7` | `249`（`20.8/s`） | `283.9 ms` | `17.5 MB` |
| **优化后 v2 · `c=50` · `GOGC=100`** | **`23,121`** | **`2.0 / 3.9 / 5.6`** | **`5,434.7`** | **`59.6`** | `158`（`13.2/s`） | `164.0 ms` | `21.1 MB` |
| 优化后 v1 · `c=50` · `GOGC=200 + 128MiB` | `21,152` | `2.2 / 4.3 / 6.0` | `5,617.0` | `59.6` | `66`（`5.5/s`） | `74.9 ms` | `17.5 MB` |
| **优化后 v2 · `c=50` · `GOGC=off + 128MiB`** | `20,835 ~ 22,256` | `2.1 / 4.0 / 5.6` | **`5,414.0`** | **`59.6`** | **`16`**（`1.3/s`） | **`18.9 ms`** | `25.6 MB` |
| **优化前 · `c=200` · `GOGC=100`** | `24,509` | `7.3 / 16.0 / 22.9` | `9,443.2` | `117.2` | `184`（`15.3/s`） | `323.2 ms` | `24.7 MB` |
| **优化后 · `c=200` · `GOGC=100`** | **`26,247 ~ 28,134`** | **`6.5 / 13.1 / 18.5`** | **`5,465.3`** | **`59.2`** | `112`（`9.3/s`） | `185.0 ms` | `25.0 MB` |
| 优化后 v1 · `c=200` · `GOGC=200 + 128MiB` | `25,590` | `7.1 / 14.2 / 20.3` | `5,636.2` | `59.0` | `51`（`4.3/s`） | `99.6 ms` | `38.4 MB` |
| **优化后 · `c=200` · `GOGC=off + 128MiB`** | `24,597 ~ 27,232` | **`6.9 / 12.7 / 16.5`** | **`5,434.8`** | **`59.0`** | **`20`**（`1.7/s`） | **`34.8 ~ 58.2 ms`** | `31.7 ~ 97.0 MB` |

**Live Trace（`c=200`, 2s 采样）调度延迟对比**：
- `before_gogc100`：`runtime.gcStart` 累计调度延迟 `3.49s`（3.26%）、`runtime.gcMarkDone` `0.85s`（0.80%）、`systemstack_switch` `8.83s`（8.26%）。
- `after_gogc100`：`gcStart` 降至 `1.80s`（1.87%，**-48%**）。
- `after_gogcoff_128m`：`gcStart` 降至 **`0.56s`**（0.59%，**-84%**）、`gcMarkDone` 降至 **`0.19s`**（0.20%，**-78%**）、`systemstack_switch` 降至 **`1.83s`**（1.93%，**-79%**），`gctrace` GC CPU 占比由 `4%` 降至 **`0%`**（<1%）。

**对 `GOGC=off + GOMEMLIMIT` 的反直觉现象解读与生产建议**：
- 尽管 `GOGC=off + GOMEMLIMIT=128MiB` 把 GC 频率砍掉了 ~90%、STW 总耗时砍掉了 ~85%，但在单机 8 核压测下其极限吞吐并未稳定超过 `GOGC=100`（`24.6k~27.2k` vs `26.2k~28.1k`）。
- 原因在于 **CPU L2/L3 缓存局部性**：Go 是非移动、非分代 GC，`GOGC=100` 时堆始终在 `15~32 MB` 区间高频复用（几乎全驻留 CPU L3 缓存）；而 `GOGC=off` 将新分配对象拉长到 `98 MB` 才回收，降低了缓存行命中率。同时若线上突发流量推高常驻堆逼近 `GOMEMLIMIT`，`GOGC=off` 更容易诱发贴线 GC 抖动。
- **生产容器推荐基线**：优先使用 **`GOGC=100~200` 配合 `GOMEMLIMIT=<容器内存上限 × 80%~85%>`**（既兜住 OOM，又兼顾缓存局部性与低 GC 频率）；仅在常驻堆极小且严格可控的无状态边车上才考虑更高 `GOGC`。

---

## 五、给 Java 背景工程师的 Go 运行时对照小结

| 主题 | Java (HotSpot JVM) | Go (1.27 运行时) | 本次专题实证教训 |
| --- | --- | --- | --- |
| **逃逸分析时机** | JIT 运行期（C2 基于实测单态调用做去虚化 + 标量替换） | **编译期静态分析**（`-gcflags='-m'`），跨接口动态派发立即保守判逃逸 | `hash.Hash` 接口导致 `visitorHash` 10 次 `Write` 全部逃逸；须先拼入缓冲再单次调用 |
| **短命对象回收** | TLAB 指针碰撞 + 分代 Eden 复制回收，短命对象成本极低 | 无分代/非移动分配器（Size Class mcache），但 Go 1.26/1.27 **Green Tea GC** 以 Span 局部性加速并发标记 | 减少带指针结构体（如 `http.Request` 4→2 次浅拷贝）与 Size Class 档位控制（512B→288B）收益极直接 |
| **对象池边界** | 现代 JVM 通常不推荐池化短命业务对象 | `sync.Pool` 适合无跨请求逃逸的大状态对象（如 `hmac.Hash`、`statusWriter`） | 绝不池化挂在 `context.Context` 上的对象（如 `RequestEvent`），因 `context.WithoutCancel` 会跨越请求生命周期造成数据竞争 |
| **内存与 GC 调优** | `-Xms` / `-Xmx` + G1/ZGC 调参 | `GOGC`（相对增长率）+ `GOMEMLIMIT`（软内存天花板） | 优先用代码减分配把 `B/req` 降下来，再配 `GOGC=100~200 + GOMEMLIMIT`，比盲目调大堆更稳 |
| **观测工具链** | JFR / Async-Profiler | 内置 `pprof`（CPU/allocs/mutex）+ `go tool trace -pprof=sync\|sched` | 单看 CPU profile 会漏掉 66% OTel 全局锁争用与 42% GC 调度等待，必须联看 `-mutexprofile` 与 `trace` |

---

## 六、明确不做的边界与防退化护栏

1. **明确不做**：
   - **不手写 JSON 解析器替换 `encoding/json`**：Go 1.27 底层 `encoding/json/v2` 在 `linkcache` 正缓存命中仅产生 2 次必要对象分配（`&link.Link` + `*time.Time`），复杂度收益比极低。
   - **不引入 `unsafe.String` / `unsafe.SliceData` 零拷贝强转**：已将应用层分配压至 `21 allocs / 1.9 KB`（全进程剩余分配主要来自 `net/http` 与 `go-redis`），不牺牲类型安全换取边际个位数百分点。
   - **不合并 `timeout` 进 `observe` 或打破中间件职责边界**：保留 `timeout` 位于 `recoverer` 内层的不变量，确保异常恢复与访问日志不被短超时打断。
2. **已沉淀的防退化护栏**：
   - 四份长期可复跑基准：[httpx/bench_test.go](../../internal/platform/httpx/bench_test.go)、[linkcache/bench_test.go](../../internal/link/linkcache/bench_test.go)、[click/click_bench_test.go](../../internal/analytics/click/click_bench_test.go)、[redirector/bench_test.go](../../internal/redirector/bench_test.go)。
   - 新增等价性与边界回归测试：`TestUAMatcherEquivalence`、`TestVisitorHashPoolSaltsAndNoAliasing`、`TestReferrerHostFastPathEquivalence`、`TestURLHostFastPathEquivalence`、`TestRedirectNonASCIIURLEscapesLocation`、`TestObserveEndsNonRecordingSpanWhenAccessLogEmitted`，并强化 `TestInitDisabledByDefault` 断言 `noop.TracerProvider`。
