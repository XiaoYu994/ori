package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"shortlink/internal/audit"
	"shortlink/internal/identity"
	"shortlink/internal/mailer"
)

const (
	invitationPendingConstraint = "uq_invitations_pending_tenant_email"
	invitationExpiresConstraint = "ck_invitations_expires_after_created"

	tenantExistsSQL = `SELECT EXISTS (SELECT 1 FROM tenants WHERE id = $1)`

	// 部分唯一索引不看 expires_at；重邀前把已过期旧邀请标记为 superseded_at，保留其 expired 历史语义，不再借写 revoked_at（ADR 0022）。
	expireStaleInvitationsSQL = `UPDATE invitations
SET superseded_at = now()
WHERE tenant_id = $1
  AND email IS NOT NULL
  AND email = $2
  AND accepted_at IS NULL
  AND revoked_at IS NULL
  AND superseded_at IS NULL
  AND expires_at IS NOT NULL
  AND expires_at <= now()`

	insertInvitationSQL = `INSERT INTO invitations (tenant_id, email, role, invited_by, expires_at, token_hash)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, tenant_id, email, role, invited_by, created_at, expires_at`

	listInvitationsSQL = `SELECT id, tenant_id, COALESCE(email, ''), role, invited_by, created_at, expires_at, accepted_at, accepted_by, revoked_at
FROM invitations
WHERE tenant_id = $1
ORDER BY id DESC`

	lockInvitationForRevokeSQL = `SELECT COALESCE(email, ''), role, accepted_at, revoked_at, superseded_at, (expires_at IS NOT NULL AND expires_at <= now()) AS expired
FROM invitations
WHERE id = $1 AND tenant_id = $2
FOR UPDATE`

	revokeInvitationSQL = `UPDATE invitations
SET revoked_at = now()
WHERE id = $1 AND tenant_id = $2`

	getInvitationEmailTargetSQL = `SELECT i.id, i.tenant_id, COALESCE(t.name, ''), COALESCE(i.email, ''), i.role,
       COALESCE(u.name, ''), COALESCE(u.email, ''),
       i.created_at, i.expires_at, i.accepted_at, i.revoked_at, i.superseded_at
FROM invitations i
LEFT JOIN tenants t ON t.id = i.tenant_id
LEFT JOIN users u ON u.id = i.invited_by
WHERE i.id = $1`

	previewInvitationSQL = `SELECT i.tenant_id, t.name, i.email, i.role, i.expires_at,
       i.accepted_at, i.accepted_by, i.revoked_at, i.superseded_at,
       (i.expires_at IS NOT NULL AND i.expires_at <= now()) AS expired,
       m.role
FROM invitations i
JOIN tenants t ON t.id = i.tenant_id
LEFT JOIN memberships m ON m.user_id = NULLIF($2::bigint, 0) AND m.tenant_id = i.tenant_id
WHERE i.token_hash = $1`

	lockInvitationByTokenHashSQL = `SELECT i.id, i.tenant_id, t.name, i.email, i.role,
       i.accepted_at, i.accepted_by, i.revoked_at, i.superseded_at,
       (i.expires_at IS NOT NULL AND i.expires_at <= now()) AS expired
FROM invitations i
JOIN tenants t ON t.id = i.tenant_id
WHERE i.token_hash = $1
FOR UPDATE OF i`

	userVerifiedEmailMatchesSQL = `SELECT EXISTS (
    SELECT 1
    FROM user_identities
    WHERE user_id = $1
      AND email = $2
      AND email_verified = TRUE
)`

	getMembershipRoleSQL = `SELECT role
FROM memberships
WHERE user_id = $1 AND tenant_id = $2`

	// 三条清理语句分别沿迁移 012 的部分索引按批次删除，禁止用 OR 混合条件。
	cleanupExpiredInvitationsByExpirySQL = `DELETE FROM invitations
WHERE id IN (
    SELECT id
    FROM invitations
    WHERE expires_at IS NOT NULL
      AND expires_at < now() - ($1::bigint * interval '1 microsecond')
      AND accepted_at IS NULL
    ORDER BY expires_at, id
    LIMIT $2
)`

	cleanupRevokedInvitationsSQL = `DELETE FROM invitations
WHERE id IN (
    SELECT id
    FROM invitations
    WHERE revoked_at IS NOT NULL
      AND revoked_at < now() - ($1::bigint * interval '1 microsecond')
    ORDER BY revoked_at, id
    LIMIT $2
)`

	cleanupSupersededInvitationsSQL = `DELETE FROM invitations
WHERE id IN (
    SELECT id
    FROM invitations
    WHERE superseded_at IS NOT NULL
      AND superseded_at < now() - ($1::bigint * interval '1 microsecond')
    ORDER BY superseded_at, id
    LIMIT $2
)`
)

var (
	// ErrInvitationPending 表示同一租户对该邮箱已存在尚未过期、未撤销且未兑现的邀请。
	ErrInvitationPending = identity.ErrInvitationPending
	// ErrInvitationExpiresNotFuture 表示创建邀请时给出的过期时间不在将来。
	ErrInvitationExpiresNotFuture = identity.ErrInvitationExpiresNotFuture
)

/*
CreateInvitationParams 指定要登记的组织成员邀请。
Email 为空表示不限邮箱的直兑邀请链接（ADR 0036）；
InvitedBy 为空表示由运维命令创建；ExpiresAt 为空表示永不过期。
*/
type CreateInvitationParams struct {
	TenantID  int64
	Email     string
	Role      identity.Role
	InvitedBy *int64
	ExpiresAt *time.Time
}

/*
CreateInvitation 在指定租户下登记一条待兑现的成员邀请，并返回仅此一次出现明文的直兑令牌。
指定邮箱时，同租户同邮箱若只剩下已经过期但尚未清理的邀请，会在同一事务里先将其标记为 superseded_at；
无邮箱直兑邀请跳过该步骤且不入队异步邀请邮件。
*/
func (s *Store) CreateInvitation(ctx context.Context, p CreateInvitationParams) (identity.IssuedInvitation, error) {
	email, err := validateCreateInvitation(p)
	if err != nil {
		return identity.IssuedInvitation{}, err
	}
	if err := ctx.Err(); err != nil {
		return identity.IssuedInvitation{}, err
	}
	var explicitUserID int64
	if p.InvitedBy != nil {
		explicitUserID = *p.InvitedBy
	}
	if _, _, _, err := requireAuditMetaOrUser(ctx, explicitUserID); err != nil {
		return identity.IssuedInvitation{}, fmt.Errorf("create invitation: %w", err)
	}

	token, tokenHash, err := identity.InvitationToken.Generate()
	if err != nil {
		return identity.IssuedInvitation{}, fmt.Errorf("create invitation: generate token: %w", err)
	}

	var inv identity.Invitation
	err = s.withTenantTx(ctx, p.TenantID, nil, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, tenantExistsSQL, p.TenantID).Scan(&exists); err != nil {
			return fmt.Errorf("create invitation: check tenant: %w", err)
		}
		if !exists {
			return ErrTenantNotFound
		}
		if email != "" {
			if _, err := tx.ExecContext(ctx, expireStaleInvitationsSQL, p.TenantID, email); err != nil {
				return fmt.Errorf("create invitation: expire stale: %w", err)
			}
		}

		created, err := insertInvitationTx(ctx, tx, p, email, tokenHash)
		if err != nil {
			return err
		}
		inv = created

		auditMeta := map[string]any{
			"mode": invitationMode(inv.Email),
			"role": string(inv.Role),
		}
		if inv.Email != "" {
			auditMeta["email"] = inv.Email
		}
		if inv.ExpiresAt != nil {
			auditMeta["expires_at"] = inv.ExpiresAt.UTC().Format(time.RFC3339Nano)
		}
		if err := insertAuditLogTx(ctx, tx, inv.TenantID, explicitUserID, audit.ActionInvitationCreate, audit.TargetInvitation, strconv.FormatInt(inv.ID, 10), auditMeta); err != nil {
			return fmt.Errorf("create invitation: %w", err)
		}
		if err := s.dispatchTxHooks(ctx, tx, InvitationCreatedEvent{Invitation: inv, Token: token}); err != nil {
			return fmt.Errorf("create invitation: %w", err)
		}
		return nil
	})
	if err != nil {
		return identity.IssuedInvitation{}, err
	}
	return identity.IssuedInvitation{
		Invitation: inv,
		Token:      token,
	}, nil
}

func validateCreateInvitation(p CreateInvitationParams) (string, error) {
	if p.TenantID <= 0 {
		return "", ErrTenantNotFound
	}
	var email string
	if strings.TrimSpace(p.Email) != "" {
		var err error
		email, err = identity.NormalizeEmail(p.Email)
		if err != nil {
			return "", err
		}
	}
	if !p.Role.Valid() {
		return "", fmt.Errorf("%w: %q", identity.ErrInvalidRole, p.Role)
	}
	if p.InvitedBy != nil && *p.InvitedBy <= 0 {
		return "", errors.New("create invitation: invited_by must be positive")
	}
	if p.ExpiresAt != nil && !p.ExpiresAt.After(time.Now()) {
		return "", ErrInvitationExpiresNotFuture
	}
	return email, nil
}

func invitationMode(email string) string {
	if email != "" {
		return "email"
	}
	return "link"
}

func insertInvitationTx(ctx context.Context, tx *sql.Tx, p CreateInvitationParams, email string, tokenHash []byte) (identity.Invitation, error) {
	var emailArg sql.NullString
	if email != "" {
		emailArg = sql.NullString{String: email, Valid: true}
	}
	var invitedBy sql.NullInt64
	if p.InvitedBy != nil {
		invitedBy = sql.NullInt64{Int64: *p.InvitedBy, Valid: true}
	}
	var expiresAt sql.NullTime
	if p.ExpiresAt != nil {
		expiresAt = sql.NullTime{Time: p.ExpiresAt.UTC(), Valid: true}
	}

	var (
		inv              identity.Invitation
		scannedEmail     sql.NullString
		scannedRole      string
		scannedInvitedBy sql.NullInt64
		scannedExpiresAt sql.NullTime
	)
	err := tx.QueryRowContext(ctx, insertInvitationSQL,
		p.TenantID, emailArg, string(p.Role), invitedBy, expiresAt, tokenHash,
	).Scan(&inv.ID, &inv.TenantID, &scannedEmail, &scannedRole, &scannedInvitedBy, &inv.CreatedAt, &scannedExpiresAt)
	if err != nil {
		if isConstraintViolation(err, "23505", invitationPendingConstraint) {
			return identity.Invitation{}, ErrInvitationPending
		}
		if isConstraintViolation(err, "23514", invitationExpiresConstraint) {
			return identity.Invitation{}, ErrInvitationExpiresNotFuture
		}
		return identity.Invitation{}, fmt.Errorf("create invitation: insert: %w", err)
	}

	inv.Email = scannedEmail.String
	inv.Role = identity.Role(scannedRole)
	inv.CreatedAt = inv.CreatedAt.UTC()
	if scannedInvitedBy.Valid {
		v := scannedInvitedBy.Int64
		inv.InvitedBy = &v
	}
	inv.ExpiresAt = nullTimeUTC(scannedExpiresAt)
	return inv, nil
}

// CreateOrgInvitation 给 HTTP 管理接口使用，复用 CreateInvitation 并记录发起人 user_id。
func (s *Store) CreateOrgInvitation(ctx context.Context, p identity.CreateInvitationParams) (identity.IssuedInvitation, error) {
	if p.InvitedBy <= 0 {
		return identity.IssuedInvitation{}, errors.New("create invitation: invited_by must be positive")
	}
	invitedBy := p.InvitedBy
	issued, err := s.CreateInvitation(ctx, CreateInvitationParams{
		TenantID:  p.TenantID,
		Email:     p.Email,
		Role:      p.Role,
		InvitedBy: &invitedBy,
		ExpiresAt: p.ExpiresAt,
	})
	if errors.Is(err, ErrTenantNotFound) {
		return identity.IssuedInvitation{}, identity.ErrOrgNotFound
	}
	return issued, err
}

// ListInvitations 按 id 降序返回指定组织的全部邀请（含待兑现、已兑现、已撤销和已过期）。
func (s *Store) ListInvitations(ctx context.Context, tenantID int64) ([]identity.Invitation, error) {
	if tenantID <= 0 {
		return nil, identity.ErrOrgNotFound
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var out []identity.Invitation
	err := s.withTenantReadTx(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, listInvitationsSQL, tenantID)
		if err != nil {
			return fmt.Errorf("list invitations: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				inv        identity.Invitation
				roleStr    string
				invitedBy  sql.NullInt64
				expiresAt  sql.NullTime
				acceptedAt sql.NullTime
				acceptedBy sql.NullInt64
				revokedAt  sql.NullTime
			)
			if err := rows.Scan(
				&inv.ID, &inv.TenantID, &inv.Email, &roleStr, &invitedBy,
				&inv.CreatedAt, &expiresAt, &acceptedAt, &acceptedBy, &revokedAt,
			); err != nil {
				return fmt.Errorf("list invitations: %w", err)
			}
			inv.Role = identity.Role(roleStr)
			inv.CreatedAt = inv.CreatedAt.UTC()
			if invitedBy.Valid {
				v := invitedBy.Int64
				inv.InvitedBy = &v
			}
			inv.ExpiresAt = nullTimeUTC(expiresAt)
			inv.AcceptedAt = nullTimeUTC(acceptedAt)
			if acceptedBy.Valid {
				v := acceptedBy.Int64
				inv.AcceptedBy = &v
			}
			inv.RevokedAt = nullTimeUTC(revokedAt)
			out = append(out, inv)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("list invitations: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

/*
RevokeInvitation 撤销指定组织下的一条待兑现邀请（ADR 0021）。
不存在或属于其他组织返回 identity.ErrInvitationNotFound；
admin 撤销 owner 邀请返回 identity.ErrMemberForbidden；
已兑现或已撤销返回 identity.ErrInvitationNotPending。
*/
func (s *Store) RevokeInvitation(ctx context.Context, p identity.RevokeInvitationParams) error {
	if p.TenantID <= 0 || p.InvitationID <= 0 {
		return identity.ErrInvitationNotFound
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return fmt.Errorf("revoke invitation: %w", err)
	}

	return s.withTenantTx(ctx, p.TenantID, nil, func(tx *sql.Tx) error {
		var (
			email        string
			roleStr      string
			acceptedAt   sql.NullTime
			revokedAt    sql.NullTime
			supersededAt sql.NullTime
			expired      bool
		)
		err := tx.QueryRowContext(ctx, lockInvitationForRevokeSQL, p.InvitationID, p.TenantID).Scan(
			&email, &roleStr, &acceptedAt, &revokedAt, &supersededAt, &expired,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return identity.ErrInvitationNotFound
		}
		if err != nil {
			return fmt.Errorf("revoke invitation: %w", err)
		}
		targetRole := identity.Role(roleStr)
		if !identity.CanAssignMemberRole(p.ActorRole, targetRole) {
			return identity.ErrMemberForbidden
		}
		if acceptedAt.Valid || revokedAt.Valid || supersededAt.Valid || expired {
			return identity.ErrInvitationNotPending
		}

		if _, err := tx.ExecContext(ctx, revokeInvitationSQL, p.InvitationID, p.TenantID); err != nil {
			return fmt.Errorf("revoke invitation: %w", err)
		}
		auditMeta := map[string]any{
			"mode": invitationMode(email),
			"role": string(targetRole),
		}
		if email != "" {
			auditMeta["email"] = email
		}
		if err := insertAuditLogTx(ctx, tx, p.TenantID, 0, audit.ActionInvitationRevoke, audit.TargetInvitation, strconv.FormatInt(p.InvitationID, 10), auditMeta); err != nil {
			return fmt.Errorf("revoke invitation: %w", err)
		}
		return nil
	})
}

/*
PreviewInvitation 按一次性直兑令牌摘要只读查询脱敏后的邀请预览（ADR 0036）。
令牌格式非法、不存在、已撤销、被取代、他人已兑现或所属组织不存在均统一返回 identity.ErrInvitationInvalid；
仅当当前已登录浏览者正是该邀请的 accepted_by 且仍为组织成员时，返回 AlreadyAcceptedByViewer=true，
用于承接 OIDC/GitHub 登录被动兑现后按 return_to 回跳邀请页的平滑体验。
*/
func (s *Store) PreviewInvitation(ctx context.Context, token string, viewerUserID int64) (identity.InvitationPreview, error) {
	if err := ctx.Err(); err != nil {
		return identity.InvitationPreview{}, err
	}
	if !identity.InvitationToken.Valid(token) {
		return identity.InvitationPreview{}, identity.ErrInvitationInvalid
	}

	var (
		tenantID     int64
		orgName      string
		email        sql.NullString
		roleStr      string
		expiresAt    sql.NullTime
		acceptedAt   sql.NullTime
		acceptedBy   sql.NullInt64
		revokedAt    sql.NullTime
		supersededAt sql.NullTime
		expired      bool
		memberRole   sql.NullString
	)
	err := s.db.QueryRowContext(ctx, previewInvitationSQL, identity.HashToken(token), max(viewerUserID, 0)).Scan(
		&tenantID, &orgName, &email, &roleStr, &expiresAt,
		&acceptedAt, &acceptedBy, &revokedAt, &supersededAt, &expired, &memberRole,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.InvitationPreview{}, identity.ErrInvitationInvalid
	}
	if err != nil {
		return identity.InvitationPreview{}, fmt.Errorf("preview invitation: %w", err)
	}
	if revokedAt.Valid || supersededAt.Valid {
		return identity.InvitationPreview{}, identity.ErrInvitationInvalid
	}
	role := identity.Role(roleStr)
	if !role.Valid() {
		return identity.InvitationPreview{}, fmt.Errorf("preview invitation: invalid role %q", roleStr)
	}

	if acceptedAt.Valid {
		if viewerUserID > 0 && acceptedBy.Valid && acceptedBy.Int64 == viewerUserID && memberRole.Valid {
			curRole := identity.Role(memberRole.String)
			if !curRole.Valid() {
				return identity.InvitationPreview{}, fmt.Errorf("preview invitation: invalid member role %q", memberRole.String)
			}
			return identity.InvitationPreview{
				OrgID:                   tenantID,
				OrgName:                 orgName,
				Role:                    curRole,
				RequiresEmail:           email.Valid,
				MaskedEmail:             identity.MaskEmail(email.String),
				ExpiresAt:               nullTimeUTC(expiresAt),
				Expired:                 false,
				AlreadyAcceptedByViewer: true,
			}, nil
		}
		return identity.InvitationPreview{}, identity.ErrInvitationInvalid
	}

	return identity.InvitationPreview{
		OrgName:       orgName,
		Role:          role,
		RequiresEmail: email.Valid,
		MaskedEmail:   identity.MaskEmail(email.String),
		ExpiresAt:     nullTimeUTC(expiresAt),
		Expired:       expired,
	}, nil
}

/*
AcceptInvitation 在单事务内为已登录用户直兑组织邀请（ADR 0036）。
严格按 users FOR UPDATE → invitations FOR UPDATE 加锁，与登录建会话、自助建组织保持同一偏序防死锁。
指定邮箱邀请强制要求 user_identities 中存在一致且 email_verified=TRUE 的记录；
无邮箱链接允许任意已登录用户（含手机号 OTP）加入，若操作者已是成员则幂等返回且不消耗该一次性链接。
*/
func (s *Store) AcceptInvitation(ctx context.Context, p identity.AcceptInvitationParams) (identity.AcceptedInvitation, error) {
	if p.UserID <= 0 {
		return identity.AcceptedInvitation{}, identity.ErrUnauthenticated
	}
	if err := ctx.Err(); err != nil {
		return identity.AcceptedInvitation{}, err
	}
	if !identity.InvitationToken.Valid(p.Token) {
		return identity.AcceptedInvitation{}, identity.ErrInvitationInvalid
	}
	if _, _, _, err := requireAuditMetaOrUser(ctx, p.UserID); err != nil {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: %w", err)
	}
	maxOwned := p.MaxOwnedOrgs
	if maxOwned <= 0 {
		maxOwned = identity.DefaultMaxOwnedOrgs
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var lockedUserID int64
	err = tx.QueryRowContext(ctx, lockUserForOrgCreateSQL, p.UserID).Scan(&lockedUserID)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.AcceptedInvitation{}, identity.ErrUnauthenticated
	}
	if err != nil {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: lock user: %w", err)
	}

	var (
		invID        int64
		tenantID     int64
		orgName      string
		email        sql.NullString
		roleStr      string
		acceptedAt   sql.NullTime
		acceptedBy   sql.NullInt64
		revokedAt    sql.NullTime
		supersededAt sql.NullTime
		expired      bool
	)
	err = tx.QueryRowContext(ctx, lockInvitationByTokenHashSQL, identity.HashToken(p.Token)).Scan(
		&invID, &tenantID, &orgName, &email, &roleStr,
		&acceptedAt, &acceptedBy, &revokedAt, &supersededAt, &expired,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.AcceptedInvitation{}, identity.ErrInvitationInvalid
	}
	if err != nil {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: lock invitation: %w", err)
	}
	if revokedAt.Valid || supersededAt.Valid {
		return identity.AcceptedInvitation{}, identity.ErrInvitationInvalid
	}
	invRole := identity.Role(roleStr)
	if !invRole.Valid() {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: invalid role %q", roleStr)
	}

	if acceptedAt.Valid {
		if !acceptedBy.Valid || acceptedBy.Int64 != p.UserID {
			return identity.AcceptedInvitation{}, identity.ErrInvitationInvalid
		}
		existingRole, isMember, err := membershipRoleTx(ctx, tx, p.UserID, tenantID)
		if err != nil {
			return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: %w", err)
		}
		if !isMember {
			return identity.AcceptedInvitation{}, identity.ErrInvitationInvalid
		}
		return identity.AcceptedInvitation{
			OrgID:         tenantID,
			OrgName:       orgName,
			Role:          existingRole,
			AlreadyMember: true,
		}, nil
	}

	if expired {
		return identity.AcceptedInvitation{}, identity.ErrInvitationExpired
	}

	if email.Valid {
		var matched bool
		if err := tx.QueryRowContext(ctx, userVerifiedEmailMatchesSQL, p.UserID, email.String).Scan(&matched); err != nil {
			return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: verify email: %w", err)
		}
		if !matched {
			return identity.AcceptedInvitation{}, identity.ErrInvitationEmailMismatch
		}
	}

	existingRole, isMember, err := membershipRoleTx(ctx, tx, p.UserID, tenantID)
	if err != nil {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: %w", err)
	}
	if isMember {
		if email.Valid {
			if _, err := tx.ExecContext(ctx, markInvitationAcceptedSQL, p.UserID, invID); err != nil {
				return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: mark accepted: %w", err)
			}
			if err := insertAuditLogTx(ctx, tx, tenantID, p.UserID, audit.ActionInvitationRedeem, audit.TargetInvitation, strconv.FormatInt(invID, 10), map[string]any{
				"method":         "link",
				"role":           string(invRole),
				"email":          email.String,
				"already_member": true,
			}); err != nil {
				return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: %w", err)
			}
			if err := tx.Commit(); err != nil {
				return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: commit: %w", err)
			}
		}
		return identity.AcceptedInvitation{
			OrgID:         tenantID,
			OrgName:       orgName,
			Role:          existingRole,
			AlreadyMember: true,
		}, nil
	}

	if invRole == identity.RoleOwner {
		var owned int
		if err := tx.QueryRowContext(ctx, countOwnedOrgsSQL, p.UserID).Scan(&owned); err != nil {
			return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: count owned orgs: %w", err)
		}
		if owned >= maxOwned {
			return identity.AcceptedInvitation{}, identity.ErrOrgLimitExceeded
		}
	}

	if _, err := tx.ExecContext(ctx, markInvitationAcceptedSQL, p.UserID, invID); err != nil {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: mark accepted: %w", err)
	}
	if _, err := tx.ExecContext(ctx, insertRedeemedMembershipSQL, p.UserID, tenantID, string(invRole)); err != nil {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: insert membership: %w", err)
	}
	auditMeta := map[string]any{
		"method": "link",
		"role":   string(invRole),
	}
	if email.Valid {
		auditMeta["email"] = email.String
	}
	if err := insertAuditLogTx(ctx, tx, tenantID, p.UserID, audit.ActionInvitationRedeem, audit.TargetInvitation, strconv.FormatInt(invID, 10), auditMeta); err != nil {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return identity.AcceptedInvitation{}, fmt.Errorf("accept invitation: commit: %w", err)
	}

	return identity.AcceptedInvitation{
		OrgID:         tenantID,
		OrgName:       orgName,
		Role:          invRole,
		AlreadyMember: false,
	}, nil
}

func membershipRoleTx(ctx context.Context, tx *sql.Tx, userID, tenantID int64) (identity.Role, bool, error) {
	var roleStr string
	err := tx.QueryRowContext(ctx, getMembershipRoleSQL, userID, tenantID).Scan(&roleStr)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	role := identity.Role(roleStr)
	if !role.Valid() {
		return "", false, fmt.Errorf("invalid membership role %q", roleStr)
	}
	return role, true, nil
}

// CleanupExpiredInvitationsByExpiry 分批删除超过保留期的已过期未兑现邀请。
func (s *Store) CleanupExpiredInvitationsByExpiry(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	return s.execRetentionCleanup(ctx, "cleanup expired invitations", cleanupExpiredInvitationsByExpirySQL, retention, limit)
}

// CleanupRevokedInvitations 分批删除超过保留期的已撤销邀请。
func (s *Store) CleanupRevokedInvitations(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	return s.execRetentionCleanup(ctx, "cleanup revoked invitations", cleanupRevokedInvitationsSQL, retention, limit)
}

// CleanupSupersededInvitations 分批删除超过保留期的被重邀替代邀请。
func (s *Store) CleanupSupersededInvitations(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	return s.execRetentionCleanup(ctx, "cleanup superseded invitations", cleanupSupersededInvitationsSQL, retention, limit)
}

// GetInvitationEmailTarget 按邀请 ID 查询发信所需的实时状态、组织名与邀请人展示信息（ADR 0027）。
func (s *Store) GetInvitationEmailTarget(ctx context.Context, invitationID int64) (mailer.InvitationEmailTarget, error) {
	if invitationID <= 0 {
		return mailer.InvitationEmailTarget{}, identity.ErrInvitationNotFound
	}
	var (
		t            mailer.InvitationEmailTarget
		expiresAt    sql.NullTime
		acceptedAt   sql.NullTime
		revokedAt    sql.NullTime
		supersededAt sql.NullTime
	)
	err := s.db.QueryRowContext(ctx, getInvitationEmailTargetSQL, invitationID).Scan(
		&t.InvitationID, &t.TenantID, &t.TenantName, &t.Email, &t.Role,
		&t.InviterName, &t.InviterEmail,
		&t.CreatedAt, &expiresAt, &acceptedAt, &revokedAt, &supersededAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return mailer.InvitationEmailTarget{}, identity.ErrInvitationNotFound
	}
	if err != nil {
		return mailer.InvitationEmailTarget{}, fmt.Errorf("get invitation email target: %w", err)
	}
	t.CreatedAt = t.CreatedAt.UTC()
	t.ExpiresAt = nullTimeUTC(expiresAt)
	t.AcceptedAt = nullTimeUTC(acceptedAt)
	t.RevokedAt = nullTimeUTC(revokedAt)
	t.SupersededAt = nullTimeUTC(supersededAt)
	return t, nil
}
