# PostgreSQL RLS 禁用直接 COPY 实证、unnest 批量导入吞吐基线与流式 CSV 并发边界复盘

- 日期：2026-11-29
- 来源：闭环 C3（CSV 批量导入与流式导出）压测剖析与并发边界验证
- 关联：[links.md](../domains/links.md)、[jobs-integrations.md](../domains/jobs-integrations.md)、[platform.md](../domains/platform.md)、[ADR 0006](../adr/0006-postgres-rls-tenant-isolation.md)、迁移 [028_bulk_import_jobs.up.sql](../../migrations/028_bulk_import_jobs.up.sql)

## 现象与背景

闭环 C3 需要同时落地两条易踩性能与正确性暗礁的链路：

1. **多租户 RLS 表的大批量写入**：`worker` 消费 `link.bulk_import`（单次上限 5000 行）按块落库 `links` 时，需对比逐行 `INSERT`、单语句 `unnest` 批量写入与 PostgreSQL `COPY FROM`（`pgx.CopyFrom`）在真实开启 `ROW LEVEL SECURITY`（`ori_tenant`）下的可行性与吞吐差异。
2. **大数据集流式 CSV 导出与协程退出边界**：`GET /api/v1/links/export`、`GET /api/v1/audit-logs/export` 与 `GET /api/v1/link-imports/{id}/errors.csv` 需通过 `internal/platform/csvx` 基于 `io.Pipe` + Keyset 游标边查边写，不因 `5s` 请求短超时中断，也不在正常结束或停机信号时泄露/死锁协程。

## 复现与实证证据

### 1. PG 17 RLS 下 `pgx.CopyFrom` 直写被数据库拒绝（`SQLSTATE 0A000`）

在 [internal/bulkimport/store_bench_test.go](../../internal/bulkimport/store_bench_test.go) 中的 `TestDirectCopyFromBlockedByRLS`（`withTenantTx` 切换至 `SET LOCAL ROLE ori_tenant` 后直接对 `links` 执行 `pgx.CopyFrom`）在真实 PostgreSQL 17 实测稳定复现报错：

- 返回 `SQLSTATE 0A000`（`ERROR: COPY FROM not supported with row-level security`）：当会话不是表 owner 且目标表启用了 RLS，PostgreSQL 直接拒绝 `COPY FROM` 协议直写，必须退而走“先 `COPY` 进事务内临时表再 `INSERT ... SELECT`（`CopyFromTempTableRLS`）”或直接使用单往返 `unnest` 数组参数化批量 `INSERT`。

### 2. 四种批量写入策略实测吞吐对比（`BenchmarkBulkInsert`）

实测环境：`AMD Ryzen 7 5700U with Radeon Graphics`（Linux amd64）、PostgreSQL 17（`go test -bench=BenchmarkBulkInsert -benchmem -run='^$' ./internal/bulkimport/...`）：

| 写入策略 | 角色 / RLS 语义 | `rows=100` 耗时与内存 | `rows=1000` 耗时与内存 |
| --- | --- | --- | --- |
| `RowByRowRLS`（事务内循环逐行 `INSERT`） | `ori_tenant` + RLS | `20,037,581 ns/op` (`23,615 B/op`, `720 allocs/op`) | `187,609,072 ns/op` (`238,780 B/op`, `7,765 allocs/op`) |
| `UnnestBatchRLS`（`INSERT INTO links ... FROM unnest(...)`） | `ori_tenant` + RLS | `6,367,686 ns/op` (`37,921 B/op`, `444 allocs/op`) | `29,336,582 ns/op` (`396,164 B/op`, `4,052 allocs/op`) |
| `CopyFromTempTableRLS`（`TEMP TABLE` + `COPY` + `INSERT SELECT`） | `ori_tenant` + RLS | `9,300,742 ns/op` (`29,881 B/op`, `262 allocs/op`) | `32,908,481 ns/op` (`251,367 B/op`, `2,074 allocs/op`) |
| `CopyFromDirectOwner`（对照基线，绕过 RLS） | owner（无 RLS 拦截） | `5,930,995 ns/op` (`28,865 B/op`, `240 allocs/op`) | `29,011,442 ns/op` (`328,224 B/op`, `2,054 allocs/op`) |

结论：`UnnestBatchRLS` 在 `rows=1000` 时比逐行插入快约 **6.4 倍**（`29.3 ms` vs `187.6 ms`），且在同为 `ori_tenant` RLS 约束下全面快于 `CopyFromTempTableRLS`（`rows=100` `6.37 ms` vs `9.30 ms`；`rows=1000` `29.34 ms` vs `32.91 ms`），与表 owner 直写 `COPY`（`29.01 ms`）仅差约 **1.1%**，同时省去了高频 `CREATE TEMP TABLE ON COMMIT DROP` 带来的 PostgreSQL 系统目录（`pg_class`/`pg_attribute`）膨胀与锁竞争。

### 3. `EXPLAIN (ANALYZE, BUFFERS)` 索引命中验证

在 [internal/bulkimport/store_test.go](../../internal/bulkimport/store_test.go) `TestStoreCleanupStaleAndExpiredAndExplainAnalyze` 中注入跨越 50 个租户的 `1000` 行 `import_jobs` 与 `2000` 行 `import_job_errors`（`ANALYZE` 后），逐一验证迁移 `028` 全部 4 个索引均有执行计划命中且零 `Seq Scan`：

- 作业列表 Keyset 分页：`idx_import_jobs_tenant_id`（非 `Seq Scan on import_jobs`）
- 失败明细 Keyset 分页：`idx_import_job_errors_tenant_job_row`（非 `Seq Scan on import_job_errors`）
- 僵死作业回收查询：`idx_import_jobs_active_updated`（非 `Seq Scan on import_jobs`）
- 过期终态清理查询：`idx_import_jobs_finished_at`（非 `Seq Scan on import_jobs`）

### 4. 工程实施中拦截的两个真实缺陷

1. **`csvx.StreamHTTP` 在传入未关闭 `ShutdownCh` 时必现死锁**：初版实现中，当 `cfg.ShutdownCh != nil` 且通道尚未关闭时，监控协程阻塞在 `select { case <-pipeCtx.Done(): ... case <-cfg.ShutdownCh: ... }`；生产者在写完数据后正常返回并等待 `wg.Wait()`，但因主函数未在 `produceDone` 路径提前调用 `cancel()`，监控协程永远阻塞，导致整个 HTTP Handler 挂死。修复方式为生产者协程结束或主函数退出前务必先触发 `cancel()` 再执行 `wg.Wait()`，已在 [internal/platform/csvx/csvx_test.go](../../internal/platform/csvx/csvx_test.go) 固化开源 `ShutdownCh` 非阻塞回归测试。
2. **Go 1.22+ `net/http.ServeMux` 路由模式冲突**：原计划将批量导入挂载在 `/api/v1/links/imports/{id}`，但 `ServeMux` 在注册时立即 `panic`——因为它与既有路由 `GET /api/v1/links/{code}/stats` 同时匹配 `/api/v1/links/imports/stats` 而互不包含。经契约调整拆为独立顶层集合 `/api/v1/link-imports*`，由 [internal/console/openapi_routes_test.go](../../internal/console/openapi_routes_test.go) 双向锁定路由全集无冲突。

## 方案落地与防再犯护栏

- **批量落库选择 `unnest` 单往返闭环**：[internal/bulkimport/store.go](../../internal/bulkimport/store.go) 固定按 `200` 行分块执行 `unnest` 插入并原子扣减月配额与 `FOR SHARE` 绑定标签，不引入临时表 DDL。
- **CSV 安全与流式封装**：[internal/platform/csvx/csvx.go](../../internal/platform/csvx/csvx.go) 集中封装 UTF-8 写出、公式注入前缀转义（`=`、`+`、`-`、`@`、`\t`、`\r`）、`io.Pipe` 客户端断连传递及 `StreamRouteProvider` 全局短超时豁免。
- **回归门禁**：`TestDirectCopyFromBlockedByRLS`、`TestStoreCleanupStaleAndExpiredAndExplainAnalyze`、`csvx_test.go`（含开放 `ShutdownCh`、取消与公式注入单测）以及真实进程 `scripts/smoke.sh` 均纳入日常 `make selfcheck` 自动执行。
