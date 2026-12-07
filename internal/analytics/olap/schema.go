/*
Package olap 实现可选的 Kafka -> ClickHouse OLAP 点击分析消费、建表治理与混合事实源查询。

架构分工：
  - PostgreSQL 继续作为短链/租户/标签元数据、RLS 权限隔离与 4 态/配额的唯一事实来源；
  - ClickHouse 承接亿级原始点击流水（ori_clicks）及 3 组增量物化视图（租户日趋势、租户 6 维日汇总、单链小时汇总）；
  - 未配置 KAFKA_BROKERS / CLICKHOUSE_URL 时本包完全不参与装配，默认单 PG 模式零开销、零破坏。
*/
package olap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

const (
	defaultStatsRetentionDays       = 90
	defaultHourlyStatsRetentionDays = 30
	defaultDialTimeout              = 5 * time.Second
	defaultMaxOpenConns             = 10
	defaultMaxIdleConns             = 5
	defaultConnMaxLifetime          = 10 * time.Minute
)

// Open 解析 ClickHouse DSN（支持 clickhouse://user:pass@host:port/db 等格式）并执行启动期 Ping 校验。
func Open(ctx context.Context, dsn string) (driver.Conn, error) {
	if dsn == "" {
		return nil, errors.New("olap: clickhouse dsn is empty")
	}
	opts, err := clickhouse.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("olap: parse clickhouse dsn: %w", err)
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = defaultDialTimeout
	}
	if opts.MaxOpenConns <= 0 {
		opts.MaxOpenConns = defaultMaxOpenConns
	}
	if opts.MaxIdleConns <= 0 {
		opts.MaxIdleConns = defaultMaxIdleConns
	}
	if opts.ConnMaxLifetime <= 0 {
		opts.ConnMaxLifetime = defaultConnMaxLifetime
	}

	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("olap: open clickhouse: %w", err)
	}
	if err := conn.Ping(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("olap: ping clickhouse: %w", err)
	}
	return conn, nil
}

// schemaStatements 返回幂等建表与物化视图 DDL 序列，按主表 -> 聚合目标表 -> 物化视图顺序执行。
func schemaStatements(statsRetentionDays, hourlyRetentionDays int) []struct {
	name string
	sql  string
} {
	if statsRetentionDays <= 0 {
		statsRetentionDays = defaultStatsRetentionDays
	}
	if hourlyRetentionDays <= 0 {
		hourlyRetentionDays = defaultHourlyStatsRetentionDays
	}

	return []struct {
		name string
		sql  string
	}{
		{
			name: "ori_clicks",
			sql: fmt.Sprintf(`CREATE TABLE IF NOT EXISTS ori_clicks (
    tenant_id    Int64,
    link_id      Int64,
    ts           DateTime64(3, 'UTC') CODEC(Delta, ZSTD(1)),
    day          Date,
    is_bot       UInt8,
    referrer     String,
    device       LowCardinality(String),
    os           LowCardinality(String),
    browser      LowCardinality(String),
    country      LowCardinality(String),
    trigger      LowCardinality(String),
    visitor_hash FixedString(16),
    has_visitor  UInt8
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(day)
ORDER BY (tenant_id, day, link_id, ts)
TTL day + INTERVAL %d DAY DELETE`, statsRetentionDays),
		},
		{
			name: "ori_tenant_daily_agg",
			sql: fmt.Sprintf(`CREATE TABLE IF NOT EXISTS ori_tenant_daily_agg (
    tenant_id  Int64,
    day        Date,
    clicks     AggregateFunction(sum, UInt64),
    bot_clicks AggregateFunction(sum, UInt64),
    visitors   AggregateFunction(uniqCombined, FixedString(16))
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(day)
ORDER BY (tenant_id, day)
TTL day + INTERVAL %d DAY DELETE`, statsRetentionDays),
		},
		{
			name: "ori_tenant_daily_mv",
			sql: `CREATE MATERIALIZED VIEW IF NOT EXISTS ori_tenant_daily_mv
TO ori_tenant_daily_agg AS
SELECT
    tenant_id,
    day,
    sumState(toUInt64(1)) AS clicks,
    sumState(toUInt64(is_bot)) AS bot_clicks,
    uniqCombinedStateIf(visitor_hash, toUInt8(is_bot = 0 AND has_visitor = 1)) AS visitors
FROM ori_clicks
GROUP BY tenant_id, day`,
		},
		{
			name: "ori_tenant_dim_daily_agg",
			sql: fmt.Sprintf(`CREATE TABLE IF NOT EXISTS ori_tenant_dim_daily_agg (
    tenant_id Int64,
    day       Date,
    dimension LowCardinality(String),
    value     String,
    clicks    UInt64
)
ENGINE = SummingMergeTree((clicks))
PARTITION BY toYYYYMM(day)
ORDER BY (tenant_id, day, dimension, value)
TTL day + INTERVAL %d DAY DELETE`, statsRetentionDays),
		},
		{
			name: "ori_tenant_dim_daily_mv",
			// Bot 仅展开 ('device', 'bot')，人类展开非空 6 维，与 PostgreSQL 侧点击归类口径 100% 一致。
			sql: `CREATE MATERIALIZED VIEW IF NOT EXISTS ori_tenant_dim_daily_mv
TO ori_tenant_dim_daily_agg AS
SELECT
    tenant_id,
    day,
    toLowCardinality(dim.1) AS dimension,
    dim.2 AS value,
    toUInt64(1) AS clicks
FROM (
    SELECT
        tenant_id,
        day,
        arrayJoin(
            if(
                is_bot = 1,
                [('device', 'bot')],
                arrayFilter(
                    x -> x.2 != '',
                    [
                        ('referrer', referrer),
                        ('device', toString(device)),
                        ('os', toString(os)),
                        ('browser', toString(browser)),
                        ('country', toString(country)),
                        ('trigger', toString(trigger))
                    ]
                )
            )
        ) AS dim
    FROM ori_clicks
)`,
		},
		{
			name: "ori_link_hourly_agg",
			sql: fmt.Sprintf(`CREATE TABLE IF NOT EXISTS ori_link_hourly_agg (
    tenant_id  Int64,
    link_id    Int64,
    day        Date,
    hour       DateTime('UTC'),
    clicks     UInt64,
    bot_clicks UInt64
)
ENGINE = SummingMergeTree((clicks, bot_clicks))
PARTITION BY toYYYYMM(day)
ORDER BY (tenant_id, link_id, hour)
TTL hour + INTERVAL %d DAY DELETE`, hourlyRetentionDays),
		},
		{
			name: "ori_link_hourly_mv",
			sql: `CREATE MATERIALIZED VIEW IF NOT EXISTS ori_link_hourly_mv
TO ori_link_hourly_agg AS
SELECT
    tenant_id,
    link_id,
    day,
    toDateTime(toStartOfHour(ts), 'UTC') AS hour,
    toUInt64(1) AS clicks,
    toUInt64(is_bot) AS bot_clicks
FROM ori_clicks`,
		},
	}
}

// EnsureSchema 幂等创建 ClickHouse 点击原始表及 3 张增量物化视图。
func EnsureSchema(ctx context.Context, conn driver.Conn, statsRetentionDays, hourlyRetentionDays int) error {
	if conn == nil {
		return errors.New("olap: clickhouse conn is nil")
	}
	for _, stmt := range schemaStatements(statsRetentionDays, hourlyRetentionDays) {
		if err := conn.Exec(ctx, stmt.sql); err != nil {
			return fmt.Errorf("olap: ensure schema %s: %w", stmt.name, err)
		}
	}
	return nil
}

/*
PurgeLink 异步清理已被彻底物理删除短链的 ClickHouse 明细与小时汇总。

为什么只清 ori_clicks（轻量删除）与 ori_link_hourly_agg，不改写租户级物化视图（ori_tenant_daily_agg /
ori_tenant_dim_daily_agg）：
 1. 租户级 Summary / Daily / Dimensions 反映保留期内的历史真实流量，删链后不回溯改写全租户历史总计；
 2. 单链详情、TopLinks 与 Tags 均先经 PostgreSQL RLS 过滤 deleted_at IS NULL 的活跃短链，删链后立刻不可见；
 3. 两表排序键均以 tenant_id 为首列，WHERE 条件携带 tenant_id 可命中主键颗粒裁剪；
    ori_clicks 的轻量删除使用 lightweight_deletes_sync = 0，ori_link_hourly_agg 的 mutation 使用 mutations_sync = 0，
    避免阻塞 worker 任务超时。
*/
func PurgeLink(ctx context.Context, conn driver.Conn, tenantID, linkID int64) error {
	if conn == nil || tenantID <= 0 || linkID <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := conn.Exec(ctx, `DELETE FROM ori_clicks WHERE tenant_id = ? AND link_id = ? SETTINGS lightweight_deletes_sync = 0`, tenantID, linkID); err != nil {
		return fmt.Errorf("olap: purge ori_clicks tenant %d link %d: %w", tenantID, linkID, err)
	}
	if err := conn.Exec(ctx, `ALTER TABLE ori_link_hourly_agg DELETE WHERE tenant_id = ? AND link_id = ? SETTINGS mutations_sync = 0`, tenantID, linkID); err != nil {
		return fmt.Errorf("olap: purge ori_link_hourly_agg tenant %d link %d: %w", tenantID, linkID, err)
	}
	return nil
}
