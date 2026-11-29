package pgtx

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	insertJobTxSQL = `INSERT INTO jobs (kind, tenant_id, payload, traceparent)
VALUES ($1, NULLIF($2::bigint, 0), $3::jsonb, $4)`

	insertJobsBatchTxSQL = `INSERT INTO jobs (kind, tenant_id, payload, traceparent)
SELECT $1, NULLIF($2::bigint, 0), p::jsonb, $3
FROM unnest($4::text[]) AS p`
)

// EnqueueJob 在当前事务内按 Go 结构体载荷入队一条异步任务，并写入可选 W3C traceparent。
func EnqueueJob(ctx context.Context, tx *sql.Tx, kind string, tenantID int64, payload any) error {
	if tx == nil {
		return fmt.Errorf("enqueue job %s: tx is nil", kind)
	}
	if kind == "" {
		return errors.New("enqueue job: kind is required")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("enqueue job %s: marshal payload: %w", kind, err)
	}
	if _, err := tx.ExecContext(ctx, insertJobTxSQL, kind, tenantID, string(raw), TraceparentFromContext(ctx)); err != nil {
		return fmt.Errorf("enqueue job %s: %w", kind, err)
	}
	return nil
}

// EnqueueJobsBatch 在当前事务内用单条 unnest 语句批量入队多条同类型异步任务。
func EnqueueJobsBatch[T any](ctx context.Context, tx *sql.Tx, kind string, tenantID int64, payloads []T) error {
	if len(payloads) == 0 {
		return nil
	}
	if tx == nil {
		return fmt.Errorf("enqueue jobs batch %s: tx is nil", kind)
	}
	if kind == "" {
		return errors.New("enqueue jobs batch: kind is required")
	}
	raws := make([]string, 0, len(payloads))
	for _, p := range payloads {
		raw, err := json.Marshal(p)
		if err != nil {
			return fmt.Errorf("enqueue jobs batch %s: marshal payload: %w", kind, err)
		}
		raws = append(raws, string(raw))
	}
	if _, err := tx.ExecContext(ctx, insertJobsBatchTxSQL, kind, tenantID, TraceparentFromContext(ctx), raws); err != nil {
		return fmt.Errorf("enqueue jobs batch %s: %w", kind, err)
	}
	return nil
}

// TraceparentFromContext 从当前 OTel Span 提取 W3C traceparent 供跨进程任务追踪关联。
func TraceparentFromContext(ctx context.Context) string {
	if ctx == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		return ""
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	return carrier.Get("traceparent")
}
