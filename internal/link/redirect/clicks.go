package redirect

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"time"
	"unicode/utf8"

	"ori/internal/analytics/click"
	"ori/internal/link"
)

/*
点击写入的日/小时聚合语句。

先在 Go 里按主键去重聚合，同一批里同一条链接、同一时间桶、同一个维度只出现一行；
unnest 的多个数组按下标配对，长度必须一致。
JOIN links 同时做两件事：只给仍然存在的链接写统计，并填 link_clicks_daily.tenant_id。
ON CONFLICT 把新点击数加到已有行上，而不是覆盖。
*/
const (
	recordClicksDailySQL = `INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks, bot_clicks)
SELECT l.tenant_id, d.link_id, d.day::date, d.clicks, d.bot_clicks
FROM unnest($1::bigint[], $2::text[], $3::bigint[], $4::bigint[])
    AS d(link_id, day, clicks, bot_clicks)
JOIN links l ON l.id = d.link_id AND l.deleted_at IS NULL
ON CONFLICT (link_id, day) DO UPDATE
SET clicks = link_clicks_daily.clicks + EXCLUDED.clicks,
    bot_clicks = link_clicks_daily.bot_clicks + EXCLUDED.bot_clicks`

	recordClicksHourlySQL = `INSERT INTO link_clicks_hourly (link_id, hour, clicks, bot_clicks)
SELECT h.link_id, h.hour, h.clicks, h.bot_clicks
FROM unnest($1::bigint[], $2::timestamptz[], $3::bigint[], $4::bigint[])
    AS h(link_id, hour, clicks, bot_clicks)
JOIN links l ON l.id = h.link_id AND l.deleted_at IS NULL
ON CONFLICT (link_id, hour) DO UPDATE
SET clicks = link_clicks_hourly.clicks + EXCLUDED.clicks,
    bot_clicks = link_clicks_hourly.bot_clicks + EXCLUDED.bot_clicks`

	recordClicksDimensionSQL = `INSERT INTO link_dimension_daily (link_id, day, dimension, value, clicks)
SELECT d.link_id, d.day::date, d.dimension, d.value, d.clicks
FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[], $5::bigint[])
    AS d(link_id, day, dimension, value, clicks)
JOIN links l ON l.id = d.link_id AND l.deleted_at IS NULL
ON CONFLICT (link_id, day, dimension, value) DO UPDATE
SET clicks = link_dimension_daily.clicks + EXCLUDED.clicks`

	/*
		访客哈希用十六进制字符串传入，在 SQL 里 decode 成 bytea。
		ON CONFLICT DO NOTHING RETURNING 仅返回本次真正新写入的 (link_id, day)，
		同语句累加到 link_clicks_daily.unique_visitors 并把每个 link_id 的增量回传给 addLinkClicks 原子写入 links.unique_visitors。
	*/
	recordClicksVisitorsSQL = `WITH ins AS (
    INSERT INTO link_visitors_daily (link_id, day, visitor_hash)
    SELECT v.link_id, v.day::date, decode(v.hash, 'hex')
    FROM unnest($1::bigint[], $2::text[], $3::text[]) AS v(link_id, day, hash)
    JOIN links l ON l.id = v.link_id AND l.deleted_at IS NULL
    ON CONFLICT DO NOTHING
    RETURNING link_id, day
),
daily_uv AS (
    SELECT link_id, day, count(*)::bigint AS uv
    FROM ins
    GROUP BY link_id, day
),
upd_daily AS (
    UPDATE link_clicks_daily d
    SET unique_visitors = d.unique_visitors + u.uv
    FROM daily_uv u
    WHERE d.link_id = u.link_id
      AND d.day = u.day
    RETURNING u.link_id, u.uv
)
SELECT link_id, sum(uv)::bigint
FROM upd_daily
GROUP BY link_id`

	// 同一行在 data 里只出现一次，调用方已经按 id 加总。
	addClicksSQL = `UPDATE links AS l
SET clicks = l.clicks + data.n,
    unique_visitors = l.unique_visitors + data.uv,
    last_clicked_at = GREATEST(l.last_clicked_at, data.last_at)
FROM unnest($1::bigint[], $2::bigint[], $3::bigint[], $4::timestamptz[]) AS data(id, n, uv, last_at)
WHERE l.id = data.id AND l.deleted_at IS NULL`
)

// maxDimensionValueBytes 与迁移里的 link_dimension_daily CHECK 约束保持一致。
const maxDimensionValueBytes = 255

type clickDayKey struct {
	linkID int64
	day    string
}

type clickHourKey struct {
	linkID int64
	hour   time.Time
}

type clickCountPair struct {
	clicks    int64
	botClicks int64
}

type clickDimensionKey struct {
	linkID    int64
	day       string
	dimension string
	value     string
}

type clickVisitorKey struct {
	linkID int64
	day    string
	hash   string
}

type linkTotalUpdate struct {
	clicks int64
	lastAt time.Time
}

/*
RecordClicks 把一个点击批次写进四张统计表（日点击、小时点击、维度、访客）和 links.clicks/last_clicked_at，
全部在同一个事务里。任何一步失败都回滚，这批点击整体丢掉，与异步点击尽力写入的失败语义一致。

先按 id 升序锁 links，再写四张统计表，避免多写入者并发锁序交叉，同时确保已删除链接直接跳过。
*/
func (s *Store) RecordClicks(ctx context.Context, clicks []click.Click) error {
	if len(clicks) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record clicks: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		return fmt.Errorf("record clicks: db now: %w", err)
	}
	daily, hourly, dimensions, visitors, totals := aggregateClicks(clicks, dbNow.UTC())
	if len(daily) == 0 {
		return nil
	}

	if err := lockLinks(ctx, tx, totals); err != nil {
		return err
	}
	if err := insertDailyClicks(ctx, tx, daily); err != nil {
		return err
	}
	if err := insertHourlyClicks(ctx, tx, hourly); err != nil {
		return err
	}
	if err := insertDimensionClicks(ctx, tx, dimensions); err != nil {
		return err
	}
	newUV, err := insertVisitorClicks(ctx, tx, visitors)
	if err != nil {
		return err
	}
	if err := addLinkClicks(ctx, tx, totals, newUV); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record clicks: %w", err)
	}
	return nil
}

// aggregateClicks 在 Go 里按键去重聚合；Bot 只记总点击/bot_clicks 与 device=bot，不污染访客和人类分析维度。
func aggregateClicks(clicks []click.Click, dbNow time.Time) (
	daily map[clickDayKey]clickCountPair,
	hourly map[clickHourKey]clickCountPair,
	dimensions map[clickDimensionKey]int64,
	visitors map[clickVisitorKey]struct{},
	totals map[int64]linkTotalUpdate,
) {
	daily = make(map[clickDayKey]clickCountPair)
	hourly = make(map[clickHourKey]clickCountPair)
	dimensions = make(map[clickDimensionKey]int64)
	visitors = make(map[clickVisitorKey]struct{})
	totals = make(map[int64]linkTotalUpdate)

	nowUTC := dbNow.UTC()
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}
	maxFutureAt := nowUTC.Add(5 * time.Minute)

	for _, c := range clicks {
		if c.LinkID <= 0 {
			continue
		}
		at := c.At.UTC()
		if at.IsZero() {
			// Recorder 会补时间；直接调用存储的测试也兜底一次，避免落到公元 1 年。
			at = nowUTC
		} else if at.After(maxFutureAt) {
			// 仅收敛远超时钟容差（5m）的未来时间戳，避免写进 *_default 分区且避免 unnest 主键重复。
			at = nowUTC
		}
		day := link.DayKey(at)
		hour := link.HourStart(at)

		dayKey := clickDayKey{linkID: c.LinkID, day: day}
		dp := daily[dayKey]
		dp.clicks++
		if c.IsBot {
			dp.botClicks++
		}
		daily[dayKey] = dp

		hourKey := clickHourKey{linkID: c.LinkID, hour: hour}
		hp := hourly[hourKey]
		hp.clicks++
		if c.IsBot {
			hp.botClicks++
		}
		hourly[hourKey] = hp

		tot := totals[c.LinkID]
		tot.clicks++
		if at.After(tot.lastAt) {
			tot.lastAt = at
		}
		totals[c.LinkID] = tot

		if c.IsBot {
			dimensions[clickDimensionKey{
				linkID: c.LinkID, day: day, dimension: click.DimensionDevice, value: click.DeviceBot,
			}]++
			continue
		}

		for _, dim := range [...]struct{ name, value string }{
			{click.DimensionReferrer, c.Referrer},
			{click.DimensionDevice, c.Device},
			{click.DimensionCountry, c.Country},
			{click.DimensionOS, c.OS},
			{click.DimensionBrowser, c.Browser},
			{click.DimensionTrigger, c.Trigger},
		} {
			if !validDimensionValue(dim.value) {
				continue
			}
			dimensions[clickDimensionKey{
				linkID: c.LinkID, day: day, dimension: dim.name, value: dim.value,
			}]++
		}

		if len(c.VisitorHash) == click.VisitorHashBytes {
			visitors[clickVisitorKey{
				linkID: c.LinkID, day: day, hash: hex.EncodeToString(c.VisitorHash),
			}] = struct{}{}
		}
	}
	return daily, hourly, dimensions, visitors, totals
}

// validDimensionValue 挡住空值和超长值；CHECK 约束要求 1 到 maxDimensionValueBytes 字节。
func validDimensionValue(v string) bool {
	return v != "" && len(v) <= maxDimensionValueBytes && utf8.ValidString(v)
}

func lockLinks(ctx context.Context, tx *sql.Tx, totals map[int64]linkTotalUpdate) error {
	ids := slices.Collect(maps.Keys(totals))
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM links WHERE id = ANY($1::bigint[]) AND deleted_at IS NULL ORDER BY id FOR UPDATE`, ids)
	if err != nil {
		return fmt.Errorf("lock links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("lock links: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("lock links: %w", err)
	}
	return nil
}

func insertDailyClicks(ctx context.Context, tx *sql.Tx, daily map[clickDayKey]clickCountPair) error {
	ids := make([]int64, 0, len(daily))
	days := make([]string, 0, len(daily))
	counts := make([]int64, 0, len(daily))
	botCounts := make([]int64, 0, len(daily))
	for key, pair := range daily {
		ids = append(ids, key.linkID)
		days = append(days, key.day)
		counts = append(counts, pair.clicks)
		botCounts = append(botCounts, pair.botClicks)
	}
	if _, err := tx.ExecContext(ctx, recordClicksDailySQL, ids, days, counts, botCounts); err != nil {
		return fmt.Errorf("record clicks daily: %w", err)
	}
	return nil
}

func insertHourlyClicks(ctx context.Context, tx *sql.Tx, hourly map[clickHourKey]clickCountPair) error {
	if len(hourly) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(hourly))
	hours := make([]time.Time, 0, len(hourly))
	counts := make([]int64, 0, len(hourly))
	botCounts := make([]int64, 0, len(hourly))
	for key, pair := range hourly {
		ids = append(ids, key.linkID)
		hours = append(hours, key.hour)
		counts = append(counts, pair.clicks)
		botCounts = append(botCounts, pair.botClicks)
	}
	if _, err := tx.ExecContext(ctx, recordClicksHourlySQL, ids, hours, counts, botCounts); err != nil {
		return fmt.Errorf("record clicks hourly: %w", err)
	}
	return nil
}

func insertDimensionClicks(ctx context.Context, tx *sql.Tx, dimensions map[clickDimensionKey]int64) error {
	if len(dimensions) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(dimensions))
	days := make([]string, 0, len(dimensions))
	names := make([]string, 0, len(dimensions))
	values := make([]string, 0, len(dimensions))
	counts := make([]int64, 0, len(dimensions))
	for key, n := range dimensions {
		ids = append(ids, key.linkID)
		days = append(days, key.day)
		names = append(names, key.dimension)
		values = append(values, key.value)
		counts = append(counts, n)
	}
	if _, err := tx.ExecContext(ctx, recordClicksDimensionSQL, ids, days, names, values, counts); err != nil {
		return fmt.Errorf("record dimension clicks: %w", err)
	}
	return nil
}

func insertVisitorClicks(ctx context.Context, tx *sql.Tx, visitors map[clickVisitorKey]struct{}) (map[int64]int64, error) {
	if len(visitors) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(visitors))
	days := make([]string, 0, len(visitors))
	hashes := make([]string, 0, len(visitors))
	for key := range visitors {
		ids = append(ids, key.linkID)
		days = append(days, key.day)
		hashes = append(hashes, key.hash)
	}
	rows, err := tx.QueryContext(ctx, recordClicksVisitorsSQL, ids, days, hashes)
	if err != nil {
		return nil, fmt.Errorf("record visitor clicks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	newUV := make(map[int64]int64)
	for rows.Next() {
		var linkID, uv int64
		if err := rows.Scan(&linkID, &uv); err != nil {
			return nil, fmt.Errorf("record visitor clicks: %w", err)
		}
		if uv > 0 {
			newUV[linkID] = uv
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("record visitor clicks: %w", err)
	}
	return newUV, nil
}

func addLinkClicks(ctx context.Context, tx *sql.Tx, totals map[int64]linkTotalUpdate, newUV map[int64]int64) error {
	ids := make([]int64, 0, len(totals))
	counts := make([]int64, 0, len(totals))
	uvCounts := make([]int64, 0, len(totals))
	lastAts := make([]time.Time, 0, len(totals))
	for id, tot := range totals {
		ids = append(ids, id)
		counts = append(counts, tot.clicks)
		uvCounts = append(uvCounts, newUV[id])
		lastAts = append(lastAts, tot.lastAt)
	}
	if _, err := tx.ExecContext(ctx, addClicksSQL, ids, counts, uvCounts, lastAts); err != nil {
		return fmt.Errorf("add clicks: %w", err)
	}
	return nil
}
