package redirect

import (
	"cmp"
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
点击写入的日/小时/维度/访客聚合语句。

调用方先在 Go 里按主键去重聚合，并在事务开头通过 lockLinks 按 id 升序锁定未软删的 links 行、
拿到活跃 link_id -> tenant_id 映射（已删除或不存在的短链直接跳过，无需子表写入再重复 JOIN links）。
ON CONFLICT 把新点击数累加到已有行上；tenant_dimension_daily 按主键严格升序排在事务末尾写入，
把跨短链同租户行锁持有时间压缩到提交前亚毫秒窗口，消除多分片与多副本死锁。
*/
const (
	recordClicksDailySQL = `INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks, bot_clicks)
SELECT d.tenant_id, d.link_id, d.day::date, d.clicks, d.bot_clicks
FROM unnest($1::bigint[], $2::bigint[], $3::text[], $4::bigint[], $5::bigint[])
    AS d(tenant_id, link_id, day, clicks, bot_clicks)
ON CONFLICT (link_id, day) DO UPDATE
SET clicks = link_clicks_daily.clicks + EXCLUDED.clicks,
    bot_clicks = link_clicks_daily.bot_clicks + EXCLUDED.bot_clicks`

	recordClicksHourlySQL = `INSERT INTO link_clicks_hourly (link_id, hour, clicks, bot_clicks)
SELECT h.link_id, h.hour, h.clicks, h.bot_clicks
FROM unnest($1::bigint[], $2::timestamptz[], $3::bigint[], $4::bigint[])
    AS h(link_id, hour, clicks, bot_clicks)
ON CONFLICT (link_id, hour) DO UPDATE
SET clicks = link_clicks_hourly.clicks + EXCLUDED.clicks,
    bot_clicks = link_clicks_hourly.bot_clicks + EXCLUDED.bot_clicks`

	recordClicksDimensionSQL = `INSERT INTO link_dimension_daily (link_id, day, dimension, value, clicks)
SELECT d.link_id, d.day::date, d.dimension, d.value, d.clicks
FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[], $5::bigint[])
    AS d(link_id, day, dimension, value, clicks)
ON CONFLICT (link_id, day, dimension, value) DO UPDATE
SET clicks = link_dimension_daily.clicks + EXCLUDED.clicks`

	// 在 SQL 侧按数据库默认排序规则对完整主键排序，确保与 analytics.lockTenantDimensionBatchSQL 的锁序在任意 collation 下严格一致。
	recordTenantDimensionSQL = `INSERT INTO tenant_dimension_daily (tenant_id, day, dimension, value, clicks)
SELECT d.tenant_id, d.day::date, d.dimension, d.value, d.clicks
FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[], $5::bigint[])
    AS d(tenant_id, day, dimension, value, clicks)
ORDER BY 1 ASC, 2 ASC, 3 ASC, 4 ASC
ON CONFLICT (tenant_id, day, dimension, value) DO UPDATE
SET clicks = tenant_dimension_daily.clicks + EXCLUDED.clicks`

	/*
		访客哈希用十六进制字符串传入，在 SQL 里 decode 成 bytea。
		ON CONFLICT DO NOTHING RETURNING 仅返回本次真正新写入的 (link_id, day)，
		同语句累加到 link_clicks_daily.unique_visitors 并把每个 link_id 的增量回传给 addLinkClicks 原子写入 links.unique_visitors。
	*/
	recordClicksVisitorsSQL = `WITH ins AS (
    INSERT INTO link_visitors_daily (link_id, day, visitor_hash)
    SELECT v.link_id, v.day::date, decode(v.hash, 'hex')
    FROM unnest($1::bigint[], $2::text[], $3::text[]) AS v(link_id, day, hash)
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

// maxDimensionValueBytes 与迁移里的 link_dimension_daily / tenant_dimension_daily CHECK 约束保持一致。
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

type tenantDimensionKey struct {
	tenantID  int64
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
RecordClicks 把一个点击批次写进五张统计表（日点击、小时点击、单链维度、访客、租户维度）和 links.clicks/unique_visitors/last_clicked_at，
全部在同一个事务里。任何一步失败都回滚，这批点击整体丢掉，与异步点击尽力写入的失败语义一致。

先按 id 升序锁 links 拿到活跃短链所属 tenant_id，再写单链统计表与主表，最后按严格主键升序写 tenant_dimension_daily，
避免多写入者并发锁序交叉，同时确保已删除链接直接跳过。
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

	if s.asyncCommit {
		if _, err := tx.ExecContext(ctx, `SET LOCAL synchronous_commit = off`); err != nil {
			return fmt.Errorf("record clicks: set async commit: %w", err)
		}
	}

	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		return fmt.Errorf("record clicks: db now: %w", err)
	}
	daily, hourly, dimensions, visitors, totals := aggregateClicks(clicks, dbNow.UTC())
	if len(daily) == 0 {
		return nil
	}

	tenantByLink, err := lockLinks(ctx, tx, totals)
	if err != nil {
		return err
	}
	if len(tenantByLink) == 0 {
		return nil
	}

	if err := insertDailyClicks(ctx, tx, daily, tenantByLink); err != nil {
		return err
	}
	if err := insertHourlyClicks(ctx, tx, hourly, tenantByLink); err != nil {
		return err
	}
	if err := insertDimensionClicks(ctx, tx, dimensions, tenantByLink); err != nil {
		return err
	}
	newUV, err := insertVisitorClicks(ctx, tx, visitors, tenantByLink)
	if err != nil {
		return err
	}
	if err := addLinkClicks(ctx, tx, totals, newUV, tenantByLink); err != nil {
		return err
	}
	if err := insertTenantDimensionClicks(ctx, tx, dimensions, tenantByLink); err != nil {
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

func lockLinks(ctx context.Context, tx *sql.Tx, totals map[int64]linkTotalUpdate) (map[int64]int64, error) {
	ids := slices.Collect(maps.Keys(totals))
	rows, err := tx.QueryContext(ctx,
		`SELECT id, tenant_id FROM links WHERE id = ANY($1::bigint[]) AND deleted_at IS NULL ORDER BY id FOR UPDATE`, ids)
	if err != nil {
		return nil, fmt.Errorf("lock links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	tenantByLink := make(map[int64]int64, len(ids))
	for rows.Next() {
		var id, tenantID int64
		if err := rows.Scan(&id, &tenantID); err != nil {
			return nil, fmt.Errorf("lock links: %w", err)
		}
		tenantByLink[id] = tenantID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lock links: %w", err)
	}
	return tenantByLink, nil
}

func insertDailyClicks(ctx context.Context, tx *sql.Tx, daily map[clickDayKey]clickCountPair, tenantByLink map[int64]int64) error {
	tenantIDs := make([]int64, 0, len(daily))
	ids := make([]int64, 0, len(daily))
	days := make([]string, 0, len(daily))
	counts := make([]int64, 0, len(daily))
	botCounts := make([]int64, 0, len(daily))
	for key, pair := range daily {
		tenantID, ok := tenantByLink[key.linkID]
		if !ok {
			continue
		}
		tenantIDs = append(tenantIDs, tenantID)
		ids = append(ids, key.linkID)
		days = append(days, key.day)
		counts = append(counts, pair.clicks)
		botCounts = append(botCounts, pair.botClicks)
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, recordClicksDailySQL, tenantIDs, ids, days, counts, botCounts); err != nil {
		return fmt.Errorf("record clicks daily: %w", err)
	}
	return nil
}

func insertHourlyClicks(ctx context.Context, tx *sql.Tx, hourly map[clickHourKey]clickCountPair, tenantByLink map[int64]int64) error {
	if len(hourly) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(hourly))
	hours := make([]time.Time, 0, len(hourly))
	counts := make([]int64, 0, len(hourly))
	botCounts := make([]int64, 0, len(hourly))
	for key, pair := range hourly {
		if _, ok := tenantByLink[key.linkID]; !ok {
			continue
		}
		ids = append(ids, key.linkID)
		hours = append(hours, key.hour)
		counts = append(counts, pair.clicks)
		botCounts = append(botCounts, pair.botClicks)
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, recordClicksHourlySQL, ids, hours, counts, botCounts); err != nil {
		return fmt.Errorf("record clicks hourly: %w", err)
	}
	return nil
}

func insertDimensionClicks(ctx context.Context, tx *sql.Tx, dimensions map[clickDimensionKey]int64, tenantByLink map[int64]int64) error {
	if len(dimensions) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(dimensions))
	days := make([]string, 0, len(dimensions))
	names := make([]string, 0, len(dimensions))
	values := make([]string, 0, len(dimensions))
	counts := make([]int64, 0, len(dimensions))
	for key, n := range dimensions {
		if _, ok := tenantByLink[key.linkID]; !ok {
			continue
		}
		ids = append(ids, key.linkID)
		days = append(days, key.day)
		names = append(names, key.dimension)
		values = append(values, key.value)
		counts = append(counts, n)
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, recordClicksDimensionSQL, ids, days, names, values, counts); err != nil {
		return fmt.Errorf("record dimension clicks: %w", err)
	}
	return nil
}

func insertTenantDimensionClicks(ctx context.Context, tx *sql.Tx, dimensions map[clickDimensionKey]int64, tenantByLink map[int64]int64) error {
	if len(dimensions) == 0 {
		return nil
	}
	byTenant := make(map[tenantDimensionKey]int64)
	for key, n := range dimensions {
		tenantID, ok := tenantByLink[key.linkID]
		if !ok {
			continue
		}
		byTenant[tenantDimensionKey{
			tenantID:  tenantID,
			day:       key.day,
			dimension: key.dimension,
			value:     key.value,
		}] += n
	}
	if len(byTenant) == 0 {
		return nil
	}

	keys := slices.Collect(maps.Keys(byTenant))
	slices.SortFunc(keys, func(a, b tenantDimensionKey) int {
		if c := cmp.Compare(a.tenantID, b.tenantID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.day, b.day); c != 0 {
			return c
		}
		if c := cmp.Compare(a.dimension, b.dimension); c != 0 {
			return c
		}
		return cmp.Compare(a.value, b.value)
	})

	tenantIDs := make([]int64, len(keys))
	days := make([]string, len(keys))
	names := make([]string, len(keys))
	values := make([]string, len(keys))
	counts := make([]int64, len(keys))
	for i, k := range keys {
		tenantIDs[i] = k.tenantID
		days[i] = k.day
		names[i] = k.dimension
		values[i] = k.value
		counts[i] = byTenant[k]
	}
	if _, err := tx.ExecContext(ctx, recordTenantDimensionSQL, tenantIDs, days, names, values, counts); err != nil {
		return fmt.Errorf("record tenant dimension clicks: %w", err)
	}
	return nil
}

func insertVisitorClicks(ctx context.Context, tx *sql.Tx, visitors map[clickVisitorKey]struct{}, tenantByLink map[int64]int64) (map[int64]int64, error) {
	if len(visitors) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(visitors))
	days := make([]string, 0, len(visitors))
	hashes := make([]string, 0, len(visitors))
	for key := range visitors {
		if _, ok := tenantByLink[key.linkID]; !ok {
			continue
		}
		ids = append(ids, key.linkID)
		days = append(days, key.day)
		hashes = append(hashes, key.hash)
	}
	if len(ids) == 0 {
		return nil, nil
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

func addLinkClicks(ctx context.Context, tx *sql.Tx, totals map[int64]linkTotalUpdate, newUV map[int64]int64, tenantByLink map[int64]int64) error {
	ids := make([]int64, 0, len(tenantByLink))
	counts := make([]int64, 0, len(tenantByLink))
	uvCounts := make([]int64, 0, len(tenantByLink))
	lastAts := make([]time.Time, 0, len(tenantByLink))
	for id, tot := range totals {
		if _, ok := tenantByLink[id]; !ok {
			continue
		}
		ids = append(ids, id)
		counts = append(counts, tot.clicks)
		uvCounts = append(uvCounts, newUV[id])
		lastAts = append(lastAts, tot.lastAt)
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, addClicksSQL, ids, counts, uvCounts, lastAts); err != nil {
		return fmt.Errorf("add clicks: %w", err)
	}
	return nil
}
