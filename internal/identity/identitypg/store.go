// Package identitypg 提供用户、多身份绑定、会话、组织、成员、邀请、API Key、OTP 与租户限额的 PostgreSQL 仓储实现。
package identitypg

import (
	"context"
	"database/sql"

	"ori/internal/audit"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
)

const effectiveUsageSQL = pgtx.EffectiveLinkUsageSQL

type rowScanner = pgdb.RowScanner

var (
	isUniqueConstraintViolation = pgdb.IsUniqueConstraintViolation
	isConstraintViolation       = pgdb.IsConstraintViolation
	nullTimeUTC                 = pgdb.NullTimeUTC
)

// Option 配置 identitypg.Store 的可选事务内扩展钩子。
type Option func(*Store)

// WithTxHooks 注册事务内领域事件钩子（如邀请异步发信），按传入顺序在同一数据库事务内执行；nil 钩子会被忽略。
func WithTxHooks(hooks ...pgtx.TxHook) Option {
	return func(s *Store) {
		for _, h := range hooks {
			if h != nil {
				s.txHooks = append(s.txHooks, h)
			}
		}
	}
}

// WithInviteOnlyRegistration 控制是否在创建新用户账号前强制校验待兑现邀请（invite_only 注册模式）。
func WithInviteOnlyRegistration(enabled bool) Option {
	return func(s *Store) {
		s.inviteOnly = enabled
	}
}

// Store 实现身份认证、多租户协作、API Key、OTP 与租户配额的 PostgreSQL 持久化。
type Store struct {
	db         *sql.DB
	txHooks    []pgtx.TxHook
	inviteOnly bool
}

// NewStore 构造身份与租户域 PostgreSQL 仓储。
func NewStore(db *sql.DB, opts ...Option) *Store {
	s := &Store{db: db}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func applyTenantRLSContext(ctx context.Context, tx *sql.Tx, tenantID int64) error {
	return pgtx.ApplyTenantRLSContext(ctx, tx, tenantID)
}

func requireAuditMeta(ctx context.Context) (string, sql.NullInt64, string, error) {
	return pgtx.RequireAuditMeta(ctx)
}

func requireAuditMetaOrUser(ctx context.Context, userID int64) (string, sql.NullInt64, string, error) {
	return pgtx.RequireAuditMetaOrUser(ctx, userID)
}

func insertAuditLogTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	explicitUserID int64,
	action audit.Action,
	targetType audit.TargetType,
	targetID string,
	metadata map[string]any,
) error {
	return pgtx.InsertAuditLog(ctx, tx, tenantID, explicitUserID, action, targetType, targetID, metadata)
}

func (s *Store) withTx(ctx context.Context, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	return pgtx.WithTx(ctx, s.db, opts, fn)
}

func (s *Store) withTenantTx(ctx context.Context, tenantID int64, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	return pgtx.WithTenantTx(ctx, s.db, tenantID, opts, fn)
}

func (s *Store) withTenantReadTx(ctx context.Context, tenantID int64, fn func(*sql.Tx) error) error {
	return pgtx.WithTenantReadTx(ctx, s.db, tenantID, fn)
}

func (s *Store) dispatchTxHooks(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
	return pgtx.DispatchHooks(ctx, tx, s.txHooks, ev)
}
