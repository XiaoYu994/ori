package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"ori/internal/audit"
	"ori/internal/bulkimport"
	"ori/internal/console"
	"ori/internal/demo"
	"ori/internal/identity"
	"ori/internal/identity/identitypg"
	"ori/internal/link"
	"ori/internal/platform/job"
	"ori/internal/platform/logx"
	"ori/internal/platform/mailer"
	"ori/internal/platform/sms"
	"ori/internal/risk"
	"ori/internal/webhook"
)

const testWebhookSecretHex = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

type stubWorkerStore struct {
	purgeCalls        int
	tenantPurgeCalls  int
	statsCalls        int
	hourlyDropCalls   int
	auditCalls        int
	whClean           int
	otpClean          int
	idemClean         int
	banCalls          int
	whReads           int
	emailReads        int
	bulkImportReads   int
	bulkImportClean   int
	domainVerifyReads int
}

func (s *stubWorkerStore) CleanupExpiredSessionsByExpiry(context.Context, time.Duration, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) CleanupRevokedSessions(context.Context, time.Duration, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) CleanupDoneJobs(context.Context, time.Duration, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) CleanupDeadJobs(context.Context, time.Duration, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) CleanupTrashedLinks(context.Context, time.Duration, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) CleanupExpiredInvitationsByExpiry(context.Context, time.Duration, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) CleanupRevokedInvitations(context.Context, time.Duration, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) CleanupSupersededInvitations(context.Context, time.Duration, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) EnsureTenantSoftDeleted(context.Context, int64) error {
	return nil
}
func (s *stubWorkerStore) purgeStep(ctx context.Context, tenantID int64, limit int) (int64, error) {
	s.tenantPurgeCalls++
	return 0, nil
}
func (s *stubWorkerStore) CleanupExpiredIdempotencyKeys(context.Context, int) (int64, error) {
	s.idemClean++
	return 0, nil
}
func (s *stubWorkerStore) EnsureAuditPartitions(context.Context, time.Time, int) (int, error) {
	s.auditCalls++
	return 0, nil
}
func (s *stubWorkerStore) DropExpiredAuditPartitions(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) CleanupExpiredOTPChallenges(context.Context, time.Duration, int) (int64, error) {
	s.otpClean++
	return 0, nil
}
func (s *stubWorkerStore) CleanupWebhookDeliveries(context.Context, time.Duration, int) (int64, error) {
	s.whClean++
	return 0, nil
}
func (s *stubWorkerStore) GetWebhookForDelivery(context.Context, int64) (webhook.DeliveryTarget, error) {
	s.whReads++
	return webhook.DeliveryTarget{}, webhook.ErrNotFound
}
func (s *stubWorkerStore) RecordWebhookDelivery(context.Context, webhook.RecordDeliveryParams) (bool, error) {
	return false, nil
}
func (s *stubWorkerStore) GetInvitationEmailTarget(context.Context, int64) (identity.InvitationEmailTarget, error) {
	s.emailReads++
	return identity.InvitationEmailTarget{}, identity.ErrInvitationNotFound
}
func (s *stubWorkerStore) BanIfURL(context.Context, int64, string, link.BanReason, link.BanSource) (*link.Link, error) {
	s.banCalls++
	return nil, nil
}
func (s *stubWorkerStore) GetDomainForVerify(context.Context, int64) (*link.Domain, error) {
	s.domainVerifyReads++
	return nil, link.ErrDomainNotFound
}
func (s *stubWorkerStore) UpdateDomainVerification(context.Context, link.DomainVerificationParams) (link.DomainVerificationResult, error) {
	return link.DomainVerificationResult{}, link.ErrDomainNotFound
}
func (s *stubWorkerStore) PurgeLinkStatsBatch(context.Context, int64, int) (int64, error) {
	s.purgeCalls++
	return 0, nil
}
func (s *stubWorkerStore) EnsureStatsPartitions(context.Context, time.Time, int) (int, error) {
	s.statsCalls++
	return 0, nil
}
func (s *stubWorkerStore) DropExpiredStatsPartitions(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}
func (s *stubWorkerStore) DropExpiredHourlyStatsPartitions(context.Context, time.Time, int) (int64, error) {
	s.hourlyDropCalls++
	return 0, nil
}
func (s *stubWorkerStore) GetImportJobForWorker(context.Context, int64) (bulkimport.ImportJob, []byte, error) {
	s.bulkImportReads++
	return bulkimport.ImportJob{}, nil, bulkimport.ErrNotFound
}
func (s *stubWorkerStore) ProcessChunk(context.Context, int64, int64, []bulkimport.ParsedRow, bool, time.Time) (bulkimport.ImportJob, bulkimport.ChunkOutcome, error) {
	return bulkimport.ImportJob{}, bulkimport.ChunkOutcome{}, nil
}
func (s *stubWorkerStore) FailImportJob(context.Context, int64, int64, string) (bulkimport.ImportJob, bool, error) {
	return bulkimport.ImportJob{}, false, nil
}
func (s *stubWorkerStore) CleanupStaleImportJobs(context.Context, time.Time, int) (int64, error) {
	s.bulkImportClean++
	return 0, nil
}
func (s *stubWorkerStore) CleanupExpiredImportJobs(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

type stubOTPConsoleStore struct{}

func (stubOTPConsoleStore) CreateOTPChallenge(context.Context, identity.OTPChallengeParams) (int64, error) {
	return 1, nil
}
func (stubOTPConsoleStore) RollbackUnsentOTPChallenge(context.Context, int64, bool) error {
	return nil
}
func (stubOTPConsoleStore) VerifyOTPChallenge(context.Context, identity.OTPChannel, string, string) error {
	return nil
}

func TestAssembleWorkerModulesAllEnabled(t *testing.T) {
	store := &stubWorkerStore{}
	reg := prometheus.NewRegistry()
	var olapPurgedTenantID, olapPurgedID int64

	assembled, err := assembleWorkerModules(
		coreWorkerModule{
			store:               store,
			identity:            store,
			tenantPurgeSteps:    []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}},
			jobs:                store,
			idempotency:         store,
			audit:               store,
			cleanupInterval:     time.Hour,
			sessionRetention:    time.Hour,
			doneJobRetention:    time.Hour,
			deadJobRetention:    time.Hour,
			invitationRetention: time.Hour,
			auditRetentionDays:  180,
		},
		otpWorkerModule{
			cleaner:         store,
			cleanupInterval: time.Hour,
			retention:       24 * time.Hour,
		},
		riskWorkerModule{
			enabled:      true,
			banner:       store,
			fetchTimeout: time.Second,
			allowedHosts: []string{"github.com"},
			blockedHosts: map[string]link.BanReason{"evil.example": link.BanReasonPhishing},
		},
		webhookWorkerModule{
			secretKey:       testWebhookSecretHex,
			store:           store,
			timeout:         time.Second,
			cleanupInterval: time.Hour,
			retention:       time.Hour,
			registry:        reg,
		},
		emailWorkerModule{
			smtp: mailer.SMTPConfig{
				Host:    "smtp.example.com",
				Port:    587,
				From:    "noreply@example.com",
				TLSMode: mailer.TLSModeStartTLS,
				Timeout: time.Second,
			},
			store: store,
		},
		analyticsWorkerModule{
			enabled: true,
			store:   store,
			olapPurge: func(_ context.Context, tenantID, linkID int64) error {
				olapPurgedTenantID = tenantID
				olapPurgedID = linkID
				return nil
			},
			cleanupInterval:     time.Hour,
			retentionDays:       90,
			hourlyRetentionDays: 30,
		},
		bulkImportWorkerModule{
			store:           store,
			cleanupInterval: time.Hour,
			staleTimeout:    time.Hour,
			retention:       time.Hour,
			registry:        reg,
		},
	)
	if err != nil {
		t.Fatalf("assembleWorkerModules: %v", err)
	}
	handlers, periodic := assembled.handlers, assembled.periodic

	if err := assembled.runStartup(context.Background()); err != nil {
		t.Fatalf("runStartup: %v", err)
	}
	if store.auditCalls != 1 || store.statsCalls != 1 {
		t.Fatalf("startup calls = audit:%d stats:%d, want 1/1", store.auditCalls, store.statsCalls)
	}

	if err := handlers[job.KindLinkRiskScan](context.Background(), job.Job{Payload: []byte(`{"link_id":1,"code":"AbC12345","url":"https://evil.example/a"}`)}); err != nil {
		t.Fatalf("risk handler: %v", err)
	}
	if err := handlers[job.KindLinkRiskScan](context.Background(), job.Job{Payload: []byte(`{"link_id":2,"code":"AbC12346","url":"https://docs.github.com/en?q=malware-payload"}`)}); err != nil {
		t.Fatalf("risk handler allowed host: %v", err)
	}
	if err := handlers[job.KindWebhookDeliver](context.Background(), job.Job{Payload: []byte(`{"webhook_id":1,"event_id":"evt-1","event":"link.created","data":{}}`)}); !job.IsSkipped(err) {
		t.Fatalf("webhook handler on missing target = %v, want job.Skip", err)
	}
	if err := handlers[job.KindInvitationEmail](context.Background(), job.Job{Payload: []byte(`{"invitation_id":1}`)}); !job.IsSkipped(err) {
		t.Fatalf("email handler on missing invitation = %v, want job.Skip", err)
	}
	purgeTenantID := int64(42)
	if err := handlers[job.KindLinkPurgeStats](context.Background(), job.Job{TenantID: &purgeTenantID, Payload: []byte(`{"link_id":7}`)}); err != nil {
		t.Fatalf("purge stats handler: %v", err)
	}
	if olapPurgedTenantID != 42 || olapPurgedID != 7 {
		t.Fatalf("olapPurge = (tenant=%d, link=%d), want (42, 7)", olapPurgedTenantID, olapPurgedID)
	}
	olapPurgedTenantID, olapPurgedID = 0, 0
	if err := handlers[job.KindLinkPurgeStats](context.Background(), job.Job{Payload: []byte(`{"link_id":8}`)}); !job.IsPermanent(err) {
		t.Fatalf("purge stats missing tenant_id with olapPurge = %v, want job.Permanent", err)
	}
	if olapPurgedTenantID != 0 || olapPurgedID != 0 {
		t.Fatalf("olapPurge unexpectedly invoked without tenant_id: (%d, %d)", olapPurgedTenantID, olapPurgedID)
	}
	if err := handlers[job.KindLinkBulkImport](context.Background(), job.Job{Payload: []byte(`{"import_job_id":9,"tenant_id":1}`)}); !job.IsSkipped(err) {
		t.Fatalf("bulk import handler on missing job = %v, want job.Skip", err)
	}
	if err := handlers[job.KindTenantPurge](context.Background(), job.Job{Payload: []byte(`{"tenant_id":11}`)}); err != nil {
		t.Fatalf("tenant purge handler: %v", err)
	}
	if store.banCalls != 1 || store.whReads != 1 || store.emailReads != 1 || store.purgeCalls != 1 || store.bulkImportReads != 1 || store.tenantPurgeCalls != 1 {
		t.Fatalf("handler calls = ban:%d wh:%d email:%d purge:%d bulkImport:%d tenantPurge:%d, want all 1",
			store.banCalls, store.whReads, store.emailReads, store.purgeCalls, store.bulkImportReads, store.tenantPurgeCalls)
	}

	names := make([]string, 0, len(periodic))
	for _, p := range periodic {
		names = append(names, p.Name)
		if p.Name == "otp.cleanup" || p.Name == "stats_partitions.maintain" || p.Name == "idempotency_keys.cleanup" || p.Name == "import_jobs.cleanup" {
			if _, err := p.Run(context.Background()); err != nil {
				t.Fatalf("%s: %v", p.Name, err)
			}
		}
	}
	if store.otpClean != 1 || store.hourlyDropCalls != 1 || store.idemClean != 1 || store.bulkImportClean != 1 {
		t.Fatalf("periodic calls = otp:%d hourlyDrop:%d idem:%d bulkImport:%d, want all 1", store.otpClean, store.hourlyDropCalls, store.idemClean, store.bulkImportClean)
	}
	for _, want := range []string{
		"sessions.cleanup_expired",
		"sessions.cleanup_revoked",
		"jobs.cleanup_done",
		"jobs.cleanup_dead",
		"links.cleanup_trashed",
		"invitations.cleanup",
		"idempotency_keys.cleanup",
		"audit_partitions.maintain",
		"otp.cleanup",
		"webhooks.cleanup_deliveries",
		"stats_partitions.maintain",
		"import_jobs.cleanup",
	} {
		if !slices.Contains(names, want) {
			t.Errorf("missing periodic task %q in %v", want, names)
		}
	}
}

func TestAssembleWorkerModulesDisabledReturnSkipWithoutSideEffects(t *testing.T) {
	store := &stubWorkerStore{}

	assembled, err := assembleWorkerModules(
		coreWorkerModule{
			store:               store,
			identity:            store,
			tenantPurgeSteps:    []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}},
			jobs:                store,
			idempotency:         store,
			audit:               store,
			cleanupInterval:     time.Hour,
			sessionRetention:    time.Hour,
			doneJobRetention:    time.Hour,
			deadJobRetention:    time.Hour,
			invitationRetention: time.Hour,
			auditRetentionDays:  180,
		},
		otpWorkerModule{cleaner: store, cleanupInterval: time.Hour, retention: 24 * time.Hour},
		riskWorkerModule{enabled: false, banner: store},
		webhookWorkerModule{secretKey: "", store: store, cleanupInterval: time.Hour, retention: time.Hour},
		emailWorkerModule{smtp: mailer.SMTPConfig{}, store: store},
		analyticsWorkerModule{enabled: false, store: store, cleanupInterval: time.Hour, retentionDays: 90},
	)
	if err != nil {
		t.Fatalf("assembleWorkerModules: %v", err)
	}
	handlers, periodic := assembled.handlers, assembled.periodic

	if err := assembled.runStartup(context.Background()); err != nil {
		t.Fatalf("runStartup with analytics disabled: %v", err)
	}
	if store.auditCalls != 1 || store.statsCalls != 0 {
		t.Fatalf("startup calls with analytics disabled = audit:%d stats:%d, want 1/0", store.auditCalls, store.statsCalls)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := assembled.runStartup(canceledCtx); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "audit_partitions.ensure") {
		t.Fatalf("runStartup(canceled) = %v, want context.Canceled wrapped with hook name", err)
	}
	if store.auditCalls != 1 || store.statsCalls != 0 {
		t.Fatalf("runStartup(canceled) ran hooks: audit:%d stats:%d, want 1/0", store.auditCalls, store.statsCalls)
	}

	// 关闭的特性必须仍注册对应 kind 并记日志返回 job.Skip，防止残留任务落入 dead。
	disabledKinds := []struct {
		kind    string
		feature string
	}{
		{job.KindLinkRiskScan, "risk_scan"},
		{job.KindWebhookDeliver, "webhooks"},
		{job.KindInvitationEmail, "email"},
		{job.KindLinkPurgeStats, "analytics"},
	}
	for _, tc := range disabledKinds {
		h, ok := handlers[tc.kind]
		if !ok {
			t.Fatalf("missing disabled skip handler for %q", tc.kind)
		}
		ctx, jobEv := logx.WithJobEvent(context.Background())
		err := h(ctx, job.Job{Kind: tc.kind, Payload: []byte(`{"link_id":1,"code":"AbC12345"}`)})
		if !job.IsSkipped(err) {
			t.Errorf("%s error = %v, want job.Skip", tc.kind, err)
		}
		if job.IsPermanent(err) {
			t.Errorf("%s error must not be job.Permanent", tc.kind)
		}
		if !strings.Contains(err.Error(), tc.feature) {
			t.Errorf("%s skip reason = %q, want feature name %q", tc.kind, err.Error(), tc.feature)
		}
		var sawFeature bool
		for _, a := range jobEv.Attrs() {
			if a.Key == "feature" && a.Value.String() == tc.feature {
				sawFeature = true
			}
		}
		if !sawFeature {
			t.Errorf("job event attrs missing feature=%s: %+v", tc.feature, jobEv.Attrs())
		}
	}
	if store.banCalls != 0 || store.whReads != 0 || store.emailReads != 0 || store.purgeCalls != 0 || store.whClean != 0 || store.statsCalls != 0 {
		t.Fatalf("disabled modules produced unexpected side effects: ban=%d wh=%d email=%d purge=%d whClean=%d stats=%d",
			store.banCalls, store.whReads, store.emailReads, store.purgeCalls, store.whClean, store.statsCalls)
	}

	// 关闭 webhooks 与 analytics 后，不再注册它们的周期维护任务，但审计分区与 OTP 清理保持启用。
	names := make([]string, 0, len(periodic))
	for _, p := range periodic {
		names = append(names, p.Name)
	}
	if slices.Contains(names, "webhooks.cleanup_deliveries") {
		t.Errorf("disabled webhooks still registered periodic cleanup: %v", names)
	}
	if slices.Contains(names, "stats_partitions.maintain") {
		t.Errorf("disabled analytics still registered stats partition maintenance: %v", names)
	}
	if !slices.Contains(names, "audit_partitions.maintain") || !slices.Contains(names, "otp.cleanup") {
		t.Errorf("core maintenance tasks missing: %v", names)
	}
}

type tenantPurgeFuncStore struct {
	stubWorkerStore
	ensureFn func(ctx context.Context, tenantID int64) error
	purgeFn  func(ctx context.Context, tenantID int64, limit int) (int64, error)
}

func (s *tenantPurgeFuncStore) EnsureTenantSoftDeleted(ctx context.Context, tenantID int64) error {
	if s.ensureFn != nil {
		return s.ensureFn(ctx, tenantID)
	}
	return nil
}

func (s *tenantPurgeFuncStore) purgeStep(ctx context.Context, tenantID int64, limit int) (int64, error) {
	s.tenantPurgeCalls++
	if s.purgeFn != nil {
		return s.purgeFn(ctx, tenantID, limit)
	}
	return 0, nil
}

func TestTenantPurgeWorkerHandlerBoundaries(t *testing.T) {
	t.Run("missing tenant_id returns permanent without touching store or steps", func(t *testing.T) {
		store := &tenantPurgeFuncStore{}
		assembled, err := assembleWorkerModules(coreWorkerModule{
			store: store, identity: store,
			tenantPurgeSteps: []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}},
			jobs:             store, idempotency: store, audit: store,
			cleanupInterval: time.Hour, auditRetentionDays: 180,
		})
		if err != nil {
			t.Fatalf("assembleWorkerModules: %v", err)
		}
		err = assembled.handlers[job.KindTenantPurge](context.Background(), job.Job{Payload: []byte(`{"tenant_id":0}`)})
		if !job.IsPermanent(err) {
			t.Fatalf("err = %v, want job.Permanent", err)
		}
		if store.tenantPurgeCalls != 0 {
			t.Fatalf("tenantPurgeCalls = %d, want 0", store.tenantPurgeCalls)
		}
	})

	t.Run("active or missing tenant returns job.Skip with zero downstream step calls", func(t *testing.T) {
		store := &tenantPurgeFuncStore{
			ensureFn: func(context.Context, int64) error {
				return identitypg.ErrTenantNotSoftDeleted
			},
		}
		assembled, err := assembleWorkerModules(coreWorkerModule{
			store: store, identity: store,
			tenantPurgeSteps: []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}},
			jobs:             store, idempotency: store, audit: store,
			cleanupInterval: time.Hour, auditRetentionDays: 180,
		})
		if err != nil {
			t.Fatalf("assembleWorkerModules: %v", err)
		}
		err = assembled.handlers[job.KindTenantPurge](context.Background(), job.Job{Payload: []byte(`{"tenant_id":5}`)})
		if !job.IsSkipped(err) {
			t.Fatalf("err = %v, want job.Skip", err)
		}
		if store.tenantPurgeCalls != 0 {
			t.Fatalf("downstream step calls = %d, want 0", store.tenantPurgeCalls)
		}
	})

	t.Run("defers when full batch limit reached across max batches", func(t *testing.T) {
		store := &tenantPurgeFuncStore{
			purgeFn: func(_ context.Context, _ int64, limit int) (int64, error) {
				return int64(limit), nil
			},
		}
		assembled, err := assembleWorkerModules(coreWorkerModule{
			store: store, identity: store,
			tenantPurgeSteps: []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}},
			jobs:             store, idempotency: store, audit: store,
			cleanupInterval: time.Hour, auditRetentionDays: 180,
		})
		if err != nil {
			t.Fatalf("assembleWorkerModules: %v", err)
		}
		err = assembled.handlers[job.KindTenantPurge](context.Background(), job.Job{Payload: []byte(`{"tenant_id":5}`)})
		delay, ok := job.DeferDelay(err)
		if !ok || delay != purgeStatsDeferDelay {
			t.Fatalf("err = %v, want job.Defer(%v)", err, purgeStatsDeferDelay)
		}
		if store.tenantPurgeCalls != maxPurgeStatsBatchesPerRun {
			t.Fatalf("tenantPurgeCalls = %d, want %d", store.tenantPurgeCalls, maxPurgeStatsBatchesPerRun)
		}
	})

	t.Run("ordered steps share remaining budget and short-circuit on step error", func(t *testing.T) {
		var (
			order       []string
			gotLimits   []int
			thirdCalls  int
			stepFailure = errors.New("db write timeout")
		)
		steps := []TenantPurgeStep{
			{
				Name: "first",
				PurgeBatch: func(_ context.Context, _ int64, limit int) (int64, error) {
					order = append(order, "first")
					gotLimits = append(gotLimits, limit)
					return 4, nil
				},
			},
			{
				Name: "second",
				PurgeBatch: func(_ context.Context, _ int64, limit int) (int64, error) {
					order = append(order, "second")
					gotLimits = append(gotLimits, limit)
					return 6, nil
				},
			},
			{
				Name: "third",
				PurgeBatch: func(_ context.Context, _ int64, limit int) (int64, error) {
					thirdCalls++
					order = append(order, "third")
					gotLimits = append(gotLimits, limit)
					return 0, nil
				},
			},
		}
		n, err := runTenantPurgeBatch(context.Background(), func(context.Context, int64) error { return nil }, steps, 9, 10)
		if err != nil || n != 10 {
			t.Fatalf("runTenantPurgeBatch = (%d, %v), want (10, nil)", n, err)
		}
		if !slices.Equal(order, []string{"first", "second"}) || !slices.Equal(gotLimits, []int{10, 6}) || thirdCalls != 0 {
			t.Fatalf("order=%v limits=%v thirdCalls=%d, want [first second]/[10 6]/0", order, gotLimits, thirdCalls)
		}

		var afterErrCalls int
		errSteps := []TenantPurgeStep{
			{Name: "partial_ok", PurgeBatch: func(context.Context, int64, int) (int64, error) { return 2, nil }},
			{Name: "broken", PurgeBatch: func(context.Context, int64, int) (int64, error) { return 0, stepFailure }},
			{Name: "unreached", PurgeBatch: func(context.Context, int64, int) (int64, error) { afterErrCalls++; return 1, nil }},
		}
		nErr, err := runTenantPurgeBatch(context.Background(), func(context.Context, int64) error { return nil }, errSteps, 9, 10)
		if !errors.Is(err, stepFailure) || !strings.Contains(err.Error(), "broken") || nErr != 2 || afterErrCalls != 0 {
			t.Fatalf("short-circuit = (%d, %v, afterErrCalls=%d)", nErr, err, afterErrCalls)
		}
	})
}

func TestAssembleWorkerModulesValidation(t *testing.T) {
	store := &stubWorkerStore{}

	tests := []struct {
		name    string
		modules []WorkerModule
	}{
		{
			name:    "nil core store",
			modules: []WorkerModule{coreWorkerModule{identity: store, tenantPurgeSteps: []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}}, jobs: store, idempotency: store, audit: store, cleanupInterval: time.Hour, auditRetentionDays: 180}},
		},
		{
			name:    "nil identity store",
			modules: []WorkerModule{coreWorkerModule{store: store, tenantPurgeSteps: []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}}, jobs: store, idempotency: store, audit: store, cleanupInterval: time.Hour, auditRetentionDays: 180}},
		},
		{
			name:    "empty tenant purge steps",
			modules: []WorkerModule{coreWorkerModule{store: store, identity: store, jobs: store, idempotency: store, audit: store, cleanupInterval: time.Hour, auditRetentionDays: 180}},
		},
		{
			name:    "nil job store",
			modules: []WorkerModule{coreWorkerModule{store: store, identity: store, tenantPurgeSteps: []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}}, idempotency: store, audit: store, cleanupInterval: time.Hour, auditRetentionDays: 180}},
		},
		{
			name:    "nil idempotency store",
			modules: []WorkerModule{coreWorkerModule{store: store, identity: store, tenantPurgeSteps: []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}}, jobs: store, audit: store, cleanupInterval: time.Hour, auditRetentionDays: 180}},
		},
		{
			name:    "nil audit store",
			modules: []WorkerModule{coreWorkerModule{store: store, identity: store, tenantPurgeSteps: []TenantPurgeStep{{Name: "stub", PurgeBatch: store.purgeStep}}, jobs: store, idempotency: store, cleanupInterval: time.Hour, auditRetentionDays: 180}},
		},
		{
			name:    "nil otp cleaner",
			modules: []WorkerModule{otpWorkerModule{cleanupInterval: time.Hour, retention: time.Hour}},
		},
		{
			name:    "enabled risk module with nil banner",
			modules: []WorkerModule{riskWorkerModule{enabled: true}},
		},
		{
			name:    "enabled webhook module with nil store",
			modules: []WorkerModule{webhookWorkerModule{secretKey: testWebhookSecretHex, cleanupInterval: time.Hour}},
		},
		{
			name:    "enabled webhook module with invalid secret key",
			modules: []WorkerModule{webhookWorkerModule{secretKey: "not-hex", store: store, cleanupInterval: time.Hour}},
		},
		{
			name:    "enabled email module with nil store",
			modules: []WorkerModule{emailWorkerModule{smtp: mailer.SMTPConfig{Host: "smtp.example.com", From: "noreply@example.com"}}},
		},
		{
			name:    "enabled email module with invalid smtp config",
			modules: []WorkerModule{emailWorkerModule{smtp: mailer.SMTPConfig{Host: "smtp.example.com"}, store: store}},
		},
		{
			name:    "enabled analytics module with nil store",
			modules: []WorkerModule{analyticsWorkerModule{enabled: true, cleanupInterval: time.Hour, retentionDays: 90}},
		},
		{
			name:    "bulkimport module with nil store",
			modules: []WorkerModule{bulkImportWorkerModule{cleanupInterval: time.Hour}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := assembleWorkerModules(tt.modules...); err == nil {
				t.Fatalf("assembleWorkerModules(%s) = nil, want error", tt.name)
			}
		})
	}
}

func TestInitOTPAuthMethods(t *testing.T) {
	store := stubOTPConsoleStore{}

	m, err := initPhoneOTPAuthMethod(PhoneOTPConfig{}, store, nil, nil, nil, nil)
	if err != nil || m != nil {
		t.Fatalf("disabled initPhoneOTPAuthMethod = (%v, %v), want (nil, nil)", m, err)
	}

	m, err = initPhoneOTPAuthMethod(PhoneOTPConfig{Provider: sms.ProviderLog}, store, nil, nil, nil, nil)
	if err != nil || m == nil || m.Descriptor().Kind != console.AuthFlowPhoneOTP {
		t.Fatalf("log initPhoneOTPAuthMethod = (%v, %v)", m, err)
	}

	// webhook 指向回环地址且无测试 allowlist 时必须在启动期拒绝。
	if _, err := initPhoneOTPAuthMethod(PhoneOTPConfig{
		Provider:   sms.ProviderWebhook,
		WebhookURL: "http://127.0.0.1:18092/sms",
	}, store, nil, nil, nil, nil); err == nil {
		t.Fatal("webhook loopback without allowlist = nil, want error")
	}

	// 显式 allowTestHosts 放行后构造成功。
	m, err = initPhoneOTPAuthMethod(PhoneOTPConfig{
		Provider:   sms.ProviderWebhook,
		WebhookURL: "http://127.0.0.1:18092/sms",
	}, store, nil, nil, []string{"127.0.0.1:18092"}, nil)
	if err != nil || m == nil || m.Descriptor().SendCodeURL != "/api/v1/auth/phone/send-code" {
		t.Fatalf("webhook with allowlist = (%v, %v)", m, err)
	}

	em, err := initEmailOTPAuthMethod(EmailOTPConfig{}, mailer.SMTPConfig{}, store, nil, nil, nil)
	if err != nil || em != nil {
		t.Fatalf("disabled initEmailOTPAuthMethod = (%v, %v), want (nil, nil)", em, err)
	}

	em, err = initEmailOTPAuthMethod(EmailOTPConfig{Provider: mailer.ProviderLog}, mailer.SMTPConfig{}, store, nil, nil, nil)
	if err != nil || em == nil || em.Descriptor().Kind != console.AuthFlowEmailOTP {
		t.Fatalf("log initEmailOTPAuthMethod = (%v, %v)", em, err)
	}

	if _, err := initEmailOTPAuthMethod(EmailOTPConfig{Provider: mailer.ProviderSMTP}, mailer.SMTPConfig{}, store, nil, nil, nil); err == nil {
		t.Fatal("email otp smtp without host = nil, want error")
	}

	em, err = initEmailOTPAuthMethod(EmailOTPConfig{Provider: mailer.ProviderSMTP}, mailer.SMTPConfig{
		Host: "smtp.example.com",
		Port: 587,
		From: "noreply@example.com",
	}, store, nil, nil, nil)
	if err != nil || em == nil || em.Descriptor().SendCodeURL != "/api/v1/auth/email/send-code" {
		t.Fatalf("smtp initEmailOTPAuthMethod = (%v, %v)", em, err)
	}
}

type auditCaptureWorkerModule struct {
	gotMeta audit.Meta
	hasMeta bool
}

func (m *auditCaptureWorkerModule) Name() string { return "audit_capture" }

func (m *auditCaptureWorkerModule) RegisterWorker(r WorkerRegistrar) error {
	r.Handle("test.audit", func(ctx context.Context, _ job.Job) error {
		m.gotMeta, m.hasMeta = audit.MetaFrom(ctx)
		return nil
	})
	return nil
}

func TestWorkerRegistryInjectsSystemAuditMeta(t *testing.T) {
	mod := &auditCaptureWorkerModule{}
	assembled, err := assembleWorkerModules(mod)
	if err != nil {
		t.Fatalf("assembleWorkerModules: %v", err)
	}
	h := assembled.handlers["test.audit"]
	if h == nil {
		t.Fatal("missing test.audit handler")
	}

	if err := h(context.Background(), job.Job{ID: 42, Kind: "test.audit"}); err != nil {
		t.Fatalf("handler err = %v", err)
	}
	if !mod.hasMeta || mod.gotMeta.ActorKind != audit.ActorSystem || mod.gotMeta.ActorID != nil || mod.gotMeta.RequestID != "job:42" {
		t.Fatalf("injected audit meta = (%+v, %v), want system job:42", mod.gotMeta, mod.hasMeta)
	}

	// 不覆盖调用方已注入的合法元数据。
	mod.hasMeta = false
	preset := audit.WithMeta(context.Background(), audit.OperatorMeta("cli:ops"))
	if err := h(preset, job.Job{ID: 42, Kind: "test.audit"}); err != nil {
		t.Fatalf("handler err with preset meta = %v", err)
	}
	if !mod.hasMeta || mod.gotMeta.ActorKind != audit.ActorOperator || mod.gotMeta.RequestID != "cli:ops" {
		t.Fatalf("preset audit meta = (%+v, %v), want operator cli:ops", mod.gotMeta, mod.hasMeta)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type stubJobQueue struct {
	mu        sync.Mutex
	pending   []job.Job
	completed []int64
	retried   []int64
	dead      []int64
	doneOnce  sync.Once
	doneCh    chan struct{}
	wantDone  int
}

func (q *stubJobQueue) Claim(_ context.Context, p job.ClaimParams) ([]job.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) == 0 || len(p.Kinds) == 0 {
		return nil, nil
	}
	var out, rest []job.Job
	for _, j := range q.pending {
		if len(out) < p.Limit && slices.Contains(p.Kinds, j.Kind) {
			out = append(out, j)
			continue
		}
		rest = append(rest, j)
	}
	q.pending = rest
	return out, nil
}

func (q *stubJobQueue) Complete(_ context.Context, id int64, _ string, _ int64) error {
	q.mu.Lock()
	q.completed = append(q.completed, id)
	done := len(q.completed) >= q.wantDone
	q.mu.Unlock()
	if done && q.doneCh != nil {
		q.doneOnce.Do(func() { close(q.doneCh) })
	}
	return nil
}

func (q *stubJobQueue) Retry(_ context.Context, p job.RetryParams) error {
	q.mu.Lock()
	q.retried = append(q.retried, p.ID)
	q.mu.Unlock()
	return nil
}

func (q *stubJobQueue) Dead(_ context.Context, id int64, _ string, _ int64, _ string) error {
	q.mu.Lock()
	q.dead = append(q.dead, id)
	q.mu.Unlock()
	return nil
}

func (q *stubJobQueue) ReapExpired(context.Context, time.Duration, int) ([]job.ReapedRecord, error) {
	return nil, nil
}

func (q *stubJobQueue) OldestPendingAges(context.Context) (map[string]time.Duration, error) {
	return map[string]time.Duration{}, nil
}

/*
TestDisabledWorkerModulesThroughRunnerMarkDoneAndRecordSkippedMetric 验证已关闭后台模块的兜底处理路径：
预置历史 webhook.deliver 与 link.risk_scan pending 任务后，关闭对应开关通过真实 job.Runner 消费，
任务被 disabledSkipHandler 记日志并以 job.Skip 标记为 done，指标记录为 result="skipped"，既不进 dead 也不 Defer。
*/
func TestDisabledWorkerModulesThroughRunnerMarkDoneAndRecordSkippedMetric(t *testing.T) {
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	registry := prometheus.NewRegistry()

	assembled, err := assembleWorkerModules(
		riskWorkerModule{enabled: false},
		webhookWorkerModule{secretKey: ""},
	)
	if err != nil {
		t.Fatalf("assembleWorkerModules: %v", err)
	}
	handlers := assembled.handlers

	tenantID := int64(42)
	q := &stubJobQueue{
		pending: []job.Job{
			{ID: 101, Kind: job.KindWebhookDeliver, TenantID: &tenantID, Payload: []byte(`{"webhook_id":1}`), Attempts: 1, MaxAttempts: 5, LockVersion: 1},
			{ID: 102, Kind: job.KindLinkRiskScan, TenantID: &tenantID, Payload: []byte(`{"link_id":2}`), Attempts: 1, MaxAttempts: 5, LockVersion: 1},
			{ID: 103, Kind: "export.csv", TenantID: &tenantID, Payload: []byte(`{"format":"csv"}`), Attempts: 0, MaxAttempts: 5, LockVersion: 0},
		},
		doneCh:   make(chan struct{}),
		wantDone: 2,
	}

	runner := job.New(q, handlers, logger, registry, job.Options{
		Concurrency:     2,
		PollInterval:    5 * time.Millisecond,
		ReapInterval:    time.Hour,
		MetricsInterval: time.Hour,
		ShutdownTimeout: 2 * time.Second,
	})

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- runner.Run(ctx)
	}()

	select {
	case <-q.doneCh:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for disabled jobs to complete")
	}
	if err := <-runErrCh; err != nil {
		t.Fatalf("runner.Run: %v", err)
	}

	q.mu.Lock()
	pending := slices.Clone(q.pending)
	completed := slices.Clone(q.completed)
	retried := slices.Clone(q.retried)
	dead := slices.Clone(q.dead)
	q.mu.Unlock()

	slices.Sort(completed)
	if !slices.Equal(completed, []int64{101, 102}) {
		t.Fatalf("completed job IDs = %v, want [101 102]", completed)
	}
	if len(pending) != 1 || pending[0].ID != 103 || pending[0].Kind != "export.csv" || pending[0].Attempts != 0 || pending[0].LockVersion != 0 {
		t.Fatalf("remaining pending = %+v, want untouched export.csv (id=103)", pending)
	}
	if len(retried) != 0 || len(dead) != 0 {
		t.Fatalf("disabled jobs must not retry or dead: retried=%v dead=%v", retried, dead)
	}

	for _, tc := range []struct {
		kind    string
		feature string
	}{
		{job.KindWebhookDeliver, "webhooks"},
		{job.KindLinkRiskScan, "risk_scan"},
	} {
		if got := counterValue(t, registry, "ori_jobs_processed_total", map[string]string{"kind": tc.kind, "result": "skipped"}); got != 1 {
			t.Errorf("ori_jobs_processed_total{kind=%q,result=skipped} = %v, want 1", tc.kind, got)
		}
		if got := counterValue(t, registry, "ori_jobs_processed_total", map[string]string{"kind": tc.kind, "result": "dead"}); got != 0 {
			t.Errorf("ori_jobs_processed_total{kind=%q,result=dead} = %v, want 0", tc.kind, got)
		}
		if got := counterValue(t, registry, "ori_jobs_processed_total", map[string]string{"kind": tc.kind, "result": "retry"}); got != 0 {
			t.Errorf("ori_jobs_processed_total{kind=%q,result=retry} = %v, want 0", tc.kind, got)
		}
	}

	logs := logBuf.String()
	for _, want := range []string{"result=skipped", `skip_reason="feature disabled: webhooks"`, `skip_reason="feature disabled: risk_scan"`, "feature=webhooks", "feature=risk_scan", "job_id=101", "job_id=102"} {
		if !strings.Contains(logs, want) {
			t.Errorf("runner logs missing %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "job skipped because feature is disabled") {
		t.Errorf("disabledSkipHandler should not emit duplicate info log alongside canonical job log:\n%s", logs)
	}
}

func counterValue(t *testing.T, reg *prometheus.Registry, metricName string, wantLabels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelsMatch(m.GetLabel(), wantLabels) {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func labelsMatch(pairs []*dto.LabelPair, want map[string]string) bool {
	if len(pairs) != len(want) {
		return false
	}
	for _, lp := range pairs {
		if v, ok := want[lp.GetName()]; !ok || v != lp.GetValue() {
			return false
		}
	}
	return true
}

func TestWorkerStartupContinuesOnNonCancelErrorAndSetsDegradedGauge(t *testing.T) {
	secondRan := false
	errFirst := errors.New("audit ensure lock timeout")
	assembled := assembledWorker{
		startup: []workerStartupHook{
			{
				name: "first",
				run: func(context.Context) error {
					return errFirst
				},
			},
			{
				name: "second",
				run: func(context.Context) error {
					secondRan = true
					return nil
				},
			},
		},
	}

	reg := prometheus.NewRegistry()
	degraded := registerWorkerStartupDegradedGauge(reg)
	runWorkerStartup(context.Background(), context.Background(), assembled, degraded, nil)

	if !secondRan {
		t.Fatal("second startup hook did not run after non-cancel error in first hook")
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	var got float64 = -1
	for _, mf := range families {
		if mf.GetName() == "ori_worker_startup_degraded" && len(mf.GetMetric()) > 0 {
			got = mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	if got != 1 {
		t.Fatalf("ori_worker_startup_degraded = %v, want 1", got)
	}
}

func TestDemoWorkerModule(t *testing.T) {
	disabled, err := assembleWorkerModules(demoWorkerModule{resetInterval: 0})
	if err != nil {
		t.Fatalf("disabled demoWorkerModule: %v", err)
	}
	if len(disabled.periodic) != 0 {
		t.Fatalf("disabled demoWorkerModule registered %d periodic tasks, want 0", len(disabled.periodic))
	}

	var (
		seedCalls      int
		gotReset       bool
		gotSecretKey   string
		invalidatedOut []link.CacheTarget
	)
	enabled, err := assembleWorkerModules(demoWorkerModule{
		resetInterval:    6 * time.Hour,
		webhookSecretKey: testWebhookSecretHex,
		seed: func(_ context.Context, _ *sql.DB, opts demo.SeedOptions) (demo.SeedResult, error) {
			seedCalls++
			gotReset = opts.Reset
			gotSecretKey = opts.WebhookSecretKey
			return demo.SeedResult{
				ResetPerformed: true,
				LinksSeeded:    25,
				DeletedTargets: []link.CacheTarget{
					{Code: "OriDocs1"},
					{Host: "go.acme.com", Code: "AbC123xy"},
				},
			}, nil
		},
		invalidateTargets: func(_ context.Context, targets []link.CacheTarget) {
			invalidatedOut = append(invalidatedOut, targets...)
		},
	})
	if err != nil {
		t.Fatalf("enabled demoWorkerModule: %v", err)
	}
	if len(enabled.periodic) != 1 || enabled.periodic[0].Name != "demo.reset" || enabled.periodic[0].Interval != 6*time.Hour {
		t.Fatalf("enabled periodic = %+v, want single demo.reset (6h)", enabled.periodic)
	}
	evCtx, jobEv := logx.WithJobEvent(context.Background())
	n, err := enabled.periodic[0].Run(evCtx)
	if err != nil {
		t.Fatalf("demo.reset Run: %v", err)
	}
	wantTargets := []link.CacheTarget{
		{Code: "OriDocs1"},
		{Host: "go.acme.com", Code: "AbC123xy"},
	}
	if n != 25 || seedCalls != 1 || !gotReset || gotSecretKey != testWebhookSecretHex ||
		!slices.Equal(invalidatedOut, wantTargets) {
		t.Fatalf("demo.reset state: n=%d seedCalls=%d reset=%v key=%q invalidated=%+v",
			n, seedCalls, gotReset, gotSecretKey, invalidatedOut)
	}
	gotAttrs := make(map[string]any, 2)
	for _, a := range jobEv.Attrs() {
		gotAttrs[a.Key] = a.Value.Any()
	}
	if gotAttrs["deleted_targets"] != int64(2) || gotAttrs["reset_interval"] != "6h0m0s" {
		t.Fatalf("demo.reset JobEvent attrs = %+v, want deleted_targets=2 reset_interval=%q", gotAttrs, "6h0m0s")
	}
}

func TestDomainVerifyWorkerModuleRegistersHandler(t *testing.T) {
	if _, err := assembleWorkerModules(domainVerifyWorkerModule{}); err == nil {
		t.Fatal("expected error when domainVerifyWorkerModule store is nil")
	}
	store := &stubWorkerStore{}
	assembled, err := assembleWorkerModules(domainVerifyWorkerModule{store: store})
	if err != nil {
		t.Fatalf("assemble domainVerifyWorkerModule: %v", err)
	}
	h, ok := assembled.handlers[job.KindDomainVerify]
	if !ok {
		t.Fatalf("missing handler for %q", job.KindDomainVerify)
	}
	err = h(context.Background(), job.Job{
		ID:      1,
		Kind:    job.KindDomainVerify,
		Payload: []byte(`{"domain_id":9,"host":"go.acme.com"}`),
	})
	if !job.IsSkipped(err) || store.domainVerifyReads != 1 {
		t.Fatalf("handler err=%v reads=%d, want skip and 1 store read", err, store.domainVerifyReads)
	}
}

func TestRiskWorkerModuleRegistersFeedsPeriodicTask(t *testing.T) {
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("feed-banned.example\n"))
	}))
	defer feedSrv.Close()

	store := &stubWorkerStore{}
	assembled, err := assembleWorkerModules(riskWorkerModule{
		enabled:      true,
		banner:       store,
		fetchTimeout: time.Second,
		feeds: RiskFeedsConfig{
			RefreshInterval: 30 * time.Minute,
			Timeout:         5 * time.Second,
			MaxEntries:      100,
			Sources: []risk.FeedSource{
				{Name: "test-feed", URL: feedSrv.URL, Format: risk.FeedFormatHost, Reason: link.BanReasonPhishing},
			},
		},
	})
	if err != nil {
		t.Fatalf("assembleWorkerModules: %v", err)
	}
	if len(assembled.periodic) != 1 {
		t.Fatalf("periodic count = %d, want 1", len(assembled.periodic))
	}
	pt := assembled.periodic[0]
	if pt.Name != "risk.feeds.refresh" || pt.Interval != 30*time.Minute || !pt.RunOnStart {
		t.Fatalf("periodic task = %+v, want risk.feeds.refresh / 30m / RunOnStart=true", pt)
	}
	n, err := pt.Run(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("risk.feeds.refresh Run = (%d, %v), want (1, nil)", n, err)
	}

	if err := assembled.handlers[job.KindLinkRiskScan](context.Background(), job.Job{
		ID:      7,
		Payload: []byte(`{"link_id":7,"code":"Feed1234","url":"https://sub.feed-banned.example/login"}`),
	}); err != nil {
		t.Fatalf("risk handler: %v", err)
	}
	if store.banCalls != 1 {
		t.Fatalf("banCalls = %d, want 1 phishing ban from feed", store.banCalls)
	}
}
