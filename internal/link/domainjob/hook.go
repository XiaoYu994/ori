// Package domainjob 提供自定义品牌域名 DNS TXT 所有权校验的事务内入队钩子与后台 Worker 处理器。
package domainjob

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
)

const enqueueDomainVerifySQL = `INSERT INTO jobs (kind, tenant_id, payload, dedup_key, max_attempts, traceparent)
VALUES ($1, $2, $3::jsonb, $4, $5, $6)
ON CONFLICT (kind, dedup_key) WHERE dedup_key IS NOT NULL AND status IN ('pending', 'running')
DO NOTHING`

// VerifyPayload 是 domain.verify 后台任务的 JSON 载荷。
type VerifyPayload struct {
	DomainID    int64     `json:"domain_id"`
	Host        string    `json:"host"`
	RequestedAt time.Time `json:"requested_at,omitempty"`
}

// VerifyHook 返回自定义域名创建与手动重试校验时入队 DNS TXT 校验任务的事务钩子。
// 人工点击重新验证时使用 NULL dedup_key 立即入队新任务，避免被仍在收尾的 running 任务或退避中的 pending 任务静默吞掉。
func VerifyHook() pgtx.TxHook {
	return func(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
		e, ok := ev.(link.DomainVerifyRequestedEvent)
		if !ok || e.DomainID <= 0 {
			return nil
		}
		payload, err := json.Marshal(VerifyPayload{
			DomainID:    e.DomainID,
			Host:        e.Host,
			RequestedAt: e.RequestedAt,
		})
		if err != nil {
			return fmt.Errorf("enqueue domain verify: marshal payload: %w", err)
		}
		var dedupKey any
		if !e.Manual {
			dedupKey = "domain.verify:" + strconv.FormatInt(e.DomainID, 10)
		}
		if _, err := tx.ExecContext(ctx, enqueueDomainVerifySQL,
			job.KindDomainVerify,
			e.TenantID,
			payload,
			dedupKey,
			job.DefaultMaxAttempts,
			pgtx.TraceparentFromContext(ctx),
		); err != nil {
			return fmt.Errorf("enqueue domain verify: %w", err)
		}
		return nil
	}
}
