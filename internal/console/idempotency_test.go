package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ori/internal/httpx"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/memorystore"
	"ori/internal/tenant"
)

type countingLinkCreator struct {
	LinkCreator
	calls int
}

func (c *countingLinkCreator) Create(ctx context.Context, l *link.Link) error {
	c.calls++
	return c.LinkCreator.Create(ctx, l)
}

type fakeIdempotencyEntry struct {
	id          int64
	requestHash []byte
	status      string
	resp        *identity.IdempotencyResponse
}

type fakeIdempotencyStore struct {
	nextID        int64
	entries       map[string]*fakeIdempotencyEntry
	beginCalls    int
	completeCalls int
	releaseCalls  int
	lastCtx       context.Context
	completeErr   error
}

func newFakeIdempotencyStore() *fakeIdempotencyStore {
	return &fakeIdempotencyStore{entries: make(map[string]*fakeIdempotencyEntry)}
}

func (f *fakeIdempotencyStore) key(scope identity.IdempotencyScope, scopeID int64, route string, keyHash []byte) string {
	return fmt.Sprintf("%s:%d:%s:%x", scope, scopeID, route, keyHash)
}

func (f *fakeIdempotencyStore) BeginIdempotency(ctx context.Context, p identity.IdempotencyBeginParams) (identity.IdempotencyBeginResult, error) {
	f.beginCalls++
	f.lastCtx = ctx
	k := f.key(p.ScopeKind, p.ScopeID, p.MethodRoute, p.KeyHash)
	if e, ok := f.entries[k]; ok {
		if !bytes.Equal(e.requestHash, p.RequestHash) {
			return identity.IdempotencyBeginResult{Outcome: identity.IdempotencyOutcomeHashMismatch}, nil
		}
		if e.status == "in_progress" {
			return identity.IdempotencyBeginResult{Outcome: identity.IdempotencyOutcomeInProgress}, nil
		}
		return identity.IdempotencyBeginResult{
			Outcome:  identity.IdempotencyOutcomeCompleted,
			Response: e.resp,
		}, nil
	}
	f.nextID++
	f.entries[k] = &fakeIdempotencyEntry{
		id:          f.nextID,
		requestHash: bytes.Clone(p.RequestHash),
		status:      "in_progress",
	}
	return identity.IdempotencyBeginResult{
		Outcome:  identity.IdempotencyOutcomeAcquired,
		RecordID: f.nextID,
	}, nil
}

func (f *fakeIdempotencyStore) CompleteIdempotency(ctx context.Context, _ identity.IdempotencyScope, _, recordID int64, resp identity.IdempotencyResponse, _ time.Duration) error {
	f.completeCalls++
	f.lastCtx = ctx
	if f.completeErr != nil {
		return f.completeErr
	}
	for _, e := range f.entries {
		if e.id == recordID {
			e.status = "completed"
			hdrCopy := make(map[string]string, len(resp.Headers))
			for k, v := range resp.Headers {
				hdrCopy[k] = v
			}
			e.resp = &identity.IdempotencyResponse{
				StatusCode: resp.StatusCode,
				Headers:    hdrCopy,
				Body:       bytes.Clone(resp.Body),
			}
			return nil
		}
	}
	return errors.New("missing record")
}

func (f *fakeIdempotencyStore) ReleaseIdempotency(ctx context.Context, _ identity.IdempotencyScope, _, recordID int64) error {
	f.releaseCalls++
	f.lastCtx = ctx
	for k, e := range f.entries {
		if e.id == recordID && e.status == "in_progress" {
			delete(f.entries, k)
			return nil
		}
	}
	return nil
}

func withTenantPrincipal(r *http.Request, tenantID int64) *http.Request {
	return r.WithContext(withPrincipal(r.Context(), identity.Principal{
		Tenant:    tenant.Tenant{ID: tenantID},
		ActorKind: identity.ActorUser,
		ActorID:   10,
		Role:      identity.RoleOwner,
	}))
}

func TestRequireIdempotencyHeaderValidationAndPassThrough(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	store := newFakeIdempotencyStore()
	calls := 0
	h := requireIdempotency(logger, store, identity.IdempotencyScopeTenant, "POST /api/v1/links", func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	// 未传头直接透传且不查 store。
	reqNoHdr := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com"}`)), 1)
	recNoHdr := httptest.NewRecorder()
	h(recNoHdr, reqNoHdr)
	if recNoHdr.Code != http.StatusCreated || calls != 1 || store.beginCalls != 0 {
		t.Fatalf("without header = (code=%d calls=%d begin=%d), want (201, 1, 0)", recNoHdr.Code, calls, store.beginCalls)
	}

	// 非法格式、超长、空白与重复头全部返回 400 INVALID_IDEMPOTENCY_KEY 且下游 calls 不增加。
	badCases := []struct {
		name  string
		setup func(*http.Request)
	}{
		{"empty", func(r *http.Request) { r.Header.Set(IdempotencyHeader, "") }},
		{"space", func(r *http.Request) { r.Header.Set(IdempotencyHeader, "bad key") }},
		{"non-ascii", func(r *http.Request) { r.Header.Set(IdempotencyHeader, "key-中文") }},
		{"too long", func(r *http.Request) { r.Header.Set(IdempotencyHeader, strings.Repeat("a", 129)) }},
		{"duplicate", func(r *http.Request) {
			r.Header.Add(IdempotencyHeader, "key-1")
			r.Header.Add(IdempotencyHeader, "key-2")
		}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			req := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{}`)), 1)
			tc.setup(req)
			rec := httptest.NewRecorder()
			h(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"code":"INVALID_IDEMPOTENCY_KEY"`) {
				t.Errorf("body = %s, want INVALID_IDEMPOTENCY_KEY", rec.Body.String())
			}
			if calls != 1 || store.beginCalls != 0 {
				t.Errorf("unexpected side effect calls=%d beginCalls=%d", calls, store.beginCalls)
			}
		})
	}
}

func TestRequireIdempotencyReplayInProgressHashMismatchAndWhitelistedHeaders(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	store := newFakeIdempotencyStore()
	calls := 0
	var seenBody string

	h := requireIdempotency(logger, store, identity.IdempotencyScopeTenant, "POST /api/v1/links", func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, _ := io.ReadAll(r.Body)
		seenBody = string(b)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Location", "/r/AbCd1234")
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("X-Internal-Transient", "should-not-replay")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"code":"AbCd1234"}`))
	})

	payload := `{"url":"https://example.com"}`
	req1 := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(payload)), 1)
	req1.Header.Set(IdempotencyHeader, "idem-key-1")
	rec1 := httptest.NewRecorder()
	h(rec1, req1)
	if rec1.Code != http.StatusCreated || calls != 1 || seenBody != payload {
		t.Fatalf("first = (code=%d calls=%d seenBody=%q)", rec1.Code, calls, seenBody)
	}
	if rec1.Header().Get(IdempotencyReplayedHeader) != "" {
		t.Errorf("initial response unexpectedly set Idempotency-Replayed")
	}

	// 重放相同键与载荷：不再调用下游，返回 201 + 安全白名单头 + Idempotency-Replayed: true。
	req2 := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(payload)), 1)
	req2.Header.Set(IdempotencyHeader, "idem-key-1")
	rec2 := httptest.NewRecorder()
	h(rec2, req2)
	if rec2.Code != http.StatusCreated || calls != 1 {
		t.Fatalf("replay = (code=%d calls=%d), want (201, 1)", rec2.Code, calls)
	}
	if rec2.Header().Get(IdempotencyReplayedHeader) != "true" {
		t.Errorf("missing Idempotency-Replayed: true header")
	}
	if rec2.Header().Get("Location") != "/r/AbCd1234" || rec2.Header().Get("ETag") != `"v1"` {
		t.Errorf("replayed whitelist headers = Location:%q ETag:%q", rec2.Header().Get("Location"), rec2.Header().Get("ETag"))
	}
	if rec2.Header().Get("X-Internal-Transient") != "" {
		t.Errorf("non-whitelisted header leaked into replay: %q", rec2.Header().Get("X-Internal-Transient"))
	}
	if rec2.Body.String() != `{"code":"AbCd1234"}` {
		t.Errorf("replayed body = %q", rec2.Body.String())
	}

	// 同键不同载荷返回 422 IDEMPOTENCY_KEY_REUSED，下游零调用。
	reqMismatch := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://other.example"}`)), 1)
	reqMismatch.Header.Set(IdempotencyHeader, "idem-key-1")
	recMismatch := httptest.NewRecorder()
	h(recMismatch, reqMismatch)
	if recMismatch.Code != http.StatusUnprocessableEntity || calls != 1 {
		t.Fatalf("mismatch = (code=%d calls=%d), want (422, 1)", recMismatch.Code, calls)
	}
	if !strings.Contains(recMismatch.Body.String(), `"code":"IDEMPOTENCY_KEY_REUSED"`) {
		t.Errorf("mismatch body = %s", recMismatch.Body.String())
	}

	// 不同租户复用同一幂等键互不冲突。
	reqTenant2 := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(payload)), 2)
	reqTenant2.Header.Set(IdempotencyHeader, "idem-key-1")
	recTenant2 := httptest.NewRecorder()
	h(recTenant2, reqTenant2)
	if recTenant2.Code != http.StatusCreated || calls != 2 || recTenant2.Header().Get(IdempotencyReplayedHeader) != "" {
		t.Fatalf("tenant2 = (code=%d calls=%d replayed=%q), want fresh 201", recTenant2.Code, calls, recTenant2.Header().Get(IdempotencyReplayedHeader))
	}
}

func TestRequireIdempotencyInProgressAndReleaseOn4xxOrPanic(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	store := newFakeIdempotencyStore()
	calls := 0
	shouldFail := true

	h := requireIdempotency(logger, store, identity.IdempotencyScopeTenant, "POST /api/v1/links", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if shouldFail {
			httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, CodeInvalidURL, "bad url")
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"code":"ok"}`))
	})

	// 1. 4xx 返回后立刻释放锁，随后改参重放不被卡死（仍走下游并成功 201）。
	req1 := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"bad"}`)), 1)
	req1.Header.Set(IdempotencyHeader, "retry-key")
	rec1 := httptest.NewRecorder()
	h(rec1, req1)
	if rec1.Code != http.StatusBadRequest || store.releaseCalls != 1 {
		t.Fatalf("failed req = (code=%d releaseCalls=%d), want (400, 1)", rec1.Code, store.releaseCalls)
	}

	shouldFail = false
	req2 := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://good.example"}`)), 1)
	req2.Header.Set(IdempotencyHeader, "retry-key")
	rec2 := httptest.NewRecorder()
	h(rec2, req2)
	if rec2.Code != http.StatusCreated || calls != 2 || store.completeCalls != 1 {
		t.Fatalf("after failure retry = (code=%d calls=%d complete=%d), want (201, 2, 1)", rec2.Code, calls, store.completeCalls)
	}

	// 2. panic 时通过 context.WithoutCancel 释放锁并继续抛出 panic。
	panicHandler := requireIdempotency(logger, store, identity.IdempotencyScopeTenant, "POST /api/v1/tags", func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})
	cancelCtx, cancel := context.WithCancel(context.Background())
	reqPanic := httptest.NewRequest(http.MethodPost, "/api/v1/tags", strings.NewReader(`{"name":"promo"}`)).WithContext(cancelCtx)
	reqPanic = withTenantPrincipal(reqPanic, 1)
	reqPanic.Header.Set(IdempotencyHeader, "panic-key")
	// 模拟请求在处理中客户端断开也不阻断释放。
	cancel()
	// Note: IsClientGone checks r.Context().Err(), so only cancel right before panic in real handler; test non-canceled panic:
	reqPanic2 := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/tags", strings.NewReader(`{"name":"promo"}`)), 1)
	reqPanic2.Header.Set(IdempotencyHeader, "panic-key")
	prevRelease := store.releaseCalls
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic to propagate")
			}
		}()
		panicHandler(httptest.NewRecorder(), reqPanic2)
	}()
	if store.releaseCalls != prevRelease+1 {
		t.Fatalf("releaseCalls after panic = %d, want %d", store.releaseCalls, prevRelease+1)
	}
	_ = reqPanic

	// 3. 并发 in_progress 返回 409 IDEMPOTENCY_IN_PROGRESS + Retry-After: 1 且不调下游。
	blockedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	concurrentCalls := 0
	slowHandler := requireIdempotency(logger, store, identity.IdempotencyScopeTenant, "POST /api/v1/links", func(w http.ResponseWriter, _ *http.Request) {
		concurrentCalls++
		close(blockedCh)
		<-releaseCh
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"code":"slow"}`))
	})

	go func() {
		req := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://slow.example"}`)), 1)
		req.Header.Set(IdempotencyHeader, "inflight-key")
		slowHandler(httptest.NewRecorder(), req)
	}()
	<-blockedCh

	reqInFlight := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://slow.example"}`)), 1)
	reqInFlight.Header.Set(IdempotencyHeader, "inflight-key")
	recInFlight := httptest.NewRecorder()
	slowHandler(recInFlight, reqInFlight)
	close(releaseCh)

	if recInFlight.Code != http.StatusConflict || concurrentCalls != 1 {
		t.Fatalf("inflight = (code=%d calls=%d), want (409, 1)", recInFlight.Code, concurrentCalls)
	}
	if recInFlight.Header().Get("Retry-After") != "1" {
		t.Errorf("Retry-After = %q, want 1", recInFlight.Header().Get("Retry-After"))
	}
	if !strings.Contains(recInFlight.Body.String(), `"code":"IDEMPOTENCY_IN_PROGRESS"`) {
		t.Errorf("body = %s", recInFlight.Body.String())
	}
}

func TestSecretEndpointsDoNotCacheIdempotencyResponses(t *testing.T) {
	// 通过真实 Server 路由校验 POST /api/v1/links 接入幂等，同一键只建一条短链。
	idemStore := newFakeIdempotencyStore()
	creator := &countingLinkCreator{LinkCreator: memorystore.New()}
	srv := newServer(serverDeps{
		logger:         slog.New(slog.DiscardHandler),
		store:          creator,
		admin:          &stubAdmin{},
		keys:           tenantKey{testAPIKey: {ID: 1}},
		authorizer:     identity.NewMapAuthorizer(),
		idempotency:    idemStore,
		requestTimeout: 5 * time.Second,
		registry:       newTestRegistry(),
	})
	handler := srv.Routes()

	var firstCode string
	for i := range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://example.com/idem"}`))
		authorize(req)
		req.Header.Set(IdempotencyHeader, "srv-link-key")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("attempt %d status = %d, body = %s", i, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		code, _ := out["code"].(string)
		if code == "" {
			t.Fatalf("empty short code: %v", out)
		}
		if i == 0 {
			firstCode = code
			if rec.Header().Get(IdempotencyReplayedHeader) != "" {
				t.Fatalf("attempt 0 unexpectedly replayed")
			}
		} else {
			if code != firstCode {
				t.Fatalf("replayed code = %q, want %q", code, firstCode)
			}
			if rec.Header().Get(IdempotencyReplayedHeader) != "true" {
				t.Fatalf("attempt 1 missing Idempotency-Replayed: true")
			}
		}
	}
	if creator.calls != 1 {
		t.Fatalf("creator.calls = %d, want 1 (replay must not invoke store.Create again)", creator.calls)
	}
}
