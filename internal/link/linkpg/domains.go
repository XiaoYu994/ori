package linkpg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"

	"ori/internal/audit"
	"ori/internal/link"
	"ori/internal/platform/pgdb"
	"ori/internal/tenant"
)

const (
	domainColumns = `d.id, d.tenant_id, d.host, d.status, d.verification_token, d.last_error, d.verified_at, d.last_checked_at, d.created_by, d.created_at, d.updated_at, d.deleted_at`

	listDomainsSQL = `SELECT ` + domainColumns + `, COALESCE(COUNT(l.id), 0)
FROM domains d
LEFT JOIN links l ON l.domain_id = d.id AND l.tenant_id = $1 AND l.deleted_at IS NULL
WHERE d.tenant_id = $1 AND d.deleted_at IS NULL
GROUP BY d.id
ORDER BY d.id DESC`

	getDomainSQL = `SELECT ` + domainColumns + `, COALESCE(COUNT(l.id), 0)
FROM domains d
LEFT JOIN links l ON l.domain_id = d.id AND l.tenant_id = $1 AND l.deleted_at IS NULL
WHERE d.tenant_id = $1 AND d.id = $2 AND d.deleted_at IS NULL
GROUP BY d.id`

	lockActiveTenantForDomainSQL = `SELECT id
FROM tenants
WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE`

	countTenantActiveDomainsSQL = `SELECT COUNT(*)
FROM domains
WHERE tenant_id = $1 AND deleted_at IS NULL`

	insertDomainSQL = `INSERT INTO domains (tenant_id, host, status, verification_token, created_by)
VALUES ($1, $2, 'pending', $3, $4)
RETURNING id, tenant_id, host, status, verification_token, last_error, verified_at, last_checked_at, created_by, created_at, updated_at, deleted_at`

	lockDomainForVerifySQL = `SELECT ` + domainColumns + `
FROM domains d
WHERE d.id = $1 AND d.tenant_id = $2 AND d.deleted_at IS NULL
FOR UPDATE`

	touchDomainForVerifySQL = `UPDATE domains d
SET status = CASE WHEN d.status = 'failed' THEN 'pending' ELSE d.status END,
    last_error = CASE WHEN d.status = 'failed' THEN '' ELSE d.last_error END,
    updated_at = now()
WHERE d.id = $1 AND d.tenant_id = $2 AND d.deleted_at IS NULL
RETURNING ` + domainColumns

	hasOtherVerifiedDomainHostSQL = `SELECT EXISTS (
    SELECT 1
    FROM domains
    WHERE host = $1
      AND status = 'verified'
      AND deleted_at IS NULL
      AND id <> $2
)`

	getDomainByIDForWorkerSQL = `SELECT ` + domainColumns + `
FROM domains d
WHERE d.id = $1 AND d.deleted_at IS NULL`

	lockDomainByIDForWorkerSQL = getDomainByIDForWorkerSQL + `
FOR UPDATE`

	updateDomainVerificationSQL = `UPDATE domains d
SET status = $1,
    verified_at = CASE WHEN $2 THEN COALESCE(d.verified_at, now()) ELSE NULL END,
    last_checked_at = now(),
    last_error = $3,
    updated_at = now()
WHERE d.id = $4 AND d.deleted_at IS NULL
RETURNING ` + domainColumns

	listDomainActiveCodesSQL = `SELECT code
FROM links
WHERE tenant_id = $1
  AND domain_id = $2
  AND deleted_at IS NULL
ORDER BY id DESC`

	countDomainActiveLinksSQL = `SELECT COUNT(*)
FROM links
WHERE tenant_id = $1 AND domain_id = $2 AND deleted_at IS NULL`

	// 按 id ASC 先锁后改，与 RecordClicks / BulkAction / CleanupTrashedLinks 统一主键升序锁序，消除 AB-BA 死锁。
	softDeleteDomainLinksSQL = `WITH locked AS (
    SELECT id
    FROM links
    WHERE tenant_id = $1
      AND domain_id = $2
      AND deleted_at IS NULL
      AND banned_at IS NULL
    ORDER BY id ASC
    FOR UPDATE
)
UPDATE links l
SET deleted_at = now(),
    updated_at = now()
FROM locked
WHERE l.id = locked.id
RETURNING l.code`

	softDeleteDomainSQL = `UPDATE domains
SET deleted_at = now(),
    updated_at = now()
WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL`
)

const (
	maxDomainLastErrorBytes            = 512
	domainAlreadyVerifiedByOtherErrMsg = "domain is already verified by another organization"
)

func scanDomain(scanner rowScanner, withActiveCount bool) (*link.Domain, error) {
	var (
		got           link.Domain
		status        string
		verifiedAt    sql.NullTime
		lastCheckedAt sql.NullTime
		createdBy     sql.NullInt64
		deletedAt     sql.NullTime
		activeCount   int64
	)
	dest := []any{
		&got.ID, &got.TenantID, &got.Host, &status, &got.VerificationToken, &got.LastError,
		&verifiedAt, &lastCheckedAt, &createdBy, &got.CreatedAt, &got.UpdatedAt, &deletedAt,
	}
	if withActiveCount {
		dest = append(dest, &activeCount)
	}
	if err := scanner.Scan(dest...); err != nil {
		return nil, err
	}
	got.Status = link.DomainStatus(status)
	got.VerifiedAt = nullTimeUTC(verifiedAt)
	got.LastCheckedAt = nullTimeUTC(lastCheckedAt)
	if createdBy.Valid {
		uid := createdBy.Int64
		got.CreatedBy = &uid
	}
	got.CreatedAt = got.CreatedAt.UTC()
	got.UpdatedAt = got.UpdatedAt.UTC()
	got.DeletedAt = nullTimeUTC(deletedAt)
	if withActiveCount {
		got.ActiveLinkCount = activeCount
	}
	return &got, nil
}

func scanDomainWithActiveCount(scanner rowScanner) (link.Domain, error) {
	d, err := scanDomain(scanner, true)
	if err != nil {
		return link.Domain{}, err
	}
	return *d, nil
}

func scanTextColumn(scanner rowScanner) (string, error) {
	var v string
	if err := scanner.Scan(&v); err != nil {
		return "", err
	}
	return v, nil
}

// ListDomains 返回租户下全部未删除的自定义品牌域名（按 ID 倒序），并统计各自名下活跃短链数。
func (s *Store) ListDomains(ctx context.Context, tenantID int64) ([]link.Domain, error) {
	if tenantID <= 0 {
		return []link.Domain{}, nil
	}
	var out []link.Domain
	err := s.withTenantReadTx(ctx, tenantID, func(tx *sql.Tx) error {
		items, qErr := pgdb.QueryAll(ctx, tx, scanDomainWithActiveCount, listDomainsSQL, tenantID)
		if qErr != nil {
			return fmt.Errorf("list domains: %w", qErr)
		}
		if items == nil {
			items = []link.Domain{}
		}
		out = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetDomain 按主键与租户查询未删除自定义域名详情及活跃短链数；不存在或越权返回 link.ErrDomainNotFound。
func (s *Store) GetDomain(ctx context.Context, tenantID, domainID int64) (*link.Domain, error) {
	if tenantID <= 0 || domainID <= 0 {
		return nil, link.ErrDomainNotFound
	}
	var got *link.Domain
	err := s.withTenantReadTx(ctx, tenantID, func(tx *sql.Tx) error {
		d, scanErr := scanDomain(tx.QueryRowContext(ctx, getDomainSQL, tenantID, domainID), true)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return link.ErrDomainNotFound
		}
		if scanErr != nil {
			return fmt.Errorf("get domain: %w", scanErr)
		}
		got = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

// GetDomainForVerify 按主键查询未删除自定义域名供后台 DNS 校验 worker 使用（非 RLS 查询，不统计活跃短链数）。
func (s *Store) GetDomainForVerify(ctx context.Context, domainID int64) (*link.Domain, error) {
	if domainID <= 0 {
		return nil, link.ErrDomainNotFound
	}
	var got *link.Domain
	err := s.withTx(ctx, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		d, scanErr := scanDomain(tx.QueryRowContext(ctx, getDomainByIDForWorkerSQL, domainID), false)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return link.ErrDomainNotFound
		}
		if scanErr != nil {
			return fmt.Errorf("get domain for verify: %w", scanErr)
		}
		got = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

/*
CreateDomain 为租户登记一条自定义品牌域名（初始状态 pending，生成随机 TXT 校验令牌），
按 tenants FOR UPDATE -> 统计活跃域名上限 -> 插入 domains -> 写审计 -> 触发验证事件的固定顺序在同一事务内完成。
*/
func (s *Store) CreateDomain(ctx context.Context, tenantID int64, host string, createdBy *int64, maxDomains int) (*link.Domain, error) {
	if tenantID <= 0 {
		return nil, tenant.ErrNotFound
	}
	normHost, err := link.NormalizeHost(host)
	if err != nil {
		return nil, err
	}
	if createdBy != nil && *createdBy <= 0 {
		return nil, fmt.Errorf("create domain: invalid created_by %d", *createdBy)
	}
	if maxDomains <= 0 {
		maxDomains = tenant.DefaultEntitlements().MaxDomains
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	actorKind, actorID, _, err := requireAuditMeta(ctx)
	if err != nil {
		return nil, fmt.Errorf("create domain: %w", err)
	}
	effectiveCreatedBy := createdBy
	if effectiveCreatedBy == nil && actorKind == string(audit.ActorUser) && actorID.Valid && actorID.Int64 > 0 {
		uid := actorID.Int64
		effectiveCreatedBy = &uid
	}

	verifyToken, err := link.GenerateVerificationToken()
	if err != nil {
		return nil, err
	}
	var createdByCol sql.NullInt64
	if effectiveCreatedBy != nil {
		createdByCol = sql.NullInt64{Int64: *effectiveCreatedBy, Valid: true}
	}

	var got *link.Domain
	err = s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		var lockedTenantID int64
		if err := tx.QueryRowContext(ctx, lockActiveTenantForDomainSQL, tenantID).Scan(&lockedTenantID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return tenant.ErrNotFound
			}
			return fmt.Errorf("create domain: lock tenant: %w", err)
		}

		var activeCount int
		if err := tx.QueryRowContext(ctx, countTenantActiveDomainsSQL, tenantID).Scan(&activeCount); err != nil {
			return fmt.Errorf("create domain: count active domains: %w", err)
		}
		if activeCount >= maxDomains {
			return link.ErrDomainLimitExceeded
		}

		d, insErr := scanDomain(tx.QueryRowContext(ctx, insertDomainSQL, tenantID, normHost, verifyToken, createdByCol), false)
		if insErr != nil {
			if isUniqueConstraintViolation(insErr, "uq_domains_tenant_active_host") {
				return link.ErrDomainConflict
			}
			return fmt.Errorf("create domain: insert: %w", insErr)
		}

		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionDomainCreate, audit.TargetDomain, strconv.FormatInt(d.ID, 10), map[string]any{
			"host":   d.Host,
			"status": string(d.Status),
		}); err != nil {
			return fmt.Errorf("create domain: %w", err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.DomainVerifyRequestedEvent{
			TenantID:    tenantID,
			DomainID:    d.ID,
			Host:        d.Host,
			RequestedAt: d.UpdatedAt,
			Manual:      false,
		}); err != nil {
			return fmt.Errorf("create domain: %w", err)
		}
		got = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

// RequestDomainVerify 触发指定域名的 DNS TXT 所有权校验（failed 状态会先重置为 pending 并清空错误）。
func (s *Store) RequestDomainVerify(ctx context.Context, tenantID, domainID int64) (*link.Domain, error) {
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return nil, fmt.Errorf("request domain verify: %w", err)
	}
	if tenantID <= 0 || domainID <= 0 {
		return nil, link.ErrDomainNotFound
	}

	var got *link.Domain
	err := s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		if _, err := scanDomain(tx.QueryRowContext(ctx, lockDomainForVerifySQL, domainID, tenantID), false); errors.Is(err, sql.ErrNoRows) {
			return link.ErrDomainNotFound
		} else if err != nil {
			return fmt.Errorf("request domain verify: lock: %w", err)
		}
		// 无论当前处于 failed/pending/verified，均推进 updated_at 使旧的在途校验失败结果无法覆写本次人工重检请求。
		d, err := scanDomain(tx.QueryRowContext(ctx, touchDomainForVerifySQL, domainID, tenantID), false)
		if err != nil {
			return fmt.Errorf("request domain verify: touch domain: %w", err)
		}
		var activeCount int64
		if err := tx.QueryRowContext(ctx, countDomainActiveLinksSQL, tenantID, domainID).Scan(&activeCount); err != nil {
			return fmt.Errorf("request domain verify: count links: %w", err)
		}
		d.ActiveLinkCount = activeCount

		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionDomainVerify, audit.TargetDomain, strconv.FormatInt(d.ID, 10), map[string]any{
			"host":    d.Host,
			"trigger": "manual",
		}); err != nil {
			return fmt.Errorf("request domain verify: %w", err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.DomainVerifyRequestedEvent{
			TenantID:    tenantID,
			DomainID:    d.ID,
			Host:        d.Host,
			RequestedAt: d.UpdatedAt,
			Manual:      true,
		}); err != nil {
			return fmt.Errorf("request domain verify: %w", err)
		}
		got = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return got, nil
}

/*
UpdateDomainVerification 由后台 DNS 校验 worker 在同一事务内写入域名验证结果与审计日志（非 RLS 事务按域名 ID 锁定）：
  - Verified=false 且 ExpectedUpdatedAt 非零值时，按预期 updated_at 做乐观并发守卫，防止陈旧失败覆盖更新后的验证态；
  - 若验证通过但同一 host 已被其他组织先行验证（命中 uq_domains_verified_host），自动转为 failed 并记录冲突原因；
  - 仅在先前持有全局 verified 资格（WasVerified=true）且本次降级为 failed 时，在锁内一并返回活跃短码列表供调用方失效缓存。
*/
func (s *Store) UpdateDomainVerification(ctx context.Context, p link.DomainVerificationParams) (link.DomainVerificationResult, error) {
	if p.DomainID <= 0 {
		return link.DomainVerificationResult{}, link.ErrDomainNotFound
	}
	nextStatus := link.DomainStatusFailed
	storedErr := truncateUTF8Bytes(p.LastError, maxDomainLastErrorBytes)
	if p.Verified {
		nextStatus = link.DomainStatusVerified
		storedErr = ""
	}
	auditCtx := audit.EnsureMeta(ctx, audit.SystemMeta("domain_verify"))

	var out link.DomainVerificationResult
	err := s.withTx(auditCtx, nil, func(tx *sql.Tx) error {
		prev, err := scanDomain(tx.QueryRowContext(auditCtx, lockDomainByIDForWorkerSQL, p.DomainID), false)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return link.ErrDomainNotFound
			}
			return fmt.Errorf("update domain verification: lock: %w", err)
		}
		if !p.Verified && !p.ExpectedUpdatedAt.IsZero() && !prev.UpdatedAt.Equal(p.ExpectedUpdatedAt.UTC()) {
			out = link.DomainVerificationResult{
				Domain:  prev,
				Applied: false,
			}
			return nil
		}

		wasVerified := prev.Status == link.DomainStatusVerified
		effectiveVerified := p.Verified
		effectiveStatus := nextStatus
		effectiveErr := storedErr

		if effectiveVerified {
			var otherVerified bool
			if err := tx.QueryRowContext(auditCtx, hasOtherVerifiedDomainHostSQL, prev.Host, prev.ID).Scan(&otherVerified); err != nil {
				return fmt.Errorf("update domain verification: check host conflict: %w", err)
			}
			if otherVerified {
				effectiveVerified = false
				effectiveStatus = link.DomainStatusFailed
				effectiveErr = domainAlreadyVerifiedByOtherErrMsg
			}
		}

		var updated *link.Domain
		if effectiveVerified {
			if _, spErr := tx.ExecContext(auditCtx, `SAVEPOINT sp_domain_verify_promote`); spErr != nil {
				return fmt.Errorf("update domain verification: savepoint: %w", spErr)
			}
			updated, err = scanDomain(tx.QueryRowContext(auditCtx, updateDomainVerificationSQL, string(effectiveStatus), effectiveVerified, effectiveErr, p.DomainID), false)
			if err != nil && isUniqueConstraintViolation(err, "uq_domains_verified_host") {
				if _, rbErr := tx.ExecContext(auditCtx, `ROLLBACK TO SAVEPOINT sp_domain_verify_promote`); rbErr != nil {
					return fmt.Errorf("update domain verification: rollback savepoint: %w", rbErr)
				}
				effectiveVerified = false
				effectiveStatus = link.DomainStatusFailed
				effectiveErr = domainAlreadyVerifiedByOtherErrMsg
				updated, err = scanDomain(tx.QueryRowContext(auditCtx, updateDomainVerificationSQL, string(effectiveStatus), false, effectiveErr, p.DomainID), false)
			} else if err == nil {
				if _, relErr := tx.ExecContext(auditCtx, `RELEASE SAVEPOINT sp_domain_verify_promote`); relErr != nil {
					return fmt.Errorf("update domain verification: release savepoint: %w", relErr)
				}
			}
		} else {
			updated, err = scanDomain(tx.QueryRowContext(auditCtx, updateDomainVerificationSQL, string(effectiveStatus), false, effectiveErr, p.DomainID), false)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return link.ErrDomainNotFound
		}
		if err != nil {
			return fmt.Errorf("update domain verification: update: %w", err)
		}
		var activeCodes []string
		if !effectiveVerified && wasVerified {
			codes, qErr := pgdb.QueryAll(auditCtx, tx, scanTextColumn, listDomainActiveCodesSQL, updated.TenantID, updated.ID)
			if qErr != nil {
				return fmt.Errorf("update domain verification: list active codes: %w", qErr)
			}
			activeCodes = codes
		}
		meta := map[string]any{
			"host":   updated.Host,
			"status": string(updated.Status),
		}
		if effectiveErr != "" {
			meta["error"] = effectiveErr
		}
		if err := insertAuditLogTx(auditCtx, tx, updated.TenantID, 0, audit.ActionDomainVerify, audit.TargetDomain, strconv.FormatInt(updated.ID, 10), meta); err != nil {
			return fmt.Errorf("update domain verification: %w", err)
		}
		out = link.DomainVerificationResult{
			Domain:      updated,
			ActiveCodes: activeCodes,
			WasVerified: wasVerified,
			Applied:     true,
		}
		return nil
	})
	if err != nil {
		return link.DomainVerificationResult{}, err
	}
	return out, nil
}

/*
DeleteDomain 软删自定义品牌域名（释放活跃主机名占坑）。
严格按 tenants FOR UPDATE -> domains FOR UPDATE 加锁；若名下仍有活跃短链且 force=false 返回 link.ErrDomainInUse，
force=true 时同步软删未封禁的活跃短链（保留 banned_at IS NULL 以满足互斥约束）。
仅当删除前域名处于 verified 状态时返回 WasVerified=true 与受影响短码，防止未验证/失败域名删除触发跨租户缓存失效 DoS。
*/
func (s *Store) DeleteDomain(ctx context.Context, tenantID, domainID int64, force bool) (link.DeleteDomainResult, error) {
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return link.DeleteDomainResult{}, fmt.Errorf("delete domain: %w", err)
	}
	if tenantID <= 0 || domainID <= 0 {
		return link.DeleteDomainResult{}, link.ErrDomainNotFound
	}

	var out link.DeleteDomainResult
	err := s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		var lockedTenantID int64
		if err := tx.QueryRowContext(ctx, lockActiveTenantForDomainSQL, tenantID).Scan(&lockedTenantID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return link.ErrDomainNotFound
			}
			return fmt.Errorf("delete domain: lock tenant: %w", err)
		}

		d, lockErr := scanDomain(tx.QueryRowContext(ctx, lockDomainForVerifySQL, domainID, tenantID), false)
		if errors.Is(lockErr, sql.ErrNoRows) {
			return link.ErrDomainNotFound
		}
		if lockErr != nil {
			return fmt.Errorf("delete domain: lock domain: %w", lockErr)
		}
		wasVerified := d.Status == link.DomainStatusVerified

		var activeCount int64
		if err := tx.QueryRowContext(ctx, countDomainActiveLinksSQL, tenantID, domainID).Scan(&activeCount); err != nil {
			return fmt.Errorf("delete domain: count links: %w", err)
		}
		if activeCount > 0 && !force {
			return link.ErrDomainInUse
		}
		var deletedCodes []string
		if activeCount > 0 && force {
			codes, dErr := softDeleteDomainLinksTx(ctx, tx, tenantID, domainID)
			if dErr != nil {
				return dErr
			}
			deletedCodes = codes
		}

		if _, err := tx.ExecContext(ctx, softDeleteDomainSQL, domainID, tenantID); err != nil {
			return fmt.Errorf("delete domain: soft delete domain: %w", err)
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionDomainDelete, audit.TargetDomain, strconv.FormatInt(domainID, 10), map[string]any{
			"host":           d.Host,
			"force":          force,
			"affected_links": len(deletedCodes),
		}); err != nil {
			return fmt.Errorf("delete domain: %w", err)
		}
		out = link.DeleteDomainResult{
			Host:        d.Host,
			WasVerified: wasVerified,
		}
		if wasVerified {
			out.AffectedCodes = deletedCodes
		}
		return nil
	})
	if err != nil {
		return link.DeleteDomainResult{}, err
	}
	return out, nil
}

func softDeleteDomainLinksTx(ctx context.Context, tx *sql.Tx, tenantID, domainID int64) ([]string, error) {
	codes, err := pgdb.QueryAll(ctx, tx, scanTextColumn, softDeleteDomainLinksSQL, tenantID, domainID)
	if err != nil {
		return nil, fmt.Errorf("delete domain: soft delete links: %w", err)
	}
	return codes, nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
