package analytics

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
)

const (
	lookupActiveLinkForStatsBaseSQL = `SELECT id, clicks, last_clicked_at
FROM links
WHERE code = $1
  AND tenant_id = $2
  AND deleted_at IS NULL`

	readDailyClicksAndVisitorsSQL = `SELECT day, clicks, bot_clicks, unique_visitors
FROM link_clicks_daily
WHERE link_id = $1 AND day BETWEEN $2::date AND $3::date
ORDER BY day`

	readDailyVisitorsFromSummarySQL = `SELECT day, unique_visitors
FROM link_clicks_daily
WHERE link_id = $1 AND day BETWEEN $2::date AND $3::date AND unique_visitors > 0
ORDER BY day`

	readHourlyClicksSQL = `SELECT hour, clicks, bot_clicks
FROM link_clicks_hourly
WHERE link_id = $1 AND hour >= $2 AND hour <= $3
ORDER BY hour`

	/*
		单遍扫描 link_dimension_daily (link_id, day, dimension, value) 主键前缀，
		一次聚合同时产出固定维度全集与高基数维度 Top N，省去 4 次重复分区扫描与往返。
	*/
	readAllLinkDimensionsSQL = `WITH agg AS (
    SELECT dimension,
           value,
           SUM(clicks)::bigint AS clicks,
           ROW_NUMBER() OVER (
               PARTITION BY dimension
               ORDER BY SUM(clicks) DESC, value ASC
           ) AS rn
    FROM link_dimension_daily
    WHERE link_id = $1
      AND day BETWEEN $2::date AND $3::date
      AND dimension IN ('referrer', 'country', 'browser', 'device', 'os', 'trigger')
    GROUP BY dimension, value
)
SELECT dimension, value, clicks
FROM agg
WHERE dimension IN ('device', 'os', 'trigger')
   OR (dimension IN ('referrer', 'country') AND rn <= $4::int)
   OR (dimension = 'browser' AND rn <= $5::int)
ORDER BY dimension ASC, clicks DESC, value ASC`

	/*
		按完整主键元组分批删除统计行，严禁使用 ctid（范围分区表 ctid 跨分区不唯一）。
		purgeClicksDailyBatchSQL 必须放在 link_dimension_daily 彻底排空之后执行，
		以便清理单链维度时仍能关联 link_clicks_daily 取得 tenant_id 同步扣减 tenant_dimension_daily。
	*/
	purgeClicksDailyBatchSQL = `DELETE FROM link_clicks_daily
WHERE (link_id, day) IN (
    SELECT link_id, day
    FROM link_clicks_daily
    WHERE link_id = $1
    LIMIT $2
)`

	purgeClicksHourlyBatchSQL = `DELETE FROM link_clicks_hourly
WHERE (link_id, hour) IN (
    SELECT link_id, hour
    FROM link_clicks_hourly
    WHERE link_id = $1
    LIMIT $2
)`

	purgeDimensionDailyReturningSQL = `WITH del AS (
    DELETE FROM link_dimension_daily
    WHERE (link_id, day, dimension, value) IN (
        SELECT link_id, day, dimension, value
        FROM link_dimension_daily
        WHERE link_id = $1
        LIMIT $2
    )
    RETURNING link_id, day, dimension, value, clicks
)
SELECT COALESCE(c.tenant_id, 0)::bigint,
       to_char(del.day, 'YYYY-MM-DD'),
       del.dimension,
       del.value,
       SUM(del.clicks)::bigint,
       COUNT(*)::bigint
FROM del
LEFT JOIN link_clicks_daily c
  ON c.link_id = del.link_id
 AND c.day = del.day
GROUP BY COALESCE(c.tenant_id, 0), del.day, del.dimension, del.value
ORDER BY 1 ASC, 2 ASC, 3 ASC, 4 ASC`

	lockTenantDimensionBatchSQL = `SELECT 1
FROM tenant_dimension_daily t
JOIN unnest($1::bigint[], $2::text[], $3::text[], $4::text[])
    AS s(tenant_id, day, dimension, value)
  ON t.tenant_id = s.tenant_id
 AND t.day = s.day::date
 AND t.dimension = s.dimension
 AND t.value = s.value
ORDER BY t.tenant_id ASC, t.day ASC, t.dimension ASC, t.value ASC
FOR UPDATE`

	deleteZeroedTenantDimensionBatchSQL = `DELETE FROM tenant_dimension_daily AS t
USING unnest($1::bigint[], $2::text[], $3::text[], $4::text[], $5::bigint[])
    AS s(tenant_id, day, dimension, value, clicks)
WHERE t.tenant_id = s.tenant_id
  AND t.day = s.day::date
  AND t.dimension = s.dimension
  AND t.value = s.value
  AND t.clicks <= s.clicks`

	decrementTenantDimensionBatchSQL = `UPDATE tenant_dimension_daily AS t
SET clicks = t.clicks - s.clicks
FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[], $5::bigint[])
    AS s(tenant_id, day, dimension, value, clicks)
WHERE t.tenant_id = s.tenant_id
  AND t.day = s.day::date
  AND t.dimension = s.dimension
  AND t.value = s.value
  AND t.clicks > s.clicks`

	purgeVisitorsDailyBatchSQL = `DELETE FROM link_visitors_daily
WHERE (link_id, day, visitor_hash) IN (
    SELECT link_id, day, visitor_hash
    FROM link_visitors_daily
    WHERE link_id = $1
    LIMIT $2
)`
)

var (
	dailyStatsPartitionSpecs = []pgtx.PartitionSpec{
		pgtx.NewPartitionSpec("link_clicks_daily", pgtx.PartitionKeyDate),
		pgtx.NewPartitionSpec("link_dimension_daily", pgtx.PartitionKeyDate),
		pgtx.NewPartitionSpec("link_visitors_daily", pgtx.PartitionKeyDate),
		pgtx.NewPartitionSpec("tenant_dimension_daily", pgtx.PartitionKeyDate),
	}
	hourlyStatsPartitionSpecs = []pgtx.PartitionSpec{
		pgtx.NewPartitionSpec("link_clicks_hourly", pgtx.PartitionKeyTimestamptz),
	}
)

// Store 实现单链统计查询、组织级宏观数据看板、删链统计回收与统计表月分区维护。
type Store struct {
	db      *sql.DB
	enabled bool
}

// StoreOption 配置 analytics.Store 的可选行为。
type StoreOption func(*Store)

// WithEnabled 控制点击分析功能开关（默认 true）；关闭时 OrgOverview 返回 link.ErrAnalyticsDisabled。
func WithEnabled(enabled bool) StoreOption {
	return func(s *Store) {
		s.enabled = enabled
	}
}

// NewStore 构造点击分析 PostgreSQL 仓储。
func NewStore(db *sql.DB, opts ...StoreOption) *Store {
	s := &Store{
		db:      db,
		enabled: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

/*
Stats 读取一条链接的日/小时趋势、Bot 计数、维度分布和每日访客。

整个查询在一个只读的 REPEATABLE READ 事务里：先确认链接存在并取终身累计与最后点击时间，
再读趋势表与维度表，同一批点击的各维度在响应里是同一个快照。
每日去重访客直接复用 link_clicks_daily.unique_visitors 原子维护列，免去扫描 link_visitors_daily 明细哈希表；
在 granularity=hour 时，趋势序列按精确小时区间读取 link_clicks_hourly，维度和访客仍按覆盖的 UTC 自然日区间读取。
链接按 code + tenant_id 查，过期链接可以看，已删除或其他租户的链接返回 link.ErrNotFound。
*/
func (s *Store) Stats(ctx context.Context, tenantID int64, code string, opts StatsOptions) (*Stats, error) {
	if !s.enabled {
		return nil, fmt.Errorf("link stats: %w", link.ErrAnalyticsDisabled)
	}
	if tenantID <= 0 || (opts.DomainID != nil && *opts.DomainID < 0) {
		return nil, link.ErrNotFound
	}
	granularity := opts.Granularity
	if granularity == "" {
		granularity = StatsGranularityDay
	}
	var from, to time.Time
	switch granularity {
	case StatsGranularityDay:
		from = link.DayStart(opts.From)
		to = link.DayStart(opts.To)
	case StatsGranularityHour:
		from = link.HourStart(opts.From)
		to = link.HourStart(opts.To)
	default:
		return nil, fmt.Errorf("link stats: unknown granularity %q", granularity)
	}

	stats := &Stats{
		Code:        code,
		Granularity: granularity,
		From:        from,
		To:          to,
	}
	err := pgtx.WithTenantTx(ctx, s.db, tenantID, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	}, func(tx *sql.Tx) error {
		linkID, totalClicks, lastClickedAt, err := LookupActiveLinkForStatsTx(ctx, tx, tenantID, code, opts.DomainID)
		if err != nil {
			return err
		}
		stats.TotalClicks = totalClicks
		stats.LastClickedAt = lastClickedAt

		fromDay, toDay := link.DayKey(from), link.DayKey(to)
		switch granularity {
		case StatsGranularityHour:
			if err := readHourlyClicks(ctx, tx, linkID, from, to, stats); err != nil {
				return err
			}
			if err := readDailyVisitorsFromSummary(ctx, tx, linkID, fromDay, toDay, stats); err != nil {
				return err
			}
		case StatsGranularityDay:
			if err := readDailyClicksAndVisitors(ctx, tx, linkID, fromDay, toDay, stats); err != nil {
				return err
			}
		}
		return readDimensionClicks(ctx, tx, linkID, fromDay, toDay, stats)
	})
	if err != nil {
		return nil, err
	}
	return stats, nil
}

/*
LookupActiveLinkForStatsTx 在租户 RLS 只读事务内按 code 与可选 domainID 定位唯一活跃短链。
未传 domainID 且同租户跨域名存在同名活跃短码时返回 link.ErrAmbiguousCode；供单库 PG 与 OLAP 混合查询共用。
*/
func LookupActiveLinkForStatsTx(ctx context.Context, tx *sql.Tx, tenantID int64, code string, domainID *int64) (linkID, totalClicks int64, lastClickedAt *time.Time, err error) {
	query := lookupActiveLinkForStatsBaseSQL
	args := []any{code, tenantID}
	switch {
	case domainID == nil:
		query += ` ORDER BY id ASC LIMIT 2`
	case *domainID == 0:
		query += ` AND domain_id IS NULL LIMIT 1`
	default:
		args = append(args, *domainID)
		query += ` AND domain_id = $3 LIMIT 1`
	}

	type statsLinkRow struct {
		id            int64
		clicks        int64
		lastClickedAt sql.NullTime
	}
	matches, err := pgdb.QueryAll(ctx, tx, func(scanner pgdb.RowScanner) (statsLinkRow, error) {
		var item statsLinkRow
		if scanErr := scanner.Scan(&item.id, &item.clicks, &item.lastClickedAt); scanErr != nil {
			return statsLinkRow{}, scanErr
		}
		return item, nil
	}, query, args...)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("link stats: %w", err)
	}
	if len(matches) == 0 {
		return 0, 0, nil, link.ErrNotFound
	}
	if domainID == nil && len(matches) > 1 {
		return 0, 0, nil, link.ErrAmbiguousCode
	}
	return matches[0].id, matches[0].clicks, pgdb.NullTimeUTC(matches[0].lastClickedAt), nil
}

func readDailyClicksAndVisitors(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *Stats) error {
	rows, err := tx.QueryContext(ctx, readDailyClicksAndVisitorsSQL, linkID, from, to)
	if err != nil {
		return fmt.Errorf("link stats daily clicks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			day       time.Time
			clicks    int64
			botClicks int64
			visitors  int64
		)
		if err := rows.Scan(&day, &clicks, &botClicks, &visitors); err != nil {
			return fmt.Errorf("link stats daily clicks: %w", err)
		}
		dayUTC := link.DayStart(day)
		stats.Clicks = append(stats.Clicks, DayClicks{
			Day:       dayUTC,
			Clicks:    clicks,
			BotClicks: botClicks,
		})
		stats.RangeClicks += clicks
		stats.RangeBotClicks += botClicks
		if visitors > 0 {
			stats.DailyVisitors = append(stats.DailyVisitors, DayVisitors{
				Day:      dayUTC,
				Visitors: visitors,
			})
			stats.UniqueVisitors += visitors
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("link stats daily clicks: %w", err)
	}
	return nil
}

func readDailyVisitorsFromSummary(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *Stats) error {
	rows, err := tx.QueryContext(ctx, readDailyVisitorsFromSummarySQL, linkID, from, to)
	if err != nil {
		return fmt.Errorf("link stats visitors: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			day      time.Time
			visitors int64
		)
		if err := rows.Scan(&day, &visitors); err != nil {
			return fmt.Errorf("link stats visitors: %w", err)
		}
		stats.DailyVisitors = append(stats.DailyVisitors, DayVisitors{
			Day:      link.DayStart(day),
			Visitors: visitors,
		})
		stats.UniqueVisitors += visitors
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("link stats visitors: %w", err)
	}
	return nil
}

func readHourlyClicks(ctx context.Context, tx *sql.Tx, linkID int64, from, to time.Time, stats *Stats) error {
	rows, err := tx.QueryContext(ctx, readHourlyClicksSQL, linkID, from, to)
	if err != nil {
		return fmt.Errorf("link stats hourly clicks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			hour      time.Time
			clicks    int64
			botClicks int64
		)
		if err := rows.Scan(&hour, &clicks, &botClicks); err != nil {
			return fmt.Errorf("link stats hourly clicks: %w", err)
		}
		stats.HourlyClicks = append(stats.HourlyClicks, HourClicks{
			Hour:      link.HourStart(hour),
			Clicks:    clicks,
			BotClicks: botClicks,
		})
		stats.RangeClicks += clicks
		stats.RangeBotClicks += botClicks
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("link stats hourly clicks: %w", err)
	}
	return nil
}

// readDimensionClicks 单次扫描指定日期范围的全部 6 个维度并按维度分发 Top N / 完整列表。
func readDimensionClicks(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *Stats) error {
	rows, err := tx.QueryContext(ctx, readAllLinkDimensionsSQL, linkID, from, to, 10, 12)
	if err != nil {
		return fmt.Errorf("link stats dimensions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			dim   string
			count DimensionCount
		)
		if err := rows.Scan(&dim, &count.Value, &count.Clicks); err != nil {
			return fmt.Errorf("link stats dimensions: %w", err)
		}
		switch dim {
		case click.DimensionReferrer:
			stats.Referrers = append(stats.Referrers, count)
		case click.DimensionCountry:
			stats.Countries = append(stats.Countries, count)
		case click.DimensionBrowser:
			stats.Browsers = append(stats.Browsers, count)
		case click.DimensionDevice:
			stats.Devices = append(stats.Devices, count)
		case click.DimensionOS:
			stats.OS = append(stats.OS, count)
		case click.DimensionTrigger:
			stats.Triggers = append(stats.Triggers, count)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("link stats dimensions: %w", err)
	}
	return nil
}

// PurgeLinkStatsBatch 按完整主键元组分批清理已删除链接的统计表残留行，并同步扣减租户维度日汇总。
func (s *Store) PurgeLinkStatsBatch(ctx context.Context, linkID int64, limit int) (int64, error) {
	if linkID <= 0 || limit <= 0 {
		return 0, nil
	}
	var deleted int64
	for _, query := range []string{purgeVisitorsDailyBatchSQL, purgeClicksHourlyBatchSQL} {
		remaining := limit - int(deleted)
		if remaining <= 0 {
			return deleted, nil
		}
		res, err := s.db.ExecContext(ctx, query, linkID, remaining)
		if err != nil {
			return deleted, fmt.Errorf("purge link stats: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deleted, fmt.Errorf("purge link stats rows: %w", err)
		}
		deleted += n
	}

	if remaining := limit - int(deleted); remaining > 0 {
		dimDeleted, err := s.purgeDimensionDailyBatch(ctx, linkID, remaining)
		if err != nil {
			return deleted, err
		}
		deleted += dimDeleted
	}

	if remaining := limit - int(deleted); remaining > 0 {
		res, err := s.db.ExecContext(ctx, purgeClicksDailyBatchSQL, linkID, remaining)
		if err != nil {
			return deleted, fmt.Errorf("purge link stats: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deleted, fmt.Errorf("purge link stats rows: %w", err)
		}
		deleted += n
	}
	return deleted, nil
}

func (s *Store) purgeDimensionDailyBatch(ctx context.Context, linkID int64, limit int) (int64, error) {
	var deletedRows int64
	err := pgdb.WithTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, purgeDimensionDailyReturningSQL, linkID, limit)
		if err != nil {
			return fmt.Errorf("purge link stats: %w", err)
		}
		defer func() { _ = rows.Close() }()

		var (
			tenantIDs []int64
			days      []string
			names     []string
			values    []string
			counts    []int64
		)
		for rows.Next() {
			var (
				tid, sumClicks, rowCnt int64
				day, dim, val          string
			)
			if err := rows.Scan(&tid, &day, &dim, &val, &sumClicks, &rowCnt); err != nil {
				return fmt.Errorf("purge link stats scan: %w", err)
			}
			deletedRows += rowCnt
			if tid > 0 && sumClicks > 0 {
				tenantIDs = append(tenantIDs, tid)
				days = append(days, day)
				names = append(names, dim)
				values = append(values, val)
				counts = append(counts, sumClicks)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("purge link stats rows: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("purge link stats close: %w", err)
		}
		if len(tenantIDs) == 0 {
			return nil
		}

		if _, err := tx.ExecContext(ctx, lockTenantDimensionBatchSQL, tenantIDs, days, names, values); err != nil {
			return fmt.Errorf("purge link stats lock tenant dimensions: %w", err)
		}

		if _, err := tx.ExecContext(ctx, deleteZeroedTenantDimensionBatchSQL, tenantIDs, days, names, values, counts); err != nil {
			return fmt.Errorf("purge link stats delete zeroed tenant dimensions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, decrementTenantDimensionBatchSQL, tenantIDs, days, names, values, counts); err != nil {
			return fmt.Errorf("purge link stats decrement tenant dimensions: %w", err)
		}
		return nil
	})
	return deletedRows, err
}

// EnsureStatsPartitions 为点击日统计表与小时统计表预创建从当月起到未来 monthsAhead 个月的月分区。
func (s *Store) EnsureStatsPartitions(ctx context.Context, now time.Time, monthsAhead int) (int, error) {
	dailyCreated, dailyErr := pgtx.EnsureMonthlyPartitions(ctx, s.db, dailyStatsPartitionSpecs, now, monthsAhead)
	if err := ctx.Err(); err != nil {
		return dailyCreated, errors.Join(dailyErr, err)
	}
	hourlyCreated, hourlyErr := pgtx.EnsureMonthlyPartitions(ctx, s.db, hourlyStatsPartitionSpecs, now, monthsAhead)
	return dailyCreated + hourlyCreated, errors.Join(dailyErr, hourlyErr)
}

// DropExpiredStatsPartitions 按天数保留期整月 DROP TABLE 过期日统计分区（link_clicks_daily、link_dimension_daily、link_visitors_daily、tenant_dimension_daily）。
func (s *Store) DropExpiredStatsPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error) {
	return pgtx.DropExpiredMonthlyPartitions(ctx, s.db, dailyStatsPartitionSpecs, now, retentionDays)
}

// DropExpiredHourlyStatsPartitions 按独立保留期整月 DROP TABLE 过期小时统计分区（link_clicks_hourly）。
func (s *Store) DropExpiredHourlyStatsPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error) {
	return pgtx.DropExpiredMonthlyPartitions(ctx, s.db, hourlyStatsPartitionSpecs, now, retentionDays)
}
