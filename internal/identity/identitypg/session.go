package identitypg

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/platform/pgdb"
	"ori/internal/tenant"
)

const (
	identityUniqueConstraint = "uq_user_identities_issuer_subject"
	maxIdentityLoginAttempts = 2

	insertSessionSQL = `INSERT INTO sessions (user_id, token_hash, expires_at, user_agent, last_ip)
VALUES ($1, $2, now() + ($3::bigint * interval '1 microsecond'), $4, $5)
RETURNING id, created_at, expires_at, now()`

	// 5 分钟节流窗口 + 无索引更新，保留 PostgreSQL HOT Update；与 api_keys.last_used_at 同构。
	touchSessionSQL = `UPDATE sessions
SET last_seen_at = now(),
    last_ip = CASE WHEN $2 <> '' THEN $2 ELSE last_ip END,
    user_agent = CASE WHEN $3 <> '' THEN $3 ELSE user_agent END
WHERE id = $1
  AND revoked_at IS NULL
  AND last_seen_at < now() - interval '5 minutes'`

	findIdentityUserIDSQL = `SELECT user_id
FROM user_identities
WHERE issuer = $1 AND subject = $2`

	updateUserIdentitySQL = `UPDATE user_identities
SET email = CASE WHEN $1 <> '' THEN $1 ELSE email END,
    email_verified = CASE
        WHEN $1 = '' THEN email_verified
        WHEN $1 = email AND email_verified THEN TRUE
        ELSE $2
    END
WHERE issuer = $3 AND subject = $4 AND user_id = $5
RETURNING user_id`

	hasVerifiedEmailForUserSQL = `SELECT 1
FROM user_identities
WHERE user_id = $1
  AND email <> ''
  AND email = $2
  AND email_verified = TRUE
LIMIT 1`

	updateUserProfileSQL = `UPDATE users
SET email = CASE WHEN email = '' AND $1 <> '' THEN $1 ELSE email END,
    name = CASE WHEN name = '' AND $2 <> '' THEN $2 ELSE name END
WHERE id = $3
RETURNING id, email, name, created_at`

	insertUserSQL = `INSERT INTO users (email, name)
VALUES ($1, $2)
RETURNING id, email, name, created_at`

	insertUserIdentitySQL = `INSERT INTO user_identities (user_id, issuer, subject, email, email_verified)
VALUES ($1, $2, $3, $4, $5)`

	// 沿 idx_user_identities_verified_email 按 user_id, id 确定性定位最早建档的已验证邮箱用户。
	findVerifiedUserByEmailSQL = `SELECT ui.user_id
FROM user_identities ui
JOIN users u ON u.id = ui.user_id
WHERE ui.email <> ''
  AND ui.email = $1
  AND ui.email_verified = TRUE
ORDER BY ui.user_id ASC, ui.id ASC
LIMIT 1`

	// 按 id 排序加行锁避免多邀请并发兑现死锁；显式带 i.email IS NOT NULL 命中部分索引并忽略无邮箱直兑链接。
	lockRedeemableInvitationsSQL = `SELECT i.id, i.tenant_id, i.email, i.role
FROM invitations i
WHERE i.email IS NOT NULL
  AND i.email = $1
  AND i.accepted_at IS NULL
  AND i.revoked_at IS NULL
  AND i.superseded_at IS NULL
  AND (i.expires_at IS NULL OR i.expires_at > now())
  AND EXISTS (SELECT 1 FROM tenants t WHERE t.id = i.tenant_id AND t.deleted_at IS NULL)
ORDER BY i.id
FOR UPDATE OF i`

	// 沿部分索引判断指定邮箱是否存在尚未过期、未撤销、未取代且属于活跃组织的待兑现邀请。
	hasPendingEmailInvitationSQL = `SELECT EXISTS (
    SELECT 1
    FROM invitations i
    WHERE i.email IS NOT NULL
      AND i.email = $1
      AND i.accepted_at IS NULL
      AND i.revoked_at IS NULL
      AND i.superseded_at IS NULL
      AND (i.expires_at IS NULL OR i.expires_at > now())
      AND EXISTS (SELECT 1 FROM tenants t WHERE t.id = i.tenant_id AND t.deleted_at IS NULL)
)`

	// 按 token_hash 查验直兑邀请令牌是否仍处于待兑现且未过期的有效态，并返回可选绑定邮箱。
	findPendingInvitationEmailByTokenHashSQL = `SELECT i.email
FROM invitations i
JOIN tenants t ON t.id = i.tenant_id AND t.deleted_at IS NULL
WHERE i.token_hash = $1
  AND i.accepted_at IS NULL
  AND i.revoked_at IS NULL
  AND i.superseded_at IS NULL
  AND (i.expires_at IS NULL OR i.expires_at > now())`

	markInvitationAcceptedSQL = `UPDATE invitations
SET accepted_at = now(),
    accepted_by = $1
WHERE id = $2`

	insertRedeemedMembershipSQL = `INSERT INTO memberships (user_id, tenant_id, role)
VALUES ($1, $2, $3)
ON CONFLICT (user_id, tenant_id) DO NOTHING`

	authenticateSessionForOrgSQL = `SELECT s.id,
       u.id,
       t.id, t.external_id, t.rate_limit_per_second,
       m.role,
       (s.last_seen_at < now() - interval '5 minutes') AS needs_touch
FROM sessions s
JOIN users u ON u.id = s.user_id
LEFT JOIN memberships m ON m.user_id = u.id AND m.tenant_id = $2
LEFT JOIN tenants t ON t.id = m.tenant_id AND t.deleted_at IS NULL
WHERE s.token_hash = $1
  AND s.revoked_at IS NULL
  AND s.expires_at > now()`

	getSessionInfoSQL = `SELECT s.id, u.id, u.email, u.name, u.created_at, s.expires_at,
       (s.last_seen_at < now() - interval '5 minutes') AS needs_touch,
       COALESCE((
           SELECT json_agg(
               json_build_object(
                   'id', t.id,
                   'name', t.name,
                   'role', m.role,
                   'link_usage', (` + effectiveUsageSQL + `),
                   'link_quota', t.link_quota
               )
               ORDER BY t.id
           )
           FROM memberships m
           JOIN tenants t ON t.id = m.tenant_id
           WHERE m.user_id = u.id
             AND t.deleted_at IS NULL
       ), '[]'::json)
FROM sessions s
JOIN users u ON u.id = s.user_id
WHERE s.token_hash = $1
  AND s.revoked_at IS NULL
  AND s.expires_at > now()`

	revokeSessionSQL = `UPDATE sessions
SET revoked_at = now()
WHERE token_hash = $1
  AND revoked_at IS NULL`

	/*
		过期会话与已吊销会话拆成两条独立清理语句：
		旧版用 OR 混合 expires_at 与无索引的 revoked_at，导致 PostgreSQL 放弃 idx_sessions_expires_at 全表扫描。
		拆分后分别走 idx_sessions_expires_at 与部分索引 idx_sessions_revoked_at，单批耗时恒为 O(limit)。
	*/
	cleanupExpiredSessionsByExpiresSQL = `DELETE FROM sessions
WHERE id IN (
    SELECT id
    FROM sessions
    WHERE expires_at < now() - ($1::bigint * interval '1 microsecond')
    ORDER BY expires_at
    LIMIT $2
)`

	cleanupExpiredSessionsByRevokedSQL = `DELETE FROM sessions
WHERE id IN (
    SELECT id
    FROM sessions
    WHERE revoked_at IS NOT NULL
      AND revoked_at < now() - ($1::bigint * interval '1 microsecond')
    ORDER BY revoked_at
    LIMIT $2
)`
)

var errIdentityConflict = errors.New("external identity unique conflict")

/*
CreateSessionForIdentity 按 (issuer, subject) 找到或创建用户，并在同一事务里签发一条新的服务端会话。
支持 OIDC ID Token、GitHub OAuth 2.0、手机号 OTP 以及邮箱 OTP：
  - 默认不跨外部 IdP（如 OIDC 与 GitHub）按邮箱合并账号；
  - 当 id.LinkByVerifiedEmail 为 true（如 Email OTP 强证实收件箱所有权）且该身份首次登录时，
    优先查找已有 email_verified=true 的同邮箱用户并将新 (issuer, subject) 挂载到同一 user_id（保留原昵称与组织关系）；
    若仅有未验证邮箱记录或无匹配记录，则绝不合并，独立新建用户。
  - 当本次身份携带已验证邮箱（email_verified=true）时，在同一事务里按该邮箱自动兑现待加入的指定邮箱邀请。

每次登录都生成全新随机 token 并只存 SHA-256，防止会话固定攻击；
如果同一 (issuer, subject) 并发首次登录撞上唯一约束，回滚本次事务（不留孤儿 users 行）后重试一次。
*/
func (s *Store) CreateSessionForIdentity(ctx context.Context, id identity.ExternalIdentity, ttl time.Duration) (identity.IssuedSession, error) {
	norm, err := id.Normalize()
	if err != nil {
		return identity.IssuedSession{}, err
	}
	if ttl < time.Microsecond {
		return identity.IssuedSession{}, identity.ErrInvalidSessionTTL
	}
	if err := ctx.Err(); err != nil {
		return identity.IssuedSession{}, err
	}

	token, hash, err := identity.SessionToken.Generate()
	if err != nil {
		return identity.IssuedSession{}, fmt.Errorf("create session for identity: generate token: %w", err)
	}

	for range maxIdentityLoginAttempts {
		issued, err := s.createSessionForIdentityTx(ctx, norm, token, hash, ttl)
		if errors.Is(err, errIdentityConflict) {
			continue
		}
		return issued, err
	}
	return identity.IssuedSession{}, fmt.Errorf("create session for identity: identity conflict after %d attempts", maxIdentityLoginAttempts)
}

func (s *Store) createSessionForIdentityTx(ctx context.Context, id identity.ExternalIdentity, token string, hash []byte, ttl time.Duration) (identity.IssuedSession, error) {
	var out identity.IssuedSession
	err := s.withTx(ctx, nil, func(tx *sql.Tx) error {
		user, isNewUser, err := upsertExternalUserTx(ctx, tx, id, s.inviteOnly)
		if err != nil {
			return err
		}
		var emailRedeemed int
		if id.EmailVerified && id.Email != "" {
			emailRedeemed, err = redeemInvitationsTx(ctx, tx, user.ID, id.Email)
			if err != nil {
				return err
			}
		}
		// invite_only 新用户必须在同一事务内锁定并消耗至少一条有效邀请，防止一次性直兑令牌被反复注册账号或并发抢注。
		if s.inviteOnly && isNewUser && emailRedeemed == 0 {
			tokenRedeemed, err := redeemRegistrationInviteTokenTx(
				ctx, tx, user.ID, id.Email, id.EmailVerified, identity.RegistrationInviteTokenFrom(ctx),
			)
			if err != nil {
				return err
			}
			if !tokenRedeemed {
				return identity.ErrRegistrationClosed
			}
		}

		/*
			会话到期时刻基于数据库时钟 now() 计算，避免 console 多副本系统时钟漂移导致
			触发 ck_sessions_expires_after_created 或提前过期。
		*/
		meta := identity.NormalizeSessionMeta(identity.SessionMetaFrom(ctx))
		sess := identity.Session{UserID: user.ID}
		var dbNow time.Time
		err = tx.QueryRowContext(ctx, insertSessionSQL, user.ID, hash, ttl.Microseconds(), meta.UserAgent, meta.ClientIP).Scan(
			&sess.ID, &sess.CreatedAt, &sess.ExpiresAt, &dbNow,
		)
		if err != nil {
			return fmt.Errorf("create session for identity: insert session: %w", err)
		}
		sess.CreatedAt = sess.CreatedAt.UTC()
		sess.ExpiresAt = sess.ExpiresAt.UTC()
		dbNow = dbNow.UTC()

		out = identity.IssuedSession{
			User:         user,
			Session:      sess,
			Token:        token,
			CookieMaxAge: sess.ExpiresAt.Sub(dbNow),
		}
		return nil
	})
	if err != nil {
		return identity.IssuedSession{}, err
	}
	return out, nil
}

func upsertExternalUserTx(ctx context.Context, tx *sql.Tx, id identity.ExternalIdentity, inviteOnly bool) (identity.User, bool, error) {
	var existingUserID int64
	findErr := tx.QueryRowContext(ctx, findIdentityUserIDSQL, id.Issuer, id.Subject).Scan(&existingUserID)
	switch {
	case findErr == nil:
		// 严格对齐全局 users -> user_identities 锁偏序，避免与解绑/绑定的 AB-BA 行锁死锁。
		if err := lockUserRowTx(ctx, tx, existingUserID, "create session for identity"); err != nil {
			if errors.Is(err, identity.ErrUserNotFound) {
				return identity.User{}, false, errIdentityConflict
			}
			return identity.User{}, false, err
		}
		var userID int64
		err := tx.QueryRowContext(ctx, updateUserIdentitySQL, id.Email, id.EmailVerified, id.Issuer, id.Subject, existingUserID).Scan(&userID)
		if errors.Is(err, sql.ErrNoRows) {
			return identity.User{}, false, errIdentityConflict
		}
		if err != nil {
			return identity.User{}, false, fmt.Errorf("create session for identity: upsert identity: %w", err)
		}
		user, err := updateUserProfileTx(ctx, tx, userID, id)
		return user, false, err

	case errors.Is(findErr, sql.ErrNoRows):
		if id.LinkByVerifiedEmail {
			var verifiedUserID int64
			vErr := tx.QueryRowContext(ctx, findVerifiedUserByEmailSQL, id.Email).Scan(&verifiedUserID)
			switch {
			case vErr == nil:
				if err := lockUserRowTx(ctx, tx, verifiedUserID, "create session for identity"); err != nil {
					if errors.Is(err, identity.ErrUserNotFound) {
						return identity.User{}, false, errIdentityConflict
					}
					return identity.User{}, false, err
				}
				var stillVerified int
				checkErr := tx.QueryRowContext(ctx, hasVerifiedEmailForUserSQL, verifiedUserID, id.Email).Scan(&stillVerified)
				switch {
				case checkErr == nil:
					user, err := linkExternalIdentityTx(ctx, tx, verifiedUserID, id)
					return user, false, err
				case errors.Is(checkErr, sql.ErrNoRows):
					user, err := insertExternalUserWithPolicyTx(ctx, tx, id, inviteOnly)
					return user, err == nil, err
				default:
					return identity.User{}, false, fmt.Errorf("create session for identity: verify locked user email: %w", checkErr)
				}
			case !errors.Is(vErr, sql.ErrNoRows):
				return identity.User{}, false, fmt.Errorf("create session for identity: find verified user: %w", vErr)
			}
		}
		user, err := insertExternalUserWithPolicyTx(ctx, tx, id, inviteOnly)
		return user, err == nil, err

	default:
		return identity.User{}, false, fmt.Errorf("create session for identity: find identity: %w", findErr)
	}
}

func insertExternalUserWithPolicyTx(ctx context.Context, tx *sql.Tx, id identity.ExternalIdentity, inviteOnly bool) (identity.User, error) {
	if inviteOnly {
		allowed, err := hasValidRegistrationInviteTx(ctx, tx, id.Email, id.EmailVerified, identity.RegistrationInviteTokenFrom(ctx))
		if err != nil {
			return identity.User{}, err
		}
		if !allowed {
			return identity.User{}, identity.ErrRegistrationClosed
		}
	}
	return insertExternalUserTx(ctx, tx, id)
}

func hasValidRegistrationInviteTx(ctx context.Context, tx *sql.Tx, email string, emailVerified bool, inviteToken string) (bool, error) {
	if emailVerified && email != "" {
		var ok bool
		if err := tx.QueryRowContext(ctx, hasPendingEmailInvitationSQL, email).Scan(&ok); err != nil {
			return false, fmt.Errorf("check pending email invitation: %w", err)
		}
		if ok {
			return true, nil
		}
	}
	if identity.InvitationToken.Valid(inviteToken) {
		var invEmail sql.NullString
		err := tx.QueryRowContext(ctx, findPendingInvitationEmailByTokenHashSQL, identity.HashToken(inviteToken)).Scan(&invEmail)
		switch {
		case err == nil:
			if !invEmail.Valid || invEmail.String == "" {
				return true, nil
			}
			if emailVerified && email == invEmail.String {
				return true, nil
			}
		case !errors.Is(err, sql.ErrNoRows):
			return false, fmt.Errorf("check pending token invitation: %w", err)
		}
	}
	return false, nil
}

/*
CanSendLoginOTP 在 invite_only 模式下于生成验证码挑战与发信前核验目标是否具备登录/注册资格：
已有同凭据用户、已有同已验证邮箱用户（供 Email OTP 挂载）或存在对应待兑现邀请时返回 true；
未开启 invite_only 时直接返回 true。
*/
func (s *Store) CanSendLoginOTP(ctx context.Context, channel identity.OTPChannel, target, inviteToken string) (bool, error) {
	if !s.inviteOnly {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var allowed bool
	err := s.withTx(ctx, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		var issuer string
		switch channel {
		case identity.OTPChannelEmail:
			issuer = identity.EmailIssuer
		case identity.OTPChannelPhone:
			issuer = identity.PhoneIssuer
		default:
			return fmt.Errorf("check login otp: invalid channel %q", channel)
		}
		var existingUserID int64
		if err := tx.QueryRowContext(ctx, findIdentityUserIDSQL, issuer, target).Scan(&existingUserID); err == nil {
			allowed = true
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check otp identity: %w", err)
		}

		if channel == identity.OTPChannelEmail {
			var verifiedUserID int64
			if err := tx.QueryRowContext(ctx, findVerifiedUserByEmailSQL, target).Scan(&verifiedUserID); err == nil {
				allowed = true
				return nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("check otp verified email: %w", err)
			}
			ok, err := hasValidRegistrationInviteTx(ctx, tx, target, true, inviteToken)
			if err != nil {
				return err
			}
			allowed = ok
			return nil
		}

		ok, err := hasValidRegistrationInviteTx(ctx, tx, "", false, inviteToken)
		if err != nil {
			return err
		}
		allowed = ok
		return nil
	})
	if err != nil {
		return false, err
	}
	return allowed, nil
}

func updateUserProfileTx(ctx context.Context, tx *sql.Tx, userID int64, id identity.ExternalIdentity) (identity.User, error) {
	var user identity.User
	err := tx.QueryRowContext(ctx, updateUserProfileSQL, id.Email, id.Name, userID).Scan(
		&user.ID, &user.Email, &user.Name, &user.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.User{}, fmt.Errorf("create session for identity: user %d missing for identity", userID)
	}
	if err != nil {
		return identity.User{}, fmt.Errorf("create session for identity: update user: %w", err)
	}
	user.CreatedAt = user.CreatedAt.UTC()
	return user, nil
}

func linkExternalIdentityTx(ctx context.Context, tx *sql.Tx, userID int64, id identity.ExternalIdentity) (identity.User, error) {
	if _, err := tx.ExecContext(ctx, insertUserIdentitySQL,
		userID, id.Issuer, id.Subject, id.Email, id.EmailVerified); err != nil {
		if isUniqueConstraintViolation(err, identityUniqueConstraint) {
			return identity.User{}, errIdentityConflict
		}
		return identity.User{}, fmt.Errorf("create session for identity: link identity: %w", err)
	}
	return updateUserProfileTx(ctx, tx, userID, id)
}

func insertExternalUserTx(ctx context.Context, tx *sql.Tx, id identity.ExternalIdentity) (identity.User, error) {
	var user identity.User
	err := tx.QueryRowContext(ctx, insertUserSQL, id.Email, id.Name).Scan(
		&user.ID, &user.Email, &user.Name, &user.CreatedAt,
	)
	if err != nil {
		return identity.User{}, fmt.Errorf("create session for identity: insert user: %w", err)
	}
	if _, err := tx.ExecContext(ctx, insertUserIdentitySQL,
		user.ID, id.Issuer, id.Subject, id.Email, id.EmailVerified); err != nil {
		if isUniqueConstraintViolation(err, identityUniqueConstraint) {
			return identity.User{}, errIdentityConflict
		}
		return identity.User{}, fmt.Errorf("create session for identity: insert identity: %w", err)
	}
	user.CreatedAt = user.CreatedAt.UTC()
	return user, nil
}

type redeemableInvitation struct {
	id       int64
	tenantID int64
	email    string
	role     string
}

func lockRedeemableInvitationsTx(ctx context.Context, tx *sql.Tx, email string) ([]redeemableInvitation, error) {
	rows, err := tx.QueryContext(ctx, lockRedeemableInvitationsSQL, email)
	if err != nil {
		return nil, fmt.Errorf("create session for identity: lock invitations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var invitations []redeemableInvitation
	for rows.Next() {
		var inv redeemableInvitation
		if err := rows.Scan(&inv.id, &inv.tenantID, &inv.email, &inv.role); err != nil {
			return nil, fmt.Errorf("create session for identity: scan invitation: %w", err)
		}
		invitations = append(invitations, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("create session for identity: iterate invitations: %w", err)
	}
	return invitations, nil
}

func redeemInvitationsTx(ctx context.Context, tx *sql.Tx, userID int64, email string) (int, error) {
	_, _, reqID, err := requireAuditMetaOrUser(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("create session for identity: %w", err)
	}

	invitations, err := lockRedeemableInvitationsTx(ctx, tx, email)
	if err != nil {
		return 0, err
	}
	if len(invitations) == 0 {
		return 0, nil
	}

	// 登录回调入参时未知 userID（常为 SystemMeta）；兑现审计绑定已落库的真实用户与原 request_id。
	redeemAuditCtx := audit.WithMeta(ctx, audit.UserMeta(userID, reqID))
	for _, inv := range invitations {
		if _, err := tx.ExecContext(ctx, markInvitationAcceptedSQL, userID, inv.id); err != nil {
			return 0, fmt.Errorf("create session for identity: accept invitation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, insertRedeemedMembershipSQL, userID, inv.tenantID, inv.role); err != nil {
			return 0, fmt.Errorf("create session for identity: insert membership: %w", err)
		}
		if err := insertAuditLogTx(
			redeemAuditCtx, tx, inv.tenantID, userID,
			audit.ActionInvitationRedeem, audit.TargetInvitation, strconv.FormatInt(inv.id, 10),
			map[string]any{"email": inv.email, "role": inv.role, "method": "email_login"},
		); err != nil {
			return 0, fmt.Errorf("create session for identity: %w", err)
		}
	}
	return len(invitations), nil
}

/*
redeemRegistrationInviteTokenTx 在 invite_only 首次注册事务内按 users -> invitations 锁序锁定并原子消耗直兑邀请令牌：
  - 仅允许未撤销、未取代、未过期且未兑现的邀请（若绑定邮箱则要求本次登录已验证同邮箱）；
  - 消耗后立即授予组织成员身份并写邀请兑现审计，后续访问 /invitations/accept 走同用户幂等预览/确认分支。
*/
func redeemRegistrationInviteTokenTx(ctx context.Context, tx *sql.Tx, userID int64, email string, emailVerified bool, inviteToken string) (bool, error) {
	if !identity.InvitationToken.Valid(inviteToken) {
		return false, nil
	}
	_, _, reqID, err := requireAuditMetaOrUser(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("create session for identity: %w", err)
	}

	var (
		invID        int64
		tenantID     int64
		orgName      string
		invEmail     sql.NullString
		roleStr      string
		acceptedAt   sql.NullTime
		acceptedBy   sql.NullInt64
		revokedAt    sql.NullTime
		supersededAt sql.NullTime
		expired      bool
	)
	err = tx.QueryRowContext(ctx, lockInvitationByTokenHashSQL, identity.HashToken(inviteToken)).Scan(
		&invID, &tenantID, &orgName, &invEmail, &roleStr,
		&acceptedAt, &acceptedBy, &revokedAt, &supersededAt, &expired,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("create session for identity: lock registration invite: %w", err)
	}
	if acceptedAt.Valid || revokedAt.Valid || supersededAt.Valid || expired {
		return false, nil
	}
	if invEmail.Valid && invEmail.String != "" && (!emailVerified || email != invEmail.String) {
		return false, nil
	}
	invRole := identity.Role(roleStr)
	if !invRole.Valid() {
		return false, fmt.Errorf("create session for identity: invalid invitation role %q", roleStr)
	}

	if _, err := tx.ExecContext(ctx, markInvitationAcceptedSQL, userID, invID); err != nil {
		return false, fmt.Errorf("create session for identity: accept registration invite: %w", err)
	}
	if _, err := tx.ExecContext(ctx, insertRedeemedMembershipSQL, userID, tenantID, string(invRole)); err != nil {
		return false, fmt.Errorf("create session for identity: insert registration membership: %w", err)
	}
	redeemAuditCtx := audit.WithMeta(ctx, audit.UserMeta(userID, reqID))
	auditMeta := map[string]any{
		"role":   string(invRole),
		"method": "invite_signup",
	}
	if invEmail.Valid && invEmail.String != "" {
		auditMeta["email"] = invEmail.String
	}
	if err := insertAuditLogTx(
		redeemAuditCtx, tx, tenantID, userID,
		audit.ActionInvitationRedeem, audit.TargetInvitation, strconv.FormatInt(invID, 10),
		auditMeta,
	); err != nil {
		return false, fmt.Errorf("create session for identity: %w", err)
	}
	return true, nil
}

/*
AuthenticateSessionForOrg 校验会话令牌并确认该用户在目标组织中的成员身份与角色。
令牌格式非法、未命中、已吊销或已过期统一返回 identity.ErrUnauthenticated（401）；
会话有效但用户不是 orgID 成员或组织不存在返回 identity.ErrOrgNotFound（404，不暴露组织是否存在）。
每次请求实时查库，确保登出、改角色、移出组织与调整限流后下一次请求立即生效。
*/
func (s *Store) AuthenticateSessionForOrg(ctx context.Context, token string, orgID int64) (identity.Principal, error) {
	if err := ctx.Err(); err != nil {
		return identity.Principal{}, err
	}
	if !identity.SessionToken.Valid(token) {
		return identity.Principal{}, identity.ErrUnauthenticated
	}

	var (
		sessionID  int64
		userID     int64
		tenantID   sql.NullInt64
		externalID sql.NullString
		rateLimit  sql.NullInt64
		roleStr    sql.NullString
		needsTouch bool
	)
	err := s.db.QueryRowContext(ctx, authenticateSessionForOrgSQL, identity.HashToken(token), orgID).Scan(
		&sessionID, &userID, &tenantID, &externalID, &rateLimit, &roleStr, &needsTouch,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	if err != nil {
		return identity.Principal{}, fmt.Errorf("authenticate session: %w", err)
	}
	if needsTouch {
		s.touchSessionBestEffort(ctx, sessionID)
	}
	if !tenantID.Valid || !roleStr.Valid {
		return identity.Principal{}, identity.ErrOrgNotFound
	}
	role := identity.Role(roleStr.String)
	if !role.Valid() {
		return identity.Principal{}, fmt.Errorf("authenticate session: invalid role %q", roleStr.String)
	}

	tn := tenant.Tenant{
		ID:        tenantID.Int64,
		RateLimit: int(rateLimit.Int64),
	}
	if externalID.Valid {
		tn.ExternalID = externalID.String
	}
	return identity.Principal{
		Tenant:    tn,
		ActorKind: identity.ActorUser,
		ActorID:   userID,
		Role:      role,
	}, nil
}

/*
GetSessionInfo 校验会话令牌并返回关联会话 ID、用户、会话过期时间及所属组织列表（按组织 ID 升序）。
用户和组织在同一条语句里读出，避免登出落在两次查询之间时仍返回 200。
令牌无效、未命中、已吊销或已过期返回 identity.ErrUnauthenticated。
*/
func (s *Store) GetSessionInfo(ctx context.Context, token string) (identity.SessionInfo, error) {
	if err := ctx.Err(); err != nil {
		return identity.SessionInfo{}, err
	}
	if !identity.SessionToken.Valid(token) {
		return identity.SessionInfo{}, identity.ErrUnauthenticated
	}

	var (
		info       identity.SessionInfo
		needsTouch bool
		orgsJSON   []byte
	)
	err := s.db.QueryRowContext(ctx, getSessionInfoSQL, identity.HashToken(token)).Scan(
		&info.SessionID, &info.User.ID, &info.User.Email, &info.User.Name, &info.User.CreatedAt, &info.ExpiresAt, &needsTouch, &orgsJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.SessionInfo{}, identity.ErrUnauthenticated
	}
	if err != nil {
		return identity.SessionInfo{}, fmt.Errorf("get session info: %w", err)
	}
	if needsTouch {
		s.touchSessionBestEffort(ctx, info.SessionID)
	}
	info.User.CreatedAt = info.User.CreatedAt.UTC()
	info.ExpiresAt = info.ExpiresAt.UTC()

	orgs, err := parseUserOrgsJSON(orgsJSON)
	if err != nil {
		return identity.SessionInfo{}, fmt.Errorf("get session info: %w", err)
	}
	info.Orgs = orgs
	return info, nil
}

// touchSessionBestEffort 按 5 分钟节流窗口刷新会话最近活跃时间与客户端元信息；写失败不阻断已鉴权请求。
func (s *Store) touchSessionBestEffort(ctx context.Context, sessionID int64) {
	meta := identity.NormalizeSessionMeta(identity.SessionMetaFrom(ctx))
	_, _ = s.db.ExecContext(ctx, touchSessionSQL, sessionID, meta.ClientIP, meta.UserAgent)
}

func parseUserOrgsJSON(raw []byte) ([]identity.UserOrg, error) {
	var rows []struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		Role      string `json:"role"`
		LinkUsage int64  `json:"link_usage"`
		LinkQuota int64  `json:"link_quota"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("decode orgs: %w", err)
	}
	orgs := make([]identity.UserOrg, 0, len(rows))
	for _, row := range rows {
		role := identity.Role(row.Role)
		if !role.Valid() {
			return nil, fmt.Errorf("invalid role %q", row.Role)
		}
		orgs = append(orgs, identity.UserOrg{
			ID:        row.ID,
			Name:      row.Name,
			Role:      role,
			LinkUsage: row.LinkUsage,
			LinkQuota: row.LinkQuota,
		})
	}
	return orgs, nil
}

/*
RevokeSession 吊销指定明文令牌对应的服务端会话，使其立刻失效。
格式非法、会话不存在或已吊销时均视为幂等成功。
*/
func (s *Store) RevokeSession(ctx context.Context, token string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !identity.SessionToken.Valid(token) {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, revokeSessionSQL, identity.HashToken(token)); err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	return nil
}

// CleanupExpiredSessions 分批删除过期或吊销时间早于 retention 的服务端会话，总计不超过 limit 行。
func (s *Store) CleanupExpiredSessions(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	deleted, err := s.CleanupExpiredSessionsByExpiry(ctx, retention, limit)
	if err != nil {
		return 0, err
	}
	remaining := int64(limit) - deleted
	if remaining <= 0 {
		return deleted, nil
	}
	revokedDeleted, err := s.CleanupRevokedSessions(ctx, retention, int(remaining))
	if err != nil {
		return 0, err
	}
	return deleted + revokedDeleted, nil
}

// CleanupExpiredSessionsByExpiry 仅沿 idx_sessions_expires_at 分批删除早于 retention 的已过期会话。
func (s *Store) CleanupExpiredSessionsByExpiry(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	return s.execRetentionCleanup(ctx, "cleanup expired sessions", cleanupExpiredSessionsByExpiresSQL, retention, limit)
}

// CleanupRevokedSessions 仅沿 idx_sessions_revoked_at 分批删除早于 retention 的已吊销会话。
func (s *Store) CleanupRevokedSessions(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	return s.execRetentionCleanup(ctx, "cleanup revoked sessions", cleanupExpiredSessionsByRevokedSQL, retention, limit)
}

func (s *Store) execRetentionCleanup(ctx context.Context, op, query string, retention time.Duration, limit int) (int64, error) {
	return pgdb.ExecRetentionCleanup(ctx, s.db, op, query, retention, limit)
}
