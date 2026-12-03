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
	"ori/internal/tenant"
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

	revokeTenantAPIKeysSQL = `UPDATE api_keys
SET revoked_at = now()
WHERE tenant_id = $1 AND revoked_at IS NULL`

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
 1. 仅允许当前 owner 执行，且需精确匹配当前组织名称（ConfirmName == orgName），且不得命中 ProtectedExternalIDs；
 2. 软删 tenants 行并吊销身份域活跃 API Key 与待兑现邀请；
 3. 写入 org.delete 必选审计日志、入队 tenant.purge 异步清理任务，并通过 pgtx.TxHook 派发 tenant.DeletedEvent
    让外围模块（短链与域名、Webhook 等）同事务停用各自资源；
 4. 仅在数据库事务成功提交后执行各钩子通过 OnAfterCommit 注册的提交后动作（如清理跳转缓存）。
*/
func (s *Store) DeleteOrg(ctx context.Context, p identity.DeleteOrgParams) error {
	if p.TenantID <= 0 {
		return identity.ErrOrgNotFound
	}
	if p.ActorUserID <= 0 {
		return identity.ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, _, _, err := requireAuditMetaOrUser(ctx, p.ActorUserID); err != nil {
		return fmt.Errorf("delete org: %w", err)
	}

	ev, afterCommit := tenant.NewDeletedEvent(p.TenantID)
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
		for _, q := range []string{revokeTenantAPIKeysSQL, revokeTenantInvitationsSQL} {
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
		if err := s.dispatchTxHooks(ctx, tx, ev); err != nil {
			return fmt.Errorf("delete org: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// 事务已提交，剥离请求取消信号，避免临界超时中断提交后的幂等清理/缓存失效回调。
	postCtx := context.WithoutCancel(ctx)
	for _, fn := range *afterCommit {
		fn(postCtx)
	}
	return nil
}

// EnsureTenantSoftDeleted 校验目标组织已软删除，否则返回 ErrTenantNotSoftDeleted。
func (s *Store) EnsureTenantSoftDeleted(ctx context.Context, tenantID int64) error {
	if tenantID <= 0 {
		return ErrTenantNotSoftDeleted
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var deletedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, selectTenantDeletedAtSQL, tenantID).Scan(&deletedAt)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !deletedAt.Valid) {
		return ErrTenantNotSoftDeleted
	}
	if err != nil {
		return fmt.Errorf("ensure tenant soft-deleted: %w", err)
	}
	return nil
}

// PurgeTenantBatch 分批清理已软删除组织的身份本域关联记录（memberships、invitations、api_keys）。
func (s *Store) PurgeTenantBatch(ctx context.Context, tenantID int64, limit int) (int64, error) {
	if tenantID <= 0 || limit <= 0 {
		return 0, nil
	}
	if err := s.EnsureTenantSoftDeleted(ctx, tenantID); err != nil {
		return 0, err
	}
	return pgtx.PurgeTenantBatchSQL(ctx, s.db, "purge identity tenant batch", []string{
		purgeTenantMembershipsBatchSQL,
		purgeTenantInvitationsBatchSQL,
		purgeTenantAPIKeysBatchSQL,
	}, tenantID, limit)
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
