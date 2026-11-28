package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"shortlink/internal/link"
	"shortlink/internal/pgredirect"
)

const readFixedDimensionsSQL = `SELECT dimension, value, sum(clicks)
FROM link_dimension_daily
WHERE link_id = $1
  AND day BETWEEN $2::date AND $3::date
  AND dimension IN ($4, $5, $6)
GROUP BY dimension, value
ORDER BY dimension, sum(clicks) DESC, value`

/*
Stats 读取一条链接的日/小时趋势、Bot 计数、维度分布和每日访客。

整个查询在一个只读的 REPEATABLE READ 事务里：先确认链接存在并取终身累计与最后点击时间，
再读趋势表、维度表和访客表，同一批点击的各维度在响应里是同一个快照。
在 granularity=hour 时，趋势序列按精确小时区间读取 link_clicks_hourly，
维度和访客仍按覆盖的 UTC 自然日区间读取（ADR 0038）。
链接按 code + tenant_id 查，过期链接可以看，已删除或其他租户的链接返回 ErrNotFound。
*/
func (s *Store) Stats(ctx context.Context, tenantID int64, code string, opts link.StatsOptions) (*link.Stats, error) {
	if tenantID <= 0 {
		return nil, link.ErrNotFound
	}
	granularity := opts.Granularity
	if granularity == "" {
		granularity = link.StatsGranularityDay
	}
	var from, to time.Time
	switch granularity {
	case link.StatsGranularityDay:
		from = link.DayStart(opts.From)
		to = link.DayStart(opts.To)
	case link.StatsGranularityHour:
		from = link.HourStart(opts.From)
		to = link.HourStart(opts.To)
	default:
		return nil, fmt.Errorf("link stats: unknown granularity %q", granularity)
	}

	stats := &link.Stats{
		Code:        code,
		Granularity: granularity,
		From:        from,
		To:          to,
	}
	err := s.withTenantTx(ctx, tenantID, &sql.TxOptions{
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
		stats.LastClickedAt = nullTimeUTC(lastClickedAt)

		fromDay, toDay := link.DayKey(from), link.DayKey(to)
		switch granularity {
		case link.StatsGranularityHour:
			if err := readHourlyClicks(ctx, tx, linkID, from, to, stats); err != nil {
				return err
			}
		case link.StatsGranularityDay:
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

func readDailyClicks(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *link.Stats) error {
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
		stats.Clicks = append(stats.Clicks, link.DayClicks{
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

func readHourlyClicks(ctx context.Context, tx *sql.Tx, linkID int64, from, to time.Time, stats *link.Stats) error {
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
		stats.HourlyClicks = append(stats.HourlyClicks, link.HourClicks{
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
固定小集合维度（device、os、trigger）合并为一次查询取全部，减少 DB 往返（ADR 0022、ADR 0038）。
点击数相同时按取值升序，保证结果稳定。
*/
func readDimensionClicks(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *link.Stats) error {
	var err error
	if stats.Referrers, err = readDimension(ctx, tx, linkID, from, to, pgredirect.DimensionReferrer, 10); err != nil {
		return err
	}
	if stats.Countries, err = readDimension(ctx, tx, linkID, from, to, pgredirect.DimensionCountry, 10); err != nil {
		return err
	}
	if stats.Browsers, err = readDimension(ctx, tx, linkID, from, to, pgredirect.DimensionBrowser, 12); err != nil {
		return err
	}
	return readFixedDimensions(ctx, tx, linkID, from, to, stats)
}

func readFixedDimensions(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *link.Stats) error {
	rows, err := tx.QueryContext(ctx, readFixedDimensionsSQL, linkID, from, to,
		pgredirect.DimensionDevice, pgredirect.DimensionOS, pgredirect.DimensionTrigger)
	if err != nil {
		return fmt.Errorf("link stats dimensions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			dim   string
			count link.DimensionCount
		)
		if err := rows.Scan(&dim, &count.Value, &count.Clicks); err != nil {
			return fmt.Errorf("link stats dimensions: %w", err)
		}
		switch dim {
		case pgredirect.DimensionDevice:
			stats.Devices = append(stats.Devices, count)
		case pgredirect.DimensionOS:
			stats.OS = append(stats.OS, count)
		case pgredirect.DimensionTrigger:
			stats.Triggers = append(stats.Triggers, count)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("link stats dimensions: %w", err)
	}
	return nil
}

// readDimension 按维度汇总日期范围内的点击数；limit <= 0 表示不限制。
func readDimension(ctx context.Context, tx *sql.Tx, linkID int64, from, to, dimension string, limit int) ([]link.DimensionCount, error) {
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

	var result []link.DimensionCount
	for rows.Next() {
		var count link.DimensionCount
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

func readDailyVisitors(ctx context.Context, tx *sql.Tx, linkID int64, from, to string, stats *link.Stats) error {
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
		stats.DailyVisitors = append(stats.DailyVisitors, link.DayVisitors{Day: link.DayStart(day), Visitors: visitors})
		stats.UniqueVisitors += visitors
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("link stats visitors: %w", err)
	}
	return nil
}
