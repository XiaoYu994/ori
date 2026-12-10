package domainjob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"ori/internal/link"
	"ori/internal/platform/events"
	"ori/internal/platform/job"
	"ori/internal/platform/logx"
)

type fakeDomainStore struct {
	dom                 *link.Domain
	getErr              error
	updateCalls         int
	guardedApplied      *bool
	overrideStatusOnOK  link.DomainStatus
	overrideLastErrOnOK string
	activeCodes         []string
	lastID              int64
	lastOK              bool
	lastErrMsg          string
	lastExpectedUpdated time.Time
}

func (f *fakeDomainStore) GetDomainForVerify(context.Context, int64) (*link.Domain, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.dom == nil {
		return nil, link.ErrDomainNotFound
	}
	cp := *f.dom
	return &cp, nil
}

func (f *fakeDomainStore) UpdateDomainVerification(_ context.Context, p link.DomainVerificationParams) (link.DomainVerificationResult, error) {
	f.updateCalls++
	f.lastID = p.DomainID
	f.lastOK = p.Verified
	f.lastErrMsg = p.LastError
	f.lastExpectedUpdated = p.ExpectedUpdatedAt
	if f.dom == nil {
		return link.DomainVerificationResult{}, link.ErrDomainNotFound
	}
	cp := *f.dom
	wasVerified := cp.Status == link.DomainStatusVerified
	if !p.Verified && f.guardedApplied != nil && !*f.guardedApplied {
		return link.DomainVerificationResult{Domain: &cp, Applied: false}, nil
	}
	if p.Verified {
		if f.overrideStatusOnOK != "" {
			cp.Status = f.overrideStatusOnOK
			cp.LastError = f.overrideLastErrOnOK
		} else {
			cp.Status = link.DomainStatusVerified
			cp.LastError = ""
		}
	} else {
		cp.Status = link.DomainStatusFailed
		cp.LastError = p.LastError
	}
	var codes []string
	if !p.Verified && wasVerified {
		codes = f.activeCodes
	}
	return link.DomainVerificationResult{
		Domain:      &cp,
		ActiveCodes: codes,
		WasVerified: wasVerified,
		Applied:     true,
	}, nil
}

type fakeTXTResolver struct {
	calls   int
	gotName string
	fn      func(ctx context.Context, name string) ([]string, error)
}

func (r *fakeTXTResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	r.calls++
	r.gotName = name
	if r.fn != nil {
		return r.fn(ctx, name)
	}
	return nil, nil
}

type fakeDomainCache struct {
	calls           int
	setCalls        int
	hosts           []string
	lastVerified    bool
	lastActiveCodes []string
}

func (c *fakeDomainCache) SetDomainVerified(_ context.Context, host string, verified bool, activeCodes []string) {
	c.setCalls++
	c.calls++
	c.hosts = append(c.hosts, host)
	c.lastVerified = verified
	c.lastActiveCodes = append([]string(nil), activeCodes...)
}

type recordingPublisher struct {
	events       []events.Event
	lastCtxErr   error
	failOnCancel bool
}

func (p *recordingPublisher) Publish(ctx context.Context, ev events.Event) error {
	p.lastCtxErr = ctx.Err()
	if p.failOnCancel && ctx.Err() != nil {
		return ctx.Err()
	}
	p.events = append(p.events, ev)
	return nil
}

func makeVerifyJob(domainID int64, attempts, maxAttempts int) job.Job {
	b, _ := json.Marshal(VerifyPayload{DomainID: domainID, Host: "go.acme.com"})
	return job.Job{
		ID:          11,
		Kind:        job.KindDomainVerify,
		Payload:     b,
		Attempts:    attempts,
		MaxAttempts: maxAttempts,
	}
}

func TestDomainVerifyHandlerSuccess(t *testing.T) {
	store := &fakeDomainStore{dom: &link.Domain{
		ID:                9,
		TenantID:          4,
		Host:              "go.acme.com",
		Status:            link.DomainStatusPending,
		VerificationToken: "ori-verify=abc123",
	}}
	resolver := &fakeTXTResolver{fn: func(context.Context, string) ([]string, error) {
		return []string{"unrelated", "  ori-verify=abc123  "}, nil
	}}
	cache := &fakeDomainCache{}
	pub := &recordingPublisher{}

	h := NewHandler(Options{
		Store:    store,
		Resolver: resolver,
		Cache:    cache,
		Events:   pub,
	})
	if err := h(context.Background(), makeVerifyJob(9, 1, 5)); err != nil {
		t.Fatalf("handler err = %v", err)
	}
	if resolver.calls != 1 || resolver.gotName != "_ori-verify.go.acme.com" {
		t.Fatalf("resolver = (calls=%d name=%q), want (1, _ori-verify.go.acme.com)", resolver.calls, resolver.gotName)
	}
	if store.updateCalls != 1 || !store.lastOK || store.lastErrMsg != "" {
		t.Fatalf("store update = (calls=%d ok=%v err=%q)", store.updateCalls, store.lastOK, store.lastErrMsg)
	}
	if cache.calls != 1 || cache.setCalls != 1 || !cache.lastVerified || len(cache.hosts) != 1 || cache.hosts[0] != "go.acme.com" {
		t.Fatalf("cache = %+v", cache)
	}
	if len(pub.events) != 1 || pub.events[0].Type != events.EventDomainVerified || pub.events[0].ResourceType != events.ResourceDomain {
		t.Fatalf("events = %+v", pub.events)
	}
}

func TestDomainVerifyHandlerRetriesThenFailsOnFinalAttempt(t *testing.T) {
	store := &fakeDomainStore{dom: &link.Domain{
		ID:                9,
		TenantID:          4,
		Host:              "go.acme.com",
		Status:            link.DomainStatusPending,
		VerificationToken: "ori-verify=abc123",
	}}
	resolver := &fakeTXTResolver{fn: func(context.Context, string) ([]string, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "_ori-verify.go.acme.com", IsNotFound: true}
	}}
	cache := &fakeDomainCache{}
	pub := &recordingPublisher{}

	h := NewHandler(Options{
		Store:    store,
		Resolver: resolver,
		Cache:    cache,
		Events:   pub,
	})

	// 非末次尝试：返回普通错误重试，不落库 failed、不推 SSE、不刷缓存。
	err := h(context.Background(), makeVerifyJob(9, 1, 5))
	if err == nil || job.IsPermanent(err) || job.IsSkipped(err) {
		t.Fatalf("non-final err = %v, want retryable err", err)
	}
	if store.updateCalls != 0 || cache.calls != 0 || len(pub.events) != 0 {
		t.Fatalf("unexpected side effects on retryable failure: update=%d cache=%d events=%d", store.updateCalls, cache.calls, len(pub.events))
	}

	// 末次尝试：pending -> failed 记录 failed 并推送 domain.verify_failed，
	// 但绝不得调用 SetDomainVerified(..., false, ...) 驱逐或毒化他租户已验证的同名主机缓存。
	if err := h(context.Background(), makeVerifyJob(9, 5, 5)); err != nil {
		t.Fatalf("final attempt err = %v, want nil after recording failed", err)
	}
	if store.updateCalls != 1 || store.lastOK || !strings.Contains(store.lastErrMsg, "not found") {
		t.Fatalf("final update = (calls=%d ok=%v err=%q)", store.updateCalls, store.lastOK, store.lastErrMsg)
	}
	if cache.calls != 0 || len(pub.events) != 1 || pub.events[0].Type != events.EventDomainVerifyFailed {
		t.Fatalf("pending->failed must not touch cache (got cache=%+v events=%+v)", cache, pub.events)
	}
}

func TestDomainVerifyHandlerContextCancelDoesNotMarkFailed(t *testing.T) {
	store := &fakeDomainStore{dom: &link.Domain{
		ID:                9,
		TenantID:          4,
		Host:              "go.acme.com",
		Status:            link.DomainStatusPending,
		VerificationToken: "ori-verify=abc123",
	}}
	ctx, cancel := context.WithCancel(context.Background())
	resolver := &fakeTXTResolver{fn: func(context.Context, string) ([]string, error) {
		cancel()
		return nil, context.Canceled
	}}
	pub := &recordingPublisher{}

	h := NewHandler(Options{Store: store, Resolver: resolver, Events: pub, DNSTimeout: time.Second})
	if err := h(ctx, makeVerifyJob(9, 5, 5)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v, want context.Canceled", err)
	}
	if store.updateCalls != 0 || len(pub.events) != 0 {
		t.Fatalf("cancel produced unexpected side effects: update=%d events=%d", store.updateCalls, len(pub.events))
	}
}

func TestDomainVerifyHandlerSkipsDeletedDomainAndRejectsBadPayload(t *testing.T) {
	resolver := &fakeTXTResolver{}
	store := &fakeDomainStore{getErr: link.ErrDomainNotFound}
	h := NewHandler(Options{Store: store, Resolver: resolver})

	if err := h(context.Background(), makeVerifyJob(9, 1, 5)); !job.IsSkipped(err) {
		t.Fatalf("deleted domain err = %v, want job.Skip", err)
	}
	if err := h(context.Background(), makeVerifyJob(0, 1, 5)); !job.IsPermanent(err) {
		t.Fatalf("bad payload err = %v, want job.Permanent", err)
	}
	if resolver.calls != 0 || store.updateCalls != 0 {
		t.Fatalf("expected 0 resolver/update calls, got resolver=%d update=%d", resolver.calls, store.updateCalls)
	}
}

func TestDomainVerifyFailureSanitizesDNSErrorAndClearsActiveCodes(t *testing.T) {
	store := &fakeDomainStore{
		dom: &link.Domain{
			ID:                19,
			TenantID:          4,
			Host:              "go.acme.com",
			Status:            link.DomainStatusVerified,
			VerificationToken: "ori-verify=abc123",
		},
		activeCodes: []string{"promo", "docs"},
	}
	resolver := &fakeTXTResolver{fn: func(context.Context, string) ([]string, error) {
		return nil, &net.DNSError{
			Err:       "read udp 10.244.0.9:51234->10.96.0.10:53: i/o timeout",
			Name:      "_ori-verify.go.acme.com",
			Server:    "10.96.0.10:53",
			IsTimeout: true,
		}
	}}
	cache := &fakeDomainCache{}
	pub := &recordingPublisher{}

	h := NewHandler(Options{
		Store:    store,
		Resolver: resolver,
		Cache:    cache,
		Events:   pub,
	})
	if err := h(context.Background(), makeVerifyJob(19, 5, 5)); err != nil {
		t.Fatalf("handler err = %v", err)
	}
	if store.updateCalls != 1 {
		t.Fatalf("updateCalls = %d, want 1", store.updateCalls)
	}
	if cache.calls != 1 || cache.setCalls != 1 || cache.lastVerified {
		t.Fatalf("verified->failed cache = %+v, want single SetDomainVerified(false)", cache)
	}
	if len(cache.lastActiveCodes) != 2 || cache.lastActiveCodes[0] != "promo" || cache.lastActiveCodes[1] != "docs" {
		t.Fatalf("SetDomainVerified activeCodes = %v, want [promo docs]", cache.lastActiveCodes)
	}
	for _, secret := range []string{"10.96.0.10", "10.244.0.9", ":53", "udp"} {
		if strings.Contains(store.lastErrMsg, secret) {
			t.Fatalf("last_error leaked internal resolver info %q: %q", secret, store.lastErrMsg)
		}
		if sseErr, _ := pub.events[0].Data["error"].(string); strings.Contains(sseErr, secret) {
			t.Fatalf("SSE error leaked internal resolver info %q: %q", secret, sseErr)
		}
	}
	if !strings.Contains(store.lastErrMsg, "timed out") {
		t.Fatalf("last_error = %q, want sanitized timeout message", store.lastErrMsg)
	}

	// 非超时的 *net.DNSError（如 server misbehaving）同样不得泄露解析器地址。
	nonTimeoutReason := formatVerifyFailureReason("_ori-verify.go.acme.com", nil, &net.DNSError{
		Err:    "server misbehaving",
		Name:   "_ori-verify.go.acme.com",
		Server: "127.0.0.53:53",
	})
	if strings.Contains(nonTimeoutReason, "127.0.0.53") || strings.Contains(nonTimeoutReason, ":53") {
		t.Fatalf("non-timeout DNSError leaked resolver IP: %q", nonTimeoutReason)
	}
	if nonTimeoutReason != "DNS TXT lookup failed for _ori-verify.go.acme.com" {
		t.Fatalf("nonTimeoutReason = %q", nonTimeoutReason)
	}
}

func TestPublishDomainEventUsesBestEffortWhenParentCtxCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pub := &recordingPublisher{failOnCancel: true}

	publishDomainEvent(ctx, nil, pub, &link.Domain{ID: 7, TenantID: 3, Host: "go.acme.com"}, events.EventDomainVerified, "verified", map[string]any{"host": "go.acme.com"})
	if len(pub.events) != 1 || pub.lastCtxErr != nil {
		t.Fatalf("PublishBestEffort should decouple canceled parent ctx: events=%d ctxErr=%v", len(pub.events), pub.lastCtxErr)
	}
}

func TestDomainVerifyHandlerHostConflictDoesNotInvalidateOtherOrgCache(t *testing.T) {
	store := &fakeDomainStore{
		dom: &link.Domain{
			ID:                21,
			TenantID:          5,
			Host:              "go.acme.com",
			Status:            link.DomainStatusPending,
			VerificationToken: "ori-verify=tok21",
		},
		overrideStatusOnOK:  link.DomainStatusFailed,
		overrideLastErrOnOK: "domain is already verified by another organization",
	}
	resolver := &fakeTXTResolver{fn: func(context.Context, string) ([]string, error) {
		return []string{"ori-verify=tok21"}, nil
	}}
	cache := &fakeDomainCache{}
	pub := &recordingPublisher{}

	h := NewHandler(Options{Store: store, Resolver: resolver, Cache: cache, Events: pub})
	if err := h(context.Background(), makeVerifyJob(21, 1, 5)); err != nil {
		t.Fatalf("handler err = %v", err)
	}
	// 严禁清掉或覆盖其他已验证组织的缓存！
	if cache.calls != 0 {
		t.Fatalf("cache.calls = %d, want 0 on cross-tenant verified conflict", cache.calls)
	}
	if len(pub.events) != 1 || pub.events[0].Type != events.EventDomainVerifyFailed {
		t.Fatalf("events = %+v, want single domain.verify_failed", pub.events)
	}
}

func TestDomainVerifyHandlerSkipsSupersededFailureAndStaleBackoffJob(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	// 1. 末次失败写回时发现行已被人工重检更新（applied=false），必须 job.Skip 且零缓存/零 SSE 副作用。
	appliedFalse := false
	store := &fakeDomainStore{
		dom: &link.Domain{
			ID:                22,
			TenantID:          5,
			Host:              "race.acme.com",
			Status:            link.DomainStatusPending,
			VerificationToken: "ori-verify=tok22",
			UpdatedAt:         t0,
		},
		guardedApplied: &appliedFalse,
	}
	resolver := &fakeTXTResolver{fn: func(context.Context, string) ([]string, error) {
		return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
	}}
	cache := &fakeDomainCache{}
	pub := &recordingPublisher{}

	h := NewHandler(Options{Store: store, Resolver: resolver, Cache: cache, Events: pub})
	if err := h(context.Background(), makeVerifyJob(22, 5, 5)); !job.IsSkipped(err) {
		t.Fatalf("superseded failure err = %v, want job.Skip", err)
	}
	if cache.calls != 0 || len(pub.events) != 0 {
		t.Fatalf("superseded failure had side effects: cache=%d events=%d", cache.calls, len(pub.events))
	}

	// 2. 旧的退避重试任务唤醒时，若域名已由更新的人工校验验证通过，应直接跳过且零 DNS 查询。
	resolver2 := &fakeTXTResolver{}
	store2 := &fakeDomainStore{
		dom: &link.Domain{
			ID:                23,
			TenantID:          5,
			Host:              "fast.acme.com",
			Status:            link.DomainStatusVerified,
			VerificationToken: "ori-verify=tok23",
			VerifiedAt:        &t1,
		},
	}
	payload, _ := json.Marshal(VerifyPayload{DomainID: 23, Host: "fast.acme.com", RequestedAt: t0})
	j := job.Job{ID: 33, Kind: job.KindDomainVerify, Payload: payload, Attempts: 2, MaxAttempts: 5}
	h2 := NewHandler(Options{Store: store2, Resolver: resolver2})
	if err := h2(context.Background(), j); !job.IsSkipped(err) {
		t.Fatalf("stale backoff job err = %v, want job.Skip", err)
	}
	if resolver2.calls != 0 || store2.updateCalls != 0 {
		t.Fatalf("stale backoff job had side effects: resolver=%d updates=%d", resolver2.calls, store2.updateCalls)
	}
}

func TestDomainVerifyLogsPreserveRawDNSErrorAndAvoidDuplicateVerifiedInfo(t *testing.T) {
	t.Run("verified sets job attr without emitting duplicate info log", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		store := &fakeDomainStore{dom: &link.Domain{
			ID:                9,
			TenantID:          4,
			Host:              "go.acme.com",
			Status:            link.DomainStatusPending,
			VerificationToken: "ori-verify=abc123",
		}}
		resolver := &fakeTXTResolver{fn: func(context.Context, string) ([]string, error) {
			return []string{"ori-verify=abc123"}, nil
		}}
		h := NewHandler(Options{Store: store, Resolver: resolver, Logger: logger})
		ctx, jobEv := logx.WithJobEvent(context.Background())
		if err := h(ctx, makeVerifyJob(9, 1, 5)); err != nil {
			t.Fatalf("handler err = %v", err)
		}
		if buf.Len() != 0 {
			t.Errorf("verified handler should rely on canonical job log without duplicate info: %s", buf.String())
		}
		var sawOutcome bool
		for _, a := range jobEv.Attrs() {
			if a.Key == "verify_outcome" && a.Value.String() == "verified" {
				sawOutcome = true
			}
		}
		if !sawOutcome {
			t.Errorf("job event attrs missing verify_outcome=verified: %+v", jobEv.Attrs())
		}
	})

	t.Run("retry error and final warn preserve underlying DNS cause while DB and SSE stay sanitized", func(t *testing.T) {
		rawDNS := &net.DNSError{
			Err:    "server misbehaving",
			Name:   "_ori-verify.go.acme.com",
			Server: "10.96.0.10:53",
		}
		store := &fakeDomainStore{dom: &link.Domain{
			ID:                10,
			TenantID:          4,
			Host:              "go.acme.com",
			Status:            link.DomainStatusPending,
			VerificationToken: "ori-verify=abc123",
		}}
		resolver := &fakeTXTResolver{fn: func(context.Context, string) ([]string, error) {
			return nil, rawDNS
		}}
		pub := &recordingPublisher{}
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		h := NewHandler(Options{Store: store, Resolver: resolver, Events: pub, Logger: logger})

		retryErr := h(context.Background(), makeVerifyJob(10, 1, 5))
		if !errors.Is(retryErr, rawDNS) || !strings.Contains(retryErr.Error(), "server misbehaving") {
			t.Fatalf("retry error = %v, want wrapped raw DNS error", retryErr)
		}

		if err := h(context.Background(), makeVerifyJob(10, 5, 5)); err != nil {
			t.Fatalf("final attempt err = %v", err)
		}
		if strings.Contains(store.lastErrMsg, "10.96.0.10") || strings.Contains(store.lastErrMsg, "server misbehaving") {
			t.Fatalf("domains.last_error leaked raw DNS error: %q", store.lastErrMsg)
		}
		var entry map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
			t.Fatalf("decode warn log: %v\n%s", err, buf.String())
		}
		if entry["level"] != "WARN" || !strings.Contains(entry["err"].(string), "server misbehaving") {
			t.Errorf("final failure warn log = %+v, want underlying DNS err", entry)
		}
	})
}
