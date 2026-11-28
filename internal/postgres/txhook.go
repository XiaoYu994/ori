package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"

	"ori/internal/identity"
	"ori/internal/job"
	"ori/internal/pgtx"
)

const enqueueInvitationEmailSQL = `INSERT INTO jobs (kind, tenant_id, payload, dedup_key, max_attempts, traceparent)
VALUES ($1, $2, $3::jsonb, $4, $5, $6)
ON CONFLICT (kind, dedup_key) WHERE dedup_key IS NOT NULL AND status IN ('pending', 'running')
DO NOTHING`

/*
StoreOption 配置 PostgreSQL Store 的可选行为与事务内扩展钩子。
默认 NewStore(db) 不自动挂载可选外围钩子，由各进程组合根按启用模块显式传入。
*/
type StoreOption func(*Store)

// WithTxHooks 注册事务内领域事件钩子，按传入顺序在同一数据库事务内执行；nil 钩子会被忽略。
func WithTxHooks(hooks ...pgtx.TxHook) StoreOption {
	return func(s *Store) {
		for _, h := range hooks {
			if h != nil {
				s.txHooks = append(s.txHooks, h)
			}
		}
	}
}

// WithAnalytics 控制读路径与更新返回是否关联 link_clicks_daily 统计表（默认 true）。
func WithAnalytics(enabled bool) StoreOption {
	return func(s *Store) {
		s.analyticsEnabled = enabled
	}
}

// InvitationEmailHook 返回成员邀请异步发信入队钩子；无邮箱直兑链接邀请跳过入队。
func InvitationEmailHook() pgtx.TxHook {
	return func(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
		e, ok := ev.(identity.InvitationCreatedEvent)
		if !ok || e.Invitation.Email == "" {
			return nil
		}
		emailPayload, err := json.Marshal(struct {
			InvitationID int64  `json:"invitation_id"`
			Token        string `json:"token,omitempty"`
		}{
			InvitationID: e.Invitation.ID,
			Token:        e.Token,
		})
		if err != nil {
			return fmt.Errorf("enqueue email: marshal payload: %w", err)
		}
		if _, err := tx.ExecContext(ctx, enqueueInvitationEmailSQL,
			job.KindInvitationEmail,
			e.Invitation.TenantID,
			emailPayload,
			"invitation:"+strconv.FormatInt(e.Invitation.ID, 10),
			job.DefaultMaxAttempts,
			pgtx.TraceparentFromContext(ctx),
		); err != nil {
			return fmt.Errorf("enqueue email: %w", err)
		}
		return nil
	}
}

func (s *Store) dispatchTxHooks(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
	return pgtx.DispatchHooks(ctx, tx, s.txHooks, ev)
}
