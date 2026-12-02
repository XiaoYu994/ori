# 0026. 时序统计表与审计日志的按月范围分区及保留期治理

- 状态：Accepted
- 日期：2026-11-24（2026-11-27 纳入 `link_clicks_hourly`；2026-12-02 纳入 `tenant_dimension_daily`）
- 相关：`0007`, `0010`, `0020`, `0028`, `0038`；使用与维护见 [analytics.md](../domains/analytics.md) 与 [jobs-integrations.md](../domains/jobs-integrations.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 原生按月声明式分区 | 对 5 张点击统计表（`link_clicks_daily`、`link_dimension_daily`、`link_visitors_daily`、`tenant_dimension_daily`、`link_clicks_hourly`）及 `audit_logs` 采用 PostgreSQL 原生 `PARTITION BY RANGE` 按月分区，并均设 `*_default` 兜底分区 |
| 自动维护与整月淘汰 | 由 `console worker` 预建未来 2 个月分区，按保留期整月 `DROP TABLE` 淘汰超期历史分区（日统计 `90d`、小时统计 `30d`、审计日志 `180d`），**永不删除 `*_default`** |
| DDL 与清理护栏 | 所有分区 DDL 在独立事务设置 `SET LOCAL lock_timeout = '3s'`；跨分区表按行分批清理（如 `link.purge_stats`）**必须依据完整主键元组**，严禁使用跨分区不唯一的 `ctid` |

## 背景与备选方案

1. **为什么不用定期 `DELETE` 清理老数据**：高频统计表与审计表若靠整表 `DELETE` 淘汰过期行，会产生海量死元组、I/O 毛刺与 `autovacuum` 滞后；按月范围分区把到期淘汰代价降为瞬时 `DROP TABLE` 元数据释放，并让时间窗查询自动触发分区裁剪。
2. **为什么不用 `pg_partman` 或 TimescaleDB 外部扩展**：保持标准 PostgreSQL 16/17 零外部扩展依赖，降低本地开发、CI 与托管云数据库迁移门槛；约百行原生 `internal/postgres/partition.go` 逻辑配合 `pg_inherits` 精确匹配即已稳定覆盖。

## 不做什么

1. **不引入 `pg_partman` / TimescaleDB 等外部数据库扩展**。
2. **不在业务请求路径做懒建分区**：所有分区预建与淘汰统一由迁移工具与 `console worker` 承担；未及时建区时由 `*_default` 兜底避免写失败。
3. **绝不自动删除或截断 `*_default` 分区**：落入默认分区的异常时间行仅由人工运维窗口处理。
4. **不对低频滚动明细表（`webhook_deliveries`、`idempotency_keys`、`otp_challenges`、`sessions`）套用按月分区**：带索引小批 `LIMIT` 清理即可满足需求。

## 后果

- 历史数据淘汰零真空压力，查询按月裁剪跳过无关分区；运维侧需保持 `console worker` 长期运行以提前预建未来月分区，且跨分区全局唯一键必须包含分区键（如 `audit_logs` 主键 `(id, created_at)`）。
