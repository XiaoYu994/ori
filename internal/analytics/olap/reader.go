package olap

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"golang.org/x/sync/errgroup"

	"ori/internal/analytics"
	"ori/internal/analytics/click"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
)

const (
	topLinksCandidateChunk    = 50
	statsReferrerCountryLimit = 10
	statsBrowserLimit         = 12

	pgOverviewSummaryAndQuotaSQL = `WITH target_tenant AS (
    SELECT id, (` + pgtx.EffectiveLinkUsageSQL + `) AS link_usage, link_quota
    FROM tenants
    WHERE id = $1
)
SELECT t.link_usage,
       t.link_quota,
       COALESCE(l.total_links, 0)::bigint,
       COALESCE(l.active_links, 0)::bigint,
       COALESCE(l.disabled_links, 0)::bigint,
       COALESCE(l.expired_links, 0)::bigint,
       COALESCE(l.banned_links, 0)::bigint
FROM target_tenant t
LEFT JOIN LATERAL (
    SELECT count(*)::bigint AS total_links,
           count(*) FILTER (
               WHERE l.banned_at IS NULL
                 AND l.disabled_at IS NULL
                 AND (l.expires_at IS NULL OR l.expires_at > $2::timestamptz)
           )::bigint AS active_links,
           count(*) FILTER (
               WHERE l.banned_at IS NULL
                 AND l.disabled_at IS NOT NULL
           )::bigint AS disabled_links,
           count(*) FILTER (
               WHERE l.banned_at IS NULL
                 AND l.disabled_at IS NULL
                 AND l.expires_at IS NOT NULL
                 AND l.expires_at <= $2::timestamptz
           )::bigint AS expired_links,
           count(*) FILTER (WHERE l.banned_at IS NOT NULL)::bigint AS banned_links
    FROM links l
    WHERE l.tenant_id = $1
      AND l.deleted_at IS NULL
) l ON true`

	pgOverviewTagBaseSQL = `SELECT t.id,
       t.name,
       t.color,
       COUNT(l.id)::bigint AS link_count,
       COUNT(l.id) FILTER (
           WHERE l.banned_at IS NULL
             AND l.disabled_at IS NULL
             AND (l.expires_at IS NULL OR l.expires_at > $2::timestamptz)
       )::bigint AS active_link_count
FROM tags t
LEFT JOIN link_tags lt
  ON lt.tenant_id = t.tenant_id
 AND lt.tag_id = t.id
LEFT JOIN links l
  ON l.id = lt.link_id
 AND l.tenant_id = lt.tenant_id
 AND l.deleted_at IS NULL
WHERE t.tenant_id = $1
GROUP BY t.id, t.name, t.color`

	pgOverviewUntaggedBaseSQL = `SELECT COUNT(l.id)::bigint AS link_count,
       COUNT(l.id) FILTER (
           WHERE l.banned_at IS NULL
             AND l.disabled_at IS NULL
             AND (l.expires_at IS NULL OR l.expires_at > $2::timestamptz)
       )::bigint AS active_link_count
FROM links l
WHERE l.tenant_id = $1
  AND l.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1
      FROM link_tags lt
      WHERE lt.tenant_id = l.tenant_id
        AND lt.link_id = l.id
  )`

	pgOverviewActiveLinksMetaSQL = `SELECT l.id,
       l.code,
       l.domain_id,
       COALESCE(dm.host, '') AS domain_host,
       l.url,
       l.title,
       l.expires_at,
       l.disabled_at,
       l.banned_at,
       COALESCE(l.ban_reason, '') AS ban_reason,
       l.clicks,
       l.last_clicked_at
FROM links l
LEFT JOIN domains dm
  ON dm.id = l.domain_id
 AND dm.deleted_at IS NULL
WHERE l.tenant_id = $1
  AND l.deleted_at IS NULL
  AND l.id = ANY($2::bigint[])`

	pgOverviewTopLinkTagsSQL = `SELECT lt.link_id, t.id, t.name, t.color
FROM link_tags lt
JOIN tags t ON t.id = lt.tag_id AND t.tenant_id = lt.tenant_id
WHERE lt.tenant_id = $1 AND lt.link_id = ANY($2::bigint[])
ORDER BY lt.link_id ASC, lower(t.name) ASC, t.id ASC`

	pgOverviewActiveLinkTagsSQL = `SELECT l.id, COALESCE(lt.tag_id, 0)::bigint
FROM links l
LEFT JOIN link_tags lt
  ON lt.tenant_id = l.tenant_id
 AND lt.link_id = l.id
WHERE l.tenant_id = $1
  AND l.deleted_at IS NULL
  AND l.id = ANY($2::bigint[])`

	chLinkLifetimeSQL = `SELECT toInt64(count()), max(ts)
FROM ori_clicks
WHERE tenant_id = ? AND link_id = ?`

	chLinkDailyStatsSQL = `SELECT day,
       toInt64(count()) AS cur_clicks,
       toInt64(countIf(is_bot = 1)) AS cur_bot_clicks,
       toInt64(uniqCombinedIf(visitor_hash, is_bot = 0 AND has_visitor = 1)) AS cur_visitors
FROM ori_clicks
WHERE tenant_id = ? AND link_id = ? AND day >= toDate(?) AND day <= toDate(?)
GROUP BY day
ORDER BY day ASC`

	chLinkHourlyStatsSQL = `SELECT hour,
       toInt64(sum(clicks)) AS cur_clicks,
       toInt64(sum(bot_clicks)) AS cur_bot_clicks
FROM ori_link_hourly_agg
WHERE tenant_id = ? AND link_id = ? AND hour >= ? AND hour <= ?
GROUP BY hour
ORDER BY hour ASC`

	chLinkDailyVisitorsSQL = `SELECT day,
       toInt64(uniqCombinedIf(visitor_hash, is_bot = 0 AND has_visitor = 1)) AS cur_visitors
FROM ori_clicks
WHERE tenant_id = ? AND link_id = ? AND day >= toDate(?) AND day <= toDate(?)
GROUP BY day
HAVING cur_visitors > 0
ORDER BY day ASC`

	chLinkDimensionsSQL = `WITH expanded AS (
    SELECT arrayJoin(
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
    WHERE tenant_id = ? AND link_id = ? AND day >= toDate(?) AND day <= toDate(?)
),
agg AS (
    SELECT dim.1 AS dimension,
           dim.2 AS value,
           toInt64(count()) AS dim_clicks
    FROM expanded
    GROUP BY dimension, value
),
ranked AS (
    SELECT dimension,
           value,
           dim_clicks,
           row_number() OVER (PARTITION BY dimension ORDER BY dim_clicks DESC, value ASC) AS rn
    FROM agg
)
SELECT dimension, value, dim_clicks
FROM ranked
WHERE dimension IN ('device', 'os', 'trigger')
   OR (dimension IN ('referrer', 'country') AND rn <= ?)
   OR (dimension = 'browser' AND rn <= ?)
ORDER BY dimension ASC, dim_clicks DESC, value ASC`

	chOverviewDailyTrendSQL = `SELECT day,
       toInt64(sumMerge(clicks)) AS cur_clicks,
       toInt64(sumMerge(bot_clicks)) AS cur_bot_clicks,
       toInt64(uniqCombinedMerge(visitors)) AS cur_visitors
FROM ori_tenant_daily_agg
WHERE tenant_id = ? AND day >= toDate(?) AND day <= toDate(?)
GROUP BY day
ORDER BY day ASC`

	chOverviewDimensionsSQL = `SELECT toString(dimension) AS dim_name,
       value,
       toInt64(sumIf(clicks, day >= toDate(?))) AS cur_clicks,
       toInt64(sumIf(clicks, day < toDate(?))) AS prev_clicks
FROM ori_tenant_dim_daily_agg
WHERE tenant_id = ? AND day >= toDate(?) AND day <= toDate(?)
  AND dimension IN ('referrer', 'device', 'browser', 'os', 'country', 'trigger')
GROUP BY dimension, value`

	chOverviewLinkPeriodSQL = `SELECT link_id,
       toInt64(countIf(day >= toDate(?))) AS cur_clicks,
       toInt64(countIf(day >= toDate(?) AND is_bot = 1)) AS cur_bot_clicks,
       toInt64(countIf(day < toDate(?))) AS prev_clicks,
       toInt64(countIf(day < toDate(?) AND is_bot = 1)) AS prev_bot_clicks
FROM ori_clicks
WHERE tenant_id = ? AND day >= toDate(?) AND day <= toDate(?)
GROUP BY link_id`

	chOverviewLinksLifetimeSQL = `SELECT link_id,
       toInt64(count()) AS total_clicks,
       max(ts) AS last_clicked_at
FROM ori_clicks
WHERE tenant_id = ? AND link_id IN ?
GROUP BY link_id`
)

// ReaderOption 配置 olap.Reader 的可选行为。
type ReaderOption func(*Reader)

// WithEnabled 控制点击分析功能开关（默认 true）；关闭时返回 link.ErrAnalyticsDisabled。
func WithEnabled(enabled bool) ReaderOption {
	return func(r *Reader) {
		r.enabled = enabled
	}
}

/*
Reader 同时实现 analytics.StatsReader 与 analytics.OverviewReader。

采用混合事实源架构：
  - 租户/短链存在性、RLS 权限隔离、配额与 4 态统计、TopLinks 元数据与标签归属走 PostgreSQL 只读事务；
  - 重型点击趋势、UV、6 维分布与热门短链点击计数直查 ClickHouse，且绝不在持有 PG 事务期间发起 ClickHouse 网络调用。
*/
type Reader struct {
	db      *sql.DB
	ch      driver.Conn
	enabled bool
}

// NewReader 构造基于 PostgreSQL 元数据 + ClickHouse OLAP 统计的混合查询器。
func NewReader(db *sql.DB, ch driver.Conn, opts ...ReaderOption) *Reader {
	r := &Reader{
		db:      db,
		ch:      ch,
		enabled: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// 编译期断言 Reader 同时实现单链统计与组织大盘接口。
var (
	_ analytics.StatsReader    = (*Reader)(nil)
	_ analytics.OverviewReader = (*Reader)(nil)
)

// Stats 读取单条活跃短链的日/小时趋势、Bot 计数、6 维分布与每日访客。
func (r *Reader) Stats(ctx context.Context, tenantID int64, code string, opts analytics.StatsOptions) (*analytics.Stats, error) {
	if !r.enabled {
		return nil, fmt.Errorf("link stats: %w", link.ErrAnalyticsDisabled)
	}
	if tenantID <= 0 || (opts.DomainID != nil && *opts.DomainID < 0) {
		return nil, link.ErrNotFound
	}
	granularity := opts.Granularity
	if granularity == "" {
		granularity = analytics.StatsGranularityDay
	}
	var from, to time.Time
	switch granularity {
	case analytics.StatsGranularityDay:
		from = link.DayStart(opts.From)
		to = link.DayStart(opts.To)
	case analytics.StatsGranularityHour:
		from = link.HourStart(opts.From)
		to = link.HourStart(opts.To)
	default:
		return nil, fmt.Errorf("link stats: unknown granularity %q", granularity)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.db == nil || r.ch == nil {
		return nil, errors.New("olap link stats: reader dependencies not initialized")
	}

	linkID, pgTotalClicks, pgLastClickedAt, err := r.lookupActiveLinkPG(ctx, tenantID, code, opts.DomainID)
	if err != nil {
		return nil, err
	}

	stats := &analytics.Stats{
		Code:          code,
		Granularity:   granularity,
		TotalClicks:   pgTotalClicks,
		LastClickedAt: pgLastClickedAt,
		From:          from,
		To:            to,
	}

	// PG RLS 校验通过后，并发执行互不依赖的 ClickHouse 统计查询（各自写入独立局部变量，等待全部完成后统一合并）。
	fromDayKey, toDayKey := link.DayKey(from), link.DayKey(to)
	var (
		chTotal      int64
		chLastAt     time.Time
		trendStats   analytics.Stats
		visitorStats analytics.Stats
		dimStats     analytics.Stats
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		// Kafka 模式下不再每笔点击回写 PG links.clicks，因此合并 ClickHouse 累计计数取较大值与最新点击时间。
		var err error
		chTotal, chLastAt, err = r.readLinkLifetimeCH(gctx, tenantID, linkID)
		return err
	})
	switch granularity {
	case analytics.StatsGranularityHour:
		g.Go(func() error {
			return r.readLinkHourlyCH(gctx, tenantID, linkID, from, to, &trendStats)
		})
		g.Go(func() error {
			return r.readLinkDailyVisitorsCH(gctx, tenantID, linkID, fromDayKey, toDayKey, &visitorStats)
		})
	case analytics.StatsGranularityDay:
		g.Go(func() error {
			return r.readLinkDailyCH(gctx, tenantID, linkID, fromDayKey, toDayKey, &trendStats)
		})
	}
	g.Go(func() error {
		return r.readLinkDimensionsCH(gctx, tenantID, linkID, fromDayKey, toDayKey, &dimStats)
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}

	if chTotal > stats.TotalClicks {
		stats.TotalClicks = chTotal
	}
	if chTotal > 0 && (stats.LastClickedAt == nil || chLastAt.After(*stats.LastClickedAt)) {
		t := chLastAt.UTC()
		stats.LastClickedAt = &t
	}
	stats.Clicks = trendStats.Clicks
	stats.HourlyClicks = trendStats.HourlyClicks
	stats.RangeClicks = trendStats.RangeClicks
	stats.RangeBotClicks = trendStats.RangeBotClicks
	if granularity == analytics.StatsGranularityHour {
		stats.DailyVisitors = visitorStats.DailyVisitors
		stats.UniqueVisitors = visitorStats.UniqueVisitors
	} else {
		stats.DailyVisitors = trendStats.DailyVisitors
		stats.UniqueVisitors = trendStats.UniqueVisitors
	}
	stats.Referrers = dimStats.Referrers
	stats.Countries = dimStats.Countries
	stats.Browsers = dimStats.Browsers
	stats.Devices = dimStats.Devices
	stats.OS = dimStats.OS
	stats.Triggers = dimStats.Triggers
	return stats, nil
}

func (r *Reader) lookupActiveLinkPG(ctx context.Context, tenantID int64, code string, domainID *int64) (int64, int64, *time.Time, error) {
	var (
		linkID        int64
		totalClicks   int64
		lastClickedAt *time.Time
	)
	err := pgtx.WithTenantTx(ctx, r.db, tenantID, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	}, func(tx *sql.Tx) error {
		query := `SELECT id, clicks, last_clicked_at FROM links WHERE code = $1 AND tenant_id = $2 AND deleted_at IS NULL`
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

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("link stats: %w", err)
		}
		defer func() { _ = rows.Close() }()

		type matchRow struct {
			id            int64
			clicks        int64
			lastClickedAt sql.NullTime
		}
		var matches []matchRow
		for rows.Next() {
			var m matchRow
			if scanErr := rows.Scan(&m.id, &m.clicks, &m.lastClickedAt); scanErr != nil {
				return fmt.Errorf("link stats: %w", scanErr)
			}
			matches = append(matches, m)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("link stats: %w", err)
		}
		if len(matches) == 0 {
			return link.ErrNotFound
		}
		if domainID == nil && len(matches) > 1 {
			return link.ErrAmbiguousCode
		}
		linkID = matches[0].id
		totalClicks = matches[0].clicks
		lastClickedAt = pgdb.NullTimeUTC(matches[0].lastClickedAt)
		return nil
	})
	return linkID, totalClicks, lastClickedAt, err
}

func (r *Reader) readLinkLifetimeCH(ctx context.Context, tenantID, linkID int64) (int64, time.Time, error) {
	var (
		total  int64
		lastAt time.Time
	)
	if err := r.ch.QueryRow(ctx, chLinkLifetimeSQL, tenantID, linkID).Scan(&total, &lastAt); err != nil {
		return 0, time.Time{}, fmt.Errorf("olap link stats lifetime: %w", err)
	}
	return total, lastAt.UTC(), nil
}

func (r *Reader) readLinkDailyCH(ctx context.Context, tenantID, linkID int64, fromDay, toDay string, stats *analytics.Stats) error {
	rows, err := r.ch.Query(ctx, chLinkDailyStatsSQL, tenantID, linkID, fromDay, toDay)
	if err != nil {
		return fmt.Errorf("olap link stats daily: %w", err)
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
			return fmt.Errorf("olap link stats daily scan: %w", err)
		}
		dayUTC := link.DayStart(day)
		stats.Clicks = append(stats.Clicks, analytics.DayClicks{
			Day:       dayUTC,
			Clicks:    clicks,
			BotClicks: botClicks,
		})
		stats.RangeClicks += clicks
		stats.RangeBotClicks += botClicks
		if visitors > 0 {
			stats.DailyVisitors = append(stats.DailyVisitors, analytics.DayVisitors{
				Day:      dayUTC,
				Visitors: visitors,
			})
			stats.UniqueVisitors += visitors
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("olap link stats daily rows: %w", err)
	}
	return nil
}

func (r *Reader) readLinkHourlyCH(ctx context.Context, tenantID, linkID int64, from, to time.Time, stats *analytics.Stats) error {
	rows, err := r.ch.Query(ctx, chLinkHourlyStatsSQL, tenantID, linkID, from.UTC(), to.UTC())
	if err != nil {
		return fmt.Errorf("olap link stats hourly: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			hour      time.Time
			clicks    int64
			botClicks int64
		)
		if err := rows.Scan(&hour, &clicks, &botClicks); err != nil {
			return fmt.Errorf("olap link stats hourly scan: %w", err)
		}
		stats.HourlyClicks = append(stats.HourlyClicks, analytics.HourClicks{
			Hour:      link.HourStart(hour),
			Clicks:    clicks,
			BotClicks: botClicks,
		})
		stats.RangeClicks += clicks
		stats.RangeBotClicks += botClicks
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("olap link stats hourly rows: %w", err)
	}
	return nil
}

func (r *Reader) readLinkDailyVisitorsCH(ctx context.Context, tenantID, linkID int64, fromDay, toDay string, stats *analytics.Stats) error {
	rows, err := r.ch.Query(ctx, chLinkDailyVisitorsSQL, tenantID, linkID, fromDay, toDay)
	if err != nil {
		return fmt.Errorf("olap link stats visitors: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			day      time.Time
			visitors int64
		)
		if err := rows.Scan(&day, &visitors); err != nil {
			return fmt.Errorf("olap link stats visitors scan: %w", err)
		}
		stats.DailyVisitors = append(stats.DailyVisitors, analytics.DayVisitors{
			Day:      link.DayStart(day),
			Visitors: visitors,
		})
		stats.UniqueVisitors += visitors
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("olap link stats visitors rows: %w", err)
	}
	return nil
}

func (r *Reader) readLinkDimensionsCH(ctx context.Context, tenantID, linkID int64, fromDay, toDay string, stats *analytics.Stats) error {
	rows, err := r.ch.Query(ctx, chLinkDimensionsSQL, tenantID, linkID, fromDay, toDay, statsReferrerCountryLimit, statsBrowserLimit)
	if err != nil {
		return fmt.Errorf("olap link stats dimensions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			dim   string
			count analytics.DimensionCount
		)
		if err := rows.Scan(&dim, &count.Value, &count.Clicks); err != nil {
			return fmt.Errorf("olap link stats dimensions scan: %w", err)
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
		return fmt.Errorf("olap link stats dimensions rows: %w", err)
	}
	return nil
}

// OrgOverview 聚合组织级宏观数据看板：元数据/RLS 走 PostgreSQL，重型统计直查 ClickHouse。
func (r *Reader) OrgOverview(ctx context.Context, tenantID int64, opts analytics.OrgOverviewOptions) (*analytics.OrgOverview, error) {
	if !r.enabled {
		return nil, fmt.Errorf("org overview: %w", link.ErrAnalyticsDisabled)
	}
	if tenantID <= 0 {
		return nil, identity.ErrOrgNotFound
	}
	days := opts.Days
	if days == 0 {
		days = analytics.DefaultOverviewDays
	}
	if err := analytics.ValidateOverviewDays(days); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.db == nil || r.ch == nil {
		return nil, errors.New("olap org overview: reader dependencies not initialized")
	}

	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	to := link.DayStart(now)
	from := to.AddDate(0, 0, -(days - 1))
	prevTo := from.AddDate(0, 0, -1)
	prevFrom := from.AddDate(0, 0, -days)

	fromKey := link.DayKey(from)
	toKey := link.DayKey(to)
	prevFromKey := link.DayKey(prevFrom)

	out := &analytics.OrgOverview{
		Days:         days,
		From:         from,
		To:           to,
		PreviousFrom: prevFrom,
		PreviousTo:   prevTo,
	}

	// 阶段 1：PG RLS 验证租户存在并读取配额、4 态分布与标签基础计数（不持有事务跨 ClickHouse RPC）。
	tagBase, untaggedBase, err := r.readOverviewMetaPG(ctx, tenantID, now, &out.Summary)
	if err != nil {
		return nil, err
	}

	// 阶段 2：并发直查 ClickHouse 3 条互不依赖的聚合查询（日趋势 MV、6 维分布 MV、按链期间点击）。
	var (
		dailyBuckets map[string]dailyBucket
		dimRows      []chDimensionRow
		periodByLink map[int64]linkPeriodClicks
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		dailyBuckets, err = r.readOverviewDailyCH(gctx, tenantID, prevFromKey, toKey)
		return err
	})
	g.Go(func() error {
		var err error
		dimRows, err = r.readOverviewDimensionsCH(gctx, tenantID, prevFromKey, fromKey, toKey)
		return err
	})
	g.Go(func() error {
		var err error
		periodByLink, err = r.readOverviewLinkPeriodsCH(gctx, tenantID, prevFromKey, fromKey, toKey)
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}

	dailySeries, totals := buildOverviewDaily(days, prevFrom, dailyBuckets)
	out.Daily = dailySeries
	out.Summary.Clicks = totals.clicks
	out.Summary.BotClicks = totals.botClicks
	out.Summary.PreviousClicks = totals.prevClicks
	out.Summary.PreviousBotClicks = totals.prevBotClicks
	out.Summary.UniqueVisitors = totals.visitors
	out.Summary.PreviousUniqueVisitors = totals.prevVisitors
	out.Summary.ClicksChangePct = analytics.ComputeChangePct(out.Summary.Clicks, out.Summary.PreviousClicks)
	out.Summary.HumanClicksChangePct = analytics.ComputeChangePct(
		max(0, out.Summary.Clicks-out.Summary.BotClicks),
		max(0, out.Summary.PreviousClicks-out.Summary.PreviousBotClicks),
	)
	out.Summary.UniqueVisitorsChangePct = analytics.ComputeChangePct(out.Summary.UniqueVisitors, out.Summary.PreviousUniqueVisitors)
	out.Dimensions = buildOverviewDimensions(dimRows, analytics.OverviewTopDimensionsLimit)

	// 阶段 3：用 PG RLS 对活跃短链（deleted_at IS NULL）做二次过滤，补齐 TopLinks 详情与标签归属。
	var activeLinkTags []linkTagPair
	if len(periodByLink) > 0 {
		out.TopLinks, activeLinkTags, err = r.enrichOverviewLinksPG(ctx, tenantID, now, periodByLink)
		if err != nil {
			return nil, err
		}
	}
	out.Tags, out.Untagged = buildOverviewTags(tagBase, untaggedBase, activeLinkTags, periodByLink, analytics.OverviewTopTagsLimit)

	// 阶段 4：为最终 Top 10 短链合并 ClickHouse 终身累计点击与最新点击时间。
	if len(out.TopLinks) > 0 {
		if err := r.mergeTopLinksLifetimeCH(ctx, tenantID, out.TopLinks); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type dailyBucket struct {
	clicks    int64
	botClicks int64
	visitors  int64
}

type overviewDailyTotals struct {
	clicks        int64
	botClicks     int64
	prevClicks    int64
	prevBotClicks int64
	visitors      int64
	prevVisitors  int64
}

// buildOverviewDaily 将 [prevFrom..to] 补齐为连续 2*days 日历，并在 Go 侧计算对比上期 LAG 与 7 日移动平均（MA7）。
func buildOverviewDaily(days int, prevFrom time.Time, byDay map[string]dailyBucket) ([]analytics.OrgOverviewDay, overviewDailyTotals) {
	totalDays := days * 2
	calDays := make([]time.Time, totalDays)
	clicks := make([]int64, totalDays)
	botClicks := make([]int64, totalDays)
	humanClicks := make([]int64, totalDays)
	visitors := make([]int64, totalDays)

	for i := range totalDays {
		d := prevFrom.AddDate(0, 0, i)
		calDays[i] = d
		b := byDay[link.DayKey(d)]
		clicks[i] = b.clicks
		botClicks[i] = b.botClicks
		humanClicks[i] = max(0, b.clicks-b.botClicks)
		visitors[i] = b.visitors
	}

	out := make([]analytics.OrgOverviewDay, 0, days)
	var totals overviewDailyTotals
	for i := days; i < totalDays; i++ {
		prevIdx := i - days
		winStart := max(0, i-6)
		winLen := float64(i - winStart + 1)
		var sumClicks, sumHuman int64
		for j := winStart; j <= i; j++ {
			sumClicks += clicks[j]
			sumHuman += humanClicks[j]
		}
		ma7Clicks := round2(float64(sumClicks) / winLen)
		ma7Human := round2(float64(sumHuman) / winLen)

		item := analytics.OrgOverviewDay{
			Day:               calDays[i],
			Clicks:            clicks[i],
			BotClicks:         botClicks[i],
			Visitors:          visitors[i],
			PreviousDay:       calDays[prevIdx],
			PreviousClicks:    clicks[prevIdx],
			PreviousBotClicks: botClicks[prevIdx],
			PreviousVisitors:  visitors[prevIdx],
			MA7Clicks:         ma7Clicks,
			MA7HumanClicks:    ma7Human,
		}
		out = append(out, item)
		totals.clicks += item.Clicks
		totals.botClicks += item.BotClicks
		totals.prevClicks += item.PreviousClicks
		totals.prevBotClicks += item.PreviousBotClicks
		totals.visitors += item.Visitors
		totals.prevVisitors += item.PreviousVisitors
	}
	return out, totals
}

func round2(v float64) float64 {
	r := math.Round(v*100) / 100
	if r == 0 {
		return 0
	}
	return r
}

type chDimensionRow struct {
	dimension  string
	value      string
	clicks     int64
	prevClicks int64
}

// buildOverviewDimensions 汇总各维度真实当期总计（截断前）并按规则过滤、排序及截断高基数维度。
func buildOverviewDimensions(rows []chDimensionRow, topLimit int) analytics.OrgOverviewDimensions {
	var dims analytics.OrgOverviewDimensions
	for _, r := range rows {
		switch r.dimension {
		case click.DimensionReferrer:
			dims.ReferrersTotal += r.clicks
			if r.clicks > 0 {
				dims.Referrers = append(dims.Referrers, analytics.OrgOverviewDimensionItem{
					Value: r.value, Clicks: r.clicks, PreviousClicks: r.prevClicks,
				})
			}
		case click.DimensionCountry:
			dims.CountriesTotal += r.clicks
			if r.clicks > 0 {
				dims.Countries = append(dims.Countries, analytics.OrgOverviewDimensionItem{
					Value: r.value, Clicks: r.clicks, PreviousClicks: r.prevClicks,
				})
			}
		case click.DimensionBrowser:
			dims.BrowsersTotal += r.clicks
			if r.clicks > 0 {
				dims.Browsers = append(dims.Browsers, analytics.OrgOverviewDimensionItem{
					Value: r.value, Clicks: r.clicks, PreviousClicks: r.prevClicks,
				})
			}
		case click.DimensionDevice:
			dims.DevicesTotal += r.clicks
			if r.clicks > 0 || r.prevClicks > 0 {
				dims.Devices = append(dims.Devices, analytics.OrgOverviewDimensionItem{
					Value: r.value, Clicks: r.clicks, PreviousClicks: r.prevClicks,
				})
			}
		case click.DimensionOS:
			dims.OSTotal += r.clicks
			if r.clicks > 0 || r.prevClicks > 0 {
				dims.OS = append(dims.OS, analytics.OrgOverviewDimensionItem{
					Value: r.value, Clicks: r.clicks, PreviousClicks: r.prevClicks,
				})
			}
		case click.DimensionTrigger:
			dims.TriggersTotal += r.clicks
			if r.clicks > 0 || r.prevClicks > 0 {
				dims.Triggers = append(dims.Triggers, analytics.OrgOverviewDimensionItem{
					Value: r.value, Clicks: r.clicks, PreviousClicks: r.prevClicks,
				})
			}
		}
	}

	sortDim := func(items []analytics.OrgOverviewDimensionItem) {
		slices.SortFunc(items, func(a, b analytics.OrgOverviewDimensionItem) int {
			if c := cmp.Compare(b.Clicks, a.Clicks); c != 0 {
				return c
			}
			return cmp.Compare(a.Value, b.Value)
		})
	}
	truncate := func(items []analytics.OrgOverviewDimensionItem) []analytics.OrgOverviewDimensionItem {
		sortDim(items)
		if topLimit > 0 && len(items) > topLimit {
			return items[:topLimit]
		}
		return items
	}

	dims.Referrers = truncate(dims.Referrers)
	dims.Countries = truncate(dims.Countries)
	dims.Browsers = truncate(dims.Browsers)
	sortDim(dims.Devices)
	sortDim(dims.OS)
	sortDim(dims.Triggers)
	return dims
}

type linkPeriodClicks struct {
	clicks        int64
	botClicks     int64
	prevClicks    int64
	prevBotClicks int64
}

type tagBaseRow struct {
	id              int64
	name            string
	color           link.TagColor
	linkCount       int64
	activeLinkCount int64
}

type linkTagPair struct {
	linkID int64
	tagID  int64 // 0 表示该活跃短链未绑定任何标签
}

func buildOverviewTags(
	tags []tagBaseRow,
	untagged tagBaseRow,
	activeLinkTags []linkTagPair,
	periodByLink map[int64]linkPeriodClicks,
	topLimit int,
) ([]analytics.OrgOverviewTagStats, analytics.OrgOverviewUntaggedStats) {
	byTag := make(map[int64]*analytics.OrgOverviewTagStats, len(tags))
	ordered := make([]*analytics.OrgOverviewTagStats, 0, len(tags))
	for _, t := range tags {
		item := &analytics.OrgOverviewTagStats{
			ID:              t.id,
			Name:            t.name,
			Color:           t.color,
			LinkCount:       t.linkCount,
			ActiveLinkCount: t.activeLinkCount,
		}
		byTag[t.id] = item
		ordered = append(ordered, item)
	}

	untaggedStats := analytics.OrgOverviewUntaggedStats{
		LinkCount:       untagged.linkCount,
		ActiveLinkCount: untagged.activeLinkCount,
	}

	for _, pair := range activeLinkTags {
		p, ok := periodByLink[pair.linkID]
		if !ok {
			continue
		}
		if pair.tagID == 0 {
			untaggedStats.Clicks += p.clicks
			untaggedStats.BotClicks += p.botClicks
			untaggedStats.PreviousClicks += p.prevClicks
			untaggedStats.PreviousBotClicks += p.prevBotClicks
			continue
		}
		if t, ok := byTag[pair.tagID]; ok {
			t.Clicks += p.clicks
			t.BotClicks += p.botClicks
			t.PreviousClicks += p.prevClicks
			t.PreviousBotClicks += p.prevBotClicks
		}
	}
	untaggedStats.ClicksChangePct = analytics.ComputeChangePct(untaggedStats.Clicks, untaggedStats.PreviousClicks)

	slices.SortFunc(ordered, func(a, b *analytics.OrgOverviewTagStats) int {
		if c := cmp.Compare(b.Clicks, a.Clicks); c != 0 {
			return c
		}
		if c := cmp.Compare(b.LinkCount, a.LinkCount); c != 0 {
			return c
		}
		if c := cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if topLimit > 0 && len(ordered) > topLimit {
		ordered = ordered[:topLimit]
	}

	outTags := make([]analytics.OrgOverviewTagStats, 0, len(ordered))
	for i, item := range ordered {
		item.Rank = i + 1
		item.ClicksChangePct = analytics.ComputeChangePct(item.Clicks, item.PreviousClicks)
		outTags = append(outTags, *item)
	}
	return outTags, untaggedStats
}

func sortedPositiveLinkIDs(periodByLink map[int64]linkPeriodClicks) []int64 {
	ids := make([]int64, 0, len(periodByLink))
	for id, p := range periodByLink {
		if p.clicks > 0 {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b int64) int {
		if c := cmp.Compare(periodByLink[b].clicks, periodByLink[a].clicks); c != 0 {
			return c
		}
		return cmp.Compare(b, a)
	})
	return ids
}

func (r *Reader) readOverviewMetaPG(
	ctx context.Context,
	tenantID int64,
	now time.Time,
	summary *analytics.OrgOverviewSummary,
) ([]tagBaseRow, tagBaseRow, error) {
	var (
		tags     []tagBaseRow
		untagged tagBaseRow
	)
	err := pgtx.WithTenantTx(ctx, r.db, tenantID, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	}, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, pgOverviewSummaryAndQuotaSQL, tenantID, now).Scan(
			&summary.LinkUsage,
			&summary.LinkQuota,
			&summary.TotalLinks,
			&summary.ActiveLinks,
			&summary.DisabledLinks,
			&summary.ExpiredLinks,
			&summary.BannedLinks,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return identity.ErrOrgNotFound
		}
		if err != nil {
			return fmt.Errorf("olap org overview summary: %w", err)
		}

		tags, err = pgdb.QueryAll(ctx, tx, func(s pgdb.RowScanner) (tagBaseRow, error) {
			var (
				row   tagBaseRow
				color string
			)
			if err := s.Scan(&row.id, &row.name, &color, &row.linkCount, &row.activeLinkCount); err != nil {
				return tagBaseRow{}, err
			}
			row.color = link.TagColor(color)
			return row, nil
		}, pgOverviewTagBaseSQL, tenantID, now)
		if err != nil {
			return fmt.Errorf("olap org overview tags base: %w", err)
		}

		if err := tx.QueryRowContext(ctx, pgOverviewUntaggedBaseSQL, tenantID, now).Scan(
			&untagged.linkCount,
			&untagged.activeLinkCount,
		); err != nil {
			return fmt.Errorf("olap org overview untagged base: %w", err)
		}
		return nil
	})
	return tags, untagged, err
}

func (r *Reader) readOverviewDailyCH(ctx context.Context, tenantID int64, prevFromKey, toKey string) (map[string]dailyBucket, error) {
	rows, err := r.ch.Query(ctx, chOverviewDailyTrendSQL, tenantID, prevFromKey, toKey)
	if err != nil {
		return nil, fmt.Errorf("olap org overview daily: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]dailyBucket)
	for rows.Next() {
		var (
			day time.Time
			b   dailyBucket
		)
		if err := rows.Scan(&day, &b.clicks, &b.botClicks, &b.visitors); err != nil {
			return nil, fmt.Errorf("olap org overview daily scan: %w", err)
		}
		out[link.DayKey(link.DayStart(day))] = b
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("olap org overview daily rows: %w", err)
	}
	return out, nil
}

func (r *Reader) readOverviewDimensionsCH(ctx context.Context, tenantID int64, prevFromKey, fromKey, toKey string) ([]chDimensionRow, error) {
	rows, err := r.ch.Query(ctx, chOverviewDimensionsSQL, fromKey, fromKey, tenantID, prevFromKey, toKey)
	if err != nil {
		return nil, fmt.Errorf("olap org overview dimensions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []chDimensionRow
	for rows.Next() {
		var row chDimensionRow
		if err := rows.Scan(&row.dimension, &row.value, &row.clicks, &row.prevClicks); err != nil {
			return nil, fmt.Errorf("olap org overview dimensions scan: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("olap org overview dimensions rows: %w", err)
	}
	return out, nil
}

func (r *Reader) readOverviewLinkPeriodsCH(ctx context.Context, tenantID int64, prevFromKey, fromKey, toKey string) (map[int64]linkPeriodClicks, error) {
	rows, err := r.ch.Query(ctx, chOverviewLinkPeriodSQL, fromKey, fromKey, fromKey, fromKey, tenantID, prevFromKey, toKey)
	if err != nil {
		return nil, fmt.Errorf("olap org overview link periods: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64]linkPeriodClicks)
	for rows.Next() {
		var (
			linkID int64
			p      linkPeriodClicks
		)
		if err := rows.Scan(&linkID, &p.clicks, &p.botClicks, &p.prevClicks, &p.prevBotClicks); err != nil {
			return nil, fmt.Errorf("olap org overview link periods scan: %w", err)
		}
		out[linkID] = p
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("olap org overview link periods rows: %w", err)
	}
	return out, nil
}

func (r *Reader) enrichOverviewLinksPG(
	ctx context.Context,
	tenantID int64,
	now time.Time,
	periodByLink map[int64]linkPeriodClicks,
) ([]analytics.OrgOverviewTopLink, []linkTagPair, error) {
	positiveIDs := sortedPositiveLinkIDs(periodByLink)
	allClickedIDs := make([]int64, 0, len(periodByLink))
	for id := range periodByLink {
		allClickedIDs = append(allClickedIDs, id)
	}

	var (
		topLinks       []analytics.OrgOverviewTopLink
		activeLinkTags []linkTagPair
	)
	err := pgtx.WithTenantTx(ctx, r.db, tenantID, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	}, func(tx *sql.Tx) error {
		// 分块（每次 50 条）回查 PG RLS 过滤已软删短链，集齐 Top 10 即止。
		for start := 0; start < len(positiveIDs) && len(topLinks) < analytics.OverviewTopLinksLimit; start += topLinksCandidateChunk {
			end := min(start+topLinksCandidateChunk, len(positiveIDs))
			chunk := positiveIDs[start:end]
			items, err := pgdb.QueryAll(ctx, tx, func(s pgdb.RowScanner) (analytics.OrgOverviewTopLink, error) {
				var (
					item          analytics.OrgOverviewTopLink
					domainCol     sql.NullInt64
					expiresAt     sql.NullTime
					disabledAt    sql.NullTime
					bannedAt      sql.NullTime
					banReason     string
					lastClickedAt sql.NullTime
				)
				if err := s.Scan(
					&item.ID,
					&item.Code,
					&domainCol,
					&item.DomainHost,
					&item.URL,
					&item.Title,
					&expiresAt,
					&disabledAt,
					&bannedAt,
					&banReason,
					&item.TotalClicks,
					&lastClickedAt,
				); err != nil {
					return analytics.OrgOverviewTopLink{}, err
				}
				if domainCol.Valid {
					did := domainCol.Int64
					item.DomainID = &did
				}
				var stateProbe link.Link
				stateProbe.ExpiresAt = pgdb.NullTimeUTC(expiresAt)
				stateProbe.DisabledAt = pgdb.NullTimeUTC(disabledAt)
				if bannedAt.Valid {
					stateProbe.Ban = &link.Ban{
						At:     bannedAt.Time.UTC(),
						Reason: link.BanReason(banReason),
					}
					item.BanReason = link.BanReason(banReason)
				}
				item.Status = stateProbe.Status(now)
				item.LastClickedAt = pgdb.NullTimeUTC(lastClickedAt)
				p := periodByLink[item.ID]
				item.Clicks = p.clicks
				item.BotClicks = p.botClicks
				item.PreviousClicks = p.prevClicks
				item.PreviousBotClicks = p.prevBotClicks
				item.ClicksChangePct = analytics.ComputeChangePct(item.Clicks, item.PreviousClicks)
				return item, nil
			}, pgOverviewActiveLinksMetaSQL, tenantID, chunk)
			if err != nil {
				return fmt.Errorf("olap org overview top links meta: %w", err)
			}
			topLinks = append(topLinks, items...)
		}

		if len(topLinks) > 0 {
			slices.SortFunc(topLinks, func(a, b analytics.OrgOverviewTopLink) int {
				if c := cmp.Compare(b.Clicks, a.Clicks); c != 0 {
					return c
				}
				return cmp.Compare(b.ID, a.ID)
			})
			if len(topLinks) > analytics.OverviewTopLinksLimit {
				topLinks = topLinks[:analytics.OverviewTopLinksLimit]
			}
			topIDs := make([]int64, len(topLinks))
			for i := range topLinks {
				topLinks[i].Rank = i + 1
				topIDs[i] = topLinks[i].ID
			}
			tagsByLink, err := loadTopLinkTagsTx(ctx, tx, tenantID, topIDs)
			if err != nil {
				return fmt.Errorf("olap org overview top link tags: %w", err)
			}
			for i := range topLinks {
				if tags := tagsByLink[topLinks[i].ID]; len(tags) > 0 {
					topLinks[i].Tags = tags
				}
			}
		}

		// 分块回查 PG 活跃短链的标签归属，避免大租户数十万有点击短链触发单次超大数组绑定与单查询尖峰。
		const activeLinkTagsChunk = 1000
		for start := 0; start < len(allClickedIDs); start += activeLinkTagsChunk {
			end := min(start+activeLinkTagsChunk, len(allClickedIDs))
			batch, err := pgdb.QueryAll(ctx, tx, func(s pgdb.RowScanner) (linkTagPair, error) {
				var p linkTagPair
				if err := s.Scan(&p.linkID, &p.tagID); err != nil {
					return linkTagPair{}, err
				}
				return p, nil
			}, pgOverviewActiveLinkTagsSQL, tenantID, allClickedIDs[start:end])
			if err != nil {
				return fmt.Errorf("olap org overview active link tags: %w", err)
			}
			activeLinkTags = append(activeLinkTags, batch...)
		}
		return nil
	})
	return topLinks, activeLinkTags, err
}

func loadTopLinkTagsTx(ctx context.Context, tx *sql.Tx, tenantID int64, linkIDs []int64) (map[int64][]link.TagSummary, error) {
	rows, err := tx.QueryContext(ctx, pgOverviewTopLinkTagsSQL, tenantID, linkIDs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64][]link.TagSummary, len(linkIDs))
	for rows.Next() {
		var (
			linkID int64
			tag    link.TagSummary
			color  string
		)
		if err := rows.Scan(&linkID, &tag.ID, &tag.Name, &color); err != nil {
			return nil, err
		}
		tag.Color = link.TagColor(color)
		out[linkID] = append(out[linkID], tag)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Reader) mergeTopLinksLifetimeCH(ctx context.Context, tenantID int64, topLinks []analytics.OrgOverviewTopLink) error {
	ids := make([]int64, len(topLinks))
	for i := range topLinks {
		ids[i] = topLinks[i].ID
	}
	rows, err := r.ch.Query(ctx, chOverviewLinksLifetimeSQL, tenantID, ids)
	if err != nil {
		return fmt.Errorf("olap org overview top links lifetime: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type lifetime struct {
		total  int64
		lastAt time.Time
	}
	byID := make(map[int64]lifetime, len(ids))
	for rows.Next() {
		var (
			id int64
			lt lifetime
		)
		if err := rows.Scan(&id, &lt.total, &lt.lastAt); err != nil {
			return fmt.Errorf("olap org overview top links lifetime scan: %w", err)
		}
		byID[id] = lt
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("olap org overview top links lifetime rows: %w", err)
	}

	for i := range topLinks {
		lt, ok := byID[topLinks[i].ID]
		if !ok || lt.total <= 0 {
			continue
		}
		if lt.total > topLinks[i].TotalClicks {
			topLinks[i].TotalClicks = lt.total
		}
		chAt := lt.lastAt.UTC()
		if topLinks[i].LastClickedAt == nil || chAt.After(*topLinks[i].LastClickedAt) {
			topLinks[i].LastClickedAt = &chAt
		}
	}
	return nil
}
