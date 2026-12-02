# 0028. PostgreSQL 行级安全（RLS）作为租户隔离第二道防线

- 状态：Accepted
- 日期：2026-11-25（2026-11-28 补齐 `tenants`/`link_clicks_daily`/`tags`/`link_tags`/`idempotency_keys` 与窄探针）
- 相关：`0009`, `0010`, `0026`, `0043`；RLS 表范围见 [auth-tenancy.md](../domains/auth-tenancy.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 双防线定位 | 应用层保留显式 `WHERE tenant_id = $1` 作第一防线；PostgreSQL 引擎级 RLS 作为兜底第二防线，覆盖全部 **12 张租户表**（`tenants`, `links`, `link_clicks_daily`, `tags`, `link_tags`, `api_keys`, `memberships`, `invitations`, `audit_logs`, `webhooks`, `webhook_deliveries`, `idempotency_keys`） |
| 事务内降权角色 | 迁移创建 `NOLOGIN NOBYPASSRLS` 非属主角色 `ori_tenant`；`withTenantTx`/`withTenantReadTx` 在事务开头执行 `SET LOCAL ROLE ori_tenant` 与 `set_config('app.tenant_id', $1, true)`；**开启 `ENABLE` 但刻意不加 `FORCE`** |
| 零 `OR` fail-closed 策略 | `USING`/`WITH CHECK` 严格只写 `(id\|tenant_id) = NULLIF(current_setting('app.tenant_id', true), '')::bigint`，禁止 `OR bypass` 后门；未设租户上下文时读返回 `0` 行、越权写抛 `SQLSTATE 42501` |
| 非 `LEAKPROOF` 检索探针边界 | 针对 PG 17 RLS 阻止 `pg_trgm` `||`/`~~*` 与 JSONB `@>` 下推 GIN 的引擎约束，允许窄只读、`SECURITY DEFINER`、**无 `tenant_id` 入参**、默认拒绝的候选 ID 探针（`ori_search_link_ids` / `ori_search_audit_log_ids`），仅返回 `<= 1000` 个主键交由外层 RLS 回表 |

## 背景与备选方案

1. **为什么不直接给连接账号设非超管或用双连接池**：本地 Compose/CI 默认账号与托管库非超管表属主若不切换 `SET LOCAL ROLE`，会默认绕过 RLS；而在事务内 `SET LOCAL` 切换为 `ori_tenant` 既能保持单连接池简单性，又利用事务作用域确保归还连接池时上下文自动清零、不泄漏给下一请求。
2. **为什么不启用 `FORCE ROW LEVEL SECURITY`**：若托管云数据库以非超管表属主连接，启用 `FORCE` 会误拦必须跨租户执行的白名单路径（公开跳转 `pgredirect`、API Key/会话鉴权、跨租户登录建组织、后台 `worker` 抢占/清理与平台 CLI），导致全站 404/401。
3. **为什么策略里绝不加 `OR current_setting('app.bypass_rls', ...) = 'on'`**：策略里的 `OR` 分支会破坏优化器索引下推导致全表扫，且非租户路径本就不切 `ori_tenant` 角色，无需策略内后门。

## 不做什么

1. **不在 `DATABASE_URL` 上强拆双连接池**：仍保留生产进一步收敛静态连接账号为非表属主 + `BYPASSRLS` + `GRANT ori_tenant` 的选项（见 [runbook.md](../runbook.md)）。
2. **不对无 `tenant_id` 的高基数单链统计子表（`link_dimension_daily`、`link_visitors_daily`、`link_clicks_hourly`）冗余 `tenant_id` 列**：单链查询先在同一事务查受 RLS 保护的 `links` 校验归属后再按 `link_id` 查子表；组织级维度概览则查询独立低基数预聚合表 `tenant_dimension_daily`（带 `tenant_id` 并开启 RLS）。
3. **绝不暴露带 `tenant_id` 入参或直接返回业务整行的 `SECURITY DEFINER` 函数**。

## 后果

- 即使后续开发者或 AI 在某条租户 SQL 中漏写 `WHERE tenant_id = $1`，数据库引擎仍会截断跨租户读写；`audit_logs` 与 `webhook_deliveries` 对租户角色仅开放 `SELECT, INSERT` 实现库级防篡改；所有 `rls_test.go` 正反用例与分区继承均受自动化守护。
