# Go 工程规范与代码约定

本文件面向人类开发者与学习复盘，沉淀本仓库的 Go 工程约定（含 Java 背景对照视角），也可直接作为从 0 起新 Go 项目的起手参考。
AI 助手每次对话必读的协作边界、验证命令与反模式红线见根目录 [AGENTS.md](../AGENTS.md)，存储层高危约束见 [internal/pgtx/AGENTS.md](../internal/pgtx/AGENTS.md)。

## 包划分、注释与命名

- **按业务领域或底座边界分包**：包名短小全小写（如 `link`、`tenant`、`click`、`httpx`），避开标准库重名，且不加 `ori` 项目名前缀（`module ori` 已提供命名空间）。对照 Java 常见按 `handler/`、`service/`、`dto/` 技术层横向切分的习惯，Go 更强调按领域聚拢依赖，避免跨包循环依赖与无意义的数据搬运。
- **固定角色文件名与单下划线分组**：垂直模块使用固定角色文件名（`<pkg>.go` 模型与错误、`store.go` 仓储、`api.go` HTTP 模块、`worker.go` 后台任务、`hook.go` 事务钩子、`metrics.go` 指标）。独立单职责文件用全小写连写（如 `clientip.go`、`ratelimit.go`），同角色拆出多文件时用单下划线作前缀分组（如 `store_query.go` / `store_write.go`、`feature_webhooks.go`、`config_serve.go` / `config_worker.go`）；不用 `doc.go`、`utils.go`、`common.go` 等泛化名。
- **注释格式与职责**：单行及 2–3 行简短说明用 `//`；较长或分段的块说明（如包注释、类型与函数设计契约）用 `/* ... */`，块内行首不加 `*`。注释写“为什么”和“注意什么”，不复述代码。
- **包注释**：写在包主文件顶部，以 `Package 包名` 开头（`main` 包以 `Command 命令名` 开头）。
- **路由命名空间**：管理 API 走 `/api/v1`，公开跳转固定 `/r/{code}`，运维端点（`/healthz`、`/readyz`、`/metrics`）不版本化。

## 错误处理与并发

- **错误定义与判断**：哨兵错误用 `errors.New`，包装用 `fmt.Errorf("...: %w", err)`；错误比较与拆包统一使用 `errors.Is` / `errors.As` / `errors.AsType`（`.golangci.yml` 已启用 `errorlint` 自动检查）。
- **错误只处理一次**：要么原样或包装返回给调用方，要么在当前层消化处理，不要既打日志又向上返回同一错误。
- **异常边界**：不用 `panic` / `recover` 模拟 Java 的 `try-catch`；`recover` 只放在中间件和 goroutine 入口兜底。
- **goroutine 与取消/超时**：每个 goroutine 必须有明确的退出条件；数据库、Redis、HTTP 调用均传 `ctx` 并设超时。
- **并发状态保护**：共享状态加锁或用 `atomic`；带锁（`sync.Mutex` / `sync.RWMutex`）的结构体一律使用指针接收者，避免值拷贝导致锁失效。

## 接口、泛型与模块化扩展点

- **小接口与调用方定义**：接口由使用方（consumer）定义，尽量小（1–3 个方法），与 Java 习惯在实现侧先建大 `Service` 接口相反；透明装饰器（`cache`、`storemetrics`）按能力拆子接口再组合，不为凑方法数套转发适配器。
- **先具体类型后抽象**：先用具体类型写，出现第二个实现或测试替换外部依赖时再抽接口；泛型同理，在至少 3 处存在稳定正交重复时再抽薄辅助（如 `pgdb.QueryAll[T]`、`job.JSONHandler[P]`）。
- **横切关注点显式组合（对照 Java AOP / Spring）**：不使用运行时反射、注解代理或 `@Transactional` / `@PreAuthorize` 式隐式切面；HTTP 鉴权、CSRF 与 `Cache-Control: no-store` 在路由装配层通过高阶函数组合（`RouteRegistrar.UserConsole`、`NoStoreCSRF`、`requireSession`、`noStore`），后台任务 JSON 解码与系统审计默认值在 `job.Chain` / `job.JSONHandler` 与 `workerRegistry.Handle`（`audit.EnsureMeta`）统一注入；跨进程共用的配置校验（如 `mailer.SMTPConfig.Validate()`）内聚在领域包内作唯一事实来源。业务权限判定（如 `CanManageMembers`）与领域逻辑保持显式直写，避免为了“像注解一样省事”丢失调用链可见性。
- **模块化扩展点**：新增外围特性或登录方式时，优先复用既有扩展点并通过 `GET /api/v1/capabilities` 自动对外宣告，不把新特性硬耦合进核心短链写事务或核心 `Server` 主体：
  - 存储层事务内事件：`pgtx.TxHook`（见 `internal/pgtx/hook.go`）
  - 控制面登录方式：`console.AuthMethod`、`console.SessionIssuer`、`console.OAuthClient`
  - 控制面业务模块：`console.Module`
  - 后台任务模块：`WorkerModule`（见 `cmd/console/workermodule.go`）

## 结构化日志与宽访问日志（`internal/platform/logx`）

- **统一根日志装配**：各进程统一通过 `logx.New`（配置加载失败或纯 CLI 兜底路径用 `logx.NewFallback`）构建 `*slog.Logger`，并在启动后同步 `slog.SetDefault(logger)` 与 `redisdb.SetLogger(logger)`，确保全局键/值级纵深脱敏、UTC JSON 时间戳、`LevelVar` 动态调级（含 TTL 自动回滚）与 `context` 顶层字段去重自动注入（`request_id`、`client_request_id`、`tenant_id`、`actor`、`job_id`、`job_kind`、`trace_id`、`span_id`、`trace_sampled`）一致生效；内层日志不手动重复传入已由 `context` 注入的 `tenant_id`/`request_id`。
- **宽访问日志与任务完成日志（Canonical Log Line）**：HTTP 请求期维度通过 `logx.SetActor`、`logx.SetAction`、`logx.SetResource`、`logx.SetOp`、`logx.SetErrorCode`、`logx.SetErrorCause`、`logx.SetCacheResult`、`logx.SetRateLimited` 与有界 `logx.AddAttrs`（上限 8 项，低基数、脱敏、绝不记录明文凭据或查询串）汇总进 `RequestEvent`（类比 Java MDC 的请求级摘要），请求结束时由外层 `observe` 中间件统一写出唯一一条访问日志（5xx 不与内层双打 `ERROR`）；后台任务通过 `logx.AddJobAttrs`（上限 12 项）挂接业务摘要，由 `job.Runner` 收尾输出唯一一条 `msg="job"` 完成日志；高频失败循环统一使用 `logx.Throttler` 节流并上报 `suppressed` 抑制计数。

## 数据库、SQL 与 PostgreSQL 实践

- **SQL 组织与参数**：多行 SQL 抽到文件顶部包级 `const`，单行短 SQL 可就近内联；单条 SQL 控制在 6–8 个位置参数以内且编号严格按出现顺序递增；JSON 载荷优先在 Go 侧用结构体序列化，避免在 SQL 里多层手拼 `jsonb_build_object`。
- **事务编排**：控制面多步写一律在事务闭包（`withTenantTx` / `s.withTx` / `pgdb.WithTx`）内编排单职责 `xxxTx` 小函数，必选审计复用 `insertAuditLogTx`，外围副作用通过 `TxHook` 挂载；需在提交状态更新后再向调用方返回哨兵错误（如 `VerifyOTPChallenge`）时，在闭包外捕获该错误并返回 `nil` 显式提交（与 Java `@Transactional` 依赖异常类型自动判定回滚不同，Go 保持控制流一目了然）。简单只读列表统一经 `pgdb.QueryAll` 收口 `rows.Close()` 与 `rows.Err()`（0 行按 Go 惯例返回 `nil` 切片，需非 `nil` 时由调用方显式兜底）；禁止用多业务域巨型写 CTE 堆叠副作用或通过“跳号插参”往旧 SQL 叠加需求。
- **租户隔离与 RLS**：所有租户读写经 `pgtx.WithTenantTx` / `pgtx.WithTenantReadTx`（`internal/pgtx/pgtx.go`）在事务内降权为受限角色 `ori_tenant` 并通过 `SET LOCAL` 绑定 `app.tenant_id`；新增含 `tenant_id` 的表时，迁移需同步授权 `ori_tenant`、`ENABLE ROW LEVEL SECURITY`（不加 `FORCE`，以免阻塞托管库非超管属主在跨租户白名单路径的查询）并建立零 `OR` 分支的 fail-closed policy。
- **索引与 HOT Update**：新增索引或改动查询/清理 SQL 时，在合成数据量上用 `EXPLAIN (ANALYZE, BUFFERS)` 确认命中预期索引；禁止用 `OR` 混合有索引列与无索引列导致全表扫描；避免给高频更新计数列建索引以保留 PostgreSQL HOT Update（仅在不更新索引列时调整 `fillfactor` 配合 HOT）。
- **分批清理、租约与分区 DDL**：后台清理与租约回收 SQL 一律带 `LIMIT` 分批执行；范围分区表分批删改必须依据完整主键元组，禁止跨分区不唯一的 `ctid`；租约回写校验单调递增 Fencing Token（`jobs.lock_version`）；分区 DDL 在事务内设 `SET LOCAL lock_timeout = '3s'` 且不碰 `*_default` 分区。

## 性能剖析、逃逸分析与运行时守则

- **先四维举证、再克制优化**：动手改热路径前先用基准（`-benchmem -count=6`）、`pprof`（CPU / `alloc_space` / `alloc_objects` / `-mutexprofile`）、`go tool trace -pprof=sync|sched` 与 `go build -gcflags='-m'` 拿到实证，改完必须二次复测（防止内联数组放大结构体等负优化）；不为了边际个位数收益引入 `unsafe` 字符串强转或破坏分层边界。
- **静态逃逸分析与接口边界（对照 Java JIT）**：Go 在编译期做静态逃逸分析，跨接口动态派发（如 `hash.Hash.Write`、`http.ResponseWriter`）会直接阻断去虚化导致参数保守逃逸（与 Java C2 运行期单态内联 + 标量替换相反）；热路径应先拼入局部或池化缓冲再单次调用接口，并将高频 HTTP 头名预规范化为 `CanonicalMIMEHeaderKey` 形式（如 `"X-Request-Id"`）。
- **`sync.Pool` 生命周期红线**：仅池化生命周期严格限定在单次同步调用内的对象（如 `visitorHMAC`、`statusWriter`），归还前清零外部引用指针且对外返回独立副本防切片别名；**绝不池化挂载在 `context.Context` 上的对象**（如 `RequestEvent`），因 `context.WithoutCancel` 会把 `ctx` 带出请求生命周期造成并发数据竞争。
- **结构体 Size Class 与 Small-Vector**：每个请求必然逃逸到堆的结构体（如 `RequestEvent`）不可盲目整块内联大数组，宜用 Small-Vector（如 `[2]slog.Attr` + 溢出切片）与紧凑字段对齐将其压进更小 size class，同时保护高频热路径零切片分配。
- **GC 与内存上限基线（对照 JVM `-Xmx`）**：优先靠代码减少每请求堆分配与带指针短命对象（放大 Go 1.26+ Green Tea GC 收益）；生产容器推荐 `GOGC=100~200` 配合 `GOMEMLIMIT=<容器内存上限 × 80%~85%>`，避免盲目设 `GOGC=off` 稀释 L2/L3 缓存局部性或诱发贴线 GC 抖动（详参 [Go 运行时与热路径优化复盘](postmortems/2026-11-30-go-runtime-escape-analysis-and-hotpath-optimization.md)）。

## 测试与工具链护栏

- **基础测试约定**：表驱动测试；HTTP handler 用 `httptest`；环境变量用 `t.Setenv`；依赖外部服务且缺环境变量时 `t.Skip`；全部测试默认开启 `-race`（`Makefile` 已配置）。
- **时间相关并发测试**：涉及定时器、ticker、限流窗口或超时唤醒的测试优先使用标准库 `testing/synctest`，替代依赖真实等待且易抖动的 `time.Sleep`。
- **自动化护栏分工**：能用工具拦住的约束尽量下沉到检查脚本，而不是堆在文档里：
  - `make fmt-check`：`gofmt` 格式检查。
  - `make vet` & `make lint`：`go vet` 与 `.golangci.yml`（启用 `standard` 及 `errorlint`、`nilerr`、`bodyclose`、`sqlclosecheck`、`rowserrcheck`、`copyloopvar`、`misspell`、`durationcheck`、`nolintlint`、`noctx`、`fatcontext`）。
  - `make arch-check`：校验 `internal/platform/...` 零业务依赖、`cmd/redirector` 与核心底座包（`buildinfo`、`logx`、`httpx`、`tracex`、`config`、`safehttp`、`pgdb`、`redisdb`、`ratelimit`、`mailer`、`sms`、`job`、`events`）及业务域包的单向静态依赖边界，以及全仓 `otel/sdk` 与导出器的隔离边界。
  - `make mod-check` & `make docker-version-check`：校验 `go.mod`/`go.sum` 已 tidy，且 `Dockerfile` 与 `go.mod` 的 Go 主版本一致。
  - `make shellcheck` & `make vulncheck`：检查 `scripts/*.sh`（警告零容忍）并用官方 `govulncheck` 扫描 Go 依赖与标准库可达漏洞。
  - 本地 Git Hooks（`lefthook.yml`，`make install-hooks`）：`pre-commit` 检查 Go/前端格式与 Shell 脚本，`commit-msg` 校验提交标题格式。

## Git 提交规范

- 格式：`<type>: <摘要>`，摘要中文、动词开头、不加句号、50 字以内；必要时空一行写正文说明“为什么改与影响”。
- `type` 取值：`init` / `feat` / `fix` / `test` / `refactor` / `docs` / `chore`。
- 一次提交只做一件事，保持历史可回溯。
