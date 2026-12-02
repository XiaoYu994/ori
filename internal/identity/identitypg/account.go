package identitypg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"ori/internal/identity"
	"ori/internal/platform/pgdb"
)

const (
	lockUserRowForAccountSQL = `SELECT id FROM users WHERE id = $1 FOR UPDATE`

	lockUserRowWithEmailSQL = `SELECT email FROM users WHERE id = $1 FOR UPDATE`

	updateUserEmailSQL = `UPDATE users SET email = $1 WHERE id = $2`

	updateAccountUserNameSQL = `UPDATE users
SET name = $1
WHERE id = $2
RETURNING id, email, name, created_at`

	listUserIdentitiesSQL = `SELECT id, user_id, issuer, subject, email, email_verified, created_at
FROM user_identities
WHERE user_id = $1
ORDER BY id ASC`

	insertUserIdentityReturningSQL = `INSERT INTO user_identities (user_id, issuer, subject, email, email_verified)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (issuer, subject) DO NOTHING
RETURNING id, user_id, issuer, subject, email, email_verified, created_at`

	getUserIdentityByKeySQL = `SELECT id, user_id, issuer, subject, email, email_verified, created_at
FROM user_identities
WHERE issuer = $1 AND subject = $2`

	backfillEmptyUserEmailSQL = `UPDATE users
SET email = $1
WHERE id = $2 AND email = ''`

	deleteUserIdentityByIDSQL = `DELETE FROM user_identities
WHERE id = $1 AND user_id = $2`

	// 沿 idx_sessions_user_id (user_id, id) 反向索引扫描并设上限，绝不给 last_seen_at 建索引。
	listUserSessionsSQL = `SELECT id, user_agent, last_ip, created_at, last_seen_at, expires_at
FROM sessions
WHERE user_id = $1
  AND revoked_at IS NULL
  AND expires_at > now()
ORDER BY id DESC
LIMIT 100`

	revokeUserSessionByIDSQL = `UPDATE sessions
SET revoked_at = now()
WHERE id = $1
  AND user_id = $2
  AND revoked_at IS NULL
  AND expires_at > now()`

	revokeOtherUserSessionsSQL = `UPDATE sessions
SET revoked_at = now()
WHERE user_id = $1
  AND id <> $2
  AND revoked_at IS NULL
  AND expires_at > now()`
)

const maxBindIdentityAttempts = 2

var errBindIdentityRaced = errors.New("bind identity conflict disappeared before lookup")

// UpdateUserProfile 校验并更新当前登录用户的展示昵称，返回更新后的主档。
func (s *Store) UpdateUserProfile(ctx context.Context, userID int64, name string) (identity.User, error) {
	if userID <= 0 {
		return identity.User{}, identity.ErrUnauthenticated
	}
	normName, err := identity.NormalizeUserName(name)
	if err != nil {
		return identity.User{}, err
	}
	if err := ctx.Err(); err != nil {
		return identity.User{}, err
	}

	var u identity.User
	err = s.db.QueryRowContext(ctx, updateAccountUserNameSQL, normName, userID).Scan(
		&u.ID, &u.Email, &u.Name, &u.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.User{}, identity.ErrUserNotFound
	}
	if err != nil {
		return identity.User{}, fmt.Errorf("update user profile: %w", err)
	}
	u.CreatedAt = u.CreatedAt.UTC()
	return u, nil
}

// ListUserIdentities 按 id 升序返回当前用户绑定的全部登录方式凭据。
func (s *Store) ListUserIdentities(ctx context.Context, userID int64) ([]identity.UserIdentity, error) {
	if userID <= 0 {
		return nil, identity.ErrUnauthenticated
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	items, err := pgdb.QueryAll(ctx, s.db, scanUserIdentity, listUserIdentitiesSQL, userID)
	if err != nil {
		return nil, fmt.Errorf("list user identities: %w", err)
	}
	return items, nil
}

/*
BindIdentityToUser 在已登录态下将外部或验证码凭据绑定到当前用户 userID：
  - 事务内先锁定父行 users FOR UPDATE；
  - 若 (issuer, subject) 已被他人占用返回 identity.ErrIdentityAlreadyBound，绝不自动合并账号；
  - 若已绑定在当前用户下则幂等返回 AlreadyBound=true；
  - 新绑定携带已验证邮箱且当前用户主档邮箱为空串时回填 users.email，不覆写已有邮箱，也不在绑定时静默兑现邀请。
*/
func (s *Store) BindIdentityToUser(ctx context.Context, userID int64, id identity.ExternalIdentity) (identity.BindIdentityResult, error) {
	if userID <= 0 {
		return identity.BindIdentityResult{}, identity.ErrUnauthenticated
	}
	norm, err := id.Normalize()
	if err != nil {
		return identity.BindIdentityResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return identity.BindIdentityResult{}, err
	}

	for range maxBindIdentityAttempts {
		res, err := s.bindIdentityToUserTx(ctx, userID, norm)
		if errors.Is(err, errBindIdentityRaced) {
			continue
		}
		return res, err
	}
	return identity.BindIdentityResult{}, fmt.Errorf("bind identity to user: conflict after %d attempts", maxBindIdentityAttempts)
}

func (s *Store) bindIdentityToUserTx(ctx context.Context, userID int64, id identity.ExternalIdentity) (identity.BindIdentityResult, error) {
	var out identity.BindIdentityResult
	err := s.withTx(ctx, nil, func(tx *sql.Tx) error {
		if err := lockUserRowTx(ctx, tx, userID, "bind identity"); err != nil {
			return err
		}

		inserted, err := scanUserIdentity(tx.QueryRowContext(
			ctx, insertUserIdentityReturningSQL, userID, id.Issuer, id.Subject, id.Email, id.EmailVerified,
		))
		switch {
		case err == nil:
			if id.EmailVerified && id.Email != "" {
				if _, err := tx.ExecContext(ctx, backfillEmptyUserEmailSQL, id.Email, userID); err != nil {
					return fmt.Errorf("bind identity: backfill user email: %w", err)
				}
			}
			out = identity.BindIdentityResult{Identity: inserted, AlreadyBound: false}
			return nil

		case errors.Is(err, sql.ErrNoRows):
			existing, findErr := scanUserIdentity(tx.QueryRowContext(ctx, getUserIdentityByKeySQL, id.Issuer, id.Subject))
			if errors.Is(findErr, sql.ErrNoRows) {
				// ON CONFLICT 撞上的同凭据恰好在两句查询间隙被原主解绑，交由外层短暂重试一次。
				return errBindIdentityRaced
			}
			if findErr != nil {
				return fmt.Errorf("bind identity: lookup conflict owner: %w", findErr)
			}
			if existing.UserID != userID {
				return identity.ErrIdentityAlreadyBound
			}
			out = identity.BindIdentityResult{Identity: existing, AlreadyBound: true}
			return nil

		default:
			return fmt.Errorf("bind identity: insert user identity: %w", err)
		}
	})
	if err != nil {
		return identity.BindIdentityResult{}, err
	}
	return out, nil
}

/*
UnlinkUserIdentity 在事务内锁定 users 父行并解绑指定登录方式。
强制校验目标凭据归属当前 userID 且用户解绑后至少仍保留 1 种登录方式，彻底消除并发解绑自我锁死竞态。
*/
func (s *Store) UnlinkUserIdentity(ctx context.Context, userID, identityID int64) (identity.UserIdentity, error) {
	if userID <= 0 {
		return identity.UserIdentity{}, identity.ErrUnauthenticated
	}
	if identityID <= 0 {
		return identity.UserIdentity{}, identity.ErrIdentityNotFound
	}
	if err := ctx.Err(); err != nil {
		return identity.UserIdentity{}, err
	}

	var removed identity.UserIdentity
	err := s.withTx(ctx, nil, func(tx *sql.Tx) error {
		var currentEmail string
		if err := tx.QueryRowContext(ctx, lockUserRowWithEmailSQL, userID).Scan(&currentEmail); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return identity.ErrUserNotFound
			}
			return fmt.Errorf("unlink identity: lock user: %w", err)
		}

		items, err := pgdb.QueryAll(ctx, tx, scanUserIdentity, listUserIdentitiesSQL, userID)
		if err != nil {
			return fmt.Errorf("unlink identity: list identities: %w", err)
		}

		var found bool
		remaining := make([]identity.UserIdentity, 0, len(items))
		for _, item := range items {
			if item.ID == identityID {
				removed = item
				found = true
				continue
			}
			remaining = append(remaining, item)
		}
		if !found {
			return identity.ErrIdentityNotFound
		}
		if len(items) <= 1 {
			return identity.ErrLastIdentity
		}

		if _, err := tx.ExecContext(ctx, deleteUserIdentityByIDSQL, identityID, userID); err != nil {
			return fmt.Errorf("unlink identity: delete identity: %w", err)
		}
		if nextEmail, shouldSync := syncUserEmailAfterUnlink(currentEmail, removed, remaining); shouldSync {
			if _, err := tx.ExecContext(ctx, updateUserEmailSQL, nextEmail, userID); err != nil {
				return fmt.Errorf("unlink identity: sync user email: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return identity.UserIdentity{}, err
	}
	return removed, nil
}

// ListUserSessions 查询当前用户未过期且未吊销的活跃会话（按 id 降序最多 100 条）。
func (s *Store) ListUserSessions(ctx context.Context, userID int64) ([]identity.ActiveSession, error) {
	if userID <= 0 {
		return nil, identity.ErrUnauthenticated
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	items, err := pgdb.QueryAll(ctx, s.db, scanActiveSession, listUserSessionsSQL, userID)
	if err != nil {
		return nil, fmt.Errorf("list user sessions: %w", err)
	}
	return items, nil
}

// RevokeUserSession 吊销属于 userID 的指定活跃会话；不属于该用户、已过期或已吊销返回 identity.ErrSessionNotFound。
func (s *Store) RevokeUserSession(ctx context.Context, userID, sessionID int64) error {
	if userID <= 0 {
		return identity.ErrUnauthenticated
	}
	if sessionID <= 0 {
		return identity.ErrSessionNotFound
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	res, err := s.db.ExecContext(ctx, revokeUserSessionByIDSQL, sessionID, userID)
	if err != nil {
		return fmt.Errorf("revoke user session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("revoke user session: rows affected: %w", err)
	}
	if n == 0 {
		return identity.ErrSessionNotFound
	}
	return nil
}

// RevokeOtherUserSessions 吊销用户除 currentSessionID 以外的全部活跃会话，返回本次下线的会话数量。
func (s *Store) RevokeOtherUserSessions(ctx context.Context, userID, currentSessionID int64) (int64, error) {
	if userID <= 0 || currentSessionID <= 0 {
		return 0, identity.ErrUnauthenticated
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	res, err := s.db.ExecContext(ctx, revokeOtherUserSessionsSQL, userID, currentSessionID)
	if err != nil {
		return 0, fmt.Errorf("revoke other user sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("revoke other user sessions: rows affected: %w", err)
	}
	return n, nil
}

func syncUserEmailAfterUnlink(currentEmail string, removed identity.UserIdentity, remaining []identity.UserIdentity) (string, bool) {
	if currentEmail == "" {
		return "", false
	}
	var (
		hasVerifiedCurrent bool
		hasAnyCurrent      bool
		fallbackVerified   string
	)
	for _, item := range remaining {
		if item.Email == currentEmail {
			hasAnyCurrent = true
			if item.EmailVerified {
				hasVerifiedCurrent = true
			}
		}
		if fallbackVerified == "" && item.EmailVerified && item.Email != "" {
			fallbackVerified = item.Email
		}
	}
	// 当主档邮箱来自刚解绑凭据且无其他已验证凭据覆盖该邮箱，或剩余凭据已完全不包含该邮箱时，
	// 回退到最早保留的已验证邮箱或清空，防止 users.email 长期残留失效邮箱。
	if (removed.Email == currentEmail && !hasVerifiedCurrent) || !hasAnyCurrent {
		if fallbackVerified == currentEmail {
			return "", false
		}
		return fallbackVerified, true
	}
	return "", false
}

func lockUserRowTx(ctx context.Context, tx *sql.Tx, userID int64, op string) error {
	var lockedID int64
	err := tx.QueryRowContext(ctx, lockUserRowForAccountSQL, userID).Scan(&lockedID)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.ErrUserNotFound
	}
	if err != nil {
		return fmt.Errorf("%s: lock user: %w", op, err)
	}
	return nil
}

func scanUserIdentity(row pgdb.RowScanner) (identity.UserIdentity, error) {
	var item identity.UserIdentity
	if err := row.Scan(
		&item.ID, &item.UserID, &item.Issuer, &item.Subject, &item.Email, &item.EmailVerified, &item.CreatedAt,
	); err != nil {
		return identity.UserIdentity{}, err
	}
	item.CreatedAt = item.CreatedAt.UTC()
	return item, nil
}

func scanActiveSession(row pgdb.RowScanner) (identity.ActiveSession, error) {
	var item identity.ActiveSession
	if err := row.Scan(
		&item.ID, &item.UserAgent, &item.LastIP, &item.CreatedAt, &item.LastSeenAt, &item.ExpiresAt,
	); err != nil {
		return identity.ActiveSession{}, err
	}
	item.CreatedAt = item.CreatedAt.UTC()
	item.LastSeenAt = item.LastSeenAt.UTC()
	item.ExpiresAt = item.ExpiresAt.UTC()
	return item, nil
}
