package demo

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ori/internal/analytics"
	"ori/internal/analytics/click"
	"ori/internal/audit"
	"ori/internal/audit/auditpg"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
	"ori/internal/webhook"
)

const (
	demoFallbackMasterKeyHex       = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	demoSeedAdvisoryLockKey  int64 = 79124031
)

// SeedOptions 控制演示数据初始化的重置与加密选项。
type SeedOptions struct {
	Reset            bool
	WebhookSecretKey string
	Now              func() time.Time
}

// SeededOrg 描述单个已初始化的演示组织摘要。
type SeededOrg struct {
	ID         int64
	Name       string
	ExternalID string
	LinkCount  int
	LinkUsage  int64
	LinkQuota  int64
}

// SeedResult 汇总演示数据初始化结果，供 CLI 与测试校验。
type SeedResult struct {
	AlreadySeeded   bool
	ResetPerformed  bool
	Orgs            []SeededOrg
	DeletedTargets  []link.CacheTarget
	LinksSeeded     int
	DaysSeeded      int
	TotalClicks     int64
	TotalUV         int64
	AuditLogsSeeded int
	APIKeysSeeded   int
	WebhooksSeeded  int
}

// Seed 幂等初始化演示组织、用户、短链、标签、60 天分析数据、审计日志、API Key 与 Webhook。
// 未传 Reset 时若演示组织已存在则直接返回 AlreadySeeded=true；传 Reset 时仅清理已知演示数据，绝不波及非演示行。
func Seed(ctx context.Context, db *sql.DB, opts SeedOptions) (SeedResult, error) {
	if db == nil {
		return SeedResult{}, errors.New("demo seed: db is nil")
	}
	if err := ctx.Err(); err != nil {
		return SeedResult{}, err
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	cipher, err := buildWebhookCipher(opts.WebhookSecretKey)
	if err != nil {
		return SeedResult{}, fmt.Errorf("demo seed: %w", err)
	}

	// 预先创建覆盖近 60 天及未来 2 个月的统计与审计月分区，避免写入落入 *_default 兜底分区。
	startMonth := pgtx.UTCMonthStart(now.AddDate(0, 0, -60))
	endMonth := pgtx.UTCMonthStart(now).AddDate(0, 2, 0)
	monthsAhead := (endMonth.Year()-startMonth.Year())*12 + int(endMonth.Month()-startMonth.Month())
	if _, err := analytics.NewStore(db).EnsureStatsPartitions(ctx, startMonth, monthsAhead); err != nil {
		return SeedResult{}, fmt.Errorf("demo seed: ensure stats partitions: %w", err)
	}
	if _, err := auditpg.NewStore(db).EnsureAuditPartitions(ctx, startMonth, monthsAhead); err != nil {
		return SeedResult{}, fmt.Errorf("demo seed: ensure audit partitions: %w", err)
	}

	var result SeedResult
	err = pgdb.WithTx(ctx, db, nil, func(tx *sql.Tx) error {
		// 多副本并行启动时串行化初始化/重置，避免并发检查后重复创建演示组织或死锁。
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, demoSeedAdvisoryLockKey); err != nil {
			return fmt.Errorf("demo seed: acquire lock: %w", err)
		}
		existingOrgs, err := loadDemoOrgsTx(ctx, tx)
		if err != nil {
			return err
		}
		if !opts.Reset && len(existingOrgs) > 0 {
			result = SeedResult{
				AlreadySeeded: true,
				Orgs:          existingOrgs,
			}
			return nil
		}
		if opts.Reset {
			deletedTargets, err := deleteDemoDataTx(ctx, tx)
			if err != nil {
				return err
			}
			result.ResetPerformed = true
			result.DeletedTargets = deletedTargets
		}

		userIDs, err := upsertDemoUsersTx(ctx, tx, now)
		if err != nil {
			return err
		}
		orgsByExtID, err := insertDemoOrgsTx(ctx, tx, userIDs, now)
		if err != nil {
			return err
		}
		tagsByOrgAndName, err := insertDemoTagsTx(ctx, tx, orgsByExtID, now)
		if err != nil {
			return err
		}
		seededLinks, monthUsageByTenant, err := insertDemoLinksTx(ctx, tx, orgsByExtID, userIDs, tagsByOrgAndName, now)
		if err != nil {
			return err
		}
		statsSummary, err := seedLinkAnalyticsTx(ctx, tx, seededLinks, now)
		if err != nil {
			return err
		}
		if err := updateTenantUsageTx(ctx, tx, orgsByExtID, monthUsageByTenant, now); err != nil {
			return err
		}
		keyIDs, err := insertDemoAPIKeysTx(ctx, tx, orgsByExtID[TeamOrgExternalID].ID, userIDs, now)
		if err != nil {
			return err
		}
		webhookIDs, err := insertDemoWebhooksTx(ctx, tx, cipher, orgsByExtID[TeamOrgExternalID].ID, userIDs["owner"], now)
		if err != nil {
			return err
		}
		auditCount, err := insertDemoAuditLogsTx(ctx, tx, orgsByExtID, userIDs, keyIDs, webhookIDs, now)
		if err != nil {
			return err
		}

		finalOrgs, err := loadDemoOrgsTx(ctx, tx)
		if err != nil {
			return err
		}
		result.Orgs = finalOrgs
		result.LinksSeeded = len(seededLinks)
		result.DaysSeeded = statsSummary.daysSeeded
		result.TotalClicks = statsSummary.totalClicks
		result.TotalUV = statsSummary.totalUV
		result.AuditLogsSeeded = auditCount
		result.APIKeysSeeded = len(keyIDs)
		result.WebhooksSeeded = len(webhookIDs)
		return nil
	})
	if err != nil {
		return SeedResult{}, err
	}
	return result, nil
}

func buildWebhookCipher(rawKey string) (*webhook.SecretCipher, error) {
	hexKey := strings.TrimSpace(rawKey)
	if hexKey == "" {
		hexKey = demoFallbackMasterKeyHex
	}
	key, err := webhook.ParseMasterKeyHex(hexKey)
	if err != nil {
		return nil, err
	}
	return webhook.NewSecretCipher(key)
}

func loadDemoOrgsTx(ctx context.Context, tx *sql.Tx) ([]SeededOrg, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT t.id,
       t.name,
       t.external_id,
       (SELECT count(*) FROM links l WHERE l.tenant_id = t.id AND l.deleted_at IS NULL)::int AS link_count,
       (`+pgtx.EffectiveLinkUsageSQL+`)::bigint AS link_usage,
       t.link_quota
FROM tenants t
WHERE t.external_id = ANY($1)
  AND t.deleted_at IS NULL
ORDER BY t.id ASC`, []string{TeamOrgExternalID, PersonalOrgExternalID})
	if err != nil {
		return nil, fmt.Errorf("load demo orgs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []SeededOrg
	for rows.Next() {
		var item SeededOrg
		if err := rows.Scan(&item.ID, &item.Name, &item.ExternalID, &item.LinkCount, &item.LinkUsage, &item.LinkQuota); err != nil {
			return nil, fmt.Errorf("scan demo org: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate demo orgs: %w", err)
	}
	return out, nil
}

func findDemoLinksTx(ctx context.Context, tx *sql.Tx, tenantIDs []int64) ([]int64, []link.CacheTarget, error) {
	if len(tenantIDs) == 0 {
		return nil, nil, nil
	}
	rows, err := tx.QueryContext(ctx, `
SELECT l.id, COALESCE(d.host, ''), l.code
FROM links l
LEFT JOIN domains d ON d.id = l.domain_id AND d.tenant_id = l.tenant_id
WHERE l.tenant_id = ANY($1)
`, tenantIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("find demo links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		linkIDs     []int64
		linkTargets []link.CacheTarget
	)
	for rows.Next() {
		var (
			id     int64
			target link.CacheTarget
		)
		if err := rows.Scan(&id, &target.Host, &target.Code); err != nil {
			return nil, nil, fmt.Errorf("scan demo link: %w", err)
		}
		linkIDs = append(linkIDs, id)
		linkTargets = append(linkTargets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate demo links: %w", err)
	}
	return linkIDs, linkTargets, nil
}

func deleteDemoDataTx(ctx context.Context, tx *sql.Tx) ([]link.CacheTarget, error) {
	userIDs, err := queryInt64SliceTx(ctx, tx,
		`SELECT id FROM users WHERE email = ANY($1)
UNION
SELECT user_id FROM user_identities WHERE issuer = $2`,
		allDemoEmails(), identity.DemoIssuer,
	)
	if err != nil {
		return nil, fmt.Errorf("find demo users: %w", err)
	}

	var tenantIDs []int64
	if len(userIDs) > 0 {
		tenantIDs, err = queryInt64SliceTx(ctx, tx,
			`SELECT id FROM tenants WHERE external_id = ANY($1)
UNION
SELECT DISTINCT m.tenant_id
FROM memberships m
WHERE m.user_id = ANY($2)
  AND NOT EXISTS (
      SELECT 1 FROM memberships other
      WHERE other.tenant_id = m.tenant_id
        AND NOT (other.user_id = ANY($2))
  )`,
			[]string{TeamOrgExternalID, PersonalOrgExternalID}, userIDs,
		)
	} else {
		tenantIDs, err = queryInt64SliceTx(ctx, tx,
			`SELECT id FROM tenants WHERE external_id = ANY($1)`,
			[]string{TeamOrgExternalID, PersonalOrgExternalID},
		)
	}
	if err != nil {
		return nil, fmt.Errorf("find demo tenants: %w", err)
	}

	linkIDs, linkTargets, err := findDemoLinksTx(ctx, tx, tenantIDs)
	if err != nil {
		return nil, err
	}

	if len(linkIDs) > 0 {
		for _, q := range []string{
			`DELETE FROM link_visitors_daily WHERE link_id = ANY($1)`,
			`DELETE FROM link_dimension_daily WHERE link_id = ANY($1)`,
			`DELETE FROM link_clicks_hourly WHERE link_id = ANY($1)`,
			`DELETE FROM link_clicks_daily WHERE link_id = ANY($1)`,
			`DELETE FROM link_tags WHERE link_id = ANY($1)`,
		} {
			if _, err := tx.ExecContext(ctx, q, linkIDs); err != nil {
				return nil, fmt.Errorf("delete demo link dependents: %w", err)
			}
		}
	}

	if len(tenantIDs) > 0 {
		for _, q := range []string{
			`DELETE FROM tenant_dimension_daily WHERE tenant_id = ANY($1)`,
			`DELETE FROM link_tags WHERE tenant_id = ANY($1)`,
			`DELETE FROM links WHERE tenant_id = ANY($1)`,
			`DELETE FROM domains WHERE tenant_id = ANY($1)`,
			`DELETE FROM tags WHERE tenant_id = ANY($1)`,
			`DELETE FROM webhook_deliveries WHERE tenant_id = ANY($1)`,
			`DELETE FROM webhooks WHERE tenant_id = ANY($1)`,
			`DELETE FROM api_keys WHERE tenant_id = ANY($1)`,
			`DELETE FROM audit_logs WHERE tenant_id = ANY($1)`,
			`DELETE FROM invitations WHERE tenant_id = ANY($1)`,
			`DELETE FROM import_job_errors WHERE tenant_id = ANY($1)`,
			`DELETE FROM import_jobs WHERE tenant_id = ANY($1)`,
			`DELETE FROM jobs WHERE tenant_id = ANY($1)`,
			`DELETE FROM idempotency_keys WHERE scope_kind = 'tenant' AND scope_id = ANY($1)`,
			`DELETE FROM memberships WHERE tenant_id = ANY($1)`,
			`DELETE FROM tenants WHERE id = ANY($1)`,
		} {
			if _, err := tx.ExecContext(ctx, q, tenantIDs); err != nil {
				return nil, fmt.Errorf("delete demo tenant dependents: %w", err)
			}
		}
	}

	if len(userIDs) > 0 {
		for _, q := range []string{
			`DELETE FROM sessions WHERE user_id = ANY($1)`,
			`DELETE FROM user_identities WHERE user_id = ANY($1)`,
			`DELETE FROM memberships WHERE user_id = ANY($1)`,
			`DELETE FROM idempotency_keys WHERE scope_kind = 'user' AND scope_id = ANY($1)`,
			`DELETE FROM users WHERE id = ANY($1)`,
		} {
			if _, err := tx.ExecContext(ctx, q, userIDs); err != nil {
				return nil, fmt.Errorf("delete demo user dependents: %w", err)
			}
		}
	}

	return linkTargets, nil
}

func queryInt64SliceTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func upsertDemoUsersTx(ctx context.Context, tx *sql.Tx, now time.Time) (map[string]int64, error) {
	out := make(map[string]int64, len(demoPersonas))
	createdAt := now.Add(-70 * day)
	for _, p := range demoPersonas {
		var userID int64
		err := tx.QueryRowContext(ctx,
			`SELECT user_id FROM user_identities WHERE issuer = $1 AND subject = $2`,
			identity.DemoIssuer, p.Subject,
		).Scan(&userID)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE email = $1 ORDER BY id ASC LIMIT 1`, p.Email).Scan(&userID)
			if errors.Is(err, sql.ErrNoRows) {
				err = tx.QueryRowContext(ctx,
					`INSERT INTO users (email, name, created_at) VALUES ($1, $2, $3) RETURNING id`,
					p.Email, p.Name, createdAt,
				).Scan(&userID)
				if err != nil {
					return nil, fmt.Errorf("insert demo user %s: %w", p.Email, err)
				}
			} else if err != nil {
				return nil, fmt.Errorf("find demo user %s: %w", p.Email, err)
			}
			if _, err := tx.ExecContext(ctx, `
INSERT INTO user_identities (user_id, issuer, subject, email, email_verified, created_at)
VALUES ($1, $2, $3, $4, TRUE, $5)
ON CONFLICT (issuer, subject) DO NOTHING`,
				userID, identity.DemoIssuer, p.Subject, p.Email, createdAt,
			); err != nil {
				return nil, fmt.Errorf("insert demo identity %s: %w", p.Subject, err)
			}
		} else if err != nil {
			return nil, fmt.Errorf("lookup demo identity %s: %w", p.Subject, err)
		}
		out[p.Key] = userID
	}
	return out, nil
}

func insertDemoOrgsTx(ctx context.Context, tx *sql.Tx, userIDs map[string]int64, now time.Time) (map[string]SeededOrg, error) {
	orgs := map[string]SeededOrg{}
	specs := []struct {
		extID     string
		name      string
		quota     int64
		rateLimit int
		createdAt time.Time
		members   []struct {
			key  string
			role identity.Role
		}
	}{
		{
			extID:     TeamOrgExternalID,
			name:      TeamOrgName,
			quota:     200,
			rateLimit: 50,
			createdAt: now.Add(-65 * day),
			members: []struct {
				key  string
				role identity.Role
			}{
				{key: "owner", role: identity.RoleOwner},
				{key: "coowner", role: identity.RoleOwner},
				{key: "admin", role: identity.RoleAdmin},
				{key: "member", role: identity.RoleMember},
			},
		},
		{
			extID:     PersonalOrgExternalID,
			name:      PersonalOrgName,
			quota:     100,
			rateLimit: 20,
			createdAt: now.Add(-35 * day),
			members: []struct {
				key  string
				role identity.Role
			}{
				{key: "owner", role: identity.RoleOwner},
				{key: "member", role: identity.RoleMember},
			},
		},
	}

	monthStart := pgtx.UTCMonthStart(now)
	for _, s := range specs {
		var id int64
		err := tx.QueryRowContext(ctx, `
INSERT INTO tenants (name, external_id, link_quota, rate_limit_per_second, link_usage, link_usage_month, created_at)
VALUES ($1, $2, $3, $4, 0, $5, $6)
RETURNING id`,
			s.name, s.extID, s.quota, s.rateLimit, monthStart, s.createdAt,
		).Scan(&id)
		if err != nil {
			return nil, fmt.Errorf("insert demo org %s: %w", s.extID, err)
		}
		for _, m := range s.members {
			if _, err := tx.ExecContext(ctx, `
INSERT INTO memberships (user_id, tenant_id, role, created_at)
VALUES ($1, $2, $3, $4)`,
				userIDs[m.key], id, string(m.role), s.createdAt,
			); err != nil {
				return nil, fmt.Errorf("insert demo membership %s/%s: %w", s.extID, m.key, err)
			}
		}
		orgs[s.extID] = SeededOrg{
			ID:         id,
			Name:       s.name,
			ExternalID: s.extID,
			LinkQuota:  s.quota,
		}
	}
	return orgs, nil
}

func insertDemoTagsTx(ctx context.Context, tx *sql.Tx, orgs map[string]SeededOrg, now time.Time) (map[string]map[string]int64, error) {
	result := map[string]map[string]int64{
		TeamOrgExternalID:     {},
		PersonalOrgExternalID: {},
	}
	byOrg := map[string][]tagSpec{
		TeamOrgExternalID:     teamTagSpecs,
		PersonalOrgExternalID: personalTagSpecs,
	}
	createdAt := now.Add(-60 * day)
	for extID, specs := range byOrg {
		tenantID := orgs[extID].ID
		for _, ts := range specs {
			var tagID int64
			err := tx.QueryRowContext(ctx, `
INSERT INTO tags (tenant_id, name, color, created_at, updated_at)
VALUES ($1, $2, $3, $4, $4)
RETURNING id`,
				tenantID, ts.Name, string(ts.Color), createdAt,
			).Scan(&tagID)
			if err != nil {
				return nil, fmt.Errorf("insert demo tag %s/%s: %w", extID, ts.Name, err)
			}
			result[extID][ts.Name] = tagID
		}
	}
	return result, nil
}

type seededLink struct {
	ID       int64
	TenantID int64
	Spec     linkSpec
	Created  time.Time
	EndAt    time.Time
}

func insertDemoLinksTx(
	ctx context.Context,
	tx *sql.Tx,
	orgs map[string]SeededOrg,
	userIDs map[string]int64,
	tags map[string]map[string]int64,
	now time.Time,
) ([]seededLink, map[int64]int64, error) {
	seeded := make([]seededLink, 0, len(demoLinkSpecs))
	monthUsage := make(map[int64]int64, len(orgs))
	monthStart := pgtx.UTCMonthStart(now)

	for _, sp := range demoLinkSpecs {
		if !link.ValidCode(sp.Code) {
			return nil, nil, fmt.Errorf("invalid demo code %q", sp.Code)
		}
		tenantID := orgs[sp.OrgExternalID].ID
		createdAt := now.Add(sp.CreatedOffset)
		if !createdAt.Before(now) {
			createdAt = now.Add(-time.Hour)
		}
		var (
			expiresAt  sql.NullTime
			disabledAt sql.NullTime
			deletedAt  sql.NullTime
			bannedAt   sql.NullTime
			banReason  sql.NullString
			banSource  sql.NullString
		)
		endAt := now
		if sp.ExpiresOffset != nil {
			t := now.Add(*sp.ExpiresOffset)
			expiresAt = sql.NullTime{Time: t, Valid: true}
			if t.Before(endAt) {
				endAt = t
			}
		}
		if sp.DisabledOff != nil {
			t := now.Add(*sp.DisabledOff)
			disabledAt = sql.NullTime{Time: t, Valid: true}
			if t.Before(endAt) {
				endAt = t
			}
		}
		if sp.DeletedOff != nil {
			t := now.Add(*sp.DeletedOff)
			deletedAt = sql.NullTime{Time: t, Valid: true}
			if t.Before(endAt) {
				endAt = t
			}
		}
		if sp.BannedOff != nil {
			t := now.Add(*sp.BannedOff)
			bannedAt = sql.NullTime{Time: t, Valid: true}
			banReason = sql.NullString{String: string(sp.BanReason), Valid: true}
			banSource = sql.NullString{String: string(sp.BanSource), Valid: true}
			if t.Before(endAt) {
				endAt = t
			}
		}
		var creatorID sql.NullInt64
		if uid := userIDs[sp.CreatorKey]; uid > 0 {
			creatorID = sql.NullInt64{Int64: uid, Valid: true}
		}

		var linkID int64
		err := tx.QueryRowContext(ctx, `
INSERT INTO links (
    tenant_id, code, url, title, created_by, version,
    expires_at, disabled_at, deleted_at, banned_at, ban_reason, ban_source,
    created_at, updated_at
)
VALUES ($1, $2, $3, $4, $5, 1, $6, $7, $8, $9, $10, $11, $12, $12)
RETURNING id`,
			tenantID, sp.Code, sp.URL, sp.Title, creatorID,
			expiresAt, disabledAt, deletedAt, bannedAt, banReason, banSource, createdAt,
		).Scan(&linkID)
		if err != nil {
			return nil, nil, fmt.Errorf("insert demo link %s: %w", sp.Code, err)
		}

		if !createdAt.Before(monthStart) {
			monthUsage[tenantID]++
		}

		for _, tagName := range sp.Tags {
			tagID := tags[sp.OrgExternalID][tagName]
			if _, err := tx.ExecContext(ctx, `
INSERT INTO link_tags (tenant_id, link_id, tag_id, created_at)
VALUES ($1, $2, $3, $4)`,
				tenantID, linkID, tagID, createdAt,
			); err != nil {
				return nil, nil, fmt.Errorf("insert demo link_tag %s/%s: %w", sp.Code, tagName, err)
			}
		}

		seeded = append(seeded, seededLink{
			ID:       linkID,
			TenantID: tenantID,
			Spec:     sp,
			Created:  createdAt,
			EndAt:    endAt,
		})
	}
	return seeded, monthUsage, nil
}

type analyticsSummary struct {
	daysSeeded  int
	totalClicks int64
	totalUV     int64
}

func seedLinkAnalyticsTx(ctx context.Context, tx *sql.Tx, links []seededLink, now time.Time) (analyticsSummary, error) {
	var (
		dailyTenantIDs []int64
		dailyLinkIDs   []int64
		dailyDays      []string
		dailyClicks    []int64
		dailyBotClicks []int64
		dailyUVs       []int64

		hourlyLinkIDs   []int64
		hourlyTimes     []time.Time
		hourlyClicks    []int64
		hourlyBotClicks []int64

		dimLinkIDs []int64
		dimDays    []string
		dimNames   []string
		dimValues  []string
		dimCounts  []int64

		visLinkIDs []int64
		visDays    []string
		visHashes  [][]byte

		updLinkIDs []int64
		updClicks  []int64
		updUVs     []int64
		updLastAt  []time.Time
	)

	today := pgtx.UTCDayStart(now)
	nowHour := link.HourStart(now)
	yesterday := today.AddDate(0, 0, -1)
	startWindowDay := today.AddDate(0, 0, -59)
	uniqueDays := make(map[string]struct{}, 60)
	var summary analyticsSummary

	for linkIdx, item := range links {
		if item.Spec.BaseDaily <= 0 || item.Spec.DeletedOff != nil {
			continue
		}
		firstDay := pgtx.UTCDayStart(item.Created)
		if firstDay.Before(startWindowDay) {
			firstDay = startWindowDay
		}
		lastDay := pgtx.UTCDayStart(item.EndAt)
		if lastDay.After(today) {
			lastDay = today
		}
		if lastDay.Before(firstDay) {
			continue
		}

		var (
			linkTotalClicks int64
			linkTotalUV     int64
			todayClicks     int64
			todayBotClicks  int64
			yestClicks      int64
			yestBotClicks   int64
			lastClickTS     time.Time
		)

		dayNum := 0
		for d := firstDay; !d.After(lastDay); d = d.AddDate(0, 0, 1) {
			dayStr := link.DayKey(d)
			uniqueDays[dayStr] = struct{}{}

			clicks := dailyCurveCount(item.Spec.BaseDaily, linkIdx, dayNum, int(today.Sub(d)/day))
			dayNum++
			if clicks <= 0 {
				continue
			}
			botClicks := clicks / 12
			if botClicks == 0 && clicks >= 10 {
				botClicks = 1
			}
			humanClicks := clicks - botClicks
			var uv int64
			if humanClicks > 0 {
				uv = max(1, (humanClicks*72+50)/100)
				if uv > humanClicks {
					uv = humanClicks
				}
			}

			dailyTenantIDs = append(dailyTenantIDs, item.TenantID)
			dailyLinkIDs = append(dailyLinkIDs, item.ID)
			dailyDays = append(dailyDays, dayStr)
			dailyClicks = append(dailyClicks, clicks)
			dailyBotClicks = append(dailyBotClicks, botClicks)
			dailyUVs = append(dailyUVs, uv)

			linkTotalClicks += clicks
			linkTotalUV += uv
			summary.totalClicks += clicks
			summary.totalUV += uv

			if d.Equal(today) {
				todayClicks = clicks
				todayBotClicks = botClicks
				lastClickTS = now.Add(-time.Duration(linkIdx*3+1) * time.Minute)
				if lastClickTS.Before(today) {
					lastClickTS = today.Add(time.Minute)
				}
			} else {
				if d.Equal(yesterday) {
					yestClicks = clicks
					yestBotClicks = botClicks
				}
				lastClickTS = d.Add(19*time.Hour + time.Duration(linkIdx%45)*time.Minute)
			}

			// 访客哈希（与 link_clicks_daily.unique_visitors 严格一一对应）。
			for i := range uv {
				visLinkIDs = append(visLinkIDs, item.ID)
				visDays = append(visDays, dayStr)
				visHashes = append(visHashes, deterministicVisitorHash(item.ID, dayStr, i))
			}

			// 6 维人类流量拆分 + bot 独立设备维度，保证分母与人类点击严丝合缝。
			appendDim := func(dimName string, labels []string, weights []int, total int64) {
				if total <= 0 {
					return
				}
				parts := distribute(total, weights)
				for idx, cnt := range parts {
					if cnt <= 0 {
						continue
					}
					dimLinkIDs = append(dimLinkIDs, item.ID)
					dimDays = append(dimDays, dayStr)
					dimNames = append(dimNames, dimName)
					dimValues = append(dimValues, labels[idx])
					dimCounts = append(dimCounts, cnt)
				}
			}

			if botClicks > 0 {
				dimLinkIDs = append(dimLinkIDs, item.ID)
				dimDays = append(dimDays, dayStr)
				dimNames = append(dimNames, click.DimensionDevice)
				dimValues = append(dimValues, click.DeviceBot)
				dimCounts = append(dimCounts, botClicks)
			}
			if humanClicks > 0 {
				appendDim(click.DimensionReferrer,
					[]string{"direct", "github.com", "google.com", "news.ycombinator.com", "mp.weixin.qq.com", "x.com"},
					[]int{32, 22, 18, 12, 10, 6},
					humanClicks,
				)
				appendDim(click.DimensionCountry,
					[]string{"CN", "US", "JP", "SG", "DE", "GB"},
					[]int{52, 20, 10, 8, 5, 5},
					humanClicks,
				)
				appendDim(click.DimensionOS,
					[]string{click.OSMacOS, click.OSWindows, click.OSIOS, click.OSAndroid, click.OSLinux},
					[]int{30, 26, 20, 16, 8},
					humanClicks,
				)
				appendDim(click.DimensionBrowser,
					[]string{click.BrowserChrome, click.BrowserSafari, click.BrowserWeChat, click.BrowserEdge, click.BrowserFirefox, click.BrowserLark},
					[]int{42, 20, 16, 10, 7, 5},
					humanClicks,
				)
				appendDim(click.DimensionDevice,
					[]string{click.DeviceDesktop, click.DeviceMobile, click.DeviceTablet},
					[]int{58, 36, 6},
					humanClicks,
				)
				qrWeight := max(item.Spec.QRPercent, 5)
				clickWeight := max(100-qrWeight, 5)
				appendDim(click.DimensionTrigger,
					[]string{click.TriggerClick, click.TriggerQR},
					[]int{clickWeight, qrWeight},
					humanClicks,
				)
			}
		}

		if item.Spec.HasHourly && (todayClicks > 0 || yestClicks > 0) {
			appendHourlySeries(today, nowHour, item.ID, todayClicks, todayBotClicks, yestClicks, yestBotClicks,
				&hourlyLinkIDs, &hourlyTimes, &hourlyClicks, &hourlyBotClicks)
		}

		if linkTotalClicks > 0 {
			updLinkIDs = append(updLinkIDs, item.ID)
			updClicks = append(updClicks, linkTotalClicks)
			updUVs = append(updUVs, linkTotalUV)
			updLastAt = append(updLastAt, lastClickTS)
		}
	}

	if len(dailyLinkIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks, bot_clicks, unique_visitors)
SELECT t_id, l_id, d::date, c, bc, uv
FROM unnest($1::bigint[], $2::bigint[], $3::text[], $4::bigint[], $5::bigint[], $6::bigint[])
    AS x(t_id, l_id, d, c, bc, uv)`,
			dailyTenantIDs, dailyLinkIDs, dailyDays, dailyClicks, dailyBotClicks, dailyUVs,
		); err != nil {
			return analyticsSummary{}, fmt.Errorf("insert demo link_clicks_daily: %w", err)
		}
	}

	if len(hourlyLinkIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO link_clicks_hourly (link_id, hour, clicks, bot_clicks)
SELECT l_id, h, c, bc
FROM unnest($1::bigint[], $2::timestamptz[], $3::bigint[], $4::bigint[])
    AS x(l_id, h, c, bc)`,
			hourlyLinkIDs, hourlyTimes, hourlyClicks, hourlyBotClicks,
		); err != nil {
			return analyticsSummary{}, fmt.Errorf("insert demo link_clicks_hourly: %w", err)
		}
	}

	if len(dimLinkIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO link_dimension_daily (link_id, day, dimension, value, clicks)
SELECT l_id, d::date, dim, val, c
FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[], $5::bigint[])
    AS x(l_id, d, dim, val, c)`,
			dimLinkIDs, dimDays, dimNames, dimValues, dimCounts,
		); err != nil {
			return analyticsSummary{}, fmt.Errorf("insert demo link_dimension_daily: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO tenant_dimension_daily (tenant_id, day, dimension, value, clicks)
SELECT c.tenant_id, d.day, d.dimension, d.value, SUM(d.clicks)::bigint
FROM link_clicks_daily c
JOIN link_dimension_daily d
  ON d.link_id = c.link_id
 AND d.day = c.day
WHERE c.link_id = ANY($1::bigint[])
GROUP BY c.tenant_id, d.day, d.dimension, d.value`,
			updLinkIDs,
		); err != nil {
			return analyticsSummary{}, fmt.Errorf("insert demo tenant_dimension_daily: %w", err)
		}
	}

	if len(visLinkIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO link_visitors_daily (link_id, day, visitor_hash)
SELECT l_id, d::date, vh
FROM unnest($1::bigint[], $2::text[], $3::bytea[])
    AS x(l_id, d, vh)`,
			visLinkIDs, visDays, visHashes,
		); err != nil {
			return analyticsSummary{}, fmt.Errorf("insert demo link_visitors_daily: %w", err)
		}
	}

	if len(updLinkIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
UPDATE links AS l
SET clicks = x.c,
    unique_visitors = x.uv,
    last_clicked_at = x.last_at
FROM unnest($1::bigint[], $2::bigint[], $3::bigint[], $4::timestamptz[])
    AS x(id, c, uv, last_at)
WHERE l.id = x.id`,
			updLinkIDs, updClicks, updUVs, updLastAt,
		); err != nil {
			return analyticsSummary{}, fmt.Errorf("update demo links totals: %w", err)
		}
	}

	summary.daysSeeded = len(uniqueDays)
	return summary, nil
}

func appendHourlySeries(
	today, nowHour time.Time,
	linkID, todayClicks, todayBotClicks, yestClicks, yestBotClicks int64,
	outIDs *[]int64,
	outHours *[]time.Time,
	outClicks *[]int64,
	outBotClicks *[]int64,
) {
	hoursToday := int(nowHour.Sub(today)/time.Hour) + 1
	if hoursToday > 0 && todayClicks > 0 {
		weights := make([]int, hoursToday)
		hours := make([]time.Time, hoursToday)
		for i := range hoursToday {
			hours[i] = today.Add(time.Duration(i) * time.Hour)
			weights[i] = 1 + (i%5)*2
		}
		parts := distribute(todayClicks, weights)
		botParts := distributeCapped(todayBotClicks, parts)
		for i, c := range parts {
			if c <= 0 {
				continue
			}
			*outIDs = append(*outIDs, linkID)
			*outHours = append(*outHours, hours[i])
			*outClicks = append(*outClicks, c)
			*outBotClicks = append(*outBotClicks, botParts[i])
		}
	}

	hoursYest := 24 - hoursToday
	if hoursYest > 0 && yestClicks > 0 {
		windowStart := nowHour.Add(-23 * time.Hour)
		yestSubset := max(1, (yestClicks*int64(hoursYest))/24)
		if yestSubset > yestClicks {
			yestSubset = yestClicks
		}
		yestBotSubset := min(yestBotClicks, yestSubset)
		weights := make([]int, hoursYest)
		hours := make([]time.Time, hoursYest)
		for i := range hoursYest {
			hours[i] = windowStart.Add(time.Duration(i) * time.Hour)
			weights[i] = 1 + ((i + 2) % 4)
		}
		parts := distribute(yestSubset, weights)
		botParts := distributeCapped(yestBotSubset, parts)
		for i, c := range parts {
			if c <= 0 {
				continue
			}
			*outIDs = append(*outIDs, linkID)
			*outHours = append(*outHours, hours[i])
			*outClicks = append(*outClicks, c)
			*outBotClicks = append(*outBotClicks, botParts[i])
		}
	}
}

func dailyCurveCount(base int64, linkIdx, dayIdx, daysAgo int) int64 {
	// 制造缓慢上升曲线 + 周期波峰，让 7d/30d 趋势、环比和 MA7 呈现自然波动。
	trend := 100 + max(0, 60-daysAgo)/2
	wave := []int64{85, 95, 110, 125, 105, 78, 72}[(dayIdx+linkIdx)%7]
	spike := int64(100)
	if daysAgo == 3 || daysAgo == 18 {
		spike = 145
	}
	val := (base * int64(trend) * wave * spike) / 1_000_000
	if val < 2 {
		val = 2
	}
	return val
}

func distribute(total int64, weights []int) []int64 {
	out := make([]int64, len(weights))
	if total <= 0 || len(weights) == 0 {
		return out
	}
	sumW := 0
	for _, w := range weights {
		sumW += w
	}
	if sumW <= 0 {
		out[0] = total
		return out
	}
	var assigned int64
	for i, w := range weights {
		v := (total * int64(w)) / int64(sumW)
		out[i] = v
		assigned += v
	}
	rem := total - assigned
	for i := 0; rem > 0; i = (i + 1) % len(out) {
		out[i]++
		rem--
	}
	return out
}

func distributeCapped(total int64, caps []int64) []int64 {
	out := make([]int64, len(caps))
	rem := total
	if rem <= 0 {
		return out
	}
	var capSum int64
	for _, c := range caps {
		capSum += c
	}
	if capSum <= 0 {
		return out
	}
	for i, c := range caps {
		if c <= 0 || rem <= 0 {
			continue
		}
		share := min((total*c)/capSum, c, rem)
		out[i] = share
		rem -= share
	}
	for i := 0; i < len(caps) && rem > 0; i++ {
		if out[i] < caps[i] {
			add := min(rem, caps[i]-out[i])
			out[i] += add
			rem -= add
		}
	}
	return out
}

func deterministicVisitorHash(linkID int64, dayStr string, index int64) []byte {
	sum := sha256.Sum256(fmt.Appendf(nil, "ori-demo-visitor:%d:%s:%d", linkID, dayStr, index))
	out := make([]byte, click.VisitorHashBytes)
	copy(out, sum[:click.VisitorHashBytes])
	return out
}

func updateTenantUsageTx(ctx context.Context, tx *sql.Tx, orgs map[string]SeededOrg, usage map[int64]int64, now time.Time) error {
	monthStart := pgtx.UTCMonthStart(now)
	for _, org := range orgs {
		if _, err := tx.ExecContext(ctx, `
UPDATE tenants
SET link_usage = $2,
    link_usage_month = $3
WHERE id = $1`,
			org.ID, usage[org.ID], monthStart,
		); err != nil {
			return fmt.Errorf("update demo tenant usage %s: %w", org.ExternalID, err)
		}
	}
	return nil
}

func insertDemoAPIKeysTx(ctx context.Context, tx *sql.Tx, teamTenantID int64, userIDs map[string]int64, now time.Time) (map[string]int64, error) {
	keyIDs := make(map[string]int64, 2)
	specs := []struct {
		key       string
		name      string
		scopes    []string
		createdBy int64
		expiresAt sql.NullTime
		lastUsed  sql.NullTime
		createdAt time.Time
	}{
		{
			key:       "cicd",
			name:      "CI/CD 发布流水线",
			scopes:    []string{string(identity.PermLinksRead), string(identity.PermLinksWrite), string(identity.PermStatsRead)},
			createdBy: userIDs["owner"],
			lastUsed:  sql.NullTime{Time: now.Add(-2 * time.Hour), Valid: true},
			createdAt: now.Add(-30 * day),
		},
		{
			key:       "analytics",
			name:      "BI 数据同步脚本",
			scopes:    []string{string(identity.PermLinksRead), string(identity.PermStatsRead)},
			createdBy: userIDs["admin"],
			expiresAt: sql.NullTime{Time: now.Add(90 * day), Valid: true},
			lastUsed:  sql.NullTime{Time: now.Add(-18 * time.Hour), Valid: true},
			createdAt: now.Add(-14 * day),
		},
	}

	for _, sp := range specs {
		var randomSecret [32]byte
		if _, err := rand.Read(randomSecret[:]); err != nil {
			return nil, fmt.Errorf("generate demo api key hash: %w", err)
		}
		hash := sha256.Sum256(randomSecret[:])
		var id int64
		if err := tx.QueryRowContext(ctx, `
INSERT INTO api_keys (tenant_id, name, key_hash, scopes, created_by, expires_at, last_used_at, created_at)
VALUES ($1, $2, $3, $4::text[], $5, $6, $7, $8)
RETURNING id`,
			teamTenantID, sp.name, hash[:], sp.scopes, sp.createdBy, sp.expiresAt, sp.lastUsed, sp.createdAt,
		).Scan(&id); err != nil {
			return nil, fmt.Errorf("insert demo api key %s: %w", sp.key, err)
		}
		keyIDs[sp.key] = id
	}
	return keyIDs, nil
}

func insertDemoWebhooksTx(ctx context.Context, tx *sql.Tx, cipher *webhook.SecretCipher, teamTenantID, ownerID int64, now time.Time) (map[string]int64, error) {
	webhookIDs := make(map[string]int64, 2)

	sec1, prefix1, err := webhook.GenerateSecret()
	if err != nil {
		return nil, err
	}
	ct1, err := cipher.Encrypt(teamTenantID, sec1)
	if err != nil {
		return nil, fmt.Errorf("encrypt demo webhook 1: %w", err)
	}
	var wh1ID int64
	if err := tx.QueryRowContext(ctx, `
INSERT INTO webhooks (
    tenant_id, url, description, events, secret_ciphertext, secret_prefix,
    enabled, consecutive_failures, disabled_reason, disabled_at, created_by, created_at, updated_at
)
VALUES ($1, $2, $3, $4::text[], $5, $6, TRUE, 0, '', NULL, $7, $8, $8)
RETURNING id`,
		teamTenantID,
		"https://hooks.example.com/ori/link-events",
		"运营平台短链事件实时通知",
		[]string{
			string(webhook.EventLinkCreated),
			string(webhook.EventLinkUpdated),
			string(webhook.EventLinkDeleted),
			string(webhook.EventLinkRestored),
		},
		ct1, prefix1, ownerID, now.Add(-25*day),
	).Scan(&wh1ID); err != nil {
		return nil, fmt.Errorf("insert demo webhook 1: %w", err)
	}
	webhookIDs["active"] = wh1ID

	sec2, prefix2, err := webhook.GenerateSecret()
	if err != nil {
		return nil, err
	}
	ct2, err := cipher.Encrypt(teamTenantID, sec2)
	if err != nil {
		return nil, fmt.Errorf("encrypt demo webhook 2: %w", err)
	}
	disabledAt := now.Add(-6 * time.Hour)
	var wh2ID int64
	if err := tx.QueryRowContext(ctx, `
INSERT INTO webhooks (
    tenant_id, url, description, events, secret_ciphertext, secret_prefix,
    enabled, consecutive_failures, disabled_reason, disabled_at, created_by, created_at, updated_at
)
VALUES ($1, $2, $3, $4::text[], $5, $6, FALSE, 10, $7, $8, $9, $10, $8)
RETURNING id`,
		teamTenantID,
		"https://legacy-crm.example.com/ori/webhook",
		"旧版 CRM 同步回调（连续失败自动熔断）",
		[]string{string(webhook.EventLinkCreated), string(webhook.EventLinkBanned)},
		ct2, prefix2, string(webhook.DisabledReasonConsecutiveFailures), disabledAt, ownerID, now.Add(-20*day),
	).Scan(&wh2ID); err != nil {
		return nil, fmt.Errorf("insert demo webhook 2: %w", err)
	}
	webhookIDs["broken"] = wh2ID

	type deliveryRow struct {
		webhookID       int64
		jobID           int64
		deliveryID      string
		event           webhook.EventType
		attempt         int
		status          webhook.DeliveryStatus
		httpStatus      *int
		durationMs      int
		errorMessage    string
		responseSnippet string
		createdAt       time.Time
	}
	s200, s503, s502 := 200, 503, 502
	deliveries := []deliveryRow{
		{
			webhookID:       wh1ID,
			jobID:           910001,
			deliveryID:      "dlv_910001",
			event:           webhook.EventLinkCreated,
			attempt:         1,
			status:          webhook.StatusSuccess,
			httpStatus:      &s200,
			durationMs:      84,
			responseSnippet: `{"received":true}`,
			createdAt:       now.Add(-12 * time.Hour),
		},
		{
			webhookID:       wh1ID,
			jobID:           910002,
			deliveryID:      "dlv_910002",
			event:           webhook.EventLinkUpdated,
			attempt:         1,
			status:          webhook.StatusSuccess,
			httpStatus:      &s200,
			durationMs:      61,
			responseSnippet: `{"ok":true}`,
			createdAt:       now.Add(-4 * time.Hour),
		},
		{
			webhookID:       wh2ID,
			jobID:           910003,
			deliveryID:      "dlv_910003",
			event:           webhook.EventLinkBanned,
			attempt:         1,
			status:          webhook.StatusRetry,
			httpStatus:      &s503,
			durationMs:      1420,
			errorMessage:    "webhook endpoint returned HTTP 503",
			responseSnippet: "Service Unavailable",
			createdAt:       now.Add(-8 * time.Hour),
		},
		{
			webhookID:       wh2ID,
			jobID:           910003,
			deliveryID:      "dlv_910003",
			event:           webhook.EventLinkBanned,
			attempt:         6,
			status:          webhook.StatusFailed,
			httpStatus:      &s502,
			durationMs:      5012,
			errorMessage:    "webhook endpoint returned HTTP 502",
			responseSnippet: "Bad Gateway",
			createdAt:       disabledAt,
		},
	}

	for _, d := range deliveries {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO webhook_deliveries (
    tenant_id, webhook_id, job_id, delivery_id, event, attempt, status,
    http_status, duration_ms, error_message, response_snippet, created_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			teamTenantID, d.webhookID, d.jobID, d.deliveryID, string(d.event), d.attempt, string(d.status),
			d.httpStatus, d.durationMs, d.errorMessage, d.responseSnippet, d.createdAt,
		); err != nil {
			return nil, fmt.Errorf("insert demo webhook delivery %s: %w", d.deliveryID, err)
		}
	}
	return webhookIDs, nil
}

func insertDemoAuditLogsTx(
	ctx context.Context,
	tx *sql.Tx,
	orgs map[string]SeededOrg,
	userIDs map[string]int64,
	keyIDs map[string]int64,
	webhookIDs map[string]int64,
	now time.Time,
) (int, error) {
	teamID := orgs[TeamOrgExternalID].ID
	personalID := orgs[PersonalOrgExternalID].ID

	type auditEntry struct {
		tenantID   int64
		actorKind  audit.ActorKind
		actorID    *int64
		action     audit.Action
		targetType audit.TargetType
		targetID   string
		requestID  string
		metadata   map[string]any
		createdAt  time.Time
	}

	ownerID := userIDs["owner"]
	adminID := userIDs["admin"]
	memberID := userIDs["member"]
	cicdKeyID := keyIDs["cicd"]
	brokenWH := fmt.Sprintf("%d", webhookIDs["broken"])
	activeWH := fmt.Sprintf("%d", webhookIDs["active"])

	entries := []auditEntry{
		{
			tenantID:   teamID,
			actorKind:  audit.ActorUser,
			actorID:    &ownerID,
			action:     audit.ActionOrgCreate,
			targetType: audit.TargetOrg,
			targetID:   fmt.Sprintf("%d", teamID),
			requestID:  "demo-req-001",
			metadata:   map[string]any{"name": TeamOrgName},
			createdAt:  now.Add(-58 * day),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorUser,
			actorID:    &ownerID,
			action:     audit.ActionAPIKeyIssue,
			targetType: audit.TargetAPIKey,
			targetID:   fmt.Sprintf("%d", cicdKeyID),
			requestID:  "demo-req-002",
			metadata:   map[string]any{"name": "CI/CD 发布流水线"},
			createdAt:  now.Add(-30 * day),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorUser,
			actorID:    &ownerID,
			action:     audit.ActionWebhookCreate,
			targetType: audit.TargetWebhook,
			targetID:   activeWH,
			requestID:  "demo-req-003",
			metadata:   map[string]any{"url": "https://hooks.example.com/ori/link-events"},
			createdAt:  now.Add(-25 * day),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorUser,
			actorID:    &adminID,
			action:     audit.ActionLinkUpdate,
			targetType: audit.TargetLink,
			targetID:   "OriWebh8",
			requestID:  "demo-req-004",
			metadata:   map[string]any{"previous_url": "https://webhooks.fyi/v1", "url": "https://webhooks.fyi/"},
			createdAt:  now.Add(-15 * day),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorUser,
			actorID:    &ownerID,
			action:     audit.ActionLinkBulkImport,
			targetType: audit.TargetImportJob,
			targetID:   "demo-batch-1",
			requestID:  "demo-req-005",
			metadata:   map[string]any{"succeeded_rows": 12, "failed_rows": 0},
			createdAt:  now.Add(-12 * day),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorAPIKey,
			actorID:    &cicdKeyID,
			action:     audit.ActionLinkCreate,
			targetType: audit.TargetLink,
			targetID:   "OriSdk11",
			requestID:  "demo-req-006",
			metadata:   map[string]any{"url": "https://pkg.go.dev/net/http"},
			createdAt:  now.Add(-8 * day),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorSystem,
			actorID:    nil,
			action:     audit.ActionLinkBan,
			targetType: audit.TargetLink,
			targetID:   "OriBan20",
			requestID:  "demo-risk-007",
			metadata:   map[string]any{"url": "https://phish-demo.invalid/login-verify", "reason": "phishing", "source": "risk"},
			createdAt:  now.Add(-4 * day),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorOperator,
			actorID:    nil,
			action:     audit.ActionTenantLimitsUpdate,
			targetType: audit.TargetOrg,
			targetID:   fmt.Sprintf("%d", teamID),
			requestID:  "cli:ops@demo-host",
			metadata:   map[string]any{"link_quota": 1000, "rate_limit_per_second": 50},
			createdAt:  now.Add(-3 * day),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorUser,
			actorID:    &memberID,
			action:     audit.ActionLinkDelete,
			targetType: audit.TargetLink,
			targetID:   "OriTrsh1",
			requestID:  "demo-req-008",
			metadata:   map[string]any{"url": "https://ori.example.com/draft-campaign"},
			createdAt:  now.Add(-2 * day),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorUser,
			actorID:    &memberID,
			action:     audit.ActionLinkCreate,
			targetType: audit.TargetLink,
			targetID:   "OriUntg2",
			requestID:  "demo-req-009",
			metadata:   map[string]any{"url": "https://news.ycombinator.com/"},
			createdAt:  now.Add(-12 * time.Hour),
		},
		{
			tenantID:   teamID,
			actorKind:  audit.ActorSystem,
			actorID:    nil,
			action:     audit.ActionWebhookAutoDisable,
			targetType: audit.TargetWebhook,
			targetID:   brokenWH,
			requestID:  "job:910003",
			metadata:   map[string]any{"delivery_id": "dlv_910003", "disabled_reason": "consecutive_failures"},
			createdAt:  now.Add(-6 * time.Hour),
		},
		{
			tenantID:   personalID,
			actorKind:  audit.ActorUser,
			actorID:    &ownerID,
			action:     audit.ActionOrgCreate,
			targetType: audit.TargetOrg,
			targetID:   fmt.Sprintf("%d", personalID),
			requestID:  "demo-req-101",
			metadata:   map[string]any{"name": PersonalOrgName},
			createdAt:  now.Add(-35 * day),
		},
		{
			tenantID:   personalID,
			actorKind:  audit.ActorUser,
			actorID:    &memberID,
			action:     audit.ActionLinkCreate,
			targetType: audit.TargetLink,
			targetID:   "MyTool05",
			requestID:  "demo-req-102",
			metadata:   map[string]any{"url": "https://jwt.io/"},
			createdAt:  now.Add(-3 * time.Hour),
		},
	}

	for _, e := range entries {
		metaBytes, err := json.Marshal(e.metadata)
		if err != nil {
			return 0, fmt.Errorf("marshal demo audit metadata: %w", err)
		}
		var actorIDArg sql.NullInt64
		if e.actorID != nil {
			actorIDArg = sql.NullInt64{Int64: *e.actorID, Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO audit_logs (tenant_id, actor_kind, actor_id, action, target_type, target_id, request_id, metadata, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9)`,
			e.tenantID, string(e.actorKind), actorIDArg, string(e.action), string(e.targetType),
			e.targetID, e.requestID, string(metaBytes), e.createdAt,
		); err != nil {
			return 0, fmt.Errorf("insert demo audit log %s: %w", e.action, err)
		}
	}
	return len(entries), nil
}
