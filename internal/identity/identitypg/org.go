package identitypg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/pgtx"
)

const tenantPurgeJobKind = "tenant.purge"

// ErrTenantNotSoftDeleted 表示目标组织不存在或尚未软删除，后台清理任务应跳过。
var ErrTenantNotSoftDeleted = errors.New("tenant is not soft-deleted")

const (
	lockUserForOrgCreateSQL = `SELECT id FROM users WHERE id = $1 FOR UPDATE`

	countOwnedOrgsSQL = `SELECT count(*)
FROM memberships m
JOIN tenants t ON t.id = m.tenant_id
WHERE m.user_id = $1
  AND m.role = 'owner'
  AND t.deleted_at IS NULL`

	insertOrgTenantSQL = `INSERT INTO tenants (name) VALUES ($1) RETURNING id, created_at`

	insertOrgOwnerMembershipSQL = `INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $2, 'owner')`

	lockActiveTenantForUpdateSQL = `SELECT name, created_at
FROM tenants
WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE`

	lockActiveTenantForDeleteSQL = `SELECT name, created_at, COALESCE(external_id, '')
FROM tenants
WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE`

	lockActiveTenantForShareSQL = `SELECT 1
FROM tenants
WHERE id = $1 AND deleted_at IS NULL
FOR SHARE`

	lockActorMembershipForUpdateSQL = `SELECT role
FROM memberships
WHERE tenant_id = $1 AND user_id = $2
FOR UPDATE`

	updateTenantNameSQL = `UPDATE tenants
SET name = $2
WHERE id = $1 AND deleted_at IS NULL`

	lockTenantMembershipsOrderSQL = `SELECT user_id, role
FROM memberships
WHERE tenant_id = $1
ORDER BY user_id ASC
FOR UPDATE`

	softDeleteTenantSQL = `UPDATE tenants
SET deleted_at = now()
WHERE id = $1 AND deleted_at IS NULL`

	softDeleteTenantDomainsSQL = `UPDATE domains
SET deleted_at = now(),
    updated_at = now()
WHERE tenant_id = $1
  AND deleted_at IS NULL
RETURNING host`

	softDeleteTenantLinksSQL = `UPDATE links AS l
SET deleted_at = now(),
    version = l.version + 1,
    updated_at = now()
FROM (
    SELECT l2.id, COALESCE(d.host, '') AS domain_host
    FROM links l2
    LEFT JOIN domains d ON d.id = l2.domain_id AND d.tenant_id = l2.tenant_id
    WHERE l2.tenant_id = $1
      AND l2.deleted_at IS NULL
      AND l2.banned_at IS NULL
) AS target
WHERE l.id = target.id
RETURNING target.domain_host, l.code`

	revokeTenantAPIKeysSQL = `UPDATE api_keys
SET revoked_at = now()
WHERE tenant_id = $1 AND revoked_at IS NULL`

	disableTenantWebhooksSQL = `UPDATE webhooks
SET enabled = FALSE,
    disabled_reason = 'manual',
    disabled_at = now(),
    updated_at = now()
WHERE tenant_id = $1 AND enabled = TRUE`

	revokeTenantInvitationsSQL = `UPDATE invitations
SET revoked_at = now()
WHERE tenant_id = $1
  AND accepted_at IS NULL
  AND revoked_at IS NULL
  AND superseded_at IS NULL`

	selectTenantDeletedAtSQL = `SELECT deleted_at FROM tenants WHERE id = $1`

	purgeTenantMembershipsBatchSQL = `DELETE FROM memberships
WHERE tenant_id = $1
  AND user_id IN (
    SELECT user_id FROM memberships WHERE tenant_id = $1 ORDER BY user_id ASC LIMIT $2
)`

	purgeTenantInvitationsBatchSQL = `DELETE FROM invitations
WHERE id IN (
    SELECT id FROM invitations WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantAPIKeysBatchSQL = `DELETE FROM api_keys
WHERE id IN (
    SELECT id FROM api_keys WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantWebhookDeliveriesBatchSQL = `DELETE FROM webhook_deliveries
WHERE id IN (
    SELECT id FROM webhook_deliveries WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantWebhooksBatchSQL = `DELETE FROM webhooks
WHERE id IN (
    SELECT id FROM webhooks WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantImportJobErrorsBatchSQL = `DELETE FROM import_job_errors
WHERE id IN (
    SELECT id FROM import_job_errors WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantImportJobsBatchSQL = `DELETE FROM import_jobs
WHERE id IN (
    SELECT id FROM import_jobs WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantLinkTagsBatchSQL = `DELETE FROM link_tags
WHERE tenant_id = $1
  AND (link_id, tag_id) IN (
    SELECT link_id, tag_id FROM link_tags WHERE tenant_id = $1 LIMIT $2
)`

	purgeTenantTagsBatchSQL = `DELETE FROM tags
WHERE id IN (
    SELECT id FROM tags WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantDomainsBatchSQL = `DELETE FROM domains
WHERE id IN (
    SELECT id FROM domains WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantIdempotencyKeysBatchSQL = `DELETE FROM idempotency_keys
WHERE id IN (
    SELECT id FROM idempotency_keys WHERE scope_kind = 'tenant' AND scope_id = $1 ORDER BY id ASC LIMIT $2
)`
)

/*
CreateOrgForUser 在同一事务内为用户创建新组织（tenants 行）并写入 owner 成员关系。
先 FOR UPDATE 锁住 users 行再统计已拥有的 owner 组织数，防止同一用户并发建组织绕过上限。
*/
func (s *Store) CreateOrgForUser(ctx context.Context, userID int64, name string, maxOwned int) (identity.CreatedOrg, error) {
	if userID <= 0 {
		return identity.CreatedOrg{}, identity.ErrUnauthenticated
	}
	normName, err := identity.NormalizeOrgName(name)
	if err != nil {
		return identity.CreatedOrg{}, err
	}
	if maxOwned <= 0 {
		maxOwned = identity.DefaultMaxOwnedOrgs
	}
	if err := ctx.Err(); err != nil {
		return identity.CreatedOrg{}, err
	}

	var out identity.CreatedOrg
	err = s.withTx(ctx, nil, func(tx *sql.Tx) error {
		var lockedUserID int64
		err := tx.QueryRowContext(ctx, lockUserForOrgCreateSQL, userID).Scan(&lockedUserID)
		if errors.Is(err, sql.ErrNoRows) {
			return identity.ErrUnauthenticated
		}
		if err != nil {
			return fmt.Errorf("create org: lock user: %w", err)
		}

		var owned int
		if err := tx.QueryRowContext(ctx, countOwnedOrgsSQL, userID).Scan(&owned); err != nil {
			return fmt.Errorf("create org: count owned orgs: %w", err)
		}
		if owned >= maxOwned {
			return identity.ErrOrgLimitExceeded
		}

		var (
			orgID     int64
			createdAt time.Time
		)
		if err := tx.QueryRowContext(ctx, insertOrgTenantSQL, normName).Scan(&orgID, &createdAt); err != nil {
			return fmt.Errorf("create org: insert tenant: %w", err)
		}
		if _, err := tx.ExecContext(ctx, insertOrgOwnerMembershipSQL, userID, orgID); err != nil {
			return fmt.Errorf("create org: insert owner membership: %w", err)
		}
		if err := insertAuditLogTx(ctx, tx, orgID, userID, audit.ActionOrgCreate, audit.TargetOrg, strconv.FormatInt(orgID, 10), map[string]any{
			"name": normName,
		}); err != nil {
			return fmt.Errorf("create org: %w", err)
		}

		out = identity.CreatedOrg{
			ID:        orgID,
			Name:      normName,
			Role:      identity.RoleOwner,
			CreatedAt: createdAt.UTC(),
		}
		return nil
	})
	if err != nil {
		return identity.CreatedOrg{}, err
	}
	return out, nil
}

/*
UpdateOrgName 在租户写事务内锁定组织与调用者成员行，仅允许 owner 重命名组织并写入 org.update 审计日志。
若新名称与当前名称完全一致，则幂等返回而不产生冗余写与审计日志。
*/
func (s *Store) UpdateOrgName(ctx context.Context, p identity.UpdateOrgParams) (identity.CreatedOrg, error) {
	if p.TenantID <= 0 {
		return identity.CreatedOrg{}, identity.ErrOrgNotFound
	}
	if p.ActorUserID <= 0 {
		return identity.CreatedOrg{}, identity.ErrForbidden
	}
	normName, err := identity.NormalizeOrgName(p.Name)
	if err != nil {
		return identity.CreatedOrg{}, err
	}
	if err := ctx.Err(); err != nil {
		return identity.CreatedOrg{}, err
	}
	if _, _, _, err := requireAuditMetaOrUser(ctx, p.ActorUserID); err != nil {
		return identity.CreatedOrg{}, fmt.Errorf("update org: %w", err)
	}

	var out identity.CreatedOrg
	err = s.withTenantTx(ctx, p.TenantID, nil, func(tx *sql.Tx) error {
		var (
			prevName  string
			createdAt time.Time
		)
		if err := tx.QueryRowContext(ctx, lockActiveTenantForUpdateSQL, p.TenantID).Scan(&prevName, &createdAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return identity.ErrOrgNotFound
			}
			return fmt.Errorf("update org: lock tenant: %w", err)
		}

		role, err := lockActorMembershipForUpdateTx(ctx, tx, p.TenantID, p.ActorUserID)
		if err != nil {
			return err
		}
		if role != identity.RoleOwner {
			return identity.ErrForbidden
		}

		if prevName != normName {
			if _, err := tx.ExecContext(ctx, updateTenantNameSQL, p.TenantID, normName); err != nil {
				return fmt.Errorf("update org: %w", err)
			}
			if err := insertAuditLogTx(ctx, tx, p.TenantID, p.ActorUserID, audit.ActionOrgUpdate, audit.TargetOrg, strconv.FormatInt(p.TenantID, 10), map[string]any{
				"previous_name": prevName,
				"name":          normName,
			}); err != nil {
				return fmt.Errorf("update org: %w", err)
			}
		}

		out = identity.CreatedOrg{
			ID:        p.TenantID,
			Name:      normName,
			Role:      role,
			CreatedAt: createdAt.UTC(),
		}
		return nil
	})
	if err != nil {
		return identity.CreatedOrg{}, err
	}
	return out, nil
}

/*
LeaveOrg 让当前登录成员主动退出指定组织。
先锁定活跃租户行再按 user_id 升序锁定组织全部成员行（与成员管理及解散保持同一 tenants -> memberships 偏序），
若退出者是唯一 owner 则拒绝并返回 identity.ErrLastOwner；否则删除其成员行并记录 member.leave 审计日志。
*/
func (s *Store) LeaveOrg(ctx context.Context, tenantID, actorUserID int64) error {
	if tenantID <= 0 || actorUserID <= 0 {
		return identity.ErrOrgNotFound
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, _, _, err := requireAuditMetaOrUser(ctx, actorUserID); err != nil {
		return fmt.Errorf("leave org: %w", err)
	}

	return s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, lockActiveTenantForShareSQL, tenantID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return identity.ErrOrgNotFound
			}
			return fmt.Errorf("leave org: lock tenant: %w", err)
		}

		callerFound, callerRole, ownerCount, err := lockTenantMembershipsOrderTx(ctx, tx, tenantID, actorUserID)
		if err != nil {
			return fmt.Errorf("leave org: %w", err)
		}
		if !callerFound {
			return identity.ErrOrgNotFound
		}
		if callerRole == identity.RoleOwner && ownerCount <= 1 {
			return identity.ErrLastOwner
		}

		res, err := tx.ExecContext(ctx, removeMemberSQL, tenantID, actorUserID)
		if err != nil {
			return fmt.Errorf("leave org: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("leave org: rows affected: %w", err)
		}
		if affected != 1 {
			return fmt.Errorf("leave org: expected 1 row deleted, got %d", affected)
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, actorUserID, audit.ActionMemberLeave, audit.TargetMember, strconv.FormatInt(actorUserID, 10), map[string]any{
			"role": string(callerRole),
		}); err != nil {
			return fmt.Errorf("leave org: %w", err)
		}
		return nil
	})
}

/*
DeleteOrg 在单事务内软删除（解散）指定组织：
锁定活跃租户 FOR UPDATE、复核调用者为 owner、精确比对确认组织名、设置 tenants.deleted_at，
软删未封禁且未删除的短链（保留 banned_at IS NULL 以满足互斥约束）、吊销有效 API Key、
停用已启用 Webhook、撤销待兑现邀请、写入 org.delete 审计日志，并入队 tenant.purge 异步清理任务。
*/
func (s *Store) DeleteOrg(ctx context.Context, p identity.DeleteOrgParams) (identity.DeleteOrgResult, error) {
	if p.TenantID <= 0 {
		return identity.DeleteOrgResult{}, identity.ErrOrgNotFound
	}
	if p.ActorUserID <= 0 {
		return identity.DeleteOrgResult{}, identity.ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return identity.DeleteOrgResult{}, err
	}
	if _, _, _, err := requireAuditMetaOrUser(ctx, p.ActorUserID); err != nil {
		return identity.DeleteOrgResult{}, fmt.Errorf("delete org: %w", err)
	}

	var result identity.DeleteOrgResult
	err := s.withTenantTx(ctx, p.TenantID, nil, func(tx *sql.Tx) error {
		var (
			orgName    string
			createdAt  time.Time
			externalID string
		)
		if err := tx.QueryRowContext(ctx, lockActiveTenantForDeleteSQL, p.TenantID).Scan(&orgName, &createdAt, &externalID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return identity.ErrOrgNotFound
			}
			return fmt.Errorf("delete org: lock tenant: %w", err)
		}

		role, err := lockActorMembershipRoleTx(ctx, tx, p.TenantID, p.ActorUserID)
		if err != nil {
			return err
		}
		if role != identity.RoleOwner {
			return identity.ErrForbidden
		}
		if externalID != "" && slices.Contains(p.ProtectedExternalIDs, externalID) {
			return identity.ErrOrgProtected
		}
		if p.ConfirmName != orgName {
			return identity.ErrOrgDeleteConfirmMismatch
		}

		if _, err := tx.ExecContext(ctx, softDeleteTenantSQL, p.TenantID); err != nil {
			return fmt.Errorf("delete org: soft delete tenant: %w", err)
		}

		affectedDomains, err := softDeleteTenantDomainsTx(ctx, tx, p.TenantID)
		if err != nil {
			return fmt.Errorf("delete org: %w", err)
		}
		affectedLinks, err := softDeleteTenantLinksTx(ctx, tx, p.TenantID)
		if err != nil {
			return fmt.Errorf("delete org: %w", err)
		}
		for _, q := range []string{revokeTenantAPIKeysSQL, disableTenantWebhooksSQL, revokeTenantInvitationsSQL} {
			if _, err := tx.ExecContext(ctx, q, p.TenantID); err != nil {
				return fmt.Errorf("delete org: cascade status: %w", err)
			}
		}

		if err := insertAuditLogTx(ctx, tx, p.TenantID, p.ActorUserID, audit.ActionOrgDelete, audit.TargetOrg, strconv.FormatInt(p.TenantID, 10), map[string]any{
			"name": orgName,
		}); err != nil {
			return fmt.Errorf("delete org: %w", err)
		}
		if err := pgtx.EnqueueJob(ctx, tx, tenantPurgeJobKind, p.TenantID, identity.TenantPurgePayload{
			TenantID: p.TenantID,
		}); err != nil {
			return fmt.Errorf("delete org: %w", err)
		}

		result.AffectedLinks = affectedLinks
		result.AffectedDomainHosts = affectedDomains
		return nil
	})
	if err != nil {
		return identity.DeleteOrgResult{}, err
	}
	return result, nil
}

// PurgeSoftDeletedTenantBatch 分批清理已软删除组织的外围控制面与关联记录（保留审计日志与软删短链供保留期清理）。
func (s *Store) PurgeSoftDeletedTenantBatch(ctx context.Context, tenantID int64, limit int) (int64, error) {
	if tenantID <= 0 || limit <= 0 {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	var deletedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, selectTenantDeletedAtSQL, tenantID).Scan(&deletedAt)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !deletedAt.Valid) {
		return 0, ErrTenantNotSoftDeleted
	}
	if err != nil {
		return 0, fmt.Errorf("purge soft deleted tenant: check tenant: %w", err)
	}

	var deleted int64
	queries := []string{
		purgeTenantMembershipsBatchSQL,
		purgeTenantInvitationsBatchSQL,
		purgeTenantAPIKeysBatchSQL,
		purgeTenantWebhookDeliveriesBatchSQL,
		purgeTenantWebhooksBatchSQL,
		purgeTenantImportJobErrorsBatchSQL,
		purgeTenantImportJobsBatchSQL,
		purgeTenantLinkTagsBatchSQL,
		purgeTenantTagsBatchSQL,
		purgeTenantDomainsBatchSQL,
		purgeTenantIdempotencyKeysBatchSQL,
	}
	for _, query := range queries {
		remaining := limit - int(deleted)
		if remaining <= 0 {
			break
		}
		res, err := s.db.ExecContext(ctx, query, tenantID, remaining)
		if err != nil {
			return deleted, fmt.Errorf("purge soft deleted tenant: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deleted, fmt.Errorf("purge soft deleted tenant rows: %w", err)
		}
		deleted += n
	}
	return deleted, nil
}

func lockActorMembershipForUpdateTx(ctx context.Context, tx *sql.Tx, tenantID, actorUserID int64) (identity.Role, error) {
	var roleStr string
	err := tx.QueryRowContext(ctx, lockActorMembershipForUpdateSQL, tenantID, actorUserID).Scan(&roleStr)
	if errors.Is(err, sql.ErrNoRows) {
		return "", identity.ErrOrgNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lock actor membership: %w", err)
	}
	role := identity.Role(roleStr)
	if !role.Valid() {
		return "", fmt.Errorf("lock actor membership: invalid role %q for user %d", roleStr, actorUserID)
	}
	return role, nil
}

func lockTenantMembershipsOrderTx(ctx context.Context, tx *sql.Tx, tenantID, actorUserID int64) (callerFound bool, callerRole identity.Role, ownerCount int, err error) {
	rows, err := tx.QueryContext(ctx, lockTenantMembershipsOrderSQL, tenantID)
	if err != nil {
		return false, "", 0, fmt.Errorf("lock memberships: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			uid     int64
			roleStr string
		)
		if err := rows.Scan(&uid, &roleStr); err != nil {
			return false, "", 0, fmt.Errorf("lock memberships: %w", err)
		}
		role := identity.Role(roleStr)
		if !role.Valid() {
			return false, "", 0, fmt.Errorf("lock memberships: invalid role %q for user %d", roleStr, uid)
		}
		if uid == actorUserID {
			callerFound = true
			callerRole = role
		}
		if role == identity.RoleOwner {
			ownerCount++
		}
	}
	if err := rows.Err(); err != nil {
		return false, "", 0, fmt.Errorf("lock memberships: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, "", 0, fmt.Errorf("lock memberships: %w", err)
	}
	return callerFound, callerRole, ownerCount, nil
}

func softDeleteTenantDomainsTx(ctx context.Context, tx *sql.Tx, tenantID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, softDeleteTenantDomainsSQL, tenantID)
	if err != nil {
		return nil, fmt.Errorf("soft delete domains: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var hosts []string
	for rows.Next() {
		var host string
		if err := rows.Scan(&host); err != nil {
			return nil, fmt.Errorf("soft delete domains: %w", err)
		}
		hosts = append(hosts, host)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("soft delete domains: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("soft delete domains: %w", err)
	}
	return hosts, nil
}

func softDeleteTenantLinksTx(ctx context.Context, tx *sql.Tx, tenantID int64) ([]identity.AffectedLink, error) {
	rows, err := tx.QueryContext(ctx, softDeleteTenantLinksSQL, tenantID)
	if err != nil {
		return nil, fmt.Errorf("soft delete links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var links []identity.AffectedLink
	for rows.Next() {
		var item identity.AffectedLink
		if err := rows.Scan(&item.Host, &item.Code); err != nil {
			return nil, fmt.Errorf("soft delete links: %w", err)
		}
		links = append(links, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("soft delete links: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("soft delete links: %w", err)
	}
	return links, nil
}
