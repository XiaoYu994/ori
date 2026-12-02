# 0007. 时序统计表与审计日志的按月范围分区及保留期治理

- 状态：Accepted
- 日期：2026-11-24（2026-11-27 纳入小时表；2026-12-02 纳入 `tenant_dimension_daily`）
- 相关：`0005`, `0006`, `0009`；维护与查询细节见 [analytics.md](../domains/analytics.md)、[jobs-integrations.md](../domains/jobs-integrations.md)、[internal/pgtx/AGENTS.md](../../internal/pgtx/AGENTS.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 原生按月声明式分区 | 对 5 张点击统计表（`link_clicks_daily`、`link_dimension_daily`、`link_visitors_daily`、`tenant_dimension_daily`、`link_clicks_hourly`）及 `audit_logs` 采用 PostgreSQL 原生 `PARTITION BY RANGE` 按月分区，均配 `*_default` 兜底分区 |
| 自动预建与整月淘汰 | 由 `console worker` 预建未来 2 个月分区，按保留期整月 `DROP TABLE` 淘汰超期历史分区（日统计 `90d`、小时统计 `30d`、审计日志 `180d`），**永不自动删除 `*_default`** |
| DDL 与跨区批删护栏 | 分区 DDL 在独立事务设置 `SET LOCAL lock_timeout = '3s'`；跨分区表按行分批清理（如 `link.purge_stats`）**必须依据完整主键元组**，严禁使用跨分区不唯一的 `ctid` |

## 背景与备选方案

1. **为什么不用定期 `DELETE` 淘汰老数据**：高频统计表与审计表若靠整表 `DELETE` 清理过期行，会产生海量死元组、I/O 毛刺与 `autovacuum` 滞后；按月范围分区把到期淘汰降为瞬时 `DROP TABLE` 元数据释放，并让时间窗查询自动触发分区裁剪。
2. **为什么不用 `pg_partman` 或 TimescaleDB 外部扩展**：保持标准 PostgreSQL 16/17 零外部扩展依赖，降低本地开发、CI 与托管云数据库迁移门槛；`internal/pgtx/partition.go` 约百行原生 SQL 配合 `pg_inherits` 精确校验即稳定覆盖。

## 关键不变量

- 跨分区全局唯一键/主键必须包含分区时间列（如 `audit_logs` 主键 `(id, created_at)`），且查询需带显式时间上界以触发分区裁剪。
- 新建月分区自动继承父表 RLS 策略与角色授权。

## 不做什么

1. **不引入 `pg_partman` / TimescaleDB 等外部数据库扩展**。
2. **不在业务请求路径做懒建分区**：分区预建与淘汰统一由迁移与 `console worker` 承担；未及时建区时由 `*_default` 兜底避免写失败。
3. **绝不自动删除或截断 `*_default` 分区**（异常时间落入行仅由人工运维窗口处理）。
4. **不对低频滚动明细表（`webhook_deliveries`、`idempotency_keys`、`otp_challenges`、`sessions`、`import_jobs`）套用按月分区**：带索引小批 `LIMIT` 清理即可满足需求。

## 后果

- **收益**：历史数据淘汰零真空压力，大跨度查询按月裁剪跳过无关子表。
- **代价**：生产需保持 `console worker` 常驻运行以提前预建未来月分区。
