package domainjob

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"ori/internal/link"
	"ori/internal/platform/events"
	"ori/internal/platform/job"
)

type fakeDomainStore struct {
	dom              *link.Domain
	getErr           error
	updateCalls      int
	updateCodesCalls int
	activeCodes      []string
	lastID           int64
	lastOK           bool
	lastErrMsg       string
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

func (f *fakeDomainStore) UpdateDomainVerification(_ context.Context, domainID int64, verified bool, errMsg string) (*link.Domain, error) {
	f.updateCalls++
	f.lastID = domainID
	f.lastOK = verified
	f.lastErrMsg = errMsg
	if f.dom == nil {
		return nil, link.ErrDomainNotFound
	}
	cp := *f.dom
	if verified {
		cp.Status = link.DomainStatusVerified
		cp.LastError = ""
	} else {
		cp.Status = link.DomainStatusFailed
		cp.LastError = errMsg
	}
	return &cp, nil
}

func (f *fakeDomainStore) UpdateDomainVerificationWithCodes(ctx context.Context, domainID int64, verified bool, errMsg string) (*link.Domain, []string, error) {
	f.updateCodesCalls++
	dom, err := f.UpdateDomainVerification(ctx, domainID, verified, errMsg)
	if err != nil {
		return nil, nil, err
	}
	return dom, f.activeCodes, nil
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

func (c *fakeDomainCache) InvalidateDomain(_ context.Context, host string, activeCodes []string) {
	c.calls++
	c.hosts = append(c.hosts, host)
	c.lastVerified = false
	c.lastActiveCodes = append([]string(nil), activeCodes...)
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

	// 末次尝试：记录 failed、刷域名缓存并推送 domain.verify_failed。
	if err := h(context.Background(), makeVerifyJob(9, 5, 5)); err != nil {
		t.Fatalf("final attempt err = %v, want nil after recording failed", err)
	}
	if store.updateCalls != 1 || store.lastOK || !strings.Contains(store.lastErrMsg, "not found") {
		t.Fatalf("final update = (calls=%d ok=%v err=%q)", store.updateCalls, store.lastOK, store.lastErrMsg)
	}
	if cache.calls != 1 || len(pub.events) != 1 || pub.events[0].Type != events.EventDomainVerifyFailed {
		t.Fatalf("final side effects cache=%+v events=%+v", cache, pub.events)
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
	if store.updateCodesCalls != 1 {
		t.Fatalf("updateCodesCalls = %d, want 1", store.updateCodesCalls)
	}
	if len(cache.lastActiveCodes) != 2 || cache.lastActiveCodes[0] != "promo" || cache.lastActiveCodes[1] != "docs" {
		t.Fatalf("InvalidateDomain activeCodes = %v, want [promo docs]", cache.lastActiveCodes)
	}
	if cache.lastVerified {
		t.Fatalf("expected cache verified=false on failure")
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
