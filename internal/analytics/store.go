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
	readFixedDimensionsSQL = `SELECT dimension, value, sum(clicks)
FROM link_dimension_daily
WHERE link_id = $1
  AND day BETWEEN $2::date AND $3::date
  AND dimension IN ($4, $5, $6)
GROUP BY dimension, value
ORDER BY dimension, sum(clicks) DESC, value`

	/*
		按完整主键元组分批删除统计行，严禁使用 ctid：
		四张统计表均为范围分区表，ctid 跨分区不唯一。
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

	purgeDimensionDailyBatchSQL = `DELETE FROM link_dimension_daily
WHERE (link_id, day, dimension, value) IN (
    SELECT link_id, day, dimension, value
    FROM link_dimension_daily
    WHERE link_id = $1
    LIMIT $2
)`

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
再读趋势表、维度表和访客表，同一批点击的各维度在响应里是同一个快照。
在 granularity=hour 时，趋势序列按精确小时区间读取 link_clicks_hourly，
维度和访客仍按覆盖的 UTC 自然日区间读取。
链接按 code + tenant_id 查，过期链接可以看，已删除或其他租户的链接返回 link.ErrNotFound。
*/
func (s *Store) Stats(ctx context.Context, tenantID int64, code string, opts StatsOptions) (*Stats, error) {
	if tenantID <= 0 {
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
		var (
			linkID        int64
			lastClickedAt sql.NullTime
		)
		err := tx.QueryRowContext(ctx,
			`SELECT id, clicks, last_clicked_at FROM links WHERE code = $1 AND tenant_id = $2 AND deleted_at IS NULL`,
			code, tenantID).Scan(&linkID, &stats.TotalClicks, &lastClickedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return link.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("link stats: %w", err)
		}
		stats.LastClickedAt = pgdb.NullTimeUTC(lastClickedAt)

		fromDay, toDay := link.DayKey(from), link.DayKey(to)
		switch granularity {
		case StatsGranularityHour:
			if err := readHourlyClicks(ctx, tx, linkID, from, to, stats); err != nil {
				return err
			}
		case StatsGranularityDay:
			if err := readDailyClicks(ctx, tx, linkID, fromDay, toDay, stats); err != nil {
				return err
			}
		}
		if err := readDimensionClicks(ctx, tx, linkID, fromDay, toDay, stats); err != nil {
			return err
		}
		return readDailyVisitors(ctx, tx, linkID, fromDay, toDay, stats)
	})
	if err != nil {
		return nil, err
	}
	return stats, nil
}

func readDailyClicks(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *Stats) error {
	rows, err := tx.QueryContext(ctx, `
SELECT day, clicks, bot_clicks
FROM link_clicks_daily
WHERE link_id = $1 AND day BETWEEN $2::date AND $3::date
ORDER BY day`, linkID, from, to)
	if err != nil {
		return fmt.Errorf("link stats daily clicks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			day       time.Time
			clicks    int64
			botClicks int64
		)
		if err := rows.Scan(&day, &clicks, &botClicks); err != nil {
			return fmt.Errorf("link stats daily clicks: %w", err)
		}
		stats.Clicks = append(stats.Clicks, DayClicks{
			Day:       link.DayStart(day),
			Clicks:    clicks,
			BotClicks: botClicks,
		})
		stats.RangeClicks += clicks
		stats.RangeBotClicks += botClicks
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("link stats daily clicks: %w", err)
	}
	return nil
}

func readHourlyClicks(ctx context.Context, tx *sql.Tx, linkID int64, from, to time.Time, stats *Stats) error {
	rows, err := tx.QueryContext(ctx, `
SELECT hour, clicks, bot_clicks
FROM link_clicks_hourly
WHERE link_id = $1 AND hour >= $2 AND hour <= $3
ORDER BY hour`, linkID, from, to)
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

/*
readDimensionClicks 分两类读取：
高基数或长尾维度（referrer、country、browser）分别按 Top N 截断；
固定小集合维度（device、os、trigger）合并为一次查询取全部，减少 DB 往返。
点击数相同时按取值升序，保证结果稳定。
*/
func readDimensionClicks(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *Stats) error {
	var err error
	if stats.Referrers, err = readDimension(ctx, tx, linkID, from, to, click.DimensionReferrer, 10); err != nil {
		return err
	}
	if stats.Countries, err = readDimension(ctx, tx, linkID, from, to, click.DimensionCountry, 10); err != nil {
		return err
	}
	if stats.Browsers, err = readDimension(ctx, tx, linkID, from, to, click.DimensionBrowser, 12); err != nil {
		return err
	}
	return readFixedDimensions(ctx, tx, linkID, from, to, stats)
}

func readFixedDimensions(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *Stats) error {
	rows, err := tx.QueryContext(ctx, readFixedDimensionsSQL, linkID, from, to,
		click.DimensionDevice, click.DimensionOS, click.DimensionTrigger)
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

// readDimension 按维度汇总日期范围内的点击数；limit <= 0 表示不限制。
func readDimension(ctx context.Context, tx *sql.Tx, linkID int64, from, to, dimension string, limit int) ([]DimensionCount, error) {
	query := `
SELECT value, sum(clicks)
FROM link_dimension_daily
WHERE link_id = $1 AND day BETWEEN $2::date AND $3::date AND dimension = $4
GROUP BY value
ORDER BY sum(clicks) DESC, value`
	args := []any{linkID, from, to, dimension}
	if limit > 0 {
		query += ` LIMIT $5`
		args = append(args, limit)
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("link stats %s: %w", dimension, err)
	}
	defer func() { _ = rows.Close() }()

	var result []DimensionCount
	for rows.Next() {
		var count DimensionCount
		if err := rows.Scan(&count.Value, &count.Clicks); err != nil {
			return nil, fmt.Errorf("link stats %s: %w", dimension, err)
		}
		result = append(result, count)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("link stats %s: %w", dimension, err)
	}
	return result, nil
}

func readDailyVisitors(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *Stats) error {
	rows, err := tx.QueryContext(ctx, `
SELECT day, count(*)
FROM link_visitors_daily
WHERE link_id = $1 AND day BETWEEN $2::date AND $3::date
GROUP BY day
ORDER BY day`, linkID, from, to)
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
		stats.DailyVisitors = append(stats.DailyVisitors, DayVisitors{Day: link.DayStart(day), Visitors: visitors})
		stats.UniqueVisitors += visitors
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("link stats visitors: %w", err)
	}
	return nil
}

// PurgeLinkStatsBatch 按完整主键元组分批清理已删除链接的四张统计表（日表与小时表）残留行。
func (s *Store) PurgeLinkStatsBatch(ctx context.Context, linkID int64, limit int) (int64, error) {
	if linkID <= 0 || limit <= 0 {
		return 0, nil
	}
	var deleted int64
	for _, query := range []string{purgeClicksDailyBatchSQL, purgeClicksHourlyBatchSQL, purgeDimensionDailyBatchSQL, purgeVisitorsDailyBatchSQL} {
		remaining := limit - int(deleted)
		if remaining <= 0 {
			break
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
	return deleted, nil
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

// DropExpiredStatsPartitions 按天数保留期整月 DROP TABLE 过期日统计分区（link_clicks_daily、link_dimension_daily、link_visitors_daily）。
func (s *Store) DropExpiredStatsPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error) {
	return pgtx.DropExpiredMonthlyPartitions(ctx, s.db, dailyStatsPartitionSpecs, now, retentionDays)
}

// DropExpiredHourlyStatsPartitions 按独立保留期整月 DROP TABLE 过期小时统计分区（link_clicks_hourly）。
func (s *Store) DropExpiredHourlyStatsPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error) {
	return pgtx.DropExpiredMonthlyPartitions(ctx, s.db, hourlyStatsPartitionSpecs, now, retentionDays)
}
