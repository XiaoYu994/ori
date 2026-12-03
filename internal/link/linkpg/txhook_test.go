package linkpg

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"ori/internal/analytics"
	"ori/internal/audit"
	"ori/internal/audit/auditpg"
	"ori/internal/identity"
	"ori/internal/identity/identitypg"
	"ori/internal/identity/invitejob"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
	"ori/internal/platform/job/jobpg"
	"ori/internal/risk"
	"ori/internal/webhook"
)

func countJobsByKind(t *testing.T, s *Store, kind string) int {
	t.Helper()
	var n int
	var err error
	if kind == "" {
		err = s.db.QueryRowContext(context.Background(), `SELECT count(*) FROM jobs`).Scan(&n)
	} else {
		err = s.db.QueryRowContext(context.Background(), `SELECT count(*) FROM jobs WHERE kind = $1`, kind).Scan(&n)
	}
	if err != nil {
		t.Fatalf("count jobs(%q): %v", kind, err)
	}
	return n
}

func TestStoreNoHooksEnqueuesZeroJobs(t *testing.T) {
	store, tenantID := newTestStoreWithOptions(t)
	ctx := testAuditCtx(context.Background())

	whStore := webhook.NewStore(store.db)
	// 即使表里存在启用中的 Webhook 订阅，未挂载 webhook.FanoutHook 时也绝不扇出任务。
	if _, err := whStore.CreateWebhook(ctx, webhook.CreateParams{
		TenantID: tenantID,
		URL:      "https://hooks.example.com/events",
		Events: []webhook.EventType{
			webhook.EventLinkCreated,
			webhook.EventLinkUpdated,
			webhook.EventLinkDeleted,
			webhook.EventLinkBanned,
			webhook.EventLinkUnbanned,
		},
		SecretCiphertext: bytes.Repeat([]byte{0xab}, 64),
		SecretPrefix:     "whsec_test",
	}); err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}

	l := mustLink(t, "https://example.com/no-hooks", tenantID)
	if err := store.Create(ctx, l); err != nil {
		t.Fatalf("Create: %v", err)
	}
	newURL := "https://example.com/no-hooks-v2"
	if _, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{URL: &newURL}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, err := store.Ban(ctx, "", l.Code, link.BanReasonSpam, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban: %v", err)
	}
	if _, err := store.Unban(ctx, "", l.Code); err != nil {
		t.Fatalf("Unban: %v", err)
	}
	if _, err := store.Delete(ctx, tenantID, l.Code, nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := identitypg.NewStore(store.db).CreateInvitation(ctx, identitypg.CreateInvitationParams{
		TenantID: tenantID,
		Email:    "nohooks@example.com",
		Role:     identity.RoleMember,
	}); err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}

	if got := countJobsByKind(t, store, ""); got != 0 {
		t.Fatalf("total jobs with no hooks = %d, want 0", got)
	}
	// 核心审计日志仍然必须完整落库。
	events, err := auditpg.NewStore(store.db).ListAuditLogs(ctx, audit.ListOptions{TenantID: tenantID, Limit: 20})
	if err != nil {
		t.Fatalf("ListAuditLogs: %v", err)
	}
	if len(events) < 7 {
		t.Fatalf("audit events count = %d, want >= 7", len(events))
	}
}

func TestStoreIndividualTxHooks(t *testing.T) {
	t.Run("only risk scan hook", func(t *testing.T) {
		store, tenantID := newTestStoreWithOptions(t, WithTxHooks(risk.ScanHook()))
		ctx := testAuditCtx(context.Background())

		l := mustLink(t, "https://example.com/risk-only", tenantID)
		if err := store.Create(ctx, l); err != nil {
			t.Fatalf("Create: %v", err)
		}
		disabled := true
		if _, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{Disabled: &disabled}); err != nil {
			t.Fatalf("Update disabled: %v", err)
		}
		newURL := "https://example.com/risk-only-v2"
		if _, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{URL: &newURL}); err != nil {
			t.Fatalf("Update url: %v", err)
		}
		// 请求显式携带了相同 URL 时不视为目标变更，不得重复入队风控扫描。
		if _, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{URL: &newURL}); err != nil {
			t.Fatalf("Update same url: %v", err)
		}
		if got := countJobsByKind(t, store, job.KindLinkRiskScan); got != 2 {
			t.Fatalf("risk_scan jobs after unchanged url update = %d, want 2", got)
		}
		if _, err := store.Delete(ctx, tenantID, l.Code, nil); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if got := countJobsByKind(t, store, job.KindLinkRiskScan); got != 2 {
			t.Fatalf("risk_scan jobs after soft delete = %d, want 2", got)
		}
		if _, err := store.Restore(ctx, tenantID, l.Code, nil); err != nil {
			t.Fatalf("Restore: %v", err)
		}

		if got := countJobsByKind(t, store, job.KindLinkRiskScan); got != 3 {
			t.Fatalf("risk_scan jobs after restore = %d, want 3", got)
		}
		if got := countJobsByKind(t, store, ""); got != 3 {
			t.Fatalf("total jobs = %d, want 3 (no purge/webhook)", got)
		}
	})

	t.Run("only stats purge and email hooks", func(t *testing.T) {
		store, tenantID := newTestStoreWithOptions(t, WithTxHooks(analytics.PurgeHook()))
		idStore := identitypg.NewStore(store.db, identitypg.WithTxHooks(invitejob.InvitationEmailHook()))
		ctx := testAuditCtx(context.Background())

		l := mustLink(t, "https://example.com/purge-only", tenantID)
		if err := store.Create(ctx, l); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := store.Delete(ctx, tenantID, l.Code, nil); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if got := countJobsByKind(t, store, job.KindLinkPurgeStats); got != 0 {
			t.Fatalf("link.purge_stats jobs after soft delete = %d, want 0", got)
		}
		if _, err := store.PermanentDelete(ctx, tenantID, l.Code, nil); err != nil {
			t.Fatalf("PermanentDelete: %v", err)
		}
		if _, err := idStore.CreateInvitation(ctx, identitypg.CreateInvitationParams{
			TenantID: tenantID,
			Email:    "email-only@example.com",
			Role:     identity.RoleViewer,
		}); err != nil {
			t.Fatalf("CreateInvitation: %v", err)
		}
		// 无邮箱直兑链接绝不入队 invitation.email 任务。
		if _, err := idStore.CreateInvitation(ctx, identitypg.CreateInvitationParams{
			TenantID: tenantID,
			Role:     identity.RoleMember,
		}); err != nil {
			t.Fatalf("CreateInvitation link-only: %v", err)
		}

		if got := countJobsByKind(t, store, job.KindLinkPurgeStats); got != 1 {
			t.Fatalf("link.purge_stats jobs = %d, want 1", got)
		}
		if got := countJobsByKind(t, store, job.KindInvitationEmail); got != 1 {
			t.Fatalf("invitation.email jobs = %d, want 1", got)
		}
		if got := countJobsByKind(t, store, ""); got != 2 {
			t.Fatalf("total jobs = %d, want 2", got)
		}
	})
}

func TestStoreFailingTxHookRollsBackTransaction(t *testing.T) {
	hookErr := errors.New("injected tx hook failure")
	failOnEvent := func(target func(pgtx.TxEvent) bool) pgtx.TxHook {
		return func(_ context.Context, _ *sql.Tx, ev pgtx.TxEvent) error {
			if target(ev) {
				return hookErr
			}
			return nil
		}
	}

	t.Run("create rollback", func(t *testing.T) {
		store, tenantID := newTestStoreWithOptions(t, WithTxHooks(
			risk.ScanHook(),
			failOnEvent(func(ev pgtx.TxEvent) bool { _, ok := ev.(link.CreatedEvent); return ok }),
		))
		ctx := testAuditCtx(context.Background())

		l := mustLink(t, "https://example.com/fail-create", tenantID)
		err := store.Create(ctx, l)
		if !errors.Is(err, hookErr) {
			t.Fatalf("Create err = %v, want %v", err, hookErr)
		}
		if got := countJobsByKind(t, store, ""); got != 0 {
			t.Fatalf("jobs after rolled back Create = %d, want 0", got)
		}
		limits, err := identitypg.NewStore(store.db).GetTenantLimits(ctx, tenantID)
		if err != nil {
			t.Fatalf("GetTenantLimits: %v", err)
		}
		if limits.LinkUsage != 0 {
			t.Fatalf("LinkUsage = %d after rolled back Create, want 0", limits.LinkUsage)
		}
		events, err := auditpg.NewStore(store.db).ListAuditLogs(ctx, audit.ListOptions{TenantID: tenantID, Limit: 10})
		if err != nil {
			t.Fatalf("ListAuditLogs: %v", err)
		}
		if len(events) != 0 {
			t.Fatalf("audit events after rolled back Create = %d, want 0", len(events))
		}
	})

	t.Run("ban rollback", func(t *testing.T) {
		store, tenantID := newTestStoreWithOptions(t, WithTxHooks(
			webhook.FanoutHook(),
			failOnEvent(func(ev pgtx.TxEvent) bool { _, ok := ev.(link.BannedEvent); return ok }),
		))
		ctx := testAuditCtx(context.Background())

		if _, err := webhook.NewStore(store.db).CreateWebhook(ctx, webhook.CreateParams{
			TenantID:         tenantID,
			URL:              "https://hooks.example.com/ban-rollback",
			Events:           []webhook.EventType{webhook.EventLinkBanned},
			SecretCiphertext: bytes.Repeat([]byte{0xcd}, 64),
			SecretPrefix:     "whsec_ban",
		}); err != nil {
			t.Fatalf("CreateWebhook: %v", err)
		}
		l := mustLink(t, "https://example.com/fail-ban", tenantID)
		if err := store.Create(ctx, l); err != nil {
			t.Fatalf("Create: %v", err)
		}
		_, err := store.Ban(ctx, "", l.Code, link.BanReasonPhishing, link.BanSourceOperator)
		if !errors.Is(err, hookErr) {
			t.Fatalf("Ban err = %v, want %v", err, hookErr)
		}
		got, err := store.GetForTenant(ctx, tenantID, l.Code, nil)
		if err != nil {
			t.Fatalf("GetForTenant: %v", err)
		}
		if got.Ban != nil {
			t.Fatalf("Ban = %+v after rolled back Ban, want nil", got.Ban)
		}
		if gotJobs := countJobsByKind(t, store, job.KindWebhookDeliver); gotJobs != 0 {
			t.Fatalf("webhook.deliver jobs after rolled back Ban = %d, want 0", gotJobs)
		}
	})

	t.Run("invitation rollback", func(t *testing.T) {
		store, tenantID := newTestStoreWithOptions(t)
		idStore := identitypg.NewStore(store.db, identitypg.WithTxHooks(
			invitejob.InvitationEmailHook(),
			failOnEvent(func(ev pgtx.TxEvent) bool { _, ok := ev.(identity.InvitationCreatedEvent); return ok }),
		))
		ctx := testAuditCtx(context.Background())

		_, err := idStore.CreateInvitation(ctx, identitypg.CreateInvitationParams{
			TenantID: tenantID,
			Email:    "rollback@example.com",
			Role:     identity.RoleMember,
		})
		if !errors.Is(err, hookErr) {
			t.Fatalf("CreateInvitation err = %v, want %v", err, hookErr)
		}
		invs, err := idStore.ListInvitations(ctx, tenantID)
		if err != nil {
			t.Fatalf("ListInvitations: %v", err)
		}
		if len(invs) != 0 {
			t.Fatalf("invitations after rollback = %d, want 0", len(invs))
		}
		if got := countJobsByKind(t, store, job.KindInvitationEmail); got != 0 {
			t.Fatalf("email jobs after rollback = %d, want 0", got)
		}
	})
}

func TestStoreWithAnalyticsDisabled(t *testing.T) {
	store, tenantID := newTestStoreWithOptions(t, WithAnalytics(false))
	ctx := testAuditCtx(context.Background())

	l := mustLink(t, "https://example.com/no-analytics", tenantID)
	if err := store.Create(ctx, l); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// 故意往 link_clicks_daily 写一行今日点击，验证 WithAnalytics(false) 确实跳过该表读取。
	if _, err := store.db.ExecContext(ctx,
		`INSERT INTO link_clicks_daily (tenant_id, link_id, day, clicks) VALUES ($1, $2, (now() AT TIME ZONE 'UTC')::date, 42)`,
		tenantID, l.ID); err != nil {
		t.Fatalf("seed clicks_daily: %v", err)
	}

	got, err := store.GetForTenant(ctx, tenantID, l.Code, nil)
	if err != nil {
		t.Fatalf("GetForTenant: %v", err)
	}
	if got.ClicksToday != 0 {
		t.Errorf("GetForTenant ClicksToday = %d, want 0 (must skip link_clicks_daily)", got.ClicksToday)
	}

	items, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: link.SortID})
	if err != nil {
		t.Fatalf("List(SortID): %v", err)
	}
	if len(items) != 1 || items[0].ClicksToday != 0 {
		t.Errorf("List(SortID) = %+v, want 1 item with ClicksToday=0", items)
	}

	for _, s := range []link.Sort{link.SortClicks, link.SortClicksToday, link.SortUniqueVisitors} {
		if _, err := store.List(ctx, link.ListOptions{TenantID: tenantID, Limit: 10, Sort: s}); !errors.Is(err, link.ErrAnalyticsDisabled) {
			t.Errorf("List(%s) err = %v, want link.ErrAnalyticsDisabled", s, err)
		}
	}

	newURL := "https://example.com/no-analytics-v2"
	updated, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{URL: &newURL})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.ClicksToday != 0 {
		t.Errorf("Update ClicksToday = %d, want 0 (must skip link_clicks_daily)", updated.ClicksToday)
	}
}

func seedTestWebhookForTxHook(t *testing.T, db *sql.DB, tenantID int64, rawURL string, events ...webhook.EventType) webhook.Subscription {
	t.Helper()
	ctx := testAuditCtx(context.Background())
	key, err := webhook.ParseMasterKeyHex(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("ParseMasterKeyHex: %v", err)
	}
	c, err := webhook.NewSecretCipher(key)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	plain, prefix, err := webhook.GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret: %v", err)
	}
	ct, err := c.Encrypt(tenantID, plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	sub, err := webhook.NewStore(db).CreateWebhook(ctx, webhook.CreateParams{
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

func claimAllPendingJobsForTxHook(t *testing.T, store *Store) []job.Job {
	t.Helper()
	ctx := context.Background()
	jobStore := jobpg.NewStore(store.db)
	var out []job.Job
	for {
		batch, err := jobStore.Claim(ctx, job.ClaimParams{
			Kinds:    []string{job.KindWebhookDeliver, job.KindLinkRiskScan, job.KindLinkPurgeStats, job.KindInvitationEmail},
			Limit:    100,
			Lease:    time.Minute,
			LockedBy: "wh-test",
		})
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if len(batch) == 0 {
			return out
		}
		for _, j := range batch {
			if err := jobStore.Complete(ctx, j.ID, "wh-test", j.LockVersion); err != nil {
				t.Fatalf("Complete job %d: %v", j.ID, err)
			}
			out = append(out, j)
		}
	}
}

func TestWebhookOutboxFanoutAndIdempotencyAndInvitationEmail(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	subAll := seedTestWebhookForTxHook(t, store.db, tenantID, "https://hooks.example.com/all", webhook.AllSubscribableEvents()...)
	subBanOnly := seedTestWebhookForTxHook(t, store.db, tenantID, "https://hooks.example.com/ban", webhook.EventLinkBanned)

	// 1. Create 短码冲突回滚不会漏发或重发重复 webhook.deliver。
	codes := []string{"dupcode1", "dupcode1", "uniq0001"}
	store.generate = func() (string, error) {
		c := codes[0]
		codes = codes[1:]
		return c, nil
	}
	first := mustLink(t, "https://example.com/1", tenantID)
	if err := store.Create(ctx, first); err != nil {
		t.Fatalf("Create first: %v", err)
	}
	second := mustLink(t, "https://example.com/2", tenantID)
	if err := store.Create(ctx, second); err != nil {
		t.Fatalf("Create second after collision: %v", err)
	}
	jobs := claimAllPendingJobsForTxHook(t, store)
	var createdDeliveries []webhook.DeliverPayload
	for _, j := range jobs {
		if j.Kind == job.KindWebhookDeliver {
			var p webhook.DeliverPayload
			if err := json.Unmarshal(j.Payload, &p); err != nil {
				t.Fatalf("unmarshal webhook payload: %v", err)
			}
			createdDeliveries = append(createdDeliveries, p)
		}
	}
	if len(createdDeliveries) != 2 || createdDeliveries[0].Event != webhook.EventLinkCreated {
		t.Fatalf("created webhook deliveries = %+v, want 2 (1 per Create)", createdDeliveries)
	}

	// 2. Ban & 幂等重复 Ban：仅第一次入队且 subAll + subBanOnly 共享同一个 event_id。
	if _, err := store.Ban(ctx, "", second.Code, link.BanReasonPhishing, link.BanSourceRisk); err != nil {
		t.Fatalf("Ban 1st: %v", err)
	}
	if _, err := store.Ban(ctx, "", second.Code, link.BanReasonMalware, link.BanSourceOperator); err != nil {
		t.Fatalf("Ban 2nd idempotent: %v", err)
	}
	banJobs := claimAllPendingJobsForTxHook(t, store)
	var banPayloads []webhook.DeliverPayload
	for _, j := range banJobs {
		if j.Kind == job.KindWebhookDeliver {
			var p webhook.DeliverPayload
			_ = json.Unmarshal(j.Payload, &p)
			banPayloads = append(banPayloads, p)
		}
	}
	if len(banPayloads) != 2 {
		t.Fatalf("ban webhook jobs = %d, want 2 (1 each for subAll & subBanOnly)", len(banPayloads))
	}
	if banPayloads[0].EventID != banPayloads[1].EventID || banPayloads[0].Event != webhook.EventLinkBanned {
		t.Fatalf("ban payloads = %+v, want shared event_id for link.banned", banPayloads)
	}
	if banPayloads[0].WebhookID == banPayloads[1].WebhookID || (banPayloads[0].WebhookID != subAll.ID && banPayloads[1].WebhookID != subAll.ID) || (banPayloads[0].WebhookID != subBanOnly.ID && banPayloads[1].WebhookID != subBanOnly.ID) {
		t.Fatalf("unexpected webhook IDs in ban fanout: %+v", banPayloads)
	}

	// 3. Unban & 幂等重复 Unban；Update；Delete 均触发对应单事件。
	if _, err := store.Unban(ctx, "", second.Code); err != nil {
		t.Fatalf("Unban 1st: %v", err)
	}
	if _, err := store.Unban(ctx, "", second.Code); err != nil {
		t.Fatalf("Unban 2nd idempotent: %v", err)
	}
	disabled := true
	if _, err := store.Update(ctx, tenantID, second.Code, nil, link.Update{Disabled: &disabled}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, err := store.Delete(ctx, tenantID, second.Code, nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	restJobs := claimAllPendingJobsForTxHook(t, store)
	eventCounts := map[webhook.EventType]int{}
	for _, j := range restJobs {
		if j.Kind == job.KindWebhookDeliver {
			var p webhook.DeliverPayload
			_ = json.Unmarshal(j.Payload, &p)
			eventCounts[p.Event]++
		}
	}
	if eventCounts[webhook.EventLinkUnbanned] != 1 || eventCounts[webhook.EventLinkUpdated] != 1 || eventCounts[webhook.EventLinkDeleted] != 1 {
		t.Fatalf("eventCounts = %+v, want unbanned=1 updated=1 deleted=1", eventCounts)
	}

	// 4. CreateInvitation 同事务入队去重 invitation.email + GetInvitationEmailTarget 查询实时信息。
	idStore := identitypg.NewStore(store.db, identitypg.WithTxHooks(invitejob.InvitationEmailHook()))
	issuedInv, err := idStore.CreateInvitation(ctx, identitypg.CreateInvitationParams{
		TenantID: tenantID,
		Email:    "invitee@example.com",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	inv := issuedInv.Invitation
	invJobs := claimAllPendingJobsForTxHook(t, store)
	if len(invJobs) != 1 || invJobs[0].Kind != job.KindInvitationEmail || invJobs[0].DedupKey != "invitation:"+strconv.FormatInt(inv.ID, 10) {
		t.Fatalf("invitation jobs = %+v, want 1 invitation.email with dedup key", invJobs)
	}
	var emailJobPayload struct {
		InvitationID int64  `json:"invitation_id"`
		Token        string `json:"token"`
	}
	if err := json.Unmarshal(invJobs[0].Payload, &emailJobPayload); err != nil {
		t.Fatalf("decode invitation.email payload: %v", err)
	}
	if emailJobPayload.InvitationID != inv.ID || emailJobPayload.Token != issuedInv.Token {
		t.Fatalf("invitation.email payload = %+v, want id=%d token=%q", emailJobPayload, inv.ID, issuedInv.Token)
	}
	target, err := idStore.GetInvitationEmailTarget(ctx, inv.ID)
	if err != nil {
		t.Fatalf("GetInvitationEmailTarget: %v", err)
	}
	if target.Email != "invitee@example.com" || target.TenantName != "test" || !target.Pending(time.Now()) {
		t.Fatalf("email target = %+v", target)
	}
}
