package analytics

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"ori/internal/analytics/click"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
)

const (
	overviewSummaryAndQuotaSQL = `WITH target_tenant AS (
    SELECT id, (` + pgtx.EffectiveLinkUsageSQL + `) AS link_usage, link_quota
    FROM tenants
    WHERE id = $1
      AND deleted_at IS NULL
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

	overviewDailyTrendSQL = `WITH calendar AS (
    SELECT generate_series($1::date, $2::date, interval '1 day')::date AS day
),
tenant_daily AS (
    SELECT c.link_id, c.day, c.clicks, c.bot_clicks
    FROM link_clicks_daily c
    WHERE c.tenant_id = $3
      AND c.day BETWEEN $1::date AND $2::date
),
daily_agg AS (
    SELECT day,
           SUM(clicks)::bigint AS clicks,
           SUM(bot_clicks)::bigint AS bot_clicks
    FROM tenant_daily
    GROUP BY day
),
daily_visitors AS (
    SELECT v.day,
           COUNT(DISTINCT v.visitor_hash)::bigint AS visitors
    FROM tenant_daily td
    JOIN link_visitors_daily v
      ON v.link_id = td.link_id
     AND v.day = td.day
    WHERE v.day BETWEEN $1::date AND $2::date
    GROUP BY v.day
),
filled AS (
    SELECT c.day,
           COALESCE(a.clicks, 0)::bigint AS clicks,
           COALESCE(a.bot_clicks, 0)::bigint AS bot_clicks,
           COALESCE(v.visitors, 0)::bigint AS visitors
    FROM calendar c
    LEFT JOIN daily_agg a ON a.day = c.day
    LEFT JOIN daily_visitors v ON v.day = c.day
),
windowed AS (
    SELECT day,
           clicks,
           bot_clicks,
           visitors,
           LAG(day, $4::int) OVER (ORDER BY day) AS previous_day,
           COALESCE(LAG(clicks, $4::int) OVER (ORDER BY day), 0)::bigint AS previous_clicks,
           COALESCE(LAG(bot_clicks, $4::int) OVER (ORDER BY day), 0)::bigint AS previous_bot_clicks,
           COALESCE(LAG(visitors, $4::int) OVER (ORDER BY day), 0)::bigint AS previous_visitors,
           ROUND(AVG(clicks) OVER (ORDER BY day ROWS BETWEEN 6 PRECEDING AND CURRENT ROW), 2)::double precision AS ma7_clicks,
           ROUND(AVG(clicks - bot_clicks) OVER (ORDER BY day ROWS BETWEEN 6 PRECEDING AND CURRENT ROW), 2)::double precision AS ma7_human_clicks
    FROM filled
)
SELECT day,
       clicks,
       bot_clicks,
       visitors,
       previous_day,
       previous_clicks,
       previous_bot_clicks,
       previous_visitors,
       ma7_clicks,
       ma7_human_clicks
FROM windowed
WHERE day >= $5::date
ORDER BY day ASC`

	overviewDimensionsSQL = `WITH dim_agg AS (
    SELECT d.dimension,
           d.value,
           GROUPING(d.dimension, d.value) AS grp_mask,
           COALESCE(SUM(d.clicks) FILTER (WHERE d.day >= $1::date), 0)::bigint AS clicks,
           COALESCE(SUM(d.clicks) FILTER (WHERE d.day < $1::date), 0)::bigint AS previous_clicks
    FROM tenant_dimension_daily d
    WHERE d.tenant_id = $2
      AND d.day BETWEEN $3::date AND $4::date
      AND d.dimension IN ('referrer', 'device', 'browser', 'os', 'country', 'trigger')
    GROUP BY GROUPING SETS ((d.dimension, d.value), (d.dimension))
),
ranked AS (
    SELECT dimension,
           COALESCE(value, '') AS value,
           grp_mask,
           clicks,
           previous_clicks,
           ROW_NUMBER() OVER (
               PARTITION BY dimension, grp_mask
               ORDER BY clicks DESC, COALESCE(value, '') ASC
           ) AS rn
    FROM dim_agg
    WHERE grp_mask = 1
       OR (dimension IN ('device', 'os', 'trigger') AND (clicks > 0 OR previous_clicks > 0))
       OR (dimension IN ('referrer', 'country', 'browser') AND clicks > 0)
)
SELECT dimension,
       value,
       grp_mask,
       clicks,
       previous_clicks
FROM ranked
WHERE grp_mask = 1
   OR dimension IN ('device', 'os', 'trigger')
   OR rn <= $5::int
ORDER BY dimension ASC, grp_mask DESC, clicks DESC, value ASC`

	overviewTopLinksSQL = `WITH link_period_clicks AS (
    SELECT c.link_id,
           COALESCE(SUM(c.clicks) FILTER (WHERE c.day >= $1::date), 0)::bigint AS clicks,
           COALESCE(SUM(c.bot_clicks) FILTER (WHERE c.day >= $1::date), 0)::bigint AS bot_clicks,
           COALESCE(SUM(c.clicks) FILTER (WHERE c.day < $1::date), 0)::bigint AS previous_clicks,
           COALESCE(SUM(c.bot_clicks) FILTER (WHERE c.day < $1::date), 0)::bigint AS previous_bot_clicks
    FROM link_clicks_daily c
    WHERE c.tenant_id = $2
      AND c.day BETWEEN $3::date AND $4::date
    GROUP BY c.link_id
),
ranked AS (
    SELECT ROW_NUMBER() OVER (ORDER BY p.clicks DESC, l.id DESC)::int AS rank,
           l.id,
           l.code,
           l.domain_id,
           COALESCE(dm.host, '') AS domain_host,
           l.url,
           l.title,
           l.expires_at,
           l.disabled_at,
           l.banned_at,
           COALESCE(l.ban_reason, '') AS ban_reason,
           p.clicks,
           p.bot_clicks,
           p.previous_clicks,
           p.previous_bot_clicks,
           l.clicks AS total_clicks,
           l.last_clicked_at
    FROM link_period_clicks p
    JOIN links l
      ON l.id = p.link_id
     AND l.tenant_id = $2
     AND l.deleted_at IS NULL
    LEFT JOIN domains dm
      ON dm.id = l.domain_id
     AND dm.deleted_at IS NULL
    WHERE p.clicks > 0
)
SELECT rank,
       id,
       code,
       domain_id,
       domain_host,
       url,
       title,
       expires_at,
       disabled_at,
       banned_at,
       ban_reason,
       clicks,
       bot_clicks,
       previous_clicks,
       previous_bot_clicks,
       total_clicks,
       last_clicked_at
FROM ranked
WHERE rank <= $5::int
ORDER BY rank ASC`

	loadOverviewTopLinkTagsSQL = `SELECT lt.link_id, t.id, t.name, t.color
FROM link_tags lt
JOIN tags t ON t.id = lt.tag_id AND t.tenant_id = lt.tenant_id
WHERE lt.tenant_id = $1 AND lt.link_id = ANY($2::bigint[])
ORDER BY lt.link_id ASC, lower(t.name) ASC, t.id ASC`

	overviewTagBreakdownSQL = `WITH link_clicks AS (
    SELECT c.link_id,
           COALESCE(SUM(c.clicks) FILTER (WHERE c.day >= $1::date), 0)::bigint AS clicks,
           COALESCE(SUM(c.bot_clicks) FILTER (WHERE c.day >= $1::date), 0)::bigint AS bot_clicks,
           COALESCE(SUM(c.clicks) FILTER (WHERE c.day < $1::date), 0)::bigint AS previous_clicks,
           COALESCE(SUM(c.bot_clicks) FILTER (WHERE c.day < $1::date), 0)::bigint AS previous_bot_clicks
    FROM link_clicks_daily c
    WHERE c.tenant_id = $2
      AND c.day BETWEEN $3::date AND $4::date
    GROUP BY c.link_id
),
tag_stats AS (
    SELECT t.id AS tag_id,
           t.name,
           t.color,
           COUNT(l.id)::bigint AS link_count,
           COUNT(l.id) FILTER (
               WHERE l.banned_at IS NULL
                 AND l.disabled_at IS NULL
                 AND (l.expires_at IS NULL OR l.expires_at > $5::timestamptz)
           )::bigint AS active_link_count,
           COALESCE(SUM(lc.clicks), 0)::bigint AS clicks,
           COALESCE(SUM(lc.bot_clicks), 0)::bigint AS bot_clicks,
           COALESCE(SUM(lc.previous_clicks), 0)::bigint AS previous_clicks,
           COALESCE(SUM(lc.previous_bot_clicks), 0)::bigint AS previous_bot_clicks
    FROM tags t
    LEFT JOIN link_tags lt
      ON lt.tenant_id = t.tenant_id
     AND lt.tag_id = t.id
    LEFT JOIN links l
      ON l.id = lt.link_id
     AND l.tenant_id = lt.tenant_id
     AND l.deleted_at IS NULL
    LEFT JOIN link_clicks lc
      ON lc.link_id = l.id
    WHERE t.tenant_id = $2
    GROUP BY t.id, t.name, t.color
),
ranked_tags AS (
    SELECT ROW_NUMBER() OVER (ORDER BY clicks DESC, link_count DESC, lower(name) ASC, tag_id ASC)::int AS rank,
           tag_id,
           name,
           color,
           link_count,
           active_link_count,
           clicks,
           bot_clicks,
           previous_clicks,
           previous_bot_clicks
    FROM tag_stats
),
untagged_stats AS (
    SELECT 0::int AS rank,
           0::bigint AS tag_id,
           ''::text AS name,
           ''::text AS color,
           COUNT(l.id)::bigint AS link_count,
           COUNT(l.id) FILTER (
               WHERE l.banned_at IS NULL
                 AND l.disabled_at IS NULL
                 AND (l.expires_at IS NULL OR l.expires_at > $5::timestamptz)
           )::bigint AS active_link_count,
           COALESCE(SUM(lc.clicks), 0)::bigint AS clicks,
           COALESCE(SUM(lc.bot_clicks), 0)::bigint AS bot_clicks,
           COALESCE(SUM(lc.previous_clicks), 0)::bigint AS previous_clicks,
           COALESCE(SUM(lc.previous_bot_clicks), 0)::bigint AS previous_bot_clicks
    FROM links l
    LEFT JOIN link_clicks lc
      ON lc.link_id = l.id
    WHERE l.tenant_id = $2
      AND l.deleted_at IS NULL
      AND NOT EXISTS (
          SELECT 1
          FROM link_tags lt
          WHERE lt.tenant_id = l.tenant_id
            AND lt.link_id = l.id
      )
)
SELECT rank,
       tag_id,
       name,
       color,
       link_count,
       active_link_count,
       clicks,
       bot_clicks,
       previous_clicks,
       previous_bot_clicks
FROM ranked_tags
WHERE rank <= $6::int
UNION ALL
SELECT rank,
       tag_id,
       name,
       color,
       link_count,
       active_link_count,
       clicks,
       bot_clicks,
       previous_clicks,
       previous_bot_clicks
FROM untagged_stats
ORDER BY rank ASC`
)

/*
OrgOverview 在单个 REPEATABLE READ 只读租户事务内聚合组织宏观数据看板：
覆盖配额与链接状态汇总、连续日历与对比上期/7 日均线、多维分布真实总计、Top 热门短链及按标签维度聚合。
*/
func (s *Store) OrgOverview(ctx context.Context, tenantID int64, opts OrgOverviewOptions) (*OrgOverview, error) {
	if !s.enabled {
		return nil, fmt.Errorf("org overview: %w", link.ErrAnalyticsDisabled)
	}
	if tenantID <= 0 {
		return nil, identity.ErrOrgNotFound
	}
	days := opts.Days
	if days == 0 {
		days = DefaultOverviewDays
	}
	if err := ValidateOverviewDays(days); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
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

	out := &OrgOverview{
		Days:         days,
		From:         from,
		To:           to,
		PreviousFrom: prevFrom,
		PreviousTo:   prevTo,
	}

	err := pgtx.WithTenantTx(ctx, s.db, tenantID, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	}, func(tx *sql.Tx) error {
		if err := ReadOverviewSummaryAndQuotaTx(ctx, tx, tenantID, now, &out.Summary); err != nil {
			return err
		}
		if err := readOverviewDailyTrendTx(ctx, tx, tenantID, days, prevFromKey, fromKey, toKey, out); err != nil {
			return err
		}
		if err := readOverviewDimensionsTx(ctx, tx, tenantID, prevFromKey, fromKey, toKey, &out.Dimensions); err != nil {
			return err
		}
		if err := readOverviewTopLinksTx(ctx, tx, tenantID, now, prevFromKey, fromKey, toKey, out); err != nil {
			return err
		}
		return readOverviewTagsTx(ctx, tx, tenantID, now, prevFromKey, fromKey, toKey, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReadOverviewSummaryAndQuotaTx 在租户 RLS 只读事务内读取活跃组织的配额与 4 态链接汇总；已软删或不存在返回 identity.ErrOrgNotFound。
func ReadOverviewSummaryAndQuotaTx(ctx context.Context, tx *sql.Tx, tenantID int64, now time.Time, summary *OrgOverviewSummary) error {
	err := tx.QueryRowContext(ctx, overviewSummaryAndQuotaSQL, tenantID, now).Scan(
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
		return fmt.Errorf("org overview summary: %w", err)
	}
	return nil
}

func readOverviewDailyTrendTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	days int,
	prevFromKey, fromKey, toKey string,
	out *OrgOverview,
) error {
	items, err := pgdb.QueryAll(ctx, tx, func(scanner pgdb.RowScanner) (OrgOverviewDay, error) {
		var (
			day     time.Time
			prevDay sql.NullTime
			item    OrgOverviewDay
		)
		if err := scanner.Scan(
			&day,
			&item.Clicks,
			&item.BotClicks,
			&item.Visitors,
			&prevDay,
			&item.PreviousClicks,
			&item.PreviousBotClicks,
			&item.PreviousVisitors,
			&item.MA7Clicks,
			&item.MA7HumanClicks,
		); err != nil {
			return OrgOverviewDay{}, err
		}
		item.Day = link.DayStart(day)
		if prevDay.Valid {
			item.PreviousDay = link.DayStart(prevDay.Time)
		} else {
			item.PreviousDay = item.Day.AddDate(0, 0, -days)
		}
		return item, nil
	}, overviewDailyTrendSQL, prevFromKey, toKey, tenantID, int32(days), fromKey)
	if err != nil {
		return fmt.Errorf("org overview daily trend: %w", err)
	}
	out.Daily = items
	for _, d := range items {
		out.Summary.Clicks += d.Clicks
		out.Summary.BotClicks += d.BotClicks
		out.Summary.PreviousClicks += d.PreviousClicks
		out.Summary.PreviousBotClicks += d.PreviousBotClicks
		out.Summary.UniqueVisitors += d.Visitors
		out.Summary.PreviousUniqueVisitors += d.PreviousVisitors
	}
	out.Summary.ClicksChangePct = ComputeChangePct(out.Summary.Clicks, out.Summary.PreviousClicks)
	out.Summary.HumanClicksChangePct = ComputeChangePct(
		max(0, out.Summary.Clicks-out.Summary.BotClicks),
		max(0, out.Summary.PreviousClicks-out.Summary.PreviousBotClicks),
	)
	out.Summary.UniqueVisitorsChangePct = ComputeChangePct(out.Summary.UniqueVisitors, out.Summary.PreviousUniqueVisitors)
	return nil
}

type overviewDimensionRow struct {
	dimension      string
	value          string
	groupMask      int
	clicks         int64
	previousClicks int64
}

func readOverviewDimensionsTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	prevFromKey, fromKey, toKey string,
	dims *OrgOverviewDimensions,
) error {
	rows, err := pgdb.QueryAll(ctx, tx, func(scanner pgdb.RowScanner) (overviewDimensionRow, error) {
		var r overviewDimensionRow
		if err := scanner.Scan(&r.dimension, &r.value, &r.groupMask, &r.clicks, &r.previousClicks); err != nil {
			return overviewDimensionRow{}, err
		}
		return r, nil
	}, overviewDimensionsSQL, fromKey, tenantID, prevFromKey, toKey, int32(OverviewTopDimensionsLimit))
	if err != nil {
		return fmt.Errorf("org overview dimensions: %w", err)
	}

	for _, r := range rows {
		if r.groupMask == 1 {
			switch r.dimension {
			case click.DimensionReferrer:
				dims.ReferrersTotal = r.clicks
			case click.DimensionCountry:
				dims.CountriesTotal = r.clicks
			case click.DimensionBrowser:
				dims.BrowsersTotal = r.clicks
			case click.DimensionDevice:
				dims.DevicesTotal = r.clicks
			case click.DimensionOS:
				dims.OSTotal = r.clicks
			case click.DimensionTrigger:
				dims.TriggersTotal = r.clicks
			}
			continue
		}
		item := OrgOverviewDimensionItem{
			Value:          r.value,
			Clicks:         r.clicks,
			PreviousClicks: r.previousClicks,
		}
		switch r.dimension {
		case click.DimensionReferrer:
			dims.Referrers = append(dims.Referrers, item)
		case click.DimensionCountry:
			dims.Countries = append(dims.Countries, item)
		case click.DimensionBrowser:
			dims.Browsers = append(dims.Browsers, item)
		case click.DimensionDevice:
			dims.Devices = append(dims.Devices, item)
		case click.DimensionOS:
			dims.OS = append(dims.OS, item)
		case click.DimensionTrigger:
			dims.Triggers = append(dims.Triggers, item)
		}
	}
	return nil
}

func readOverviewTopLinksTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	now time.Time,
	prevFromKey, fromKey, toKey string,
	out *OrgOverview,
) error {
	items, err := pgdb.QueryAll(ctx, tx, func(scanner pgdb.RowScanner) (OrgOverviewTopLink, error) {
		var (
			item          OrgOverviewTopLink
			domainCol     sql.NullInt64
			expiresAt     sql.NullTime
			disabledAt    sql.NullTime
			bannedAt      sql.NullTime
			banReason     string
			lastClickedAt sql.NullTime
		)
		if err := scanner.Scan(
			&item.Rank,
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
			&item.Clicks,
			&item.BotClicks,
			&item.PreviousClicks,
			&item.PreviousBotClicks,
			&item.TotalClicks,
			&lastClickedAt,
		); err != nil {
			return OrgOverviewTopLink{}, err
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
		item.ClicksChangePct = ComputeChangePct(item.Clicks, item.PreviousClicks)
		return item, nil
	}, overviewTopLinksSQL, fromKey, tenantID, prevFromKey, toKey, int32(OverviewTopLinksLimit))
	if err != nil {
		return fmt.Errorf("org overview top links: %w", err)
	}
	if len(items) == 0 {
		return nil
	}

	linkIDs := make([]int64, len(items))
	for i := range items {
		linkIDs[i] = items[i].ID
	}
	tagsByLink, err := LoadOverviewTopLinkTagsTx(ctx, tx, tenantID, linkIDs)
	if err != nil {
		return fmt.Errorf("org overview top link tags: %w", err)
	}
	for i := range items {
		if tags := tagsByLink[items[i].ID]; len(tags) > 0 {
			items[i].Tags = tags
		}
	}
	out.TopLinks = items
	return nil
}

// LoadOverviewTopLinkTagsTx 在租户 RLS 只读事务内批量加载热门短链的标签列表，供单库 PG 与 OLAP 混合查询共用。
func LoadOverviewTopLinkTagsTx(ctx context.Context, tx *sql.Tx, tenantID int64, linkIDs []int64) (map[int64][]link.TagSummary, error) {
	if len(linkIDs) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, loadOverviewTopLinkTagsSQL, tenantID, linkIDs)
	if err != nil {
		return nil, fmt.Errorf("load link tags: %w", err)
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
			return nil, fmt.Errorf("load link tags: %w", err)
		}
		tag.Color = link.TagColor(color)
		out[linkID] = append(out[linkID], tag)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load link tags: %w", err)
	}
	return out, nil
}

type overviewTagRow struct {
	rank              int
	id                int64
	name              string
	color             string
	linkCount         int64
	activeLinkCount   int64
	clicks            int64
	botClicks         int64
	previousClicks    int64
	previousBotClicks int64
}

func readOverviewTagsTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	now time.Time,
	prevFromKey, fromKey, toKey string,
	out *OrgOverview,
) error {
	rows, err := pgdb.QueryAll(ctx, tx, func(scanner pgdb.RowScanner) (overviewTagRow, error) {
		var r overviewTagRow
		if err := scanner.Scan(
			&r.rank,
			&r.id,
			&r.name,
			&r.color,
			&r.linkCount,
			&r.activeLinkCount,
			&r.clicks,
			&r.botClicks,
			&r.previousClicks,
			&r.previousBotClicks,
		); err != nil {
			return overviewTagRow{}, err
		}
		return r, nil
	}, overviewTagBreakdownSQL, fromKey, tenantID, prevFromKey, toKey, now, int32(OverviewTopTagsLimit))
	if err != nil {
		return fmt.Errorf("org overview tags: %w", err)
	}

	for _, r := range rows {
		pct := ComputeChangePct(r.clicks, r.previousClicks)
		if r.id == 0 {
			out.Untagged = OrgOverviewUntaggedStats{
				LinkCount:         r.linkCount,
				ActiveLinkCount:   r.activeLinkCount,
				Clicks:            r.clicks,
				BotClicks:         r.botClicks,
				PreviousClicks:    r.previousClicks,
				PreviousBotClicks: r.previousBotClicks,
				ClicksChangePct:   pct,
			}
			continue
		}
		out.Tags = append(out.Tags, OrgOverviewTagStats{
			Rank:              r.rank,
			ID:                r.id,
			Name:              r.name,
			Color:             link.TagColor(r.color),
			LinkCount:         r.linkCount,
			ActiveLinkCount:   r.activeLinkCount,
			Clicks:            r.clicks,
			BotClicks:         r.botClicks,
			PreviousClicks:    r.previousClicks,
			PreviousBotClicks: r.previousBotClicks,
			ClicksChangePct:   pct,
		})
	}
	return nil
}
