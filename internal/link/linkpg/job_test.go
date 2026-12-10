package linkpg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/identity"
	"ori/internal/identity/identitypg"
	"ori/internal/identity/invitejob"
	"ori/internal/link"
	"ori/internal/platform/job"
	"ori/internal/platform/job/jobpg"
	"ori/internal/webhook"
)

type riskScanPayload struct {
	LinkID int64  `json:"link_id"`
	Code   string `json:"code"`
	URL    string `json:"url"`
}

func TestLinkCreateAndUpdateEnqueueRiskScanAtomically(t *testing.T) {
	store, tenantID := newTestStore(t)
	jobStore := jobpg.NewStore(store.db)
	ctx := testAuditCtx(context.Background())

	// Create 成功时同语句入队一条 link.risk_scan。
	l := mustLink(t, "https://example.com/initial", tenantID)
	if err := store.Create(ctx, l); err != nil {
		t.Fatalf("Create: %v", err)
	}

	claimed, err := jobStore.Claim(ctx, job.ClaimParams{
		Kinds:    []string{job.KindLinkRiskScan},
		Limit:    10,
		Lease:    time.Minute,
		LockedBy: "test-worker",
	})
	if err != nil {
		t.Fatalf("Claim after Create: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed = %d, want 1", len(claimed))
	}
	if claimed[0].Kind != job.KindLinkRiskScan {
		t.Errorf("kind = %q, want %q", claimed[0].Kind, job.KindLinkRiskScan)
	}
	if claimed[0].TenantID == nil || *claimed[0].TenantID != tenantID {
		t.Errorf("tenant_id = %v, want %d", claimed[0].TenantID, tenantID)
	}
	var payload riskScanPayload
	if err := json.Unmarshal(claimed[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.LinkID != l.ID || payload.Code != l.Code || payload.URL != l.URL {
		t.Errorf("payload = %+v, want link (%d, %q, %q)", payload, l.ID, l.Code, l.URL)
	}
	if err := jobStore.Complete(ctx, claimed[0].ID, "test-worker", claimed[0].LockVersion); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// 只修改 disabled 或 expires_at 不应入队任何后台任务。
	disabled := true
	if _, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{Disabled: &disabled}); err != nil {
		t.Fatalf("Update disabled: %v", err)
	}
	claimed, err = jobStore.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 10, Lease: time.Minute, LockedBy: "test-worker"})
	if err != nil {
		t.Fatalf("Claim after Update disabled: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("claimed after disabled-only Update = %+v, want 0", claimed)
	}

	// 修改 URL 应同事务入队一条 link.risk_scan。
	newURL := "https://example.com/updated-url"
	if _, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{URL: &newURL}); err != nil {
		t.Fatalf("Update url: %v", err)
	}
	claimed, err = jobStore.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 10, Lease: time.Minute, LockedBy: "test-worker"})
	if err != nil {
		t.Fatalf("Claim after Update url: %v", err)
	}
	if len(claimed) != 1 || claimed[0].Kind != job.KindLinkRiskScan {
		t.Fatalf("claimed after url Update = %+v, want 1 link.risk_scan", claimed)
	}
	if err := json.Unmarshal(claimed[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal updated payload: %v", err)
	}
	if payload.URL != newURL {
		t.Errorf("payload.URL = %q, want %q", payload.URL, newURL)
	}
	if err := jobStore.Complete(ctx, claimed[0].ID, "test-worker", claimed[0].LockVersion); err != nil {
		t.Fatalf("Complete url job %s: %v", claimed[0].Kind, err)
	}

	// 配额不足时回滚，不留孤儿任务。
	zero := int64(0)
	if _, err := identitypg.NewStore(store.db).SetTenantLimits(ctx, tenantID, identitypg.SetTenantLimitsParams{LinkQuota: &zero}); err != nil {
		t.Fatalf("SetTenantLimits: %v", err)
	}
	overQuota := mustLink(t, "https://example.com/over-quota", tenantID)
	if err := store.Create(ctx, overQuota); !errors.Is(err, link.ErrQuotaExceeded) {
		t.Fatalf("Create over quota = %v, want ErrQuotaExceeded", err)
	}
	claimed, err = jobStore.Claim(ctx, job.ClaimParams{Kinds: []string{job.KindLinkRiskScan}, Limit: 10, Lease: time.Minute, LockedBy: "test-worker"})
	if err != nil {
		t.Fatalf("Claim after quota failure: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("claimed after failed Create = %d, want 0", len(claimed))
	}
}

func TestBanIfURLPreventsStaleRiskBan(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	badURL := "https://evil.example/phish"
	goodURL := "https://safe.example/home"
	l := mustLink(t, badURL, tenantID)
	if err := store.Create(ctx, l); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 租户在扫描完成前把 URL 改成合规地址。
	if _, err := store.Update(ctx, tenantID, l.Code, nil, link.Update{URL: &goodURL}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	// 旧扫描携带 badURL 调 BanIfURL，必须返回 ErrURLChanged 且不封禁新链接。
	if _, err := store.BanIfURL(ctx, l.ID, badURL, link.BanReasonPhishing, link.BanSourceRisk); !errors.Is(err, link.ErrURLChanged) {
		t.Fatalf("BanIfURL stale URL error = %v, want ErrURLChanged", err)
	}
	got, err := store.GetForTenant(ctx, tenantID, l.Code, nil)
	if err != nil {
		t.Fatalf("GetForTenant after skipped stale ban: %v", err)
	}
	if got.URL != goodURL {
		t.Errorf("URL = %q, want %q", got.URL, goodURL)
	}

	// 匹配当前 URL 时正常封禁。
	banned, err := store.BanIfURL(ctx, l.ID, goodURL, link.BanReasonSpam, link.BanSourceRisk)
	if err != nil {
		t.Fatalf("BanIfURL matching URL: %v", err)
	}
	if banned.Ban == nil || banned.Ban.Reason != link.BanReasonSpam || banned.Ban.Source != link.BanSourceRisk {
		t.Errorf("ban = %+v, want spam/risk", banned.Ban)
	}

	// 不存在的链接主键返回 ErrNotFound。
	if _, err := store.BanIfURL(ctx, l.ID+999999, badURL, link.BanReasonPhishing, link.BanSourceRisk); !errors.Is(err, link.ErrNotFound) {
		t.Fatalf("BanIfURL missing error = %v, want ErrNotFound", err)
	}
}

func TestCleanupExpiredSessions(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// CleanupExpiredSessions 拆分清理过期会话与已吊销超保留期会话，并遵守 limit 上限。
	activeSess, err := identitypg.NewStore(store.db).CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: "https://dex.example", Subject: "sub-active", Email: "a@example.com", EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity active: %v", err)
	}
	oldExpiredSess, err := identitypg.NewStore(store.db).CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: "https://dex.example", Subject: "sub-old", Email: "b@example.com", EmailVerified: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity old: %v", err)
	}
	oldRevokedSess, err := identitypg.NewStore(store.db).CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: "https://dex.example", Subject: "sub-revoked-old", Email: "c@example.com", EmailVerified: true,
	}, 24*time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity old revoked: %v", err)
	}
	recentRevokedSess, err := identitypg.NewStore(store.db).CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer: "https://dex.example", Subject: "sub-revoked-recent", Email: "d@example.com", EmailVerified: true,
	}, 24*time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity recent revoked: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE sessions SET created_at = now() - interval '12 days', expires_at = now() - interval '10 days' WHERE id = $1`,
		oldExpiredSess.Session.ID); err != nil {
		t.Fatalf("backdate expired session: %v", err)
	}
	// 已吊销但 expires_at 仍在将来：验证拆分后的第二条按 revoked_at 清理的索引路径生效。
	if _, err := store.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = now() - interval '10 days' WHERE id = $1`,
		oldRevokedSess.Session.ID); err != nil {
		t.Fatalf("backdate old revoked session: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = now() - interval '1 hour' WHERE id = $1`,
		recentRevokedSess.Session.ID); err != nil {
		t.Fatalf("set recent revoked session: %v", err)
	}

	deletedSess, err := identitypg.NewStore(store.db).CleanupExpiredSessionsByExpiry(ctx, 7*24*time.Hour, 1)
	if err != nil {
		t.Fatalf("CleanupExpiredSessionsByExpiry limit=1: %v", err)
	}
	if deletedSess != 1 {
		t.Errorf("deletedSess (limit=1) = %d, want 1", deletedSess)
	}
	deletedSess2, err := identitypg.NewStore(store.db).CleanupRevokedSessions(ctx, 7*24*time.Hour, 100)
	if err != nil {
		t.Fatalf("CleanupRevokedSessions: %v", err)
	}
	if deletedSess2 != 1 {
		t.Errorf("deletedSess2 (revoked) = %d, want 1 (old revoked session)", deletedSess2)
	}
	var keptSessions int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM sessions`).Scan(&keptSessions); err != nil {
		t.Fatalf("count remaining sessions: %v", err)
	}
	if keptSessions != 2 {
		t.Errorf("remaining sessions = %d, want 2 (active + recent revoked)", keptSessions)
	}
	if _, err := identitypg.NewStore(store.db).GetSessionInfo(ctx, activeSess.Token); err != nil {
		t.Errorf("active session should remain valid: %v", err)
	}
}

func TestCleanupInvitations(t *testing.T) {
	store, tenantID := newTestStore(t)
	ctx := testAuditCtx(context.Background())

	// 分别清理超期未接受、已撤销、被取代的老记录，保留活跃待兑现邀请。
	activeInv, err := identitypg.NewStore(store.db, identitypg.WithTxHooks(invitejob.InvitationEmailHook())).CreateInvitation(ctx, identitypg.CreateInvitationParams{
		TenantID: tenantID, Email: "active-inv@example.com", Role: identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation active: %v", err)
	}
	future := time.Now().Add(time.Hour)
	expiredInv, err := identitypg.NewStore(store.db, identitypg.WithTxHooks(invitejob.InvitationEmailHook())).CreateInvitation(ctx, identitypg.CreateInvitationParams{
		TenantID: tenantID, Email: "expired-inv@example.com", Role: identity.RoleMember, ExpiresAt: &future,
	})
	if err != nil {
		t.Fatalf("CreateInvitation expired: %v", err)
	}
	revokedInv, err := identitypg.NewStore(store.db, identitypg.WithTxHooks(invitejob.InvitationEmailHook())).CreateInvitation(ctx, identitypg.CreateInvitationParams{
		TenantID: tenantID, Email: "revoked-inv@example.com", Role: identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation revoked: %v", err)
	}
	supersededInv, err := identitypg.NewStore(store.db, identitypg.WithTxHooks(invitejob.InvitationEmailHook())).CreateInvitation(ctx, identitypg.CreateInvitationParams{
		TenantID: tenantID, Email: "superseded-inv@example.com", Role: identity.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation superseded: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE invitations SET created_at = now() - interval '45 days', expires_at = now() - interval '40 days' WHERE id = $1`,
		expiredInv.Invitation.ID); err != nil {
		t.Fatalf("backdate expired invitation: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE invitations SET created_at = now() - interval '45 days', revoked_at = now() - interval '40 days' WHERE id = $1`,
		revokedInv.Invitation.ID); err != nil {
		t.Fatalf("backdate revoked invitation: %v", err)
	}
	if _, err := store.db.ExecContext(ctx,
		`UPDATE invitations SET created_at = now() - interval '45 days', superseded_at = now() - interval '40 days' WHERE id = $1`,
		supersededInv.Invitation.ID); err != nil {
		t.Fatalf("backdate superseded invitation: %v", err)
	}

	retention := 30 * 24 * time.Hour
	nExp, err := identitypg.NewStore(store.db).CleanupExpiredInvitationsByExpiry(ctx, retention, 100)
	if err != nil || nExp != 1 {
		t.Fatalf("CleanupExpiredInvitationsByExpiry = (%d, %v), want (1, nil)", nExp, err)
	}
	nRev, err := identitypg.NewStore(store.db).CleanupRevokedInvitations(ctx, retention, 100)
	if err != nil || nRev != 1 {
		t.Fatalf("CleanupRevokedInvitations = (%d, %v), want (1, nil)", nRev, err)
	}
	nSup, err := identitypg.NewStore(store.db).CleanupSupersededInvitations(ctx, retention, 100)
	if err != nil || nSup != 1 {
		t.Fatalf("CleanupSupersededInvitations = (%d, %v), want (1, nil)", nSup, err)
	}
	var keptInvID int64
	if err := store.db.QueryRowContext(ctx, `SELECT id FROM invitations`).Scan(&keptInvID); err != nil || keptInvID != activeInv.Invitation.ID {
		t.Errorf("remaining invitation = (%d, %v), want %d", keptInvID, err, activeInv.Invitation.ID)
	}
}

func TestCrossDomainEnqueueTraceparent(t *testing.T) {
	store, tenantID := newTestStore(t)
	jobStore := jobpg.NewStore(store.db)
	ctx := testAuditCtx(context.Background())

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(t.Context())
		otel.SetTracerProvider(noop.NewTracerProvider())
	})

	// 带有效 span 时，TxHook 与跨域入队路径均持久化合法 W3C traceparent。
	tracedCtx, span := otel.Tracer("test").Start(ctx, "enqueue-parent")
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(tracedCtx, carrier)
	wantTP := carrier.Get("traceparent")
	if wantTP == "" {
		t.Fatal("expected non-empty injected traceparent")
	}

	whStore := webhook.NewStore(store.db)
	sub, err := whStore.CreateWebhook(tracedCtx, webhook.CreateParams{
		TenantID:         tenantID,
		URL:              "https://example.com/wh",
		Events:           []webhook.EventType{webhook.EventLinkCreated},
		SecretCiphertext: bytes.Repeat([]byte{0xab}, 64),
		SecretPrefix:     "whsec_test",
	})
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	if _, err := whStore.EnqueueWebhookTest(tracedCtx, tenantID, sub.ID); err != nil {
		t.Fatalf("EnqueueWebhookTest: %v", err)
	}
	l := mustLink(t, "https://example.com/traced", tenantID)
	if err := store.Create(tracedCtx, l); err != nil {
		t.Fatalf("Create link: %v", err)
	}
	if _, err := store.Delete(tracedCtx, tenantID, l.Code, nil); err != nil {
		t.Fatalf("Delete link: %v", err)
	}
	if _, err := store.PermanentDelete(tracedCtx, tenantID, l.Code, nil); err != nil {
		t.Fatalf("PermanentDelete link: %v", err)
	}
	if _, err := identitypg.NewStore(store.db, identitypg.WithTxHooks(invitejob.InvitationEmailHook())).CreateInvitation(tracedCtx, identitypg.CreateInvitationParams{
		TenantID: tenantID,
		Email:    "traced-invite@example.com",
		Role:     identity.RoleMember,
	}); err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	span.End()

	claimed, err := jobStore.Claim(ctx, job.ClaimParams{
		Kinds:    []string{job.KindLinkRiskScan, job.KindLinkPurgeStats, job.KindWebhookDeliver, job.KindInvitationEmail},
		Limit:    20,
		Lease:    time.Minute,
		LockedBy: "tp-worker",
	})
	if err != nil {
		t.Fatalf("Claim traced jobs: %v", err)
	}
	if len(claimed) != 5 {
		t.Fatalf("claimed = %d, want 5 (webhook test + risk_scan + webhook fanout + purge_stats + invitation.email)", len(claimed))
	}
	for _, j := range claimed {
		if j.Traceparent != wantTP {
			t.Errorf("job %d (%s) traceparent = %q, want %q", j.ID, j.Kind, j.Traceparent, wantTP)
		}
	}
}
