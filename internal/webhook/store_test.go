package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
	"ori/internal/platform/pgdb"
	"ori/internal/tenant"
)

func testAuditCtx(ctx context.Context) context.Context {
	return audit.WithMeta(ctx, audit.SystemMeta("test"))
}

func newTestWebhookStore(t testing.TB) (*Store, int64) {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse TEST_DATABASE_URL: %v", err)
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if !strings.HasSuffix(dbName, "_test") {
		t.Fatalf("refusing to truncate non-test database %q: name must end with _test", dbName)
	}

	ctx := testAuditCtx(context.Background())
	db, err := pgdb.Open(ctx, dsn, pgdb.DefaultPoolConfig())
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	release, err := pgdb.HoldTestDBLock(ctx, db)
	if err != nil {
		t.Fatalf("lock test database: %v", err)
	}
	t.Cleanup(release)

	if _, err := db.ExecContext(ctx, `TRUNCATE domains, links, tags, link_tags, api_keys, tenants,
    link_clicks_daily, link_clicks_hourly, link_dimension_daily, link_visitors_daily, tenant_dimension_daily,
    users, user_identities, memberships, sessions, invitations, jobs, audit_logs,
    webhooks, webhook_deliveries, otp_challenges, idempotency_keys RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	var tenantID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO tenants (name) VALUES ('test') RETURNING id`).Scan(&tenantID); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	return NewStore(db), tenantID
}

func testWebhookCipher(t testing.TB) *SecretCipher {
	t.Helper()
	key, err := ParseMasterKeyHex(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("ParseMasterKeyHex: %v", err)
	}
	c, err := NewSecretCipher(key)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	return c
}

func seedTestWebhook(t testing.TB, store *Store, tenantID int64, rawURL string, events ...EventType) Subscription {
	t.Helper()
	ctx := testAuditCtx(context.Background())
	c := testWebhookCipher(t)
	plain, prefix, err := GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret: %v", err)
	}
	ct, err := c.Encrypt(tenantID, plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	sub, err := store.CreateWebhook(ctx, CreateParams{
		TenantID:         tenantID,
		URL:              rawURL,
		Description:      "test hook",
		Events:           events,
		SecretCiphertext: ct,
		SecretPrefix:     prefix,
	})
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	return sub
}

func explainWebhookQuery(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatalf("explain query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var sb strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan explain line: %v", err)
		}
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate explain rows: %v", err)
	}
	return sb.String()
}

func TestWebhookCRUDRotationCapAndAudit(t *testing.T) {
	store, tenantID := newTestWebhookStore(t)
	ctx := testAuditCtx(context.Background())
	c := testWebhookCipher(t)

	// 1. 并发创建超过上限（tenant.DefaultMaxWebhooks = 5）时严格只允许 5 条成功。
	const workers = tenant.DefaultMaxWebhooks + 3
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			plain, prefix, err := GenerateSecret()
			if err != nil {
				errs[i] = err
				return
			}
			ct, err := c.Encrypt(tenantID, plain)
			if err != nil {
				errs[i] = err
				return
			}
			_, errs[i] = store.CreateWebhook(ctx, CreateParams{
				TenantID:         tenantID,
				URL:              fmt.Sprintf("https://hooks.example.com/%d", i),
				Events:           []EventType{EventLinkCreated},
				SecretCiphertext: ct,
				SecretPrefix:     prefix,
			})
		})
	}
	wg.Wait()

	var okCount, limitCount int
	for _, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrLimitExceeded):
			limitCount++
		default:
			t.Fatalf("unexpected CreateWebhook error: %v", err)
		}
	}
	if okCount != tenant.DefaultMaxWebhooks || limitCount != workers-tenant.DefaultMaxWebhooks {
		t.Fatalf("concurrent create ok=%d limit=%d, want (%d, %d)", okCount, limitCount, tenant.DefaultMaxWebhooks, workers-tenant.DefaultMaxWebhooks)
	}

	subs, err := store.ListWebhooks(ctx, tenantID)
	if err != nil || len(subs) != tenant.DefaultMaxWebhooks {
		t.Fatalf("ListWebhooks = (%d, %v), want %d", len(subs), err, tenant.DefaultMaxWebhooks)
	}
	target := subs[0]

	// 2. 更新、手动停用与重新启用（应清零失败计数）、密钥轮换、测试 ping 与删除。
	disabled := false
	newURL := "https://hooks.example.com/updated"
	upd, err := store.UpdateWebhook(ctx, UpdateParams{
		TenantID:  tenantID,
		WebhookID: target.ID,
		URL:       &newURL,
		Enabled:   &disabled,
	})
	if err != nil {
		t.Fatalf("UpdateWebhook disable: %v", err)
	}
	if upd.Enabled || upd.DisabledReason != DisabledReasonManual || upd.URL != newURL {
		t.Fatalf("updated disabled = %+v", upd)
	}

	newPlain, newPrefix, _ := GenerateSecret()
	newCT, _ := c.Encrypt(tenantID, newPlain)
	rot, err := store.RotateWebhookSecret(ctx, tenantID, target.ID, newCT, newPrefix)
	if err != nil || rot.SecretPrefix != newPrefix {
		t.Fatalf("RotateWebhookSecret = (%+v, %v)", rot, err)
	}

	pingRes, err := store.EnqueueWebhookTest(ctx, tenantID, target.ID)
	if err != nil || pingRes.JobID <= 0 || !strings.HasPrefix(pingRes.DeliveryID, "dlv_") {
		t.Fatalf("EnqueueWebhookTest = (%+v, %v)", pingRes, err)
	}

	// 跨租户不可见与删除。
	otherTenant := tenantID + 999
	if err := store.DeleteWebhook(ctx, otherTenant, target.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant DeleteWebhook = %v, want ErrNotFound", err)
	}
	if err := store.DeleteWebhook(ctx, tenantID, target.ID); err != nil {
		t.Fatalf("DeleteWebhook: %v", err)
	}
	if _, err := store.GetWebhookForDelivery(ctx, target.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetWebhookForDelivery after delete = %v, want ErrNotFound", err)
	}

	// 校验相关审计动作完整落盘。
	rows, err := store.db.QueryContext(ctx, `SELECT DISTINCT action FROM audit_logs WHERE tenant_id = $1`, tenantID)
	if err != nil {
		t.Fatalf("query audit actions: %v", err)
	}
	defer func() { _ = rows.Close() }()
	seenActions := map[audit.Action]bool{}
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			t.Fatalf("scan audit action: %v", err)
		}
		seenActions[audit.Action(action)] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit actions: %v", err)
	}
	for _, want := range []audit.Action{
		audit.ActionWebhookCreate,
		audit.ActionWebhookUpdate,
		audit.ActionWebhookRotateSecret,
		audit.ActionWebhookTest,
		audit.ActionWebhookDelete,
	} {
		if !seenActions[want] {
			t.Errorf("missing audit action %s", want)
		}
	}
}

func TestFanoutHookDispatchesLinkLifecycleEvents(t *testing.T) {
	store, tenantID := newTestWebhookStore(t)
	ctx := testAuditCtx(context.Background())

	subAll := seedTestWebhook(t, store, tenantID, "https://hooks.example.com/all", AllSubscribableEvents()...)
	subBanOnly := seedTestWebhook(t, store, tenantID, "https://hooks.example.com/ban", EventLinkBanned)
	hook := FanoutHook()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	sampleLink := link.Link{
		ID:        11,
		Code:      "AbCd1234",
		URL:       "https://example.com/hooked",
		Title:     "Hooked",
		CreatedAt: now,
		TenantID:  tenantID,
		TagIDs:    []int64{3, 7},
		Ban: &link.Ban{
			At:     now.Add(time.Minute),
			Reason: link.BanReasonPhishing,
			Source: link.BanSourceRisk,
		},
	}

	if err := pgtx.WithTenantTx(ctx, store.db, tenantID, nil, func(tx *sql.Tx) error {
		return pgtx.DispatchHooks(ctx, tx, []pgtx.TxHook{hook},
			link.CreatedEvent{Link: sampleLink},
		)
	}); err != nil {
		t.Fatalf("dispatch CreatedEvent: %v", err)
	}
	if err := pgtx.WithTenantTx(ctx, store.db, tenantID, nil, func(tx *sql.Tx) error {
		return pgtx.DispatchHooks(ctx, tx, []pgtx.TxHook{hook},
			link.BannedEvent{Link: sampleLink, NewlyBanned: true},
		)
	}); err != nil {
		t.Fatalf("dispatch BannedEvent(newly=true): %v", err)
	}
	// 幂等重跑 NewlyBanned=false 与 WasBanned=false 绝不扇出重复任务。
	if err := pgtx.WithTenantTx(ctx, store.db, tenantID, nil, func(tx *sql.Tx) error {
		if err := hook(ctx, tx, link.BannedEvent{Link: sampleLink, NewlyBanned: false}); err != nil {
			return err
		}
		if err := hook(ctx, tx, link.UnbannedEvent{Link: sampleLink, WasBanned: false, UnbannedAt: now}); err != nil {
			return err
		}
		if err := hook(ctx, tx, link.UpdatedEvent{Link: sampleLink, URLChanged: false, ChangedFields: []string{"title"}, UpdatedAt: now}); err != nil {
			return err
		}
		if err := hook(ctx, tx, link.DeletedEvent{TenantID: tenantID, LinkID: sampleLink.ID, Code: sampleLink.Code, URL: sampleLink.URL, DeletedAt: now}); err != nil {
			return err
		}
		if err := hook(ctx, tx, link.RestoredEvent{Link: sampleLink, RestoredAt: now}); err != nil {
			return err
		}
		return hook(ctx, tx, link.UnbannedEvent{Link: sampleLink, WasBanned: true, PreviousReason: link.BanReasonPhishing, PreviousSource: link.BanSourceRisk, UnbannedAt: now})
	}); err != nil {
		t.Fatalf("dispatch remaining link events: %v", err)
	}

	rows, err := store.db.QueryContext(ctx, `SELECT payload FROM jobs WHERE kind = $1 ORDER BY id`, job.KindWebhookDeliver)
	if err != nil {
		t.Fatalf("query jobs: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var payloads []DeliverPayload
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan job payload: %v", err)
		}
		var p DeliverPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		payloads = append(payloads, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate job payloads: %v", err)
	}
	if len(payloads) != 7 {
		t.Fatalf("webhook.deliver jobs = %d, want 7 (1 created + 2 banned + 1 updated + 1 deleted + 1 restored + 1 unbanned)", len(payloads))
	}
	for _, p := range payloads {
		if p.Event == EventLinkCreated || p.Event == EventLinkUpdated || p.Event == EventLinkRestored {
			var parsed struct {
				TagIDs []int64 `json:"tag_ids"`
			}
			if err := json.Unmarshal(p.Data, &parsed); err != nil || len(parsed.TagIDs) != 2 || parsed.TagIDs[0] != 3 || parsed.TagIDs[1] != 7 {
				t.Fatalf("event %s data = %s, want tag_ids=[3,7]", p.Event, string(p.Data))
			}
		}
	}
	if payloads[1].Event != EventLinkBanned || payloads[2].Event != EventLinkBanned ||
		payloads[1].EventID != payloads[2].EventID || payloads[1].WebhookID == payloads[2].WebhookID {
		t.Fatalf("ban fanout payloads = %+v, want shared event_id across subAll(%d) and subBanOnly(%d)", payloads[1:3], subAll.ID, subBanOnly.ID)
	}
}

func TestFanoutHookSkipsExcludedTenantExternalIDs(t *testing.T) {
	store, tenantID := newTestWebhookStore(t)
	ctx := testAuditCtx(context.Background())

	var demoTenantID int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO tenants (name, external_id) VALUES ('demo-org', 'demo:team') RETURNING id`).Scan(&demoTenantID); err != nil {
		t.Fatalf("insert demo tenant: %v", err)
	}
	seedTestWebhook(t, store, tenantID, "https://hooks.example.com/prod", EventLinkCreated)
	seedTestWebhook(t, store, demoTenantID, "https://hooks.example.com/demo", EventLinkCreated)

	hook := FanoutHook(WithExcludedTenantExternalIDs("demo:team"))
	now := time.Now().UTC()

	// 演示组织短链事件绝不入队 webhook.deliver，避免向 showcase 示例域名发起真实出站投递。
	if err := pgtx.WithTenantTx(ctx, store.db, demoTenantID, nil, func(tx *sql.Tx) error {
		return hook(ctx, tx, link.CreatedEvent{Link: link.Link{ID: 1, TenantID: demoTenantID, Code: "Demo1234", URL: "https://go.dev/", CreatedAt: now}})
	}); err != nil {
		t.Fatalf("dispatch demo CreatedEvent: %v", err)
	}
	var demoJobs int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE kind = $1 AND tenant_id = $2`, job.KindWebhookDeliver, demoTenantID).Scan(&demoJobs); err != nil {
		t.Fatalf("count demo jobs: %v", err)
	}
	if demoJobs != 0 {
		t.Fatalf("demo webhook jobs = %d, want 0", demoJobs)
	}

	// 普通组织仍正常扇出。
	if err := pgtx.WithTenantTx(ctx, store.db, tenantID, nil, func(tx *sql.Tx) error {
		return hook(ctx, tx, link.CreatedEvent{Link: link.Link{ID: 2, TenantID: tenantID, Code: "Prod1234", URL: "https://example.com/", CreatedAt: now}})
	}); err != nil {
		t.Fatalf("dispatch prod CreatedEvent: %v", err)
	}
	var prodJobs int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE kind = $1 AND tenant_id = $2`, job.KindWebhookDeliver, tenantID).Scan(&prodJobs); err != nil {
		t.Fatalf("count prod jobs: %v", err)
	}
	if prodJobs != 1 {
		t.Fatalf("prod webhook jobs = %d, want 1", prodJobs)
	}
}

func TestRecordWebhookDeliveryCircuitBreakerAndCleanup(t *testing.T) {
	store, tenantID := newTestWebhookStore(t)
	ctx := testAuditCtx(context.Background())

	sub := seedTestWebhook(t, store, tenantID, "https://hooks.example.com/cb", EventLinkCreated)
	code500 := 500
	code200 := 200

	// 2 次非 ping 终态失败（阈值 2）后应自动停用并写系统审计日志；ping 不受影响。
	if disabled, err := store.RecordWebhookDelivery(ctx, RecordDeliveryParams{
		TenantID:               tenantID,
		WebhookID:              sub.ID,
		JobID:                  101,
		DeliveryID:             "dlv_101",
		Event:                  EventPing,
		Attempt:                1,
		Status:                 StatusFailed,
		HTTPStatus:             &code500,
		DurationMs:             15,
		ErrorMessage:           "http 500",
		TerminalFailure:        true,
		IsPing:                 true,
		MaxConsecutiveFailures: 2,
	}); err != nil || disabled {
		t.Fatalf("ping failure = (%v, %v), want (false, nil)", disabled, err)
	}

	disabled1, err := store.RecordWebhookDelivery(ctx, RecordDeliveryParams{
		TenantID:               tenantID,
		WebhookID:              sub.ID,
		JobID:                  102,
		DeliveryID:             "dlv_102",
		Event:                  EventLinkCreated,
		Attempt:                6,
		Status:                 StatusFailed,
		HTTPStatus:             &code500,
		DurationMs:             20,
		ErrorMessage:           "http 500",
		TerminalFailure:        true,
		MaxConsecutiveFailures: 2,
	})
	if err != nil || disabled1 {
		t.Fatalf("1st terminal failure = (%v, %v), want (false, nil)", disabled1, err)
	}

	// 仅改备注保留连续失败计数；修改启用中订阅的 URL 时清零连续失败计数。
	descOnly := "keep failures on desc update"
	keptFail, err := store.UpdateWebhook(ctx, UpdateParams{TenantID: tenantID, WebhookID: sub.ID, Description: &descOnly})
	if err != nil || keptFail.ConsecutiveFailures != 1 {
		t.Fatalf("UpdateWebhook desc only = (%+v, %v), want consecutive_failures=1", keptFail, err)
	}
	fixedURL := "https://hooks.example.com/fixed"
	urlReset, err := store.UpdateWebhook(ctx, UpdateParams{TenantID: tenantID, WebhookID: sub.ID, URL: &fixedURL})
	if err != nil || urlReset.ConsecutiveFailures != 0 || urlReset.URL != fixedURL {
		t.Fatalf("UpdateWebhook url change = (%+v, %v), want consecutive_failures=0", urlReset, err)
	}
	if _, err := store.RecordWebhookDelivery(ctx, RecordDeliveryParams{
		TenantID:               tenantID,
		WebhookID:              sub.ID,
		JobID:                  1020,
		DeliveryID:             "dlv_1020",
		Event:                  EventLinkCreated,
		Attempt:                6,
		Status:                 StatusFailed,
		HTTPStatus:             &code500,
		DurationMs:             20,
		ErrorMessage:           "http 500",
		TerminalFailure:        true,
		MaxConsecutiveFailures: 2,
	}); err != nil {
		t.Fatalf("re-seed 1st terminal failure: %v", err)
	}

	disabled2, err := store.RecordWebhookDelivery(ctx, RecordDeliveryParams{
		TenantID:               tenantID,
		WebhookID:              sub.ID,
		JobID:                  103,
		DeliveryID:             "dlv_103",
		Event:                  EventLinkCreated,
		Attempt:                6,
		Status:                 StatusFailed,
		HTTPStatus:             &code500,
		DurationMs:             25,
		ErrorMessage:           "http 500",
		TerminalFailure:        true,
		MaxConsecutiveFailures: 2,
	})
	if err != nil || !disabled2 {
		t.Fatalf("2nd terminal failure = (%v, %v), want (true, nil)", disabled2, err)
	}

	subs, err := store.ListWebhooks(ctx, tenantID)
	if err != nil || len(subs) != 1 || subs[0].Enabled || subs[0].DisabledReason != DisabledReasonConsecutiveFailures || subs[0].ConsecutiveFailures != 2 {
		t.Fatalf("sub after auto-disable = %+v, err=%v", subs, err)
	}
	autoDisabledAt := subs[0].DisabledAt

	// 对已自动熔断的订阅幂等更新 enabled=false 不得篡改 consecutive_failures / disabled_reason / disabled_at。
	keepDisabled := false
	updatedDesc := "keep circuit breaker reason"
	kept, err := store.UpdateWebhook(ctx, UpdateParams{
		TenantID:    tenantID,
		WebhookID:   sub.ID,
		Description: &updatedDesc,
		Enabled:     &keepDisabled,
	})
	if err != nil || kept.Enabled || kept.DisabledReason != DisabledReasonConsecutiveFailures || kept.ConsecutiveFailures != 2 || kept.DisabledAt == nil || autoDisabledAt == nil || !kept.DisabledAt.Equal(*autoDisabledAt) {
		t.Fatalf("idempotent disabled UpdateWebhook = (%+v, %v), want preserved consecutive_failures & disabled_at", kept, err)
	}

	// 已停用期间晚到的在途终态失败只落投递记录，不再推进 consecutive_failures。
	if lateDisabled, err := store.RecordWebhookDelivery(ctx, RecordDeliveryParams{
		TenantID:               tenantID,
		WebhookID:              sub.ID,
		JobID:                  105,
		DeliveryID:             "dlv_105",
		Event:                  EventLinkCreated,
		Attempt:                6,
		Status:                 StatusFailed,
		HTTPStatus:             &code500,
		DurationMs:             20,
		ErrorMessage:           "http 500",
		TerminalFailure:        true,
		MaxConsecutiveFailures: 2,
	}); err != nil || lateDisabled {
		t.Fatalf("late terminal failure on disabled webhook = (%v, %v), want (false, nil)", lateDisabled, err)
	}
	subsAfterLate, err := store.ListWebhooks(ctx, tenantID)
	if err != nil || len(subsAfterLate) != 1 || subsAfterLate[0].ConsecutiveFailures != 2 || subsAfterLate[0].DisabledReason != DisabledReasonConsecutiveFailures {
		t.Fatalf("subs after late failure = %+v, err=%v", subsAfterLate, err)
	}

	// 重新启用后成功投递，确保计数归零；同时验证游标分页与保留期批删。
	reEnable := true
	reEnabled, err := store.UpdateWebhook(ctx, UpdateParams{TenantID: tenantID, WebhookID: sub.ID, Enabled: &reEnable})
	if err != nil || !reEnabled.Enabled || reEnabled.ConsecutiveFailures != 0 || reEnabled.DisabledReason != DisabledReasonNone {
		t.Fatalf("reEnabled = (%+v, %v)", reEnabled, err)
	}

	if _, err := store.RecordWebhookDelivery(ctx, RecordDeliveryParams{
		TenantID:   tenantID,
		WebhookID:  sub.ID,
		JobID:      104,
		DeliveryID: "dlv_104",
		Event:      EventLinkCreated,
		Attempt:    1,
		Status:     StatusSuccess,
		HTTPStatus: &code200,
		DurationMs: 12,
	}); err != nil {
		t.Fatalf("record success: %v", err)
	}

	page1, err := store.ListWebhookDeliveries(ctx, DeliveryListOptions{TenantID: tenantID, WebhookID: sub.ID, Limit: 2})
	if err != nil || len(page1) != 2 || page1[0].DeliveryID != "dlv_104" || page1[1].DeliveryID != "dlv_105" {
		t.Fatalf("page1 = (%+v, %v)", page1, err)
	}
	page2, err := store.ListWebhookDeliveries(ctx, DeliveryListOptions{
		TenantID:  tenantID,
		WebhookID: sub.ID,
		Limit:     10,
		Cursor:    &DeliveryListCursor{ID: page1[1].ID},
	})
	if err != nil || len(page2) != 4 || page2[0].DeliveryID != "dlv_103" || page2[1].DeliveryID != "dlv_1020" || page2[2].DeliveryID != "dlv_102" || page2[3].DeliveryID != "dlv_101" {
		t.Fatalf("page2 = (%+v, %v), want 4 remaining items (dlv_103, dlv_1020, dlv_102, dlv_101)", page2, err)
	}

	if _, err := store.db.ExecContext(ctx, `UPDATE webhook_deliveries SET created_at = now() - interval '10 days' WHERE delivery_id IN ('dlv_101', 'dlv_102')`); err != nil {
		t.Fatalf("backdate deliveries: %v", err)
	}
	cleaned, err := store.CleanupWebhookDeliveries(ctx, 7*24*time.Hour, 100)
	if err != nil || cleaned != 2 {
		t.Fatalf("CleanupWebhookDeliveries = (%d, %v), want 2", cleaned, err)
	}
}

func TestWebhookExplainPlansOnSyntheticData(t *testing.T) {
	store, tenantID := newTestWebhookStore(t)
	ctx := testAuditCtx(context.Background())
	t.Cleanup(func() {
		_, _ = store.db.ExecContext(context.Background(), `TRUNCATE webhooks, webhook_deliveries RESTART IDENTITY`)
	})

	if _, err := store.db.ExecContext(ctx, `
INSERT INTO webhooks (tenant_id, url, events, secret_ciphertext, secret_prefix, enabled, disabled_reason, disabled_at)
SELECT (g % 200) + 1,
       'https://hooks.example.com/' || g,
       ARRAY['link.created', 'link.updated'],
       decode(repeat('ab', 40), 'hex'),
       'whsec_aabbcc',
       (g % 2 = 0),
       CASE WHEN g % 2 = 0 THEN '' ELSE 'manual' END,
       CASE WHEN g % 2 = 0 THEN NULL ELSE now() END
FROM generate_series(1, 1000) AS g;

INSERT INTO webhook_deliveries (tenant_id, webhook_id, job_id, delivery_id, event, attempt, status, duration_ms, created_at)
SELECT (g % 200) + 1,
       (g % 500) + 1,
       g,
       'dlv_' || g,
       'link.created',
       1,
       'success',
       15,
       now() - ((g % 30) * interval '1 day')
FROM generate_series(1, 30000) AS g;

ANALYZE webhooks;
ANALYZE webhook_deliveries;
`); err != nil {
		t.Fatalf("seed synthetic webhook data: %v", err)
	}

	fanoutPlan := explainWebhookQuery(t, ctx, store.db, `EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)
SELECT id
FROM webhooks
WHERE tenant_id = $1
  AND enabled = TRUE
  AND 'link.created' = ANY(events)`, tenantID+1)
	if !strings.Contains(fanoutPlan, "idx_webhooks_tenant_enabled") || strings.Contains(fanoutPlan, "Seq Scan on webhooks") {
		t.Errorf("fanout query missed idx_webhooks_tenant_enabled:\n%s", fanoutPlan)
	}

	listDeliveriesPlan := explainWebhookQuery(t, ctx, store.db, "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\n"+listWebhookDeliveriesFirstSQL, 7, 7, 20)
	if !strings.Contains(listDeliveriesPlan, "idx_webhook_deliveries_tenant_webhook_id") || strings.Contains(listDeliveriesPlan, "Seq Scan on webhook_deliveries") {
		t.Errorf("listWebhookDeliveriesFirstSQL missed idx_webhook_deliveries_tenant_webhook_id:\n%s", listDeliveriesPlan)
	}

	cleanupPlan := explainWebhookQuery(t, ctx, store.db, "EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT)\n"+cleanupWebhookDeliveriesSQL, (7 * 24 * time.Hour).Microseconds(), 50)
	if !strings.Contains(cleanupPlan, "idx_webhook_deliveries_created_at_id") || strings.Contains(cleanupPlan, "Seq Scan on webhook_deliveries") {
		t.Errorf("cleanupWebhookDeliveriesSQL missed idx_webhook_deliveries_created_at_id:\n%s", cleanupPlan)
	}
}

func TestWebhookWriteLiveActorMembershipCheck(t *testing.T) {
	store, tenantID := newTestWebhookStore(t)
	ctx := context.Background()

	var adminID, memberID, outsiderID int64
	if err := store.db.QueryRowContext(ctx, `INSERT INTO users (email, name) VALUES ('wh-admin@example.com', 'Admin') RETURNING id`).Scan(&adminID); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `INSERT INTO users (email, name) VALUES ('wh-member@example.com', 'Member') RETURNING id`).Scan(&memberID); err != nil {
		t.Fatalf("seed member: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `INSERT INTO users (email, name) VALUES ('wh-out@example.com', 'Out') RETURNING id`).Scan(&outsiderID); err != nil {
		t.Fatalf("seed outsider: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO memberships (user_id, tenant_id, role) VALUES ($1, $3, 'admin'), ($2, $3, 'member')`, adminID, memberID, tenantID); err != nil {
		t.Fatalf("seed memberships: %v", err)
	}

	adminCtx := audit.WithMeta(ctx, audit.UserMeta(adminID, "req-wh-admin"))
	memberCtx := audit.WithMeta(ctx, audit.UserMeta(memberID, "req-wh-member"))
	outsiderCtx := audit.WithMeta(ctx, audit.UserMeta(outsiderID, "req-wh-out"))

	sub, err := store.CreateWebhook(adminCtx, CreateParams{
		TenantID:         tenantID,
		URL:              "https://hooks.example.com/rbac",
		Events:           []EventType{EventLinkCreated},
		SecretCiphertext: bytesRepeat(0xab, 40),
		SecretPrefix:     "whsec_rbac01",
		CreatedBy:        &adminID,
	})
	if err != nil {
		t.Fatalf("admin CreateWebhook: %v", err)
	}

	newDesc := "blocked"
	if _, err := store.CreateWebhook(memberCtx, CreateParams{
		TenantID:         tenantID,
		URL:              "https://hooks.example.com/member",
		Events:           []EventType{EventLinkCreated},
		SecretCiphertext: bytesRepeat(0xab, 40),
		SecretPrefix:     "whsec_rbac02",
		CreatedBy:        &memberID,
	}); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("member CreateWebhook err = %v, want identity.ErrForbidden", err)
	}
	if _, err := store.UpdateWebhook(memberCtx, UpdateParams{TenantID: tenantID, WebhookID: sub.ID, Description: &newDesc}); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("member UpdateWebhook err = %v, want identity.ErrForbidden", err)
	}
	if _, err := store.RotateWebhookSecret(memberCtx, tenantID, sub.ID, bytesRepeat(0xcd, 40), "whsec_rbac03"); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("member RotateWebhookSecret err = %v, want identity.ErrForbidden", err)
	}
	if _, err := store.EnqueueWebhookTest(memberCtx, tenantID, sub.ID); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("member EnqueueWebhookTest err = %v, want identity.ErrForbidden", err)
	}
	if err := store.DeleteWebhook(memberCtx, tenantID, sub.ID); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("member DeleteWebhook err = %v, want identity.ErrForbidden", err)
	}
	if err := store.DeleteWebhook(outsiderCtx, tenantID, sub.ID); !errors.Is(err, identity.ErrOrgNotFound) {
		t.Fatalf("outsider DeleteWebhook err = %v, want identity.ErrOrgNotFound", err)
	}
}

func TestWebhookSoftDeletedTenantBlockedOnCreateAndDelivery(t *testing.T) {
	store, tenantID := newTestWebhookStore(t)
	ctx := testAuditCtx(context.Background())

	sub := seedTestWebhook(t, store, tenantID, "https://hooks.example.com/active", EventLinkCreated)
	if _, err := store.GetWebhookForDelivery(ctx, sub.ID); err != nil {
		t.Fatalf("GetWebhookForDelivery active tenant: %v", err)
	}

	if _, err := store.db.ExecContext(ctx, `UPDATE tenants SET deleted_at = now() WHERE id = $1`, tenantID); err != nil {
		t.Fatalf("soft-delete tenant: %v", err)
	}

	if _, err := store.CreateWebhook(ctx, CreateParams{
		TenantID:         tenantID,
		URL:              "https://hooks.example.com/after-delete",
		Events:           []EventType{EventLinkCreated},
		SecretCiphertext: bytesRepeat(0xef, 40),
		SecretPrefix:     "whsec_del01",
	}); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("CreateWebhook on soft-deleted tenant = %v, want ErrTenantNotFound", err)
	}

	if _, err := store.GetWebhookForDelivery(ctx, sub.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetWebhookForDelivery on soft-deleted tenant = %v, want ErrNotFound", err)
	}
}

func bytesRepeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}
