package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
	"time"

	"ori/internal/audit"
	"ori/internal/console/consolepg"
	"ori/internal/identity"
	"ori/internal/identity/identitypg"
	"ori/internal/link"
	"ori/internal/webhook"
)

type recordingTenantCacheInvalidator struct {
	targetCalls int
	domainCalls int
	targets     []link.CacheTarget
	domainHosts []string
}

func (r *recordingTenantCacheInvalidator) InvalidateTargets(_ context.Context, targets []link.CacheTarget) {
	r.targetCalls++
	r.targets = append(r.targets, targets...)
}

func (r *recordingTenantCacheInvalidator) InvalidateDomain(_ context.Context, host string, _ []string) {
	r.domainCalls++
	r.domainHosts = append(r.domainHosts, host)
}

func TestCrossDomainTenantDissolveAndOrderedPurge(t *testing.T) {
	db := openTestDB(t)
	ctx := audit.WithMeta(context.Background(), audit.SystemMeta("test"))
	if _, err := db.ExecContext(ctx, `TRUNCATE domains, links, tags, link_tags, api_keys, tenants,
    link_clicks_daily, link_clicks_hourly, link_dimension_daily, link_visitors_daily, tenant_dimension_daily,
    users, user_identities, memberships, sessions, invitations, jobs, audit_logs,
    webhooks, webhook_deliveries, otp_challenges, idempotency_keys,
    import_jobs, import_job_errors RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate test tables: %v", err)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	cache := &recordingTenantCacheInvalidator{}
	idStore := newConfiguredIdentityStore(db, StoreFeatures{}, cache)
	pgStore := newConfiguredPostgresStore(db, StoreFeatures{})
	bulkStore := newConfiguredBulkImportStore(db, StoreFeatures{})
	whStore := webhook.NewStore(db)
	idemStore := consolepg.NewIdempotencyStore(db)

	owner, err := idStore.CreateSessionForIdentity(ctx, identity.ExternalIdentity{
		Issuer:        identity.EmailIssuer,
		Subject:       "cross-owner-" + suffix + "@example.com",
		Email:         "cross-owner-" + suffix + "@example.com",
		EmailVerified: true,
		Name:          "Owner",
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateSessionForIdentity: %v", err)
	}
	orgName := "Doomed Cross Org " + suffix
	org, err := idStore.CreateOrgForUser(ctx, owner.User.ID, orgName, 10)
	if err != nil {
		t.Fatalf("CreateOrgForUser: %v", err)
	}

	brandHost := "go-" + suffix + ".acme-dissolve.test"
	var customDomainID int64
	if err := db.QueryRowContext(ctx, `
INSERT INTO domains (tenant_id, host, status, verification_token, verified_at)
VALUES ($1, $2, 'verified', 'ori-verify=0123456789abcdef', now())
RETURNING id
`, org.ID, brandHost).Scan(&customDomainID); err != nil {
		t.Fatalf("seed domain: %v", err)
	}

	act1 := "a1" + suffix[len(suffix)-6:]
	act2 := "a2" + suffix[len(suffix)-6:]
	brandCode := "br" + suffix[len(suffix)-6:]
	bannedCode := "bn" + suffix[len(suffix)-6:]
	if _, err := db.ExecContext(ctx, `
INSERT INTO links (code, url, tenant_id, domain_id) VALUES
    ($1, 'https://example.com/1', $4, NULL),
    ($2, 'https://example.com/2', $4, NULL),
    ($3, 'https://example.com/brand', $4, $5)
`, act1, act2, brandCode, org.ID, customDomainID); err != nil {
		t.Fatalf("seed links: %v", err)
	}
	var linkID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM links WHERE tenant_id = $1 AND code = $2`, org.ID, act1).Scan(&linkID); err != nil {
		t.Fatalf("lookup link id: %v", err)
	}
	var tagID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO tags (tenant_id, name, color) VALUES ($1, $2, 'mint') RETURNING id`, org.ID, "tag-"+suffix).Scan(&tagID); err != nil {
		t.Fatalf("seed tag: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO link_tags (tenant_id, link_id, tag_id) VALUES ($1, $2, $3)`, org.ID, linkID, tagID); err != nil {
		t.Fatalf("seed link_tags: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO links (code, url, tenant_id, banned_at, ban_reason, ban_source)
VALUES ($1, 'https://evil.example', $2, now(), 'phishing', 'operator')
`, bannedCode, org.ID); err != nil {
		t.Fatalf("seed banned link: %v", err)
	}

	var webhookID int64
	if err := db.QueryRowContext(ctx, `
INSERT INTO webhooks (tenant_id, url, events, secret_ciphertext, secret_prefix, enabled)
VALUES ($1, 'https://hooks.example.com/cb', ARRAY['link.created'], decode(repeat('ab', 40), 'hex'), 'whsec_test11', TRUE)
RETURNING id
`, org.ID).Scan(&webhookID); err != nil {
		t.Fatalf("seed webhook: %v", err)
	}
	var jobID int64
	if err := db.QueryRowContext(ctx, `
INSERT INTO jobs (kind, tenant_id, payload)
VALUES ('webhook.deliver', $1, '{}'::jsonb)
RETURNING id
`, org.ID).Scan(&jobID); err != nil {
		t.Fatalf("seed job: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO webhook_deliveries (tenant_id, webhook_id, job_id, delivery_id, event, attempt, status, duration_ms)
VALUES ($1, $2, $3, $4, 'link.created', 1, 'success', 12)
`, org.ID, webhookID, jobID, "dlv-"+suffix); err != nil {
		t.Fatalf("seed webhook_delivery: %v", err)
	}

	var importJobID int64
	if err := db.QueryRowContext(ctx, `
INSERT INTO import_jobs (tenant_id, created_by, actor_kind, actor_id, filename, status, total_rows, finished_at)
VALUES ($1, $2, 'user', $2, 'bulk.csv', 'completed', 1, now())
RETURNING id
`, org.ID, owner.User.ID).Scan(&importJobID); err != nil {
		t.Fatalf("seed import_job: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO import_job_errors (tenant_id, import_job_id, row_number, raw_url, error_code, error_message)
VALUES ($1, $2, 1, 'bad', 'INVALID_URL', 'invalid url')
`, org.ID, importJobID); err != nil {
		t.Fatalf("seed import_job_errors: %v", err)
	}

	keyHash := sha256.Sum256([]byte("idem-key-" + suffix))
	reqHash := sha256.Sum256([]byte("idem-req-" + suffix))
	if _, err := db.ExecContext(ctx, `
INSERT INTO idempotency_keys (scope_kind, scope_id, tenant_id, method_route, key_hash, request_hash, status, expires_at)
VALUES ('tenant', $1, $1, 'POST /api/v1/links', $2, $3, 'in_progress', now() + interval '1 minute')
`, org.ID, keyHash[:], reqHash[:]); err != nil {
		t.Fatalf("seed idempotency_keys: %v", err)
	}

	// 确认名错误回滚：缓存与所有业务域表均不得产生副作用。
	if err := idStore.DeleteOrg(ctx, identity.DeleteOrgParams{
		TenantID: org.ID, ActorUserID: owner.User.ID, ConfirmName: "wrong",
	}); !errors.Is(err, identity.ErrOrgDeleteConfirmMismatch) {
		t.Fatalf("mismatch DeleteOrg err = %v", err)
	}
	if cache.targetCalls != 0 || cache.domainCalls != 0 {
		t.Fatalf("cache invalidator called on rollback: targets=%d domains=%d", cache.targetCalls, cache.domainCalls)
	}

	// 正常解散：通过 TxHook 同事务软删 domains/非封禁 links 并禁用 webhooks，提交后触发缓存失效。
	if err := idStore.DeleteOrg(ctx, identity.DeleteOrgParams{
		TenantID: org.ID, ActorUserID: owner.User.ID, ConfirmName: orgName,
	}); err != nil {
		t.Fatalf("DeleteOrg: %v", err)
	}
	if cache.targetCalls != 1 || cache.domainCalls != 1 || len(cache.domainHosts) != 1 || cache.domainHosts[0] != brandHost {
		t.Fatalf("cache invalidation = targets:%d(%+v) domains:%d(%v)", cache.targetCalls, cache.targets, cache.domainCalls, cache.domainHosts)
	}
	gotTargets := make(map[link.CacheTarget]bool, len(cache.targets))
	for _, tgt := range cache.targets {
		gotTargets[tgt] = true
	}
	for _, want := range []link.CacheTarget{
		{Host: "", Code: act1},
		{Host: "", Code: act2},
		{Host: brandHost, Code: brandCode},
	} {
		if !gotTargets[want] {
			t.Fatalf("cache targets = %+v, missing %+v", cache.targets, want)
		}
	}

	var bannedDeleted, activeNonDeleted, activeDomains, enabledHooks int
	for table, dst := range map[string]*int{
		`SELECT count(*) FROM links WHERE tenant_id = $1 AND banned_at IS NOT NULL AND deleted_at IS NOT NULL`: &bannedDeleted,
		`SELECT count(*) FROM links WHERE tenant_id = $1 AND deleted_at IS NULL AND banned_at IS NULL`:         &activeNonDeleted,
		`SELECT count(*) FROM domains WHERE tenant_id = $1 AND deleted_at IS NULL`:                             &activeDomains,
		`SELECT count(*) FROM webhooks WHERE tenant_id = $1 AND enabled = TRUE`:                                &enabledHooks,
	} {
		if err := db.QueryRowContext(ctx, table, org.ID).Scan(dst); err != nil {
			t.Fatalf("query %s: %v", table, err)
		}
	}
	if bannedDeleted != 0 || activeNonDeleted != 0 || activeDomains != 0 || enabledHooks != 0 {
		t.Fatalf("dissolve cascade mismatch: bannedDeleted=%d activeNonDeleted=%d activeDomains=%d enabledHooks=%d",
			bannedDeleted, activeNonDeleted, activeDomains, enabledHooks)
	}

	// 活跃域名唯一索引必须已释放，新组织可立即重新绑定同名域名。
	otherOrg, err := idStore.CreateOrgForUser(ctx, owner.User.ID, "Successor Org "+suffix, 10)
	if err != nil {
		t.Fatalf("create successor org: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO domains (tenant_id, host, status, verification_token)
VALUES ($1, $2, 'pending', 'ori-verify=fedcba9876543210')
`, otherOrg.ID, brandHost); err != nil {
		t.Fatalf("rebind domain on successor org failed: %v", err)
	}

	// 验证与 worker.go 一致的 5 域有序清理步骤（小批量循环到彻底排空）。
	steps := []TenantPurgeStep{
		{Name: "identity", PurgeBatch: idStore.PurgeTenantBatch},
		{Name: "webhooks", PurgeBatch: whStore.PurgeTenantBatch},
		{Name: "bulk_import", PurgeBatch: bulkStore.PurgeTenantBatch},
		{Name: "links", PurgeBatch: pgStore.PurgeTenantBatch},
		{Name: "idempotency", PurgeBatch: idemStore.PurgeTenantBatch},
	}
	for range 10 {
		n, err := runTenantPurgeBatch(ctx, idStore.EnsureTenantSoftDeleted, steps, org.ID, 3)
		if err != nil {
			t.Fatalf("runTenantPurgeBatch: %v", err)
		}
		if n < 3 {
			break
		}
	}

	// 所有外围控制面表已彻底清理，links 与 org.delete 审计日志按保留策略保留。
	for _, q := range []string{
		`SELECT count(*) FROM memberships WHERE tenant_id = $1`,
		`SELECT count(*) FROM webhook_deliveries WHERE tenant_id = $1`,
		`SELECT count(*) FROM webhooks WHERE tenant_id = $1`,
		`SELECT count(*) FROM import_job_errors WHERE tenant_id = $1`,
		`SELECT count(*) FROM import_jobs WHERE tenant_id = $1`,
		`SELECT count(*) FROM link_tags WHERE tenant_id = $1`,
		`SELECT count(*) FROM tags WHERE tenant_id = $1`,
		`SELECT count(*) FROM domains WHERE tenant_id = $1`,
		`SELECT count(*) FROM idempotency_keys WHERE scope_kind = 'tenant' AND scope_id = $1`,
	} {
		var c int
		if err := db.QueryRowContext(ctx, q, org.ID).Scan(&c); err != nil {
			t.Fatalf("check purge (%s): %v", q, err)
		}
		if c != 0 {
			t.Fatalf("remaining rows for %q = %d, want 0", q, c)
		}
	}
	var linksRemaining, auditsRemaining int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM links WHERE tenant_id = $1`, org.ID).Scan(&linksRemaining); err != nil {
		t.Fatalf("count remaining links: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_logs WHERE tenant_id = $1 AND action = $2`, org.ID, string(audit.ActionOrgDelete)).Scan(&auditsRemaining); err != nil {
		t.Fatalf("count org.delete audit: %v", err)
	}
	if linksRemaining != 4 || auditsRemaining != 1 {
		t.Fatalf("preserved links=%d (want 4), org.delete audit=%d (want 1)", linksRemaining, auditsRemaining)
	}

	// 再次验证 EnsureTenantSoftDeleted 拒绝活跃组织。
	if err := idStore.EnsureTenantSoftDeleted(ctx, otherOrg.ID); !errors.Is(err, identitypg.ErrTenantNotSoftDeleted) {
		t.Fatalf("EnsureTenantSoftDeleted(active) = %v, want ErrTenantNotSoftDeleted", err)
	}
}
