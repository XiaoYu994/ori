# 0006. PostgreSQL 行级安全（RLS）作为租户隔离第二道防线

- 状态：Accepted
- 日期：2026-11-25（2026-11-28 补齐受控检索探针；随新业务表持续扩展全覆盖）
- 相关：`0001`, `0005`, `0007`；受保护表清单见 [auth-tenancy.md](../domains/auth-tenancy.md)，存储红线见 [internal/pgtx/AGENTS.md](../../internal/pgtx/AGENTS.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 双防线定位 | 应用层 SQL 保留显式 `WHERE tenant_id = $1` 作第一防线（兼顾索引计划清晰度）；PostgreSQL 引擎级 RLS 作兜底第二防线，覆盖全部租户业务与任务外围表（当前 17 张） |
| 事务级降权角色 | 迁移创建 `NOLOGIN NOBYPASSRLS` 非属主角色 `ori_tenant`；`pgtx.WithTenantTx` / `WithTenantReadTx` 在事务首句执行 `SET LOCAL ROLE ori_tenant` 与 `set_config('app.tenant_id', $1, true)`；**开启 `ENABLE` 但刻意不加 `FORCE`** |
| 零 `OR` fail-closed 策略 | `USING` / `WITH CHECK` 严格只写 `(id\|tenant_id) = NULLIF(current_setting('app.tenant_id', true), '')::bigint`，严禁 `OR` 旁路后门；未设租户上下文时读返 `0` 行、越权写抛 `SQLSTATE 42501` |
| 受控 `SECURITY DEFINER` 探针 | 针对 PG 17 RLS 阻止非 `LEAKPROOF` 操作符（`pg_trgm` `||`/`~~*`、JSONB `@>`）下推 GIN 索引的限制，仅允许窄只读、**无 `tenant_id` 入参**、默认拒绝的候选主键探针（上限 `1000` 行交由外层 RLS 回表复核） |

## 背景与备选方案

1. **为什么用单连接池 + 事务内 `SET LOCAL ROLE ori_tenant` 而非拆双连接池**：本地/CI 默认账号与托管云库表属主若不切换角色会默认绕过 RLS；在事务内用 `SET LOCAL` 降权既维持单连接池极简运维，又由 PostgreSQL 事务边界保证连接归还池时角色与 `app.tenant_id` 100% 自动清零，绝不串租户。
2. **为什么不启用 `FORCE ROW LEVEL SECURITY` 也绝不在策略里写 `OR bypass = 'on'`**：若生产以非超管表属主连接，开启 `FORCE` 会误拦必须跨租户执行的白名单路径（公开跳转 `link/redirect`、凭证鉴权、登录建组织、`worker` 全局抢占/分区维护与运维 CLI）；而在策略内加 `OR` 分支会摧毁优化器索引下推导致全表扫描。

## 关键不变量

- `audit_logs` 与 `webhook_deliveries` 对 `ori_tenant` 仅授予 `SELECT, INSERT`（库级防篡改）。
- 开启 RLS 的表在 PG 中禁止 `ori_tenant` 直接执行 `COPY FROM`（`SQLSTATE 0A000`），批量导入统一采用单往返 `INSERT ... SELECT * FROM unnest(...)`。

## 不做什么

1. **不在 `DATABASE_URL` 层强拆两套连接池**（生产仍可按 [runbook.md](../runbook.md) 收敛连接账号为非表属主 + `BYPASSRLS` + `GRANT ori_tenant`）。
2. **不对高基数单链统计子表（`link_dimension_daily`、`link_visitors_daily`、`link_clicks_hourly`）冗余 `tenant_id` 列**：单链查询先在同一 RLS 事务查 `links` 验权后再按 `link_id` 查子表；跨链组织看板则查询独立低基数且受 RLS 保护的预聚合表 `tenant_dimension_daily`。
3. **绝不暴露带 `tenant_id` 入参或直接返回业务整行的 `SECURITY DEFINER` 函数**。

## 后果

- **收益**：即使应用层某条租户 SQL 漏写 `WHERE tenant_id = $1`，数据库引擎仍会硬阻断跨租户读写；所有新表授权、分区继承与正反越权均由 `rls_test.go` 自动化守护。
- **代价**：每次租户事务开头多一条轻量会话参数/角色设置（已合并往返），新增含 GIN 检索的租户表时需验证 RLS 下的执行计划下推。
