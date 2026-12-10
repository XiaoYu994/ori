package webhook

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
	"ori/internal/platform/pgdb"
	"ori/internal/tenant"
)

const (
	webhookColumns = `id, tenant_id, url, description, events, secret_prefix, enabled,
       consecutive_failures, disabled_reason, disabled_at, created_by, created_at, updated_at`

	listWebhooksSQL = `SELECT ` + webhookColumns + `
FROM webhooks
WHERE tenant_id = $1
ORDER BY id DESC`

	lockTenantForWebhookCreateSQL = `SELECT id FROM tenants WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`

	lockWebhookActorRoleSQL = `SELECT role FROM memberships WHERE tenant_id = $1 AND user_id = $2 FOR SHARE`

	countWebhooksByTenantSQL = `SELECT count(*) FROM webhooks WHERE tenant_id = $1`

	insertWebhookSQL = `INSERT INTO webhooks (tenant_id, url, description, events, secret_ciphertext, secret_prefix, created_by)
VALUES ($1, $2, $3, $4::text[], $5, $6, $7)
RETURNING ` + webhookColumns

	lockWebhookSQL = `SELECT ` + webhookColumns + `
FROM webhooks
WHERE id = $1 AND tenant_id = $2
FOR UPDATE`

	updateWebhookSQL = `UPDATE webhooks
SET url = $1,
    description = $2,
    events = $3::text[],
    enabled = $4,
    consecutive_failures = $5,
    disabled_reason = $6,
    disabled_at = $7,
    updated_at = now()
WHERE id = $8 AND tenant_id = $9
RETURNING ` + webhookColumns

	deleteWebhookSQL = `DELETE FROM webhooks WHERE id = $1 AND tenant_id = $2`

	rotateWebhookSecretSQL = `UPDATE webhooks
SET secret_ciphertext = $1,
    secret_prefix = $2,
    updated_at = now()
WHERE id = $3 AND tenant_id = $4
RETURNING ` + webhookColumns

	webhookExistsForTenantSQL = `SELECT EXISTS (SELECT 1 FROM webhooks WHERE id = $1 AND tenant_id = $2)`

	insertWebhookTestJobSQL = `INSERT INTO jobs (kind, tenant_id, payload, max_attempts, traceparent)
VALUES ($1, $2, $3::jsonb, 1, $4)
RETURNING id`

	enqueueWebhookEventSQL = `INSERT INTO jobs (kind, tenant_id, payload, max_attempts, traceparent)
SELECT $1,
       w.tenant_id,
       jsonb_build_object(
           'webhook_id', w.id,
           'event_id', $2::text,
           'event', $3::text,
           'occurred_at', $4::timestamptz,
           'data', $5::jsonb
       ),
       $6,
       $7
FROM webhooks w
WHERE w.tenant_id = $8
  AND w.enabled = TRUE
  AND $3::text = ANY(w.events)`

	enqueueWebhookEventExcludingTenantsSQL = `INSERT INTO jobs (kind, tenant_id, payload, max_attempts, traceparent)
SELECT $1,
       w.tenant_id,
       jsonb_build_object(
           'webhook_id', w.id,
           'event_id', $2::text,
           'event', $3::text,
           'occurred_at', $4::timestamptz,
           'data', $5::jsonb
       ),
       $6,
       $7
FROM webhooks w
JOIN tenants t ON t.id = w.tenant_id AND t.deleted_at IS NULL
WHERE w.tenant_id = $8
  AND w.enabled = TRUE
  AND $3::text = ANY(w.events)
  AND NOT (COALESCE(t.external_id, '') = ANY($9::text[]))`

	deliveryColumns = `id, tenant_id, webhook_id, job_id, delivery_id, event, attempt, status,
       http_status, duration_ms, error_message, response_snippet, created_at`

	listWebhookDeliveriesFirstSQL = `SELECT ` + deliveryColumns + `
FROM webhook_deliveries
WHERE tenant_id = $1 AND webhook_id = $2
ORDER BY id DESC
LIMIT $3`

	listWebhookDeliveriesAfterSQL = `SELECT ` + deliveryColumns + `
FROM webhook_deliveries
WHERE tenant_id = $1 AND webhook_id = $2 AND id < $3
ORDER BY id DESC
LIMIT $4`

	getWebhookForDeliverySQL = `SELECT w.id, w.tenant_id, w.url, w.enabled, w.secret_ciphertext
FROM webhooks w
JOIN tenants t ON t.id = w.tenant_id AND t.deleted_at IS NULL
WHERE w.id = $1`

	insertWebhookDeliverySQL = `INSERT INTO webhook_deliveries (
    tenant_id, webhook_id, job_id, delivery_id, event, attempt, status,
    http_status, duration_ms, error_message, response_snippet
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`

	// 条件清零仅在订阅仍处于启用态且 consecutive_failures > 0 时更新，无二级索引，触发 PostgreSQL HOT Update。
	resetWebhookFailuresSQL = `UPDATE webhooks
SET consecutive_failures = 0,
    updated_at = now()
WHERE id = $1 AND tenant_id = $2 AND enabled = TRUE AND consecutive_failures > 0`

	lockWebhookForDeliveryRecordSQL = `SELECT enabled, consecutive_failures
FROM webhooks
WHERE id = $1 AND tenant_id = $2
FOR UPDATE`

	incrementWebhookFailureSQL = `UPDATE webhooks
SET consecutive_failures = $1,
    enabled = $2,
    disabled_reason = $3,
    disabled_at = $4,
    updated_at = now()
WHERE id = $5 AND tenant_id = $6`

	cleanupWebhookDeliveriesSQL = `DELETE FROM webhook_deliveries
WHERE id IN (
    SELECT id
    FROM webhook_deliveries
    WHERE created_at < now() - ($1::bigint * interval '1 microsecond')
    ORDER BY created_at, id
    LIMIT $2
)`

	purgeTenantWebhookDeliveriesBatchSQL = `DELETE FROM webhook_deliveries
WHERE id IN (
    SELECT id FROM webhook_deliveries WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantWebhooksBatchSQL = `DELETE FROM webhooks
WHERE id IN (
    SELECT id FROM webhooks WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`
)

// Store 实现 Webhook 订阅管理、投递目标查询、投递明细落库与清理的 PostgreSQL 仓储。
type Store struct {
	db *sql.DB
}

// NewStore 构造 Webhook PostgreSQL 仓储。
func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

// ListWebhooks 按 id 倒序返回指定组织的全部 Webhook 订阅（不含加密密文）。
func (s *Store) ListWebhooks(ctx context.Context, tenantID int64) ([]Subscription, error) {
	if tenantID <= 0 {
		return nil, ErrTenantNotFound
	}
	var out []Subscription
	err := pgtx.WithTenantReadTx(ctx, s.db, tenantID, func(tx *sql.Tx) error {
		got, err := pgdb.QueryAll(ctx, tx, scanWebhookSubscription, listWebhooksSQL, tenantID)
		if err != nil {
			return fmt.Errorf("list webhooks: %w", err)
		}
		out = got
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

/*
CreateWebhook 在同一事务内锁住租户行校验单租户订阅上限（最多 MaxPerTenant 条），
写入加密后的订阅密钥与 webhook.create 审计日志。
*/
func (s *Store) CreateWebhook(ctx context.Context, p CreateParams) (Subscription, error) {
	if p.TenantID <= 0 {
		return Subscription{}, ErrTenantNotFound
	}
	if len(p.Events) == 0 {
		return Subscription{}, ErrInvalidEvents
	}
	if len(p.SecretCiphertext) == 0 || p.SecretPrefix == "" {
		return Subscription{}, errors.New("create webhook: secret ciphertext and prefix are required")
	}
	if err := ctx.Err(); err != nil {
		return Subscription{}, err
	}
	var explicitUserID int64
	if p.CreatedBy != nil {
		if *p.CreatedBy <= 0 {
			return Subscription{}, errors.New("create webhook: created_by must be positive")
		}
		explicitUserID = *p.CreatedBy
	}
	if _, _, _, err := pgtx.RequireAuditMetaOrUser(ctx, explicitUserID); err != nil {
		return Subscription{}, fmt.Errorf("create webhook: %w", err)
	}

	var sub Subscription
	err := pgtx.WithTenantTx(ctx, s.db, p.TenantID, nil, func(tx *sql.Tx) error {
		// 先锁活跃租户行再锁 memberships 行，与 UpdateOrgName / LeaveOrg / DeleteOrg 保持一致的 tenants -> memberships 偏序，消除 AB-BA 死锁。
		var lockedTenantID int64
		err := tx.QueryRowContext(ctx, lockTenantForWebhookCreateSQL, p.TenantID).Scan(&lockedTenantID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTenantNotFound
		}
		if err != nil {
			return fmt.Errorf("create webhook: lock tenant: %w", err)
		}
		if err := requireWebhookManagerTx(ctx, tx, p.TenantID, p.CreatedBy); err != nil {
			return err
		}

		var count int
		if err := tx.QueryRowContext(ctx, countWebhooksByTenantSQL, p.TenantID).Scan(&count); err != nil {
			return fmt.Errorf("create webhook: count webhooks: %w", err)
		}
		if count >= tenant.DefaultEntitlements().MaxWebhooks {
			return ErrLimitExceeded
		}

		var createdBy sql.NullInt64
		if p.CreatedBy != nil {
			createdBy = sql.NullInt64{Int64: *p.CreatedBy, Valid: true}
		}
		eventStrings := eventsToStrings(p.Events)
		created, err := scanWebhookSubscription(tx.QueryRowContext(ctx, insertWebhookSQL,
			p.TenantID, p.URL, p.Description, eventStrings, p.SecretCiphertext, p.SecretPrefix, createdBy,
		))
		if err != nil {
			return fmt.Errorf("create webhook: insert: %w", err)
		}
		sub = created

		if err := pgtx.InsertAuditLog(ctx, tx, sub.TenantID, explicitUserID, audit.ActionWebhookCreate, audit.TargetWebhook, strconv.FormatInt(sub.ID, 10), map[string]any{
			"url":           sub.URL,
			"events":        eventStrings,
			"secret_prefix": sub.SecretPrefix,
			"description":   sub.Description,
		}); err != nil {
			return fmt.Errorf("create webhook: %w", err)
		}
		return nil
	})
	if err != nil {
		return Subscription{}, err
	}
	return sub, nil
}

// UpdateWebhook 局部更新订阅配置；重新启用时同步清零连续失败计数与停用原因。
func (s *Store) UpdateWebhook(ctx context.Context, p UpdateParams) (Subscription, error) {
	if p.TenantID <= 0 || p.WebhookID <= 0 {
		return Subscription{}, ErrNotFound
	}
	if p.URL == nil && p.Description == nil && p.Events == nil && p.Enabled == nil {
		return Subscription{}, errors.New("update webhook: no fields to update")
	}
	if err := ctx.Err(); err != nil {
		return Subscription{}, err
	}
	if _, _, _, err := pgtx.RequireAuditMeta(ctx); err != nil {
		return Subscription{}, fmt.Errorf("update webhook: %w", err)
	}

	var updated Subscription
	err := pgtx.WithTenantTx(ctx, s.db, p.TenantID, nil, func(tx *sql.Tx) error {
		if err := requireWebhookManagerTx(ctx, tx, p.TenantID, nil); err != nil {
			return err
		}
		cur, err := scanWebhookSubscription(tx.QueryRowContext(ctx, lockWebhookSQL, p.WebhookID, p.TenantID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("update webhook: lock: %w", err)
		}

		nextURL := cur.URL
		nextDesc := cur.Description
		nextEvents := eventsToStrings(cur.Events)
		nextEnabled := cur.Enabled
		nextFailures := cur.ConsecutiveFailures
		nextReason := cur.DisabledReason
		var nextDisabledAt sql.NullTime
		if cur.DisabledAt != nil {
			nextDisabledAt = sql.NullTime{Time: cur.DisabledAt.UTC(), Valid: true}
		}

		changedFields := make([]string, 0, 4)
		auditMeta := map[string]any{}
		if p.URL != nil {
			nextURL = *p.URL
			changedFields = append(changedFields, "url")
			auditMeta["url"] = nextURL
		}
		if p.Description != nil {
			nextDesc = *p.Description
			changedFields = append(changedFields, "description")
			auditMeta["description"] = nextDesc
		}
		if p.Events != nil {
			nextEvents = eventsToStrings(p.Events)
			changedFields = append(changedFields, "events")
			auditMeta["events"] = nextEvents
		}
		if p.Enabled != nil {
			changedFields = append(changedFields, "enabled")
			auditMeta["enabled"] = *p.Enabled
			if *p.Enabled {
				nextEnabled = true
				nextFailures = 0
				nextReason = DisabledReasonNone
				nextDisabledAt = sql.NullTime{}
			} else if cur.Enabled {
				// 仅在由启用切为停用时写成 manual；原本已熔断停用时保留 consecutive_failures 与原时间。
				nextEnabled = false
				nextReason = DisabledReasonManual
				nextDisabledAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
			}
		} else if p.URL != nil && *p.URL != cur.URL && cur.Enabled {
			nextFailures = 0
		}
		auditMeta["fields"] = changedFields

		res, err := scanWebhookSubscription(tx.QueryRowContext(ctx, updateWebhookSQL,
			nextURL, nextDesc, nextEvents,
			nextEnabled, nextFailures, string(nextReason), nextDisabledAt,
			p.WebhookID, p.TenantID,
		))
		if err != nil {
			return fmt.Errorf("update webhook: %w", err)
		}
		updated = res
		if err := pgtx.InsertAuditLog(ctx, tx, p.TenantID, 0, audit.ActionWebhookUpdate, audit.TargetWebhook, strconv.FormatInt(p.WebhookID, 10), auditMeta); err != nil {
			return fmt.Errorf("update webhook: %w", err)
		}
		return nil
	})
	if err != nil {
		return Subscription{}, err
	}
	return updated, nil
}

// DeleteWebhook 按租户删除 Webhook 订阅并写审计日志。
func (s *Store) DeleteWebhook(ctx context.Context, tenantID, webhookID int64) error {
	if tenantID <= 0 || webhookID <= 0 {
		return ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, _, _, err := pgtx.RequireAuditMeta(ctx); err != nil {
		return fmt.Errorf("delete webhook: %w", err)
	}

	return pgtx.WithTenantTx(ctx, s.db, tenantID, nil, func(tx *sql.Tx) error {
		if err := requireWebhookManagerTx(ctx, tx, tenantID, nil); err != nil {
			return err
		}
		cur, err := scanWebhookSubscription(tx.QueryRowContext(ctx, lockWebhookSQL, webhookID, tenantID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("delete webhook: lock: %w", err)
		}
		if _, err := tx.ExecContext(ctx, deleteWebhookSQL, webhookID, tenantID); err != nil {
			return fmt.Errorf("delete webhook: %w", err)
		}
		if err := pgtx.InsertAuditLog(ctx, tx, tenantID, 0, audit.ActionWebhookDelete, audit.TargetWebhook, strconv.FormatInt(webhookID, 10), map[string]any{
			"url": cur.URL,
		}); err != nil {
			return fmt.Errorf("delete webhook: %w", err)
		}
		return nil
	})
}

// RotateWebhookSecret 替换加密签名密钥与前缀，并写入审计日志。
func (s *Store) RotateWebhookSecret(ctx context.Context, tenantID, webhookID int64, ciphertext []byte, prefix string) (Subscription, error) {
	if tenantID <= 0 || webhookID <= 0 {
		return Subscription{}, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return Subscription{}, err
	}
	if _, _, _, err := pgtx.RequireAuditMeta(ctx); err != nil {
		return Subscription{}, fmt.Errorf("rotate webhook secret: %w", err)
	}

	var updated Subscription
	err := pgtx.WithTenantTx(ctx, s.db, tenantID, nil, func(tx *sql.Tx) error {
		if err := requireWebhookManagerTx(ctx, tx, tenantID, nil); err != nil {
			return err
		}
		res, err := scanWebhookSubscription(tx.QueryRowContext(ctx, rotateWebhookSecretSQL, ciphertext, prefix, webhookID, tenantID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("rotate webhook secret: %w", err)
		}
		updated = res
		if err := pgtx.InsertAuditLog(ctx, tx, tenantID, 0, audit.ActionWebhookRotateSecret, audit.TargetWebhook, strconv.FormatInt(webhookID, 10), map[string]any{
			"secret_prefix": updated.SecretPrefix,
		}); err != nil {
			return fmt.Errorf("rotate webhook secret: %w", err)
		}
		return nil
	})
	if err != nil {
		return Subscription{}, err
	}
	return updated, nil
}

// EnqueueWebhookTest 为指定订阅同事务入队一条 max_attempts=1 的 webhook.ping 测试任务并记审计。
func (s *Store) EnqueueWebhookTest(ctx context.Context, tenantID, webhookID int64) (TestEnqueueResult, error) {
	if tenantID <= 0 || webhookID <= 0 {
		return TestEnqueueResult{}, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return TestEnqueueResult{}, err
	}
	if _, _, _, err := pgtx.RequireAuditMeta(ctx); err != nil {
		return TestEnqueueResult{}, fmt.Errorf("enqueue webhook test: %w", err)
	}

	var out TestEnqueueResult
	err := pgtx.WithTenantTx(ctx, s.db, tenantID, nil, func(tx *sql.Tx) error {
		if err := requireWebhookManagerTx(ctx, tx, tenantID, nil); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, webhookExistsForTenantSQL, webhookID, tenantID).Scan(&exists); err != nil {
			return fmt.Errorf("enqueue webhook test: check webhook: %w", err)
		}
		if !exists {
			return ErrNotFound
		}

		eventID, err := newWebhookEventID()
		if err != nil {
			return fmt.Errorf("enqueue webhook test: %w", err)
		}
		dataJSON, err := json.Marshal(struct {
			WebhookID int64 `json:"webhook_id"`
			Ping      bool  `json:"ping"`
		}{
			WebhookID: webhookID,
			Ping:      true,
		})
		if err != nil {
			return fmt.Errorf("enqueue webhook test: marshal data: %w", err)
		}
		payloadJSON, err := json.Marshal(DeliverPayload{
			WebhookID:  webhookID,
			EventID:    eventID,
			Event:      EventPing,
			OccurredAt: time.Now().UTC(),
			Data:       dataJSON,
		})
		if err != nil {
			return fmt.Errorf("enqueue webhook test: marshal payload: %w", err)
		}

		var jobID int64
		if err := tx.QueryRowContext(ctx, insertWebhookTestJobSQL,
			job.KindWebhookDeliver, tenantID, string(payloadJSON), pgtx.TraceparentFromContext(ctx),
		).Scan(&jobID); err != nil {
			return fmt.Errorf("enqueue webhook test: insert job: %w", err)
		}
		deliveryID := FormatDeliveryID(jobID)
		if err := pgtx.InsertAuditLog(ctx, tx, tenantID, 0, audit.ActionWebhookTest, audit.TargetWebhook, strconv.FormatInt(webhookID, 10), map[string]any{
			"job_id":      jobID,
			"delivery_id": deliveryID,
		}); err != nil {
			return fmt.Errorf("enqueue webhook test: %w", err)
		}
		out = TestEnqueueResult{
			JobID:      jobID,
			DeliveryID: deliveryID,
		}
		return nil
	})
	if err != nil {
		return TestEnqueueResult{}, err
	}
	return out, nil
}

func newWebhookEventID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate webhook event id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("evt_%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

/*
enqueueWebhookEventTx 在当前事务内为租户所有启用且订阅该事件的 Webhook 扇出入队投递任务。
单次事件的所有订阅共享同一个 event_id，业务数据由 Go 结构体序列化后传入，避免在 SQL 中多层手拼 JSON。
*/
func enqueueWebhookEventTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	event EventType,
	occurredAt time.Time,
	data any,
	excludedExternalIDs []string,
) error {
	eventID, err := newWebhookEventID()
	if err != nil {
		return err
	}
	dataJSON, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("enqueue webhook %s: marshal data: %w", event, err)
	}
	if len(excludedExternalIDs) > 0 {
		if _, err := tx.ExecContext(ctx, enqueueWebhookEventExcludingTenantsSQL,
			job.KindWebhookDeliver, eventID, string(event), occurredAt.UTC(), string(dataJSON),
			DefaultMaxAttempts, pgtx.TraceparentFromContext(ctx), tenantID, excludedExternalIDs,
		); err != nil {
			return fmt.Errorf("enqueue webhook %s: %w", event, err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, enqueueWebhookEventSQL,
		job.KindWebhookDeliver, eventID, string(event), occurredAt.UTC(), string(dataJSON),
		DefaultMaxAttempts, pgtx.TraceparentFromContext(ctx), tenantID,
	); err != nil {
		return fmt.Errorf("enqueue webhook %s: %w", event, err)
	}
	return nil
}

// ListWebhookDeliveries 按 id 倒序游标分页返回单条订阅的投递尝试记录。
func (s *Store) ListWebhookDeliveries(ctx context.Context, opts DeliveryListOptions) ([]Delivery, error) {
	if opts.TenantID <= 0 || opts.WebhookID <= 0 {
		return nil, ErrNotFound
	}
	if opts.Limit <= 0 {
		return nil, errors.New("list webhook deliveries: limit must be positive")
	}
	if opts.Cursor != nil && opts.Cursor.ID <= 0 {
		return nil, errors.New("list webhook deliveries: cursor id must be positive")
	}

	out := make([]Delivery, 0, opts.Limit)
	err := pgtx.WithTenantReadTx(ctx, s.db, opts.TenantID, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, webhookExistsForTenantSQL, opts.WebhookID, opts.TenantID).Scan(&exists); err != nil {
			return fmt.Errorf("list webhook deliveries: check webhook: %w", err)
		}
		if !exists {
			return ErrNotFound
		}

		var (
			got []Delivery
			err error
		)
		if opts.Cursor == nil {
			got, err = pgdb.QueryAll(ctx, tx, scanWebhookDelivery, listWebhookDeliveriesFirstSQL, opts.TenantID, opts.WebhookID, opts.Limit)
		} else {
			got, err = pgdb.QueryAll(ctx, tx, scanWebhookDelivery, listWebhookDeliveriesAfterSQL, opts.TenantID, opts.WebhookID, opts.Cursor.ID, opts.Limit)
		}
		if err != nil {
			return fmt.Errorf("list webhook deliveries: %w", err)
		}
		out = got
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetWebhookForDelivery 在 worker 投递前加载订阅当前 URL、启用状态与密文密钥。
func (s *Store) GetWebhookForDelivery(ctx context.Context, webhookID int64) (DeliveryTarget, error) {
	if webhookID <= 0 {
		return DeliveryTarget{}, ErrNotFound
	}
	var target DeliveryTarget
	err := s.db.QueryRowContext(ctx, getWebhookForDeliverySQL, webhookID).Scan(
		&target.ID, &target.TenantID, &target.URL, &target.Enabled, &target.SecretCiphertext,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return DeliveryTarget{}, ErrNotFound
	}
	if err != nil {
		return DeliveryTarget{}, fmt.Errorf("get webhook for delivery: %w", err)
	}
	return target, nil
}

/*
RecordWebhookDelivery 持久化单次投递尝试记录；
对非 webhook.ping 业务事件，成功时条件清零连续失败计数，终态失败时累计并在达到阈值时同事务自动停用并写系统审计日志。
*/
func (s *Store) RecordWebhookDelivery(ctx context.Context, p RecordDeliveryParams) (bool, error) {
	if p.TenantID <= 0 || p.WebhookID <= 0 || p.JobID <= 0 {
		return false, errors.New("record webhook delivery: invalid ids")
	}
	if p.TerminalFailure && !p.IsPing && p.MaxConsecutiveFailures > 0 {
		if _, _, _, err := pgtx.RequireAuditMeta(ctx); err != nil {
			return false, fmt.Errorf("record webhook delivery: %w", err)
		}
	}

	autoDisabled := false
	err := pgtx.WithTenantTx(ctx, s.db, p.TenantID, nil, func(tx *sql.Tx) error {
		var httpStatus sql.NullInt64
		if p.HTTPStatus != nil {
			httpStatus = sql.NullInt64{Int64: int64(*p.HTTPStatus), Valid: true}
		}
		if _, err := tx.ExecContext(ctx, insertWebhookDeliverySQL,
			p.TenantID, p.WebhookID, p.JobID, p.DeliveryID, string(p.Event),
			p.Attempt, string(p.Status), httpStatus, p.DurationMs, p.ErrorMessage, p.ResponseSnippet,
		); err != nil {
			return fmt.Errorf("record webhook delivery: insert log: %w", err)
		}

		switch {
		case p.IsPing:
			// webhook.ping 不修改熔断计数器，也不触发自动停用。
		case p.Status == StatusSuccess:
			if _, err := tx.ExecContext(ctx, resetWebhookFailuresSQL, p.WebhookID, p.TenantID); err != nil {
				return fmt.Errorf("record webhook delivery: reset failures: %w", err)
			}
		case p.TerminalFailure:
			var (
				wasEnabled   bool
				prevFailures int
			)
			err := tx.QueryRowContext(ctx, lockWebhookForDeliveryRecordSQL, p.WebhookID, p.TenantID).Scan(&wasEnabled, &prevFailures)
			if err == nil && wasEnabled {
				nextFailures := prevFailures + 1
				nextEnabled := true
				var nextReason DisabledReason
				var nextDisabledAt sql.NullTime
				if p.MaxConsecutiveFailures > 0 && nextFailures >= p.MaxConsecutiveFailures {
					autoDisabled = true
					nextEnabled = false
					nextReason = DisabledReasonConsecutiveFailures
					nextDisabledAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
				}
				if _, err := tx.ExecContext(ctx, incrementWebhookFailureSQL,
					nextFailures, nextEnabled, string(nextReason), nextDisabledAt, p.WebhookID, p.TenantID,
				); err != nil {
					return fmt.Errorf("record webhook delivery: update failure count: %w", err)
				}
				if autoDisabled {
					if err := pgtx.InsertAuditLog(ctx, tx, p.TenantID, 0, audit.ActionWebhookAutoDisable, audit.TargetWebhook, strconv.FormatInt(p.WebhookID, 10), map[string]any{
						"consecutive_failures": nextFailures,
						"disabled_reason":      string(DisabledReasonConsecutiveFailures),
						"delivery_id":          p.DeliveryID,
					}); err != nil {
						return fmt.Errorf("record webhook delivery: audit auto disable: %w", err)
					}
				}
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("record webhook delivery: lock webhook: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return autoDisabled, nil
}

// CleanupWebhookDeliveries 分批删除早于 retention 的历史投递明细，控制表膨胀。
func (s *Store) CleanupWebhookDeliveries(ctx context.Context, retention time.Duration, limit int) (int64, error) {
	return pgdb.ExecRetentionCleanup(ctx, s.db, "cleanup webhook deliveries", cleanupWebhookDeliveriesSQL, retention, limit)
}

// requireWebhookManagerTx 对由浏览器用户发起的 Webhook 写事务复核实时组织成员身份与管理权限。
func requireWebhookManagerTx(ctx context.Context, tx *sql.Tx, tenantID int64, explicitUserID *int64) error {
	meta, ok := audit.MetaFrom(ctx)
	var actorUserID int64
	switch {
	case ok && meta.ActorKind == audit.ActorUser && meta.ActorID != nil:
		actorUserID = *meta.ActorID
		if explicitUserID != nil && *explicitUserID != actorUserID {
			return identity.ErrForbidden
		}
	case ok && (meta.ActorKind == audit.ActorOperator || meta.ActorKind == audit.ActorSystem):
		return nil
	case explicitUserID != nil && *explicitUserID > 0:
		actorUserID = *explicitUserID
	default:
		return identity.ErrForbidden
	}

	var roleStr string
	err := tx.QueryRowContext(ctx, lockWebhookActorRoleSQL, tenantID, actorUserID).Scan(&roleStr)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.ErrOrgNotFound
	}
	if err != nil {
		return fmt.Errorf("check webhook actor role: %w", err)
	}
	if !identity.RoleCan(identity.Role(roleStr), identity.PermWebhooksWrite) {
		return identity.ErrForbidden
	}
	return nil
}

// PurgeTenantBatch 按子表到父表顺序分批物理删除已解散租户的 Webhook 投递记录与订阅配置。
// 调用方须先通过 identitypg.EnsureTenantSoftDeleted 校验目标组织已软删。
func (s *Store) PurgeTenantBatch(ctx context.Context, tenantID int64, limit int) (int64, error) {
	return pgtx.PurgeTenantBatchSQL(ctx, s.db, "purge webhook tenant batch", []string{
		purgeTenantWebhookDeliveriesBatchSQL,
		purgeTenantWebhooksBatchSQL,
	}, tenantID, limit)
}

func scanWebhookSubscription(scanner pgdb.RowScanner) (Subscription, error) {
	var (
		sub        Subscription
		eventsRaw  []string
		reasonStr  string
		disabledAt sql.NullTime
		createdBy  sql.NullInt64
	)
	if err := scanner.Scan(
		&sub.ID, &sub.TenantID, &sub.URL, &sub.Description, &eventsRaw,
		&sub.SecretPrefix, &sub.Enabled, &sub.ConsecutiveFailures, &reasonStr,
		&disabledAt, &createdBy, &sub.CreatedAt, &sub.UpdatedAt,
	); err != nil {
		return Subscription{}, err
	}
	sub.Events = make([]EventType, len(eventsRaw))
	for i, ev := range eventsRaw {
		sub.Events[i] = EventType(ev)
	}
	sub.DisabledReason = DisabledReason(reasonStr)
	sub.DisabledAt = pgdb.NullTimeUTC(disabledAt)
	if createdBy.Valid {
		v := createdBy.Int64
		sub.CreatedBy = &v
	}
	sub.CreatedAt = sub.CreatedAt.UTC()
	sub.UpdatedAt = sub.UpdatedAt.UTC()
	return sub, nil
}

func scanWebhookDelivery(scanner pgdb.RowScanner) (Delivery, error) {
	var (
		d          Delivery
		eventStr   string
		statusStr  string
		httpStatus sql.NullInt64
	)
	if err := scanner.Scan(
		&d.ID, &d.TenantID, &d.WebhookID, &d.JobID, &d.DeliveryID,
		&eventStr, &d.Attempt, &statusStr, &httpStatus, &d.DurationMs,
		&d.ErrorMessage, &d.ResponseSnippet, &d.CreatedAt,
	); err != nil {
		return Delivery{}, err
	}
	d.Event = EventType(eventStr)
	d.Status = DeliveryStatus(statusStr)
	if httpStatus.Valid {
		code := int(httpStatus.Int64)
		d.HTTPStatus = &code
	}
	d.CreatedAt = d.CreatedAt.UTC()
	return d, nil
}

func eventsToStrings(events []EventType) []string {
	out := make([]string, len(events))
	for i, ev := range events {
		out[i] = string(ev)
	}
	return out
}
