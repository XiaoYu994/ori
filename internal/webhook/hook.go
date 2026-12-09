package webhook

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/tenant"
)

const disableTenantWebhooksSQL = `UPDATE webhooks
SET enabled = FALSE,
    disabled_reason = 'manual',
    disabled_at = now(),
    updated_at = now()
WHERE tenant_id = $1 AND enabled = TRUE`

// TenantDeleteHook 返回在组织解散事务内同步禁用该租户所有活跃 Webhook 订阅的事务钩子。
func TenantDeleteHook() pgtx.TxHook {
	return func(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
		e, ok := ev.(tenant.DeletedEvent)
		if !ok {
			return nil
		}
		if _, err := tx.ExecContext(ctx, disableTenantWebhooksSQL, e.TenantID); err != nil {
			return fmt.Errorf("disable tenant webhooks: %w", err)
		}
		return nil
	}
}

type linkCreatedWebhookData struct {
	LinkID    int64      `json:"link_id"`
	Code      string     `json:"code"`
	URL       string     `json:"url"`
	Title     string     `json:"title,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	TagIDs    []int64    `json:"tag_ids,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

type linkUpdatedWebhookData struct {
	LinkID        int64      `json:"link_id"`
	Code          string     `json:"code"`
	URL           string     `json:"url"`
	Title         string     `json:"title,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	DisabledAt    *time.Time `json:"disabled_at,omitempty"`
	TagIDs        []int64    `json:"tag_ids,omitempty"`
	ChangedFields []string   `json:"changed_fields"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type linkDeletedWebhookData struct {
	LinkID    int64     `json:"link_id"`
	Code      string    `json:"code"`
	URL       string    `json:"url"`
	DeletedAt time.Time `json:"deleted_at"`
}

type linkRestoredWebhookData struct {
	LinkID     int64      `json:"link_id"`
	Code       string     `json:"code"`
	URL        string     `json:"url"`
	Title      string     `json:"title,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	DisabledAt *time.Time `json:"disabled_at,omitempty"`
	TagIDs     []int64    `json:"tag_ids,omitempty"`
	RestoredAt time.Time  `json:"restored_at"`
}

type linkBannedWebhookData struct {
	LinkID    int64          `json:"link_id"`
	Code      string         `json:"code"`
	URL       string         `json:"url"`
	BannedAt  time.Time      `json:"banned_at"`
	BanReason link.BanReason `json:"ban_reason"`
	BanSource link.BanSource `json:"ban_source"`
}

type linkUnbannedWebhookData struct {
	LinkID         int64          `json:"link_id"`
	Code           string         `json:"code"`
	URL            string         `json:"url"`
	ExpiresAt      *time.Time     `json:"expires_at,omitempty"`
	DisabledAt     *time.Time     `json:"disabled_at,omitempty"`
	PreviousReason link.BanReason `json:"previous_reason,omitempty"`
	PreviousSource link.BanSource `json:"previous_source,omitempty"`
	UnbannedAt     time.Time      `json:"unbanned_at"`
}

type fanoutConfig struct {
	excludedExternalIDs []string
}

// FanoutOption 配置 Webhook 事务内事件扇出钩子的可选策略。
type FanoutOption func(*fanoutConfig)

// WithExcludedTenantExternalIDs 排除指定 external_id 的租户（如公开演示组织），避免其示例订阅触发真实出站投递。
func WithExcludedTenantExternalIDs(ids ...string) FanoutOption {
	return func(c *fanoutConfig) {
		for _, id := range ids {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				c.excludedExternalIDs = append(c.excludedExternalIDs, trimmed)
			}
		}
	}
}

// FanoutHook 返回租户 Webhook 事务内事件扇出钩子：覆盖短链 6 类生命周期事件。
func FanoutHook(opts ...FanoutOption) pgtx.TxHook {
	var cfg fanoutConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return func(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
		switch e := ev.(type) {
		case link.CreatedEvent:
			return enqueueWebhookEventTx(ctx, tx, e.Link.TenantID, EventLinkCreated, e.Link.CreatedAt, linkCreatedWebhookData{
				LinkID:    e.Link.ID,
				Code:      e.Link.Code,
				URL:       e.Link.URL,
				Title:     e.Link.Title,
				ExpiresAt: e.Link.ExpiresAt,
				TagIDs:    e.Link.TagIDs,
				CreatedAt: e.Link.CreatedAt,
			}, cfg.excludedExternalIDs)
		case link.UpdatedEvent:
			return enqueueWebhookEventTx(ctx, tx, e.Link.TenantID, EventLinkUpdated, e.UpdatedAt, linkUpdatedWebhookData{
				LinkID:        e.Link.ID,
				Code:          e.Link.Code,
				URL:           e.Link.URL,
				Title:         e.Link.Title,
				ExpiresAt:     e.Link.ExpiresAt,
				DisabledAt:    e.Link.DisabledAt,
				TagIDs:        e.Link.TagIDs,
				ChangedFields: e.ChangedFields,
				UpdatedAt:     e.UpdatedAt,
			}, cfg.excludedExternalIDs)
		case link.DeletedEvent:
			return enqueueWebhookEventTx(ctx, tx, e.TenantID, EventLinkDeleted, e.DeletedAt, linkDeletedWebhookData{
				LinkID:    e.LinkID,
				Code:      e.Code,
				URL:       e.URL,
				DeletedAt: e.DeletedAt,
			}, cfg.excludedExternalIDs)
		case link.RestoredEvent:
			return enqueueWebhookEventTx(ctx, tx, e.Link.TenantID, EventLinkRestored, e.RestoredAt, linkRestoredWebhookData{
				LinkID:     e.Link.ID,
				Code:       e.Link.Code,
				URL:        e.Link.URL,
				Title:      e.Link.Title,
				ExpiresAt:  e.Link.ExpiresAt,
				DisabledAt: e.Link.DisabledAt,
				TagIDs:     e.Link.TagIDs,
				RestoredAt: e.RestoredAt,
			}, cfg.excludedExternalIDs)
		case link.BannedEvent:
			if !e.NewlyBanned || e.Link.Ban == nil {
				return nil
			}
			return enqueueWebhookEventTx(ctx, tx, e.Link.TenantID, EventLinkBanned, e.Link.Ban.At, linkBannedWebhookData{
				LinkID:    e.Link.ID,
				Code:      e.Link.Code,
				URL:       e.Link.URL,
				BannedAt:  e.Link.Ban.At,
				BanReason: e.Link.Ban.Reason,
				BanSource: e.Link.Ban.Source,
			}, cfg.excludedExternalIDs)
		case link.UnbannedEvent:
			if !e.WasBanned {
				return nil
			}
			return enqueueWebhookEventTx(ctx, tx, e.Link.TenantID, EventLinkUnbanned, e.UnbannedAt, linkUnbannedWebhookData{
				LinkID:         e.Link.ID,
				Code:           e.Link.Code,
				URL:            e.Link.URL,
				ExpiresAt:      e.Link.ExpiresAt,
				DisabledAt:     e.Link.DisabledAt,
				PreviousReason: e.PreviousReason,
				PreviousSource: e.PreviousSource,
				UnbannedAt:     e.UnbannedAt,
			}, cfg.excludedExternalIDs)
		default:
			// 批量导入事件（link.BulkCreatedEvent）有意不做逐行 Webhook 扇出，
			// 防止一次导入数千条短链冲击租户回调端点并触发连续失败自动熔断。
			return nil
		}
	}
}
