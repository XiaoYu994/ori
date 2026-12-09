package linkpg

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"ori/internal/audit"
	"ori/internal/link"
	"ori/internal/platform/pgdb"
)

/*
管理接口的查询一律按 code + tenant_id 定位，并且不按 expires_at、disabled_at
或 banned_at 过滤：管理员能看到、修改和删除过期和停用的链接，被封禁的链接
照常返回但只能读。跳转视角仍然只看可跳转的链接。详见 docs/domains/links.md。

clicks_today 用左连接取 UTC 今天的行；没有点击时补 0。
左连接不会过滤掉链接，所以列表和详情仍然包含过期链接。
封禁的三个字段同有同无，由数据库 CHECK 保证。
*/
const (
	aliasedLinkColumns        = `l.id, l.domain_id, COALESCE(dm.host, ''), l.code, l.url, l.title, l.expires_at, l.created_at, l.tenant_id, l.created_by, l.version, l.disabled_at, l.deleted_at, l.banned_at, l.ban_reason, l.ban_source`
	adminLinkColumns          = aliasedLinkColumns + `, l.clicks, COALESCE(d.clicks, 0), l.unique_visitors, l.last_clicked_at, u.id, COALESCE(u.name, ''), COALESCE(u.email, '')`
	unclickedTodayLinkColumns = aliasedLinkColumns + `, l.clicks, 0::bigint, l.unique_visitors, l.last_clicked_at, u.id, COALESCE(u.name, ''), COALESCE(u.email, '')`
	zeroTodayLinkColumns      = aliasedLinkColumns + `, l.clicks, 0::bigint, 0::bigint, NULL::timestamptz, u.id, COALESCE(u.name, ''), COALESCE(u.email, '')`
	updAdminLinkColumns       = aliasedLinkColumns + `, l.clicks, l.unique_visitors, l.updated_at, l.last_clicked_at, u.id, COALESCE(u.name, ''), COALESCE(u.email, '')`
	todayJoin                 = ` LEFT JOIN link_clicks_daily d ON d.link_id = l.id AND d.day = (now() AT TIME ZONE 'UTC')::date`
	creatorJoin               = ` LEFT JOIN users u ON u.id = l.created_by`
	domainJoin                = ` LEFT JOIN domains dm ON dm.id = l.domain_id AND dm.deleted_at IS NULL`

	/*
		linkColumns 是 links 单表 RETURNING 的基础列，顺序不能改；
		再由外层 CTE 左连 domains 取回 DomainHost 后交给 scanLink 扫描。
	*/
	linkColumns = `id, domain_id, code, url, title, expires_at, created_at, tenant_id, created_by, version, disabled_at, deleted_at, banned_at, ban_reason, ban_source`

	/*
		statusFilter* 与 link.Link.Status(now) 的优先级严格一致（banned > disabled > expired > active），
		拆出独立条件避免用 OR 混合不同列破坏部分索引（迁移 014、024）与租户索引命中。
		按今日点击排序拆成两段有序索引扫描，消除旧版 LEFT JOIN + COALESCE 导致的整租户全量排序：
		1. 今日有点击段：以 link_clicks_daily 为驱动表，直接走 idx_link_clicks_daily_tenant_day_clicks；
		2. 今日 0 点击段：仅在第一段不足 limit 或游标已落入 clicks_today = 0 时，沿 idx_links_tenant_id 逆序补齐。
	*/
	statusFilterBannedSQL   = ` AND l.banned_at IS NOT NULL`
	statusFilterDisabledSQL = ` AND l.banned_at IS NULL AND l.disabled_at IS NOT NULL`
	statusFilterExpiredSQL  = ` AND l.banned_at IS NULL AND l.disabled_at IS NULL AND l.expires_at IS NOT NULL AND l.expires_at <= now()`
	statusFilterActiveSQL   = ` AND l.banned_at IS NULL AND l.disabled_at IS NULL AND (l.expires_at IS NULL OR l.expires_at > now())`

	listLinksBaseSQL = `SELECT ` + adminLinkColumns + `
FROM links l` + todayJoin + creatorJoin + domainJoin + `
WHERE l.tenant_id = $1 AND l.deleted_at IS NULL`

	listLinksNoAnalyticsBaseSQL = `SELECT ` + zeroTodayLinkColumns + `
FROM links l` + creatorJoin + domainJoin + `
WHERE l.tenant_id = $1 AND l.deleted_at IS NULL`

	listTrashedLinksBaseSQL = `SELECT ` + adminLinkColumns + `
FROM links l` + todayJoin + creatorJoin + domainJoin + `
WHERE l.tenant_id = $1 AND l.deleted_at IS NOT NULL`

	listTrashedLinksNoAnalyticsBaseSQL = `SELECT ` + zeroTodayLinkColumns + `
FROM links l` + creatorJoin + domainJoin + `
WHERE l.tenant_id = $1 AND l.deleted_at IS NOT NULL`

	listClickedTodayBaseSQL = `SELECT ` + adminLinkColumns + `
FROM link_clicks_daily d
JOIN links l ON l.id = d.link_id` + creatorJoin + domainJoin + `
WHERE d.tenant_id = $1
  AND d.day = (now() AT TIME ZONE 'UTC')::date
  AND l.tenant_id = $1
  AND l.deleted_at IS NULL`

	listUnclickedTodayBaseSQL = `SELECT ` + unclickedTodayLinkColumns + `
FROM links l` + creatorJoin + domainJoin + `
WHERE l.tenant_id = $1 AND l.deleted_at IS NULL`

	notExistsClickedTodaySQL = `
  AND NOT EXISTS (
      SELECT 1
      FROM link_clicks_daily d
      WHERE d.link_id = l.id
        AND d.day = (now() AT TIME ZONE 'UTC')::date
  )`

	getForTenantBaseSQL = `SELECT ` + adminLinkColumns + `
FROM links l` + todayJoin + creatorJoin + domainJoin + `
WHERE l.code = $1 AND l.tenant_id = $2 AND l.deleted_at IS NULL`

	getForTenantNoAnalyticsBaseSQL = `SELECT ` + zeroTodayLinkColumns + `
FROM links l` + creatorJoin + domainJoin + `
WHERE l.code = $1 AND l.tenant_id = $2 AND l.deleted_at IS NULL`

	/*
		用 COALESCE / CASE 而不是读-改-写：没传的字段保持原值（url / title 用 COALESCE，可空 expires_at 用 $3/$4）。
		清空 expires_at 时 $4 为 NULL；重复停用保留第一次的时间，启用把 disabled_at 清成 NULL。
		调用方先在事务内 FOR UPDATE 校验归属、封禁与乐观锁版本号，再执行单表更新并递增 version。
	*/
	peekLinkForTenantUpdateBaseSQL = `SELECT l.id, l.domain_id
FROM links l
WHERE l.code = $1 AND l.tenant_id = $2 AND l.deleted_at IS NULL`

	lockLinkForTenantUpdateBaseSQL = `SELECT l.id, l.domain_id, COALESCE(dm.host, ''), l.url, (l.banned_at IS NOT NULL), l.version
FROM links l` + domainJoin + `
WHERE l.code = $1 AND l.tenant_id = $2 AND l.deleted_at IS NULL`

	updateLinkRowSQL = `WITH upd AS (
    UPDATE links
    SET url = COALESCE($1::text, url),
        title = COALESCE($2::text, title),
        expires_at = CASE WHEN $3 THEN $4::timestamptz ELSE expires_at END,
        disabled_at = CASE WHEN NOT $5 THEN disabled_at
                           WHEN $6 THEN COALESCE(disabled_at, now())
                           ELSE NULL END,
        version = version + 1,
        updated_at = now()
    WHERE id = $7 AND deleted_at IS NULL AND version = $8
    RETURNING ` + linkColumns + `, clicks, unique_visitors, updated_at, last_clicked_at
)
SELECT ` + updAdminLinkColumns + `
FROM upd l` + creatorJoin + domainJoin

	peekActiveLinkForTenantLifecycleBaseSQL = `SELECT l.id, l.domain_id
FROM links l
WHERE l.code = $1 AND l.tenant_id = $2 AND l.deleted_at IS NULL`

	lockActiveLinkForTenantLifecycleBaseSQL = `SELECT l.id, l.domain_id, COALESCE(dm.host, ''), l.url, (l.banned_at IS NOT NULL), (l.deleted_at IS NOT NULL)
FROM links l` + domainJoin + `
WHERE l.code = $1 AND l.tenant_id = $2 AND l.deleted_at IS NULL`

	peekTrashedLinkForTenantLifecycleBaseSQL = `SELECT l.id, l.domain_id
FROM links l
WHERE l.code = $1 AND l.tenant_id = $2 AND l.deleted_at IS NOT NULL`

	lockTrashedLinkForTenantLifecycleBaseSQL = `SELECT l.id, l.domain_id, COALESCE(dm.host, ''), l.url, (l.banned_at IS NOT NULL), (l.deleted_at IS NOT NULL)
FROM links l` + domainJoin + `
WHERE l.code = $1 AND l.tenant_id = $2 AND l.deleted_at IS NOT NULL`

	peekBannedLinkForTenantLifecycleBaseSQL = `SELECT l.id, l.domain_id
FROM links l
WHERE l.code = $1 AND l.tenant_id = $2 AND l.banned_at IS NOT NULL`

	lockBannedLinkForTenantLifecycleBaseSQL = `SELECT l.id, l.domain_id, COALESCE(dm.host, ''), l.url, (l.banned_at IS NOT NULL), (l.deleted_at IS NOT NULL)
FROM links l` + domainJoin + `
WHERE l.code = $1 AND l.tenant_id = $2 AND l.banned_at IS NOT NULL`

	lockDomainForTenantShareSQL = `SELECT host, status, (deleted_at IS NOT NULL)
FROM domains
WHERE id = $1 AND tenant_id = $2
FOR SHARE`

	peekVerifiedDomainByHostSQL = `SELECT id, tenant_id
FROM domains
WHERE host = $1 AND status = 'verified' AND deleted_at IS NULL`

	lockVerifiedDomainByHostForShareSQL = peekVerifiedDomainByHostSQL + `
FOR SHARE`

	existsActiveDomainByHostSQL = `SELECT EXISTS (
    SELECT 1
    FROM domains
    WHERE host = $1 AND deleted_at IS NULL
)`

	lockActiveDomainsByHostForShareSQL = `SELECT id, tenant_id, status
FROM domains
WHERE host = $1 AND deleted_at IS NULL
ORDER BY id ASC
FOR SHARE`

	peekDefaultLinkTenantIDSQL = `SELECT tenant_id
FROM links
WHERE COALESCE(domain_id, 0) = 0 AND code = $1`

	lockTenantActiveForShareSQL = `SELECT (deleted_at IS NOT NULL)
FROM tenants
WHERE id = $1
FOR SHARE`

	peekLinkDomainIDByIDSQL = `SELECT domain_id
FROM links
WHERE id = $1`

	lockDomainByIDForShareSQL = `SELECT host, status, (deleted_at IS NOT NULL)
FROM domains
WHERE id = $1
FOR SHARE`

	softDeleteLinkRowSQL = `UPDATE links
SET deleted_at = now(),
    updated_at = now()
WHERE id = $1 AND deleted_at IS NULL AND banned_at IS NULL
RETURNING deleted_at`

	restoreLinkRowSQL = `WITH upd AS (
    UPDATE links
    SET deleted_at = NULL,
        version = version + 1,
        updated_at = now()
    WHERE id = $1 AND deleted_at IS NOT NULL AND banned_at IS NULL
    RETURNING ` + linkColumns + `, clicks, unique_visitors, updated_at, last_clicked_at
)
SELECT ` + updAdminLinkColumns + `
FROM upd l` + creatorJoin + domainJoin

	permanentDeleteLinkRowSQL = `DELETE FROM links
WHERE id = $1 AND deleted_at IS NOT NULL AND banned_at IS NULL
RETURNING now()`

	cleanupTrashedLinksSQL = `WITH del AS (
    DELETE FROM links
    WHERE id IN (
        SELECT id
        FROM links
        WHERE deleted_at IS NOT NULL
          AND deleted_at < now() - ($1::bigint * interval '1 microsecond')
        ORDER BY deleted_at, id
        LIMIT $2
        FOR UPDATE SKIP LOCKED
    )
    RETURNING tenant_id, id, domain_id, code, url, now() AS purged_at
)
SELECT del.tenant_id, del.id, del.domain_id, COALESCE(dm.host, ''), del.code, del.url, del.purged_at
FROM del
LEFT JOIN domains dm ON dm.id = del.domain_id AND dm.deleted_at IS NULL`

	cleanupInsertAuditLogsSQL = `INSERT INTO audit_logs (tenant_id, actor_kind, actor_id, action, target_type, target_id, request_id, metadata)
SELECT u.tenant_id, $1::text, $2::bigint, $3::text, $4::text, u.target_id, $5::text, u.metadata::jsonb
FROM unnest($6::bigint[], $7::text[], $8::text[]) AS u(tenant_id, target_id, metadata)`

	selectTodayLinkClicksSQL = `SELECT COALESCE((
    SELECT clicks
    FROM link_clicks_daily
    WHERE link_id = $1
      AND day = (now() AT TIME ZONE 'UTC')::date
), 0)`

	lockDefaultLinkForUpdateSQL = `SELECT ` + aliasedLinkColumns + `
FROM links l` + domainJoin + `
WHERE COALESCE(l.domain_id, 0) = 0 AND l.code = $1
FOR UPDATE OF l`

	lockCustomLinkForUpdateSQL = `SELECT ` + aliasedLinkColumns + `
FROM links l` + domainJoin + `
WHERE COALESCE(l.domain_id, 0) = $1 AND l.code = $2
FOR UPDATE OF l`

	lockLinkByIDForUpdateSQL = `SELECT ` + aliasedLinkColumns + `
FROM links l` + domainJoin + `
WHERE l.id = $1
FOR UPDATE OF l`

	banLinkRowSQL = `WITH upd AS (
    UPDATE links
    SET banned_at = now(),
        ban_reason = $1,
        ban_source = $2,
        deleted_at = NULL,
        version = version + 1,
        updated_at = now()
    WHERE id = $3
    RETURNING ` + linkColumns + `
)
SELECT ` + aliasedLinkColumns + `
FROM upd l` + domainJoin

	unbanLinkRowSQL = `WITH upd AS (
    UPDATE links
    SET banned_at = NULL,
        ban_reason = NULL,
        ban_source = NULL,
        version = version + 1,
        updated_at = now()
    WHERE id = $1
    RETURNING ` + linkColumns + `, updated_at
)
SELECT ` + aliasedLinkColumns + `, l.updated_at
FROM upd l` + domainJoin
)

// rowScanner 让 QueryRow 和 Rows 共用一段扫描逻辑。
type rowScanner = pgdb.RowScanner

func nullableTextParam(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func scanCreator(creatorID sql.NullInt64, name, email string) *link.Creator {
	if !creatorID.Valid {
		return nil
	}
	return &link.Creator{
		ID:    creatorID.Int64,
		Name:  name,
		Email: email,
	}
}

func scanUpdatedAdminLink(scanner rowScanner) (*link.AdminLink, time.Time, error) {
	var (
		got           link.AdminLink
		updatedAt     time.Time
		lastClickedAt sql.NullTime
		creatorID     sql.NullInt64
		creatorName   string
		creatorEmail  string
	)
	base, err := scanLink(scanner, &got.Clicks, &got.UniqueVisitors, &updatedAt, &lastClickedAt, &creatorID, &creatorName, &creatorEmail)
	if err != nil {
		return nil, time.Time{}, err
	}
	got.Link = *base
	got.LastClickedAt = nullTimeUTC(lastClickedAt)
	got.Creator = scanCreator(creatorID, creatorName, creatorEmail)
	return &got, updatedAt.UTC(), nil
}

/*
appendDomainIDFilter 为租户 RLS 查询追加可选域名作用域过滤。
PG 17 在 ori_tenant RLS 下将 COALESCE(l.domain_id, 0) 视为非 leakproof 无法下推 uq_links_domain_code，
因此租户作用域点查与批量加锁依赖 idx_links_tenant_code (tenant_id, code)，列表按域筛选依赖 idx_links_tenant_domain_id，
统一保持原始 l.domain_id IS NULL / l.domain_id = $N 谓词即可。
*/
func appendDomainIDFilter(b *strings.Builder, args *[]any, domainID *int64) error {
	if domainID == nil {
		return nil
	}
	if *domainID < 0 {
		return fmt.Errorf("invalid domain_id %d", *domainID)
	}
	if *domainID == 0 {
		b.WriteString(` AND l.domain_id IS NULL`)
		return nil
	}
	*args = append(*args, *domainID)
	fmt.Fprintf(b, ` AND l.domain_id = $%d`, len(*args))
	return nil
}

func buildGetForTenantQuery(code string, tenantID int64, domainID *int64, analyticsEnabled bool) (string, []any, error) {
	var b strings.Builder
	if !analyticsEnabled {
		b.WriteString(getForTenantNoAnalyticsBaseSQL)
	} else {
		b.WriteString(getForTenantBaseSQL)
	}
	args := []any{code, tenantID}
	if err := appendDomainIDFilter(&b, &args, domainID); err != nil {
		return "", nil, err
	}
	if domainID == nil {
		b.WriteString("\nORDER BY l.id ASC\nLIMIT 2")
	} else {
		b.WriteString("\nLIMIT 1")
	}
	return b.String(), args, nil
}

/*
GetForTenant 按短码、可选域名和租户查一条未删除链接，包含已过期链接。
已软删除、不存在、domain_id 不存在和其他租户的链接都返回 link.ErrNotFound；
未传 domain_id 且同短码在多个域名下同时存在时返回 link.ErrAmbiguousCode。
*/
func (s *Store) GetForTenant(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error) {
	if tenantID <= 0 || (domainID != nil && *domainID < 0) {
		return nil, link.ErrNotFound
	}
	query, args, err := buildGetForTenantQuery(code, tenantID, domainID, s.analyticsEnabled)
	if err != nil {
		return nil, link.ErrNotFound
	}

	var got *link.AdminLink
	err = s.withTenantReadTx(ctx, tenantID, func(tx *sql.Tx) error {
		items, qErr := queryAdminLinks(ctx, tx, 2, query, args...)
		if qErr != nil {
			return fmt.Errorf("get link for tenant: %w", qErr)
		}
		if len(items) == 0 {
			return link.ErrNotFound
		}
		if domainID == nil && len(items) > 1 {
			return link.ErrAmbiguousCode
		}
		scanned := &items[0]
		byLinkID, tagErr := loadLinkTagsBatchTx(ctx, tx, tenantID, []int64{scanned.ID})
		if tagErr != nil {
			return fmt.Errorf("get link for tenant: %w", tagErr)
		}
		scanned.Tags = byLinkID[scanned.ID]
		got = scanned
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

// searchCandidateLimit 限制 RLS 安全探针单次返回的最大候选主键数；超过说明命中过宽，自动回退外层既有排序索引。
const searchCandidateLimit = 1000

const probeSearchLinkIDsSQL = `SELECT id FROM ori_search_link_ids($1, $2, $3)`

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func appendLinkFilters(b *strings.Builder, args *[]any, status link.Status, domainID *int64, query string, candidateIDs []int64, useCandidates bool, tagIDs []int64, tagMode link.TagMatchMode) error {
	if err := appendDomainIDFilter(b, args, domainID); err != nil {
		return err
	}
	if status != "" {
		switch status {
		case link.StatusBanned:
			b.WriteString(statusFilterBannedSQL)
		case link.StatusDisabled:
			b.WriteString(statusFilterDisabledSQL)
		case link.StatusExpired:
			b.WriteString(statusFilterExpiredSQL)
		case link.StatusActive:
			b.WriteString(statusFilterActiveSQL)
		default:
			return fmt.Errorf("list links: invalid status %q", status)
		}
	}
	if query != "" {
		*args = append(*args, "%"+likeEscaper.Replace(query)+"%")
		idx := len(*args)
		fmt.Fprintf(b, ` AND (l.code ILIKE $%d OR l.url ILIKE $%d OR l.title ILIKE $%d)`, idx, idx, idx)
		if useCandidates && len(candidateIDs) > 0 {
			*args = append(*args, candidateIDs)
			fmt.Fprintf(b, ` AND l.id = ANY($%d::bigint[])`, len(*args))
		}
	}
	switch {
	case len(tagIDs) == 1:
		*args = append(*args, tagIDs[0])
		fmt.Fprintf(b, ` AND EXISTS (SELECT 1 FROM link_tags lt WHERE lt.tenant_id = $1 AND lt.link_id = l.id AND lt.tag_id = $%d)`, len(*args))
	case len(tagIDs) > 1 && tagMode == link.TagMatchAny:
		*args = append(*args, tagIDs)
		fmt.Fprintf(b, ` AND EXISTS (SELECT 1 FROM link_tags lt WHERE lt.tenant_id = $1 AND lt.link_id = l.id AND lt.tag_id = ANY($%d::bigint[]))`, len(*args))
	case len(tagIDs) > 1:
		*args = append(*args, tagIDs, len(tagIDs))
		fmt.Fprintf(b, ` AND l.id IN (SELECT lt.link_id FROM link_tags lt WHERE lt.tenant_id = $1 AND lt.tag_id = ANY($%d::bigint[]) GROUP BY lt.link_id HAVING COUNT(*) = $%d)`, len(*args)-1, len(*args))
	}
	return nil
}

// hasTrgmWord 判断检索词是否包含至少 3 个连续字母/数字字符，低于该阈值 pg_trgm 无法抽取三元组。
func hasTrgmWord(q string) bool {
	run := 0
	for _, r := range q {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			run++
			if run >= 3 {
				return true
			}
			continue
		}
		run = 0
	}
	return false
}

// probeSearchLinkIDsTx 调用只读 SECURITY DEFINER 探针利用 idx_links_search_trgm 预先收敛候选短链主键。
func probeSearchLinkIDsTx(ctx context.Context, tx *sql.Tx, query string, trashed bool) ([]int64, bool, error) {
	if query == "" || !hasTrgmWord(query) {
		return nil, false, nil
	}
	pattern := "%" + likeEscaper.Replace(query) + "%"
	rows, err := tx.QueryContext(ctx, probeSearchLinkIDsSQL, pattern, trashed, searchCandidateLimit+1)
	if err != nil {
		return nil, false, fmt.Errorf("list links: search candidate probe: %w", err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]int64, 0, 32)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, false, fmt.Errorf("list links: scan search candidate id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("list links: iterate search candidate ids: %w", err)
	}
	if len(ids) > searchCandidateLimit {
		return nil, false, nil
	}
	return ids, true, nil
}

func buildListLinksQuery(sort link.Sort, cursor *link.ListCursor, tenantID int64, limit int, status link.Status, domainID *int64, query string, candidateIDs []int64, useCandidates bool, tagIDs []int64, tagMode link.TagMatchMode, includeAnalytics bool) (string, []any, error) {
	var b strings.Builder
	var args []any
	var orderBy string

	baseSQL := listLinksBaseSQL
	if !includeAnalytics {
		baseSQL = listLinksNoAnalyticsBaseSQL
	}

	switch sort {
	case link.SortID:
		b.WriteString(baseSQL)
		args = []any{tenantID}
		if cursor != nil {
			args = append(args, cursor.ID)
			fmt.Fprintf(&b, " AND l.id < $%d", len(args))
		}
		orderBy = "\nORDER BY l.id DESC\nLIMIT $%d"
	case link.SortClicks:
		b.WriteString(baseSQL)
		args = []any{tenantID}
		if cursor != nil {
			args = append(args, cursor.Clicks, cursor.ID)
			fmt.Fprintf(&b, " AND (l.clicks, l.id) < ($%d, $%d)", len(args)-1, len(args))
		}
		orderBy = "\nORDER BY l.clicks DESC, l.id DESC\nLIMIT $%d"
	case link.SortUniqueVisitors:
		b.WriteString(baseSQL)
		args = []any{tenantID}
		if cursor != nil {
			args = append(args, cursor.UniqueVisitors, cursor.ID)
			fmt.Fprintf(&b, " AND (l.unique_visitors, l.id) < ($%d, $%d)", len(args)-1, len(args))
		}
		orderBy = "\nORDER BY l.unique_visitors DESC, l.id DESC\nLIMIT $%d"
	default:
		return "", nil, fmt.Errorf("list links: unknown sort %q", sort)
	}

	if err := appendLinkFilters(&b, &args, status, domainID, query, candidateIDs, useCandidates, tagIDs, tagMode); err != nil {
		return "", nil, err
	}
	args = append(args, limit)
	fmt.Fprintf(&b, orderBy, len(args))
	return b.String(), args, nil
}

func buildListTrashedLinksQuery(cursor *link.ListCursor, tenantID int64, limit int, domainID *int64, query string, candidateIDs []int64, useCandidates bool, tagIDs []int64, tagMode link.TagMatchMode, includeAnalytics bool) (string, []any, error) {
	var b strings.Builder
	if includeAnalytics {
		b.WriteString(listTrashedLinksBaseSQL)
	} else {
		b.WriteString(listTrashedLinksNoAnalyticsBaseSQL)
	}
	args := []any{tenantID}
	if cursor != nil {
		if cursor.DeletedAt == nil || cursor.DeletedAt.IsZero() || cursor.ID <= 0 {
			return "", nil, fmt.Errorf("list trashed links: invalid cursor")
		}
		args = append(args, cursor.DeletedAt.UTC(), cursor.ID)
		fmt.Fprintf(&b, "\n  AND (l.deleted_at, l.id) < ($%d, $%d)", len(args)-1, len(args))
	}
	if err := appendLinkFilters(&b, &args, "", domainID, query, candidateIDs, useCandidates, tagIDs, tagMode); err != nil {
		return "", nil, err
	}
	args = append(args, limit)
	fmt.Fprintf(&b, "\nORDER BY l.deleted_at DESC, l.id DESC\nLIMIT $%d", len(args))
	return b.String(), args, nil
}

func buildClickedTodayQuery(cursor *link.ListCursor, tenantID int64, limit int, status link.Status, domainID *int64, query string, candidateIDs []int64, useCandidates bool, tagIDs []int64, tagMode link.TagMatchMode) (string, []any, error) {
	var b strings.Builder
	b.WriteString(listClickedTodayBaseSQL)
	args := []any{tenantID}
	if cursor != nil {
		args = append(args, cursor.ClicksToday, cursor.ID)
		fmt.Fprintf(&b, "\n  AND (d.clicks, d.link_id) < ($%d, $%d)", len(args)-1, len(args))
	}
	if err := appendLinkFilters(&b, &args, status, domainID, query, candidateIDs, useCandidates, tagIDs, tagMode); err != nil {
		return "", nil, err
	}
	args = append(args, limit)
	fmt.Fprintf(&b, "\nORDER BY d.clicks DESC, d.link_id DESC\nLIMIT $%d", len(args))
	return b.String(), args, nil
}

func buildUnclickedTodayQuery(afterID *int64, tenantID int64, limit int, status link.Status, domainID *int64, query string, candidateIDs []int64, useCandidates bool, tagIDs []int64, tagMode link.TagMatchMode) (string, []any, error) {
	var b strings.Builder
	b.WriteString(listUnclickedTodayBaseSQL)
	args := []any{tenantID}
	if afterID != nil {
		args = append(args, *afterID)
		fmt.Fprintf(&b, "\n  AND l.id < $%d", len(args))
	}
	b.WriteString(notExistsClickedTodaySQL)
	if err := appendLinkFilters(&b, &args, status, domainID, query, candidateIDs, useCandidates, tagIDs, tagMode); err != nil {
		return "", nil, err
	}
	args = append(args, limit)
	fmt.Fprintf(&b, "\nORDER BY l.id DESC\nLIMIT $%d", len(args))
	return b.String(), args, nil
}

/*
List 返回租户的链接，包含已过期链接，按 opts.Sort 固定降序，并支持按状态、域名、关键词与多标签交集/并集筛选；
当 opts.Trashed 为 true 时独立扫描回收站（按 deleted_at DESC, id DESC 排序，不支持 status 与按点击排序）。
*/
func (s *Store) List(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
	if opts.Limit <= 0 {
		return nil, fmt.Errorf("list links: limit must be positive")
	}
	normTagIDs, err := link.NormalizeTagIDs(opts.TagIDs, link.MaxTagFilterIDs)
	if err != nil {
		return nil, err
	}
	if opts.TagMode != "" && !opts.TagMode.Valid() {
		return nil, fmt.Errorf("list links: invalid tag mode %q", opts.TagMode)
	}
	if opts.TenantID <= 0 {
		if opts.DomainID != nil && *opts.DomainID < 0 {
			return nil, fmt.Errorf("list links: invalid domain_id %d", *opts.DomainID)
		}
		return []link.AdminLink{}, nil
	}

	if opts.Trashed {
		if opts.Status != "" {
			return nil, fmt.Errorf("list links: status filter is not supported for trashed links")
		}
		if opts.Sort != "" && opts.Sort != link.SortID {
			return nil, fmt.Errorf("list links: sort %q is not supported for trashed links", opts.Sort)
		}
		// 预先校验游标与 domain_id 格式，避免进入事务后再失败。
		if _, _, err := buildListTrashedLinksQuery(opts.Cursor, opts.TenantID, opts.Limit, opts.DomainID, "", nil, false, normTagIDs, opts.TagMode, s.analyticsEnabled); err != nil {
			return nil, err
		}
		var out []link.AdminLink
		if err := s.withTenantReadTx(ctx, opts.TenantID, func(tx *sql.Tx) error {
			var (
				candidateIDs  []int64
				useCandidates bool
			)
			if !opts.SkipSearchProbe {
				var pErr error
				candidateIDs, useCandidates, pErr = probeSearchLinkIDsTx(ctx, tx, opts.Query, true)
				if pErr != nil {
					return pErr
				}
				if useCandidates && len(candidateIDs) == 0 {
					out = []link.AdminLink{}
					return nil
				}
			}
			query, args, qErr := buildListTrashedLinksQuery(opts.Cursor, opts.TenantID, opts.Limit, opts.DomainID, opts.Query, candidateIDs, useCandidates, normTagIDs, opts.TagMode, s.analyticsEnabled)
			if qErr != nil {
				return qErr
			}
			items, qErr := queryAdminLinks(ctx, tx, opts.Limit, query, args...)
			if qErr != nil {
				return qErr
			}
			if err := hydrateAdminLinksTagsTx(ctx, tx, opts.TenantID, items); err != nil {
				return fmt.Errorf("list trashed links: %w", err)
			}
			out = items
			return nil
		}); err != nil {
			return nil, err
		}
		return out, nil
	}

	if opts.Status != "" && !opts.Status.Valid() {
		return nil, fmt.Errorf("list links: invalid status %q", opts.Status)
	}

	if !s.analyticsEnabled && (opts.Sort == link.SortClicks || opts.Sort == link.SortClicksToday || opts.Sort == link.SortUniqueVisitors) {
		return nil, fmt.Errorf("list links: %w", link.ErrAnalyticsDisabled)
	}
	if opts.Sort == link.SortClicksToday {
		return s.listByClicksToday(ctx, opts, normTagIDs)
	}

	// 预先校验 sort 与 domain_id 参数，不改变原有无效 sort 的同步错误行为。
	if _, _, err := buildListLinksQuery(opts.Sort, opts.Cursor, opts.TenantID, opts.Limit, opts.Status, opts.DomainID, "", nil, false, normTagIDs, opts.TagMode, s.analyticsEnabled); err != nil {
		return nil, err
	}
	var out []link.AdminLink
	if err := s.withTenantReadTx(ctx, opts.TenantID, func(tx *sql.Tx) error {
		var (
			candidateIDs  []int64
			useCandidates bool
		)
		if !opts.SkipSearchProbe {
			var pErr error
			candidateIDs, useCandidates, pErr = probeSearchLinkIDsTx(ctx, tx, opts.Query, false)
			if pErr != nil {
				return pErr
			}
			if useCandidates && len(candidateIDs) == 0 {
				out = []link.AdminLink{}
				return nil
			}
		}
		query, args, qErr := buildListLinksQuery(opts.Sort, opts.Cursor, opts.TenantID, opts.Limit, opts.Status, opts.DomainID, opts.Query, candidateIDs, useCandidates, normTagIDs, opts.TagMode, s.analyticsEnabled)
		if qErr != nil {
			return qErr
		}
		items, qErr := queryAdminLinks(ctx, tx, opts.Limit, query, args...)
		if qErr != nil {
			return qErr
		}
		if err := hydrateAdminLinksTagsTx(ctx, tx, opts.TenantID, items); err != nil {
			return fmt.Errorf("list links: %w", err)
		}
		out = items
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) listByClicksToday(ctx context.Context, opts link.ListOptions, tagIDs []int64) ([]link.AdminLink, error) {
	if opts.DomainID != nil && *opts.DomainID < 0 {
		return nil, fmt.Errorf("list links: invalid domain_id %d", *opts.DomainID)
	}
	// 游标已经落入今日 0 点击段时，跳过 link_clicks_daily 直接按 links (tenant_id, id DESC) 翻页。
	if opts.Cursor != nil && opts.Cursor.ClicksToday <= 0 {
		afterID := opts.Cursor.ID
		var out []link.AdminLink
		if err := s.withTenantReadTx(ctx, opts.TenantID, func(tx *sql.Tx) error {
			var (
				candidateIDs  []int64
				useCandidates bool
			)
			if !opts.SkipSearchProbe {
				var pErr error
				candidateIDs, useCandidates, pErr = probeSearchLinkIDsTx(ctx, tx, opts.Query, false)
				if pErr != nil {
					return pErr
				}
				if useCandidates && len(candidateIDs) == 0 {
					out = []link.AdminLink{}
					return nil
				}
			}
			query, args, qErr := buildUnclickedTodayQuery(&afterID, opts.TenantID, opts.Limit, opts.Status, opts.DomainID, opts.Query, candidateIDs, useCandidates, tagIDs, opts.TagMode)
			if qErr != nil {
				return qErr
			}
			items, qErr := queryAdminLinks(ctx, tx, opts.Limit, query, args...)
			if qErr != nil {
				return qErr
			}
			if err := hydrateAdminLinksTagsTx(ctx, tx, opts.TenantID, items); err != nil {
				return fmt.Errorf("list links: %w", err)
			}
			out = items
			return nil
		}); err != nil {
			return nil, err
		}
		return out, nil
	}

	var result []link.AdminLink
	err := s.withTenantTx(ctx, opts.TenantID, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	}, func(tx *sql.Tx) error {
		var (
			candidateIDs  []int64
			useCandidates bool
		)
		if !opts.SkipSearchProbe {
			var pErr error
			candidateIDs, useCandidates, pErr = probeSearchLinkIDsTx(ctx, tx, opts.Query, false)
			if pErr != nil {
				return pErr
			}
			if useCandidates && len(candidateIDs) == 0 {
				result = []link.AdminLink{}
				return nil
			}
		}
		query, args, err := buildClickedTodayQuery(opts.Cursor, opts.TenantID, opts.Limit, opts.Status, opts.DomainID, opts.Query, candidateIDs, useCandidates, tagIDs, opts.TagMode)
		if err != nil {
			return err
		}
		items, err := queryAdminLinks(ctx, tx, opts.Limit, query, args...)
		if err != nil {
			return err
		}

		if remaining := opts.Limit - len(items); remaining > 0 {
			unclickedQuery, unclickedArgs, err := buildUnclickedTodayQuery(nil, opts.TenantID, remaining, opts.Status, opts.DomainID, opts.Query, candidateIDs, useCandidates, tagIDs, opts.TagMode)
			if err != nil {
				return err
			}
			more, err := queryAdminLinks(ctx, tx, remaining, unclickedQuery, unclickedArgs...)
			if err != nil {
				return err
			}
			items = append(items, more...)
		}
		if err := hydrateAdminLinksTagsTx(ctx, tx, opts.TenantID, items); err != nil {
			return fmt.Errorf("list links: %w", err)
		}
		result = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

type queryContexter = pgdb.Querier

func queryAdminLinks(ctx context.Context, q queryContexter, capHint int, query string, args ...any) ([]link.AdminLink, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanAdminLinks(rows, capHint)
}

func scanAdminLinks(rows *sql.Rows, capHint int) ([]link.AdminLink, error) {
	result := make([]link.AdminLink, 0, capHint)
	for rows.Next() {
		got, err := scanAdminLink(rows)
		if err != nil {
			return nil, fmt.Errorf("list links: %w", err)
		}
		result = append(result, *got)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	return result, nil
}

type lockedTenantLink struct {
	id         int64
	domainID   *int64
	domainHost string
	url        string
	banned     bool
	deleted    bool
	version    int
}

type lockedDomainState struct {
	found   bool
	deleted bool
	host    string
	status  link.DomainStatus
}

func (d lockedDomainState) verifyActive() error {
	if !d.found || d.deleted {
		return link.ErrDomainNotFound
	}
	if d.status != link.DomainStatusVerified {
		return link.ErrDomainNotVerified
	}
	return nil
}

func (d lockedDomainState) cacheHost() (string, bool) {
	if !d.found || d.deleted {
		return "", false
	}
	return d.host, true
}

func buildLockLinkForTenantQuery(baseSQL, code string, tenantID int64, domainID *int64, forUpdate bool) (string, []any, error) {
	var b strings.Builder
	b.WriteString(baseSQL)
	args := []any{code, tenantID}
	if err := appendDomainIDFilter(&b, &args, domainID); err != nil {
		return "", nil, err
	}
	if domainID == nil {
		b.WriteString("\nORDER BY l.id ASC\nLIMIT 2")
	} else {
		b.WriteString("\nLIMIT 1")
	}
	if forUpdate {
		b.WriteString("\nFOR UPDATE OF l")
	}
	return b.String(), args, nil
}

func peekLinkDomainForTenantOpTx(ctx context.Context, tx *sql.Tx, peekBaseSQL, code string, tenantID int64) (*int64, error) {
	query, args, err := buildLockLinkForTenantQuery(peekBaseSQL, code, tenantID, nil, false)
	if err != nil {
		return nil, link.ErrNotFound
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var (
		count    int
		domainID *int64
	)
	for rows.Next() {
		var (
			id        int64
			domainCol sql.NullInt64
		)
		if err := rows.Scan(&id, &domainCol); err != nil {
			return nil, err
		}
		count++
		if count == 1 && domainCol.Valid {
			did := domainCol.Int64
			domainID = &did
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, link.ErrNotFound
	}
	if count > 1 {
		return nil, link.ErrAmbiguousCode
	}
	return domainID, nil
}

func lockTenantDomainForShareTx(ctx context.Context, tx *sql.Tx, tenantID, domainID int64) (lockedDomainState, error) {
	var (
		host    string
		status  string
		deleted bool
	)
	err := tx.QueryRowContext(ctx, lockDomainForTenantShareSQL, domainID, tenantID).Scan(&host, &status, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return lockedDomainState{found: false, deleted: true}, nil
	}
	if err != nil {
		return lockedDomainState{}, err
	}
	return lockedDomainState{
		found:   true,
		deleted: deleted,
		host:    host,
		status:  link.DomainStatus(status),
	}, nil
}

/*
lockLinkWithDomainForTenantOpTx 严格按 domains FOR SHARE -> links FOR UPDATE 顺序加锁，
与 Create / DeleteDomain 的锁序保持一致以消除并发 AB-BA 死锁：
  - 调用方已传 domainID > 0 时直接先锁对应 domains 行；
  - 调用方未传 domainID 时先做无锁窥探拿到目标 domain_id 再锁 domains，最后再加锁 links 并校验归属一致。
*/
func lockLinkWithDomainForTenantOpTx(
	ctx context.Context,
	tx *sql.Tx,
	peekBaseSQL, lockBaseSQL string,
	withVersion bool,
	code string,
	tenantID int64,
	domainID *int64,
) (lockedTenantLink, lockedDomainState, error) {
	if domainID != nil && *domainID < 0 {
		return lockedTenantLink{}, lockedDomainState{}, link.ErrNotFound
	}
	var targetDomainID *int64
	switch {
	case domainID == nil:
		peeked, err := peekLinkDomainForTenantOpTx(ctx, tx, peekBaseSQL, code, tenantID)
		if err != nil {
			return lockedTenantLink{}, lockedDomainState{}, err
		}
		targetDomainID = peeked
	case *domainID > 0:
		did := *domainID
		targetDomainID = &did
	}

	var domState lockedDomainState
	if targetDomainID != nil {
		var err error
		domState, err = lockTenantDomainForShareTx(ctx, tx, tenantID, *targetDomainID)
		if err != nil {
			return lockedTenantLink{}, lockedDomainState{}, err
		}
	}

	cur, err := lockLinkForTenantOpTx(ctx, tx, lockBaseSQL, withVersion, code, tenantID, domainID)
	if err != nil {
		return lockedTenantLink{}, lockedDomainState{}, err
	}
	if cur.domainID != nil {
		// 仅当 domainID==nil 且窥探行在加锁前被物理清除并重建到其他域名时才会不匹配，fail-closed 防锁序倒挂。
		if targetDomainID == nil || *targetDomainID != *cur.domainID {
			return lockedTenantLink{}, lockedDomainState{}, link.ErrNotFound
		}
		if host, ok := domState.cacheHost(); ok {
			cur.domainHost = host
		} else {
			cur.domainHost = ""
		}
	}
	return cur, domState, nil
}

// lockTrashedOrBannedLinkWithDomainForTenantOpTx 优先定位回收站短链，避免同短码的活跃他域链接触发误报 ErrAmbiguousCode；
// 若无匹配回收站记录再回查已封禁记录，保持对封禁短链执行恢复/永久删除仍返回 link.ErrBanned 的契约。
func lockTrashedOrBannedLinkWithDomainForTenantOpTx(
	ctx context.Context,
	tx *sql.Tx,
	code string,
	tenantID int64,
	domainID *int64,
) (lockedTenantLink, lockedDomainState, error) {
	cur, domState, err := lockLinkWithDomainForTenantOpTx(
		ctx, tx, peekTrashedLinkForTenantLifecycleBaseSQL, lockTrashedLinkForTenantLifecycleBaseSQL, false, code, tenantID, domainID,
	)
	if !errors.Is(err, link.ErrNotFound) {
		return cur, domState, err
	}
	return lockLinkWithDomainForTenantOpTx(
		ctx, tx, peekBannedLinkForTenantLifecycleBaseSQL, lockBannedLinkForTenantLifecycleBaseSQL, false, code, tenantID, domainID,
	)
}

func lockLinkForTenantOpTx(ctx context.Context, tx *sql.Tx, baseSQL string, withVersion bool, code string, tenantID int64, domainID *int64) (lockedTenantLink, error) {
	if domainID != nil && *domainID < 0 {
		return lockedTenantLink{}, link.ErrNotFound
	}
	query, args, err := buildLockLinkForTenantQuery(baseSQL, code, tenantID, domainID, true)
	if err != nil {
		return lockedTenantLink{}, link.ErrNotFound
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return lockedTenantLink{}, err
	}
	defer func() { _ = rows.Close() }()

	var matches []lockedTenantLink
	for rows.Next() {
		var (
			item      lockedTenantLink
			domainCol sql.NullInt64
		)
		var scanErr error
		if withVersion {
			scanErr = rows.Scan(&item.id, &domainCol, &item.domainHost, &item.url, &item.banned, &item.version)
		} else {
			scanErr = rows.Scan(&item.id, &domainCol, &item.domainHost, &item.url, &item.banned, &item.deleted)
		}
		if scanErr != nil {
			return lockedTenantLink{}, scanErr
		}
		if domainCol.Valid {
			did := domainCol.Int64
			item.domainID = &did
		}
		matches = append(matches, item)
	}
	if err := rows.Err(); err != nil {
		return lockedTenantLink{}, err
	}
	if len(matches) == 0 {
		return lockedTenantLink{}, link.ErrNotFound
	}
	if domainID == nil && len(matches) > 1 {
		return lockedTenantLink{}, link.ErrAmbiguousCode
	}
	return matches[0], nil
}

/*
Update 修改 URL、标题、expires_at 和/或停用状态，并递增乐观锁 version。
链接不存在、已软删除或属于其他租户都返回 link.ErrNotFound；未指定 domain_id 且跨域名同名返回 link.ErrAmbiguousCode；
已封禁返回 link.ErrBanned；传入 expected_version 且与当前版本不一致返回 link.ErrVersionConflict。
*/
func (s *Store) Update(ctx context.Context, tenantID int64, code string, domainID *int64, u link.Update) (*link.AdminLink, error) {
	if u.Empty() {
		return nil, fmt.Errorf("update link: no fields to update")
	}
	if u.Title != nil {
		normalized, err := link.ValidateTitle(*u.Title)
		if err != nil {
			return nil, err
		}
		u.Title = &normalized
	}
	if u.ExpectedVersion != nil && *u.ExpectedVersion <= 0 {
		return nil, fmt.Errorf("update link: expected_version must be positive")
	}

	var (
		hasExpires    bool
		newExpiry     any
		hasDisabled   bool
		disabledValue bool
		hasTags       bool
		normTagIDs    []int64
	)
	metaFields := make([]string, 0, 5)
	auditMeta := map[string]any{}
	if u.URL != nil {
		metaFields = append(metaFields, "url")
		auditMeta["url"] = *u.URL
	}
	if u.Title != nil {
		metaFields = append(metaFields, "title")
		auditMeta["title"] = *u.Title
	}
	if u.ClearExpiresAt {
		hasExpires = true
		newExpiry = nil
		metaFields = append(metaFields, "expires_at")
		auditMeta["clear_expires_at"] = true
	} else if u.ExpiresAt != nil {
		hasExpires = true
		newExpiry = u.ExpiresAt.UTC()
		metaFields = append(metaFields, "expires_at")
		auditMeta["expires_at"] = u.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	if u.Disabled != nil {
		hasDisabled = true
		disabledValue = *u.Disabled
		metaFields = append(metaFields, "disabled")
		auditMeta["disabled"] = disabledValue
	}
	if u.TagIDs != nil {
		hasTags = true
		normalizedTags, err := link.NormalizeTagIDs(*u.TagIDs, link.MaxTagsPerLink)
		if err != nil {
			return nil, err
		}
		normTagIDs = normalizedTags
		metaFields = append(metaFields, "tags")
		auditMeta["tag_ids"] = normTagIDs
	}
	auditMeta["fields"] = metaFields
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return nil, fmt.Errorf("update link: %w", err)
	}
	if tenantID <= 0 || (domainID != nil && *domainID < 0) {
		return nil, link.ErrNotFound
	}

	var got *link.AdminLink
	err := s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		cur, domState, err := lockLinkWithDomainForTenantOpTx(ctx, tx, peekLinkForTenantUpdateBaseSQL, lockLinkForTenantUpdateBaseSQL, true, code, tenantID, domainID)
		if err != nil {
			if errors.Is(err, link.ErrNotFound) || errors.Is(err, link.ErrAmbiguousCode) {
				return err
			}
			return fmt.Errorf("update link: %w", err)
		}
		if cur.banned {
			return link.ErrBanned
		}
		if cur.domainID != nil {
			if err := domState.verifyActive(); err != nil {
				return err
			}
		}
		if u.ExpectedVersion != nil && cur.version != *u.ExpectedVersion {
			return link.ErrVersionConflict
		}

		scanned, updatedAt, err := scanUpdatedAdminLink(tx.QueryRowContext(ctx, updateLinkRowSQL,
			nullableTextParam(u.URL), nullableTextParam(u.Title), hasExpires, newExpiry, hasDisabled, disabledValue, cur.id, cur.version,
		))
		if errors.Is(err, sql.ErrNoRows) {
			return link.ErrVersionConflict
		}
		if err != nil {
			return fmt.Errorf("update link: %w", err)
		}
		if hasTags {
			tags, err := syncLinkTagsTx(ctx, tx, tenantID, cur.id, normTagIDs, true)
			if err != nil {
				return err
			}
			scanned.Tags = tags
			scanned.TagIDs = normTagIDs
		} else {
			byLinkID, err := loadLinkTagsBatchTx(ctx, tx, tenantID, []int64{cur.id})
			if err != nil {
				return fmt.Errorf("update link: %w", err)
			}
			scanned.Tags = byLinkID[cur.id]
			scanned.TagIDs = tagIDsFromSummaries(scanned.Tags)
		}
		if !s.analyticsEnabled {
			scanned.UniqueVisitors = 0
			scanned.LastClickedAt = nil
		} else {
			if err := tx.QueryRowContext(ctx, selectTodayLinkClicksSQL, cur.id).Scan(&scanned.ClicksToday); err != nil {
				return fmt.Errorf("update link: read today clicks: %w", err)
			}
		}
		urlChanged := u.URL != nil && *u.URL != cur.url
		if urlChanged {
			auditMeta["previous_url"] = cur.url
		}
		if scanned.DomainID != nil {
			auditMeta["domain_id"] = *scanned.DomainID
			if scanned.DomainHost != "" {
				auditMeta["host"] = scanned.DomainHost
			}
		}
		auditMeta["version"] = scanned.Version
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionLinkUpdate, audit.TargetLink, scanned.Code, auditMeta); err != nil {
			return fmt.Errorf("update link: %w", err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.UpdatedEvent{
			Link:          scanned.Link,
			URLChanged:    urlChanged,
			ChangedFields: metaFields,
			UpdatedAt:     updatedAt,
		}); err != nil {
			return fmt.Errorf("update link: %w", err)
		}
		got = scanned
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

/*
Delete 将短链软删除移入回收站（设置 deleted_at），返回其活跃绑定自定义域名主机名（默认域或已软删域名为空串），
写必选审计日志并经 TxHook 分发 DeletedEvent。已封禁返回 link.ErrBanned；跨域名同名未传 domain_id 返回 link.ErrAmbiguousCode。
*/
func (s *Store) Delete(ctx context.Context, tenantID int64, code string, domainID *int64) (string, error) {
	target, _, err := s.DeleteWithCacheTarget(ctx, tenantID, code, domainID)
	if err != nil {
		return "", err
	}
	return target.Host, nil
}

/*
DeleteWithCacheTarget 在软删除短链的同时返回精确的跳转缓存失效目标与是否允许写缓存标记：
若短链绑定了已软删的自定义域名，cacheable=false 且 target.Host=""，防止 linkcache 误将负缓存写入
他租户重绑定的同名域名键或默认域 "_" 键。
*/
func (s *Store) DeleteWithCacheTarget(ctx context.Context, tenantID int64, code string, domainID *int64) (link.CacheTarget, bool, error) {
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return link.CacheTarget{}, false, fmt.Errorf("delete link: %w", err)
	}
	if tenantID <= 0 || (domainID != nil && *domainID < 0) {
		return link.CacheTarget{}, false, link.ErrNotFound
	}
	var (
		target    link.CacheTarget
		cacheable bool
	)
	err := s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		cur, domState, err := lockLinkWithDomainForTenantOpTx(ctx, tx, peekActiveLinkForTenantLifecycleBaseSQL, lockActiveLinkForTenantLifecycleBaseSQL, false, code, tenantID, domainID)
		if err != nil {
			if errors.Is(err, link.ErrNotFound) || errors.Is(err, link.ErrAmbiguousCode) {
				return err
			}
			return fmt.Errorf("delete link: %w", err)
		}
		if cur.banned {
			return link.ErrBanned
		}
		if cur.deleted {
			return link.ErrNotFound
		}

		var deletedAt time.Time
		if err := tx.QueryRowContext(ctx, softDeleteLinkRowSQL, cur.id).Scan(&deletedAt); err != nil {
			return fmt.Errorf("delete link: %w", err)
		}
		deletedAt = deletedAt.UTC()

		auditMeta := map[string]any{
			"link_id": cur.id,
			"url":     cur.url,
			"soft":    true,
		}
		if cur.domainID != nil {
			auditMeta["domain_id"] = *cur.domainID
			if cur.domainHost != "" {
				auditMeta["host"] = cur.domainHost
			}
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionLinkDelete, audit.TargetLink, code, auditMeta); err != nil {
			return fmt.Errorf("delete link: %w", err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.DeletedEvent{
			TenantID:   tenantID,
			LinkID:     cur.id,
			DomainID:   cur.domainID,
			DomainHost: cur.domainHost,
			Code:       code,
			URL:        cur.url,
			DeletedAt:  deletedAt,
		}); err != nil {
			return fmt.Errorf("delete link: %w", err)
		}
		if cur.domainID == nil {
			target = link.CacheTarget{Host: "", Code: code}
			cacheable = true
		} else if host, ok := domState.cacheHost(); ok {
			target = link.CacheTarget{Host: host, Code: code}
			cacheable = true
		} else {
			target = link.CacheTarget{Host: "", Code: code}
			cacheable = false
		}
		return nil
	})
	if err != nil {
		return link.CacheTarget{}, false, err
	}
	return target, cacheable, nil
}

/*
Restore 将回收站中的短链恢复为主列表可管理状态，清空 deleted_at 并递增 version，
写 audit.ActionLinkRestore，并经 RestoredEvent 重新触发异步 URL 风控扫描。
绑定自定义域名的短链在恢复前先按 domains FOR SHARE -> links FOR UPDATE 锁序校验域名未软删且仍为 verified。
*/
func (s *Store) Restore(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error) {
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return nil, fmt.Errorf("restore link: %w", err)
	}
	if tenantID <= 0 || (domainID != nil && *domainID < 0) {
		return nil, link.ErrNotFound
	}
	var got *link.AdminLink
	err := s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		cur, domState, err := lockTrashedOrBannedLinkWithDomainForTenantOpTx(ctx, tx, code, tenantID, domainID)
		if err != nil {
			if errors.Is(err, link.ErrNotFound) || errors.Is(err, link.ErrAmbiguousCode) {
				return err
			}
			return fmt.Errorf("restore link: %w", err)
		}
		if cur.banned {
			return link.ErrBanned
		}
		if !cur.deleted {
			return link.ErrNotFound
		}
		if cur.domainID != nil {
			if err := domState.verifyActive(); err != nil {
				return err
			}
		}

		scanned, updatedAt, err := scanUpdatedAdminLink(tx.QueryRowContext(ctx, restoreLinkRowSQL, cur.id))
		if err != nil {
			return fmt.Errorf("restore link: %w", err)
		}
		byLinkID, err := loadLinkTagsBatchTx(ctx, tx, tenantID, []int64{cur.id})
		if err != nil {
			return fmt.Errorf("restore link: %w", err)
		}
		scanned.Tags = byLinkID[cur.id]
		scanned.TagIDs = tagIDsFromSummaries(scanned.Tags)
		if !s.analyticsEnabled {
			scanned.UniqueVisitors = 0
			scanned.LastClickedAt = nil
		} else {
			if err := tx.QueryRowContext(ctx, selectTodayLinkClicksSQL, cur.id).Scan(&scanned.ClicksToday); err != nil {
				return fmt.Errorf("restore link: read today clicks: %w", err)
			}
		}
		auditMeta := map[string]any{
			"link_id": scanned.ID,
			"url":     scanned.URL,
			"version": scanned.Version,
		}
		if scanned.DomainID != nil {
			auditMeta["domain_id"] = *scanned.DomainID
			if scanned.DomainHost != "" {
				auditMeta["host"] = scanned.DomainHost
			}
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionLinkRestore, audit.TargetLink, scanned.Code, auditMeta); err != nil {
			return fmt.Errorf("restore link: %w", err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.RestoredEvent{
			Link:       scanned.Link,
			RestoredAt: updatedAt,
		}); err != nil {
			return fmt.Errorf("restore link: %w", err)
		}
		got = scanned
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

/*
PermanentDelete 永久物理删除已在回收站中的短链，返回其活跃绑定自定义域名主机名（默认域或已软删域名为空串），
写 audit.ActionLinkPurge 并经 PurgedEvent 异步分批清理统计表。
未入回收站的活跃链接或不属于该租户的链接返回 link.ErrNotFound；已封禁返回 link.ErrBanned。
*/
func (s *Store) PermanentDelete(ctx context.Context, tenantID int64, code string, domainID *int64) (string, error) {
	target, _, err := s.PermanentDeleteWithCacheTarget(ctx, tenantID, code, domainID)
	if err != nil {
		return "", err
	}
	return target.Host, nil
}

/*
PermanentDeleteWithCacheTarget 在物理删除回收站短链的同时返回精确的缓存失效目标与 cacheable 标记；
绑定已软删自定义域名时返回 cacheable=false 且 target.Host=""，阻断跨租户负缓存 DoS。
*/
func (s *Store) PermanentDeleteWithCacheTarget(ctx context.Context, tenantID int64, code string, domainID *int64) (link.CacheTarget, bool, error) {
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return link.CacheTarget{}, false, fmt.Errorf("permanent delete link: %w", err)
	}
	if tenantID <= 0 || (domainID != nil && *domainID < 0) {
		return link.CacheTarget{}, false, link.ErrNotFound
	}
	var (
		target    link.CacheTarget
		cacheable bool
	)
	err := s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		cur, domState, err := lockTrashedOrBannedLinkWithDomainForTenantOpTx(ctx, tx, code, tenantID, domainID)
		if err != nil {
			if errors.Is(err, link.ErrNotFound) || errors.Is(err, link.ErrAmbiguousCode) {
				return err
			}
			return fmt.Errorf("permanent delete link: %w", err)
		}
		if cur.banned {
			return link.ErrBanned
		}
		if !cur.deleted {
			return link.ErrNotFound
		}

		var purgedAt time.Time
		if err := tx.QueryRowContext(ctx, permanentDeleteLinkRowSQL, cur.id).Scan(&purgedAt); err != nil {
			return fmt.Errorf("permanent delete link: %w", err)
		}
		purgedAt = purgedAt.UTC()
		if _, err := tx.ExecContext(ctx, deleteLinkTagsByLinkSQL, tenantID, cur.id); err != nil {
			return fmt.Errorf("permanent delete link: delete link_tags: %w", err)
		}

		auditMeta := map[string]any{
			"link_id": cur.id,
			"url":     cur.url,
			"trigger": "manual",
		}
		if cur.domainID != nil {
			auditMeta["domain_id"] = *cur.domainID
			if cur.domainHost != "" {
				auditMeta["host"] = cur.domainHost
			}
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionLinkPurge, audit.TargetLink, code, auditMeta); err != nil {
			return fmt.Errorf("permanent delete link: %w", err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.PurgedEvent{
			TenantID:   tenantID,
			LinkID:     cur.id,
			DomainID:   cur.domainID,
			DomainHost: cur.domainHost,
			Code:       code,
			URL:        cur.url,
			PurgedAt:   purgedAt,
		}); err != nil {
			return fmt.Errorf("permanent delete link: %w", err)
		}
		if cur.domainID == nil {
			target = link.CacheTarget{Host: "", Code: code}
			cacheable = true
		} else if host, ok := domState.cacheHost(); ok {
			target = link.CacheTarget{Host: host, Code: code}
			cacheable = true
		} else {
			target = link.CacheTarget{Host: "", Code: code}
			cacheable = false
		}
		return nil
	})
	if err != nil {
		return link.CacheTarget{}, false, err
	}
	return target, cacheable, nil
}

/*
CleanupTrashedLinks 由 worker 按保留期（如 30 天）分批物理清理过期回收站短链，
使用 FOR UPDATE SKIP LOCKED 避免阻塞活跃请求，并在关闭结果集后同事务触发 LinkPurgedEvent 入队统计清理。
*/
func (s *Store) CleanupTrashedLinks(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	if retention < 0 {
		return 0, fmt.Errorf("cleanup trashed links: retention must not be negative")
	}
	if limit <= 0 {
		return 0, fmt.Errorf("cleanup trashed links: limit must be positive")
	}
	var count int64
	err := s.withTx(ctx, nil, func(tx *sql.Tx) error {
		events, err := scanCleanupPurgedEvents(ctx, tx, retention, limit)
		if err != nil {
			return err
		}
		if len(events) > 0 {
			linkIDs := make([]int64, len(events))
			for i, ev := range events {
				linkIDs[i] = ev.LinkID
			}
			if _, err := tx.ExecContext(ctx, deleteLinkTagsByLinkIDsSQL, linkIDs); err != nil {
				return fmt.Errorf("cleanup trashed links: delete link_tags: %w", err)
			}
			if err := insertCleanupPurgeAuditLogsTx(ctx, tx, events); err != nil {
				return fmt.Errorf("cleanup trashed links: %w", err)
			}
		}
		for _, ev := range events {
			if err := s.dispatchTxHooks(ctx, tx, ev); err != nil {
				return fmt.Errorf("cleanup trashed links: %w", err)
			}
		}
		count = int64(len(events))
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func insertCleanupPurgeAuditLogsTx(ctx context.Context, tx *sql.Tx, events []link.PurgedEvent) error {
	auditCtx := audit.EnsureMeta(ctx, audit.SystemMeta("cleanup:trashed_links"))
	actorKind, actorID, reqID, err := requireAuditMeta(auditCtx)
	if err != nil {
		return fmt.Errorf("audit meta: %w", err)
	}
	tenantIDs := make([]int64, len(events))
	targetIDs := make([]string, len(events))
	metaJSONs := make([]string, len(events))
	for i, ev := range events {
		tenantIDs[i] = ev.TenantID
		targetIDs[i] = ev.Code
		metaPayload := map[string]any{
			"link_id": ev.LinkID,
			"url":     ev.URL,
			"trigger": "retention",
		}
		if ev.DomainID != nil {
			metaPayload["domain_id"] = *ev.DomainID
			if ev.DomainHost != "" {
				metaPayload["host"] = ev.DomainHost
			}
		}
		raw, err := json.Marshal(metaPayload)
		if err != nil {
			return fmt.Errorf("marshal purge audit metadata: %w", err)
		}
		metaJSONs[i] = string(raw)
	}
	if _, err := tx.ExecContext(ctx, cleanupInsertAuditLogsSQL,
		actorKind, actorID, string(audit.ActionLinkPurge), string(audit.TargetLink), reqID,
		tenantIDs, targetIDs, metaJSONs,
	); err != nil {
		return fmt.Errorf("insert purge audit logs: %w", err)
	}
	return nil
}

func tagIDsFromSummaries(tags []link.TagSummary) []int64 {
	if len(tags) == 0 {
		return nil
	}
	ids := make([]int64, len(tags))
	for i, t := range tags {
		ids[i] = t.ID
	}
	slices.Sort(ids)
	return ids
}

func scanCleanupPurgedEvents(ctx context.Context, tx *sql.Tx, retention time.Duration, limit int) ([]link.PurgedEvent, error) {
	rows, err := tx.QueryContext(ctx, cleanupTrashedLinksSQL, retention.Microseconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("cleanup trashed links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var events []link.PurgedEvent
	for rows.Next() {
		var (
			ev        link.PurgedEvent
			domainCol sql.NullInt64
		)
		if err := rows.Scan(&ev.TenantID, &ev.LinkID, &domainCol, &ev.DomainHost, &ev.Code, &ev.URL, &ev.PurgedAt); err != nil {
			return nil, fmt.Errorf("cleanup trashed links: %w", err)
		}
		if domainCol.Valid {
			did := domainCol.Int64
			ev.DomainID = &did
		}
		ev.PurgedAt = ev.PurgedAt.UTC()
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cleanup trashed links: %w", err)
	}
	return events, nil
}

func lockLinkByHostCodeTx(ctx context.Context, tx *sql.Tx, host, code string, requireVerified bool) (*link.Link, error) {
	if host == "" {
		if requireVerified {
			var tenantID int64
			if err := tx.QueryRowContext(ctx, peekDefaultLinkTenantIDSQL, code).Scan(&tenantID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil, link.ErrNotFound
				}
				return nil, err
			}
			// 按 tenants FOR SHARE -> links FOR UPDATE 锁序校验所属租户未软删，防止解封已解散组织短链并回写正缓存。
			var tenantDeleted bool
			if err := tx.QueryRowContext(ctx, lockTenantActiveForShareSQL, tenantID).Scan(&tenantDeleted); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil, link.ErrNotFound
				}
				return nil, err
			}
			if tenantDeleted {
				return nil, link.ErrNotFound
			}
			got, err := scanLink(tx.QueryRowContext(ctx, lockDefaultLinkForUpdateSQL, code))
			if errors.Is(err, sql.ErrNoRows) {
				return nil, link.ErrNotFound
			}
			if err != nil {
				return nil, err
			}
			if got.TenantID != tenantID {
				return nil, link.ErrNotFound
			}
			return got, nil
		}
		got, err := scanLink(tx.QueryRowContext(ctx, lockDefaultLinkForUpdateSQL, code))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, link.ErrNotFound
		}
		return got, err
	}
	normHost := link.NormalizeRequestHost(host)
	if normHost == "" {
		return nil, link.ErrNotFound
	}

	type hostDomainCandidate struct {
		id       int64
		tenantID int64
		status   link.DomainStatus
	}

	if requireVerified {
		var (
			verifiedID int64
			tenantID   int64
		)
		err := tx.QueryRowContext(ctx, peekVerifiedDomainByHostSQL, normHost).Scan(&verifiedID, &tenantID)
		if errors.Is(err, sql.ErrNoRows) {
			var anyActive bool
			if exErr := tx.QueryRowContext(ctx, existsActiveDomainByHostSQL, normHost).Scan(&anyActive); exErr != nil {
				return nil, exErr
			}
			if anyActive {
				return nil, link.ErrDomainNotVerified
			}
			return nil, link.ErrDomainNotFound
		}
		if err != nil {
			return nil, err
		}

		// 严格对齐 tenants FOR SHARE -> domains FOR SHARE -> links FOR UPDATE 锁序，与 DeleteOrg/DeleteDomain 防死锁。
		var tenantDeleted bool
		if err := tx.QueryRowContext(ctx, lockTenantActiveForShareSQL, tenantID).Scan(&tenantDeleted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, link.ErrNotFound
			}
			return nil, err
		}
		if tenantDeleted {
			return nil, link.ErrNotFound
		}
		var (
			lockedHost    string
			lockedStatus  string
			lockedDeleted bool
		)
		if err := tx.QueryRowContext(ctx, lockDomainByIDForShareSQL, verifiedID).Scan(&lockedHost, &lockedStatus, &lockedDeleted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, link.ErrDomainNotFound
			}
			return nil, err
		}
		if lockedDeleted {
			return nil, link.ErrDomainNotFound
		}
		if link.DomainStatus(lockedStatus) != link.DomainStatusVerified {
			return nil, link.ErrDomainNotVerified
		}
		got, err := scanLink(tx.QueryRowContext(ctx, lockCustomLinkForUpdateSQL, verifiedID, code))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, link.ErrNotFound
		}
		return got, err
	}

	// Ban 路径优先沿 uq_domains_verified_host 精确锁定唯一已验证域名，未命中时再兜底检查复检失败的同 host 候选。
	var (
		verifiedID       int64
		verifiedTenantID int64
	)
	verErr := tx.QueryRowContext(ctx, lockVerifiedDomainByHostForShareSQL, normHost).Scan(&verifiedID, &verifiedTenantID)
	if verErr == nil {
		got, err := scanLink(tx.QueryRowContext(ctx, lockCustomLinkForUpdateSQL, verifiedID, code))
		if err == nil {
			return got, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	} else if !errors.Is(verErr, sql.ErrNoRows) {
		return nil, verErr
	}

	rows, err := tx.QueryContext(ctx, lockActiveDomainsByHostForShareSQL, normHost)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var candidates []hostDomainCandidate
	for rows.Next() {
		var (
			c      hostDomainCandidate
			status string
		)
		if scanErr := rows.Scan(&c.id, &c.tenantID, &status); scanErr != nil {
			return nil, scanErr
		}
		c.status = link.DomainStatus(status)
		candidates = append(candidates, c)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return nil, closeErr
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, c := range candidates {
		if c.id == verifiedID {
			continue
		}
		got, err := scanLink(tx.QueryRowContext(ctx, lockCustomLinkForUpdateSQL, c.id, code))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		return got, err
	}
	return nil, link.ErrNotFound
}

func lockLinkByIDWithDomainTx(ctx context.Context, tx *sql.Tx, linkID int64) (*link.Link, error) {
	var domainCol sql.NullInt64
	if err := tx.QueryRowContext(ctx, peekLinkDomainIDByIDSQL, linkID).Scan(&domainCol); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, link.ErrNotFound
		}
		return nil, err
	}
	if domainCol.Valid {
		var (
			host    string
			status  string
			deleted bool
		)
		if err := tx.QueryRowContext(ctx, lockDomainByIDForShareSQL, domainCol.Int64).Scan(&host, &status, &deleted); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	got, err := scanLink(tx.QueryRowContext(ctx, lockLinkByIDForUpdateSQL, linkID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, link.ErrNotFound
	}
	return got, err
}

/*
Ban 按域名（空串为默认平台域）与短码封禁一条链接，不要求租户 ID：平台封禁的是短码指向的内容。
若链接此时正处于回收站，banLinkRowSQL 会同步清空 deleted_at 并递增 version 将其拉回只读封禁态留证。
*/
func (s *Store) Ban(ctx context.Context, host, code string, reason link.BanReason, source link.BanSource) (*link.Link, error) {
	return s.banWithLock(ctx, host, code, 0, "", reason, source)
}

/*
BanIfURL 按链接主键并在当前 URL 仍等于 expectedURL 时封禁，用于异步风控防并发改写误封与跨域名精确定位。
链接已物理删除返回 link.ErrNotFound；链接在回收站仍会被拉回封禁态；URL 已变更返回 link.ErrURLChanged。
若所属自定义域名已软删，返回链接的 DomainHost 为空串（保留 DomainID），阻止 linkcache 污染他租户或默认域缓存。
*/
func (s *Store) BanIfURL(ctx context.Context, linkID int64, expectedURL string, reason link.BanReason, source link.BanSource) (*link.Link, error) {
	if expectedURL == "" {
		return nil, errors.New("ban link: expected URL is required")
	}
	if linkID <= 0 {
		return nil, link.ErrNotFound
	}
	return s.banWithLock(ctx, "", "", linkID, expectedURL, reason, source)
}

func (s *Store) banWithLock(ctx context.Context, host, code string, linkID int64, expectedURL string, reason link.BanReason, source link.BanSource) (*link.Link, error) {
	if !reason.Valid() {
		return nil, fmt.Errorf("ban link: invalid reason %q", reason)
	}
	if !source.Valid() {
		return nil, fmt.Errorf("ban link: invalid source %q", source)
	}
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return nil, fmt.Errorf("ban link: %w", err)
	}

	var got *link.Link
	err := s.withTx(ctx, nil, func(tx *sql.Tx) error {
		var (
			existing *link.Link
			err      error
		)
		if linkID > 0 {
			existing, err = lockLinkByIDWithDomainTx(ctx, tx, linkID)
		} else {
			existing, err = lockLinkByHostCodeTx(ctx, tx, host, code, false)
		}
		if err != nil {
			if errors.Is(err, link.ErrNotFound) {
				return err
			}
			return fmt.Errorf("ban link: %w", err)
		}
		if expectedURL != "" && existing.URL != expectedURL {
			return link.ErrURLChanged
		}

		cur := existing
		newlyBanned := existing.Ban == nil
		if newlyBanned {
			wasTrashed := existing.DeletedAt != nil
			cur, err = scanLink(tx.QueryRowContext(ctx, banLinkRowSQL, string(reason), string(source), existing.ID))
			if err != nil {
				return fmt.Errorf("ban link: %w", err)
			}
			auditMeta := map[string]any{
				"link_id": cur.ID,
				"url":     cur.URL,
				"reason":  string(cur.Ban.Reason),
				"source":  string(cur.Ban.Source),
			}
			if cur.DomainID != nil {
				auditMeta["domain_id"] = *cur.DomainID
				if cur.DomainHost != "" {
					auditMeta["host"] = cur.DomainHost
				}
			}
			if wasTrashed {
				auditMeta["restored_from_trash"] = true
			}
			if err := insertAuditLogTx(ctx, tx, cur.TenantID, 0, audit.ActionLinkBan, audit.TargetLink, cur.Code, auditMeta); err != nil {
				return fmt.Errorf("ban link: %w", err)
			}
		}
		if err := s.dispatchTxHooks(ctx, tx, link.BannedEvent{
			Link:        *cur,
			NewlyBanned: newlyBanned,
		}); err != nil {
			return fmt.Errorf("ban link: %w", err)
		}
		got = cur
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

/*
Unban 按域名与短码解封，把三个封禁字段一起清空并递增 version，不要求租户 ID。
自定义域名解封时先按 domains FOR SHARE -> links FOR UPDATE 锁序校验域名未软删且仍为 verified；
没被封禁的链接解封是空操作，仍然返回这一行；短码不存在返回 link.ErrNotFound。
解封后链接可能仍然停用或过期，能不能跳转由调用方看 Servable。
*/
func (s *Store) Unban(ctx context.Context, host, code string) (*link.Link, error) {
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return nil, fmt.Errorf("unban link: %w", err)
	}

	var got *link.Link
	err := s.withTx(ctx, nil, func(tx *sql.Tx) error {
		existing, err := lockLinkByHostCodeTx(ctx, tx, host, code, true)
		if err != nil {
			if errors.Is(err, link.ErrNotFound) || errors.Is(err, link.ErrDomainNotFound) || errors.Is(err, link.ErrDomainNotVerified) {
				return err
			}
			return fmt.Errorf("unban link: %w", err)
		}

		cur := existing
		var (
			wasBanned  bool
			prevReason link.BanReason
			prevSource link.BanSource
			unbannedAt time.Time
		)
		if existing.Ban != nil {
			wasBanned = true
			prevReason = existing.Ban.Reason
			prevSource = existing.Ban.Source
			cur, err = scanLink(tx.QueryRowContext(ctx, unbanLinkRowSQL, existing.ID), &unbannedAt)
			if err != nil {
				return fmt.Errorf("unban link: %w", err)
			}
			unbannedAt = unbannedAt.UTC()
		}

		if wasBanned {
			auditMeta := map[string]any{
				"link_id": cur.ID,
				"url":     cur.URL,
			}
			if cur.DomainID != nil {
				auditMeta["domain_id"] = *cur.DomainID
				if cur.DomainHost != "" {
					auditMeta["host"] = cur.DomainHost
				}
			}
			if prevReason != "" {
				auditMeta["previous_reason"] = string(prevReason)
			}
			if prevSource != "" {
				auditMeta["previous_source"] = string(prevSource)
			}
			if err := insertAuditLogTx(ctx, tx, cur.TenantID, 0, audit.ActionLinkUnban, audit.TargetLink, cur.Code, auditMeta); err != nil {
				return fmt.Errorf("unban link: %w", err)
			}
		}
		if err := s.dispatchTxHooks(ctx, tx, link.UnbannedEvent{
			Link:           *cur,
			WasBanned:      wasBanned,
			PreviousReason: prevReason,
			PreviousSource: prevSource,
			UnbannedAt:     unbannedAt,
		}); err != nil {
			return fmt.Errorf("unban link: %w", err)
		}
		got = cur
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

/*
scanLink 读取链接的基础列（顺序与 aliasedLinkColumns 严格一致）：
id、domain_id、domain_host、code、url、title、expires_at、created_at、tenant_id、created_by、version、disabled_at、deleted_at、banned_at、ban_reason、ban_source。
*/
func scanLink(scanner rowScanner, extra ...any) (*link.Link, error) {
	var (
		got        link.Link
		domainCol  sql.NullInt64
		expiresAt  sql.NullTime
		createdBy  sql.NullInt64
		disabledAt sql.NullTime
		deletedAt  sql.NullTime
		bannedAt   sql.NullTime
		banReason  sql.NullString
		banSource  sql.NullString
	)
	dest := []any{
		&got.ID, &domainCol, &got.DomainHost, &got.Code, &got.URL, &got.Title, &expiresAt, &got.CreatedAt, &got.TenantID,
		&createdBy, &got.Version, &disabledAt, &deletedAt, &bannedAt, &banReason, &banSource,
	}
	dest = append(dest, extra...)
	if err := scanner.Scan(dest...); err != nil {
		return nil, err
	}
	if domainCol.Valid {
		did := domainCol.Int64
		got.DomainID = &did
	}
	got.ExpiresAt = nullTimeUTC(expiresAt)
	if createdBy.Valid {
		uid := createdBy.Int64
		got.CreatedBy = &uid
	}
	got.DisabledAt = nullTimeUTC(disabledAt)
	got.DeletedAt = nullTimeUTC(deletedAt)
	if bannedAt.Valid {
		got.Ban = &link.Ban{
			At:     bannedAt.Time.UTC(),
			Reason: link.BanReason(banReason.String),
			Source: link.BanSource(banSource.String),
		}
	}
	got.CreatedAt = got.CreatedAt.UTC()
	return &got, nil
}

// scanAdminLink 读取链接、统计计数、最后点击时间与创建者摘要。列顺序和 adminLinkColumns 一致。
func scanAdminLink(scanner rowScanner) (*link.AdminLink, error) {
	var (
		got           link.AdminLink
		lastClickedAt sql.NullTime
		creatorID     sql.NullInt64
		creatorName   string
		creatorEmail  string
	)
	base, err := scanLink(scanner, &got.Clicks, &got.ClicksToday, &got.UniqueVisitors, &lastClickedAt, &creatorID, &creatorName, &creatorEmail)
	if err != nil {
		return nil, err
	}
	got.Link = *base
	got.LastClickedAt = nullTimeUTC(lastClickedAt)
	got.Creator = scanCreator(creatorID, creatorName, creatorEmail)
	return &got, nil
}
