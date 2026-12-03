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
	dom         *link.Domain
	getErr      error
	updateCalls int
	lastID      int64
	lastOK      bool
	lastErrMsg  string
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
	calls int
	hosts []string
}

func (c *fakeDomainCache) InvalidateDomain(_ context.Context, host string, _ []string) {
	c.calls++
	c.hosts = append(c.hosts, host)
}

type recordingPublisher struct {
	events []events.Event
}

func (p *recordingPublisher) Publish(_ context.Context, ev events.Event) error {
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
	if cache.calls != 1 || len(cache.hosts) != 1 || cache.hosts[0] != "go.acme.com" {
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
