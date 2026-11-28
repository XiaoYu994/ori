// Package invitejob 提供成员邀请异步发信的事务内入队钩子与后台 Worker 处理器。
package invitejob

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"

	"ori/internal/identity"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
)

const enqueueInvitationEmailSQL = `INSERT INTO jobs (kind, tenant_id, payload, dedup_key, max_attempts, traceparent)
VALUES ($1, $2, $3::jsonb, $4, $5, $6)
ON CONFLICT (kind, dedup_key) WHERE dedup_key IS NOT NULL AND status IN ('pending', 'running')
DO NOTHING`

// InvitationEmailHook 返回成员邀请异步发信入队钩子；无邮箱直兑链接邀请跳过入队。
func InvitationEmailHook() pgtx.TxHook {
	return func(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
		e, ok := ev.(identity.InvitationCreatedEvent)
		if !ok || e.Invitation.Email == "" {
			return nil
		}
		emailPayload, err := json.Marshal(invitationEmailPayload{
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
