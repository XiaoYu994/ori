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
	"sync"
	"testing"
	"time"

	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/tenant"
)

type fakeIdempotencyEntry struct {
	id          int64
	requestHash []byte
	status      string
	resp        *IdempotencyResponse
}

type fakeIdempotencyStore struct {
	mu                sync.Mutex
	nextID            int64
	entries           map[string]*fakeIdempotencyEntry
	beginCalls        int
	completeCalls     int
	releaseCalls      int
	lastCtx           context.Context
	lastReleaseCtxErr error
	completeErr       error
}

func newFakeIdempotencyStore() *fakeIdempotencyStore {
	return &fakeIdempotencyStore{entries: make(map[string]*fakeIdempotencyEntry)}
}

func (f *fakeIdempotencyStore) key(scope IdempotencyScope, scopeID int64, route string, keyHash []byte) string {
	return fmt.Sprintf("%s:%d:%s:%x", scope, scopeID, route, keyHash)
}

func (f *fakeIdempotencyStore) BeginIdempotency(ctx context.Context, p IdempotencyBeginParams) (IdempotencyBeginResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beginCalls++
	f.lastCtx = ctx
	k := f.key(p.ScopeKind, p.ScopeID, p.MethodRoute, p.KeyHash)
	if e, ok := f.entries[k]; ok {
		if !bytes.Equal(e.requestHash, p.RequestHash) {
			return IdempotencyBeginResult{Outcome: IdempotencyOutcomeHashMismatch}, nil
		}
		if e.status == "in_progress" {
			return IdempotencyBeginResult{Outcome: IdempotencyOutcomeInProgress}, nil
		}
		return IdempotencyBeginResult{
			Outcome:  IdempotencyOutcomeCompleted,
			Response: e.resp,
		}, nil
	}
	f.nextID++
	f.entries[k] = &fakeIdempotencyEntry{
		id:          f.nextID,
		requestHash: bytes.Clone(p.RequestHash),
		status:      "in_progress",
	}
	return IdempotencyBeginResult{
		Outcome:  IdempotencyOutcomeAcquired,
		RecordID: f.nextID,
	}, nil
}

func (f *fakeIdempotencyStore) CompleteIdempotency(ctx context.Context, _ IdempotencyScope, _, recordID int64, resp IdempotencyResponse, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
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
			e.resp = &IdempotencyResponse{
				StatusCode: resp.StatusCode,
				Headers:    hdrCopy,
				Body:       bytes.Clone(resp.Body),
			}
			return nil
		}
	}
	return errors.New("missing record")
}

func (f *fakeIdempotencyStore) ReleaseIdempotency(ctx context.Context, _ IdempotencyScope, _, recordID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls++
	f.lastCtx = ctx
	f.lastReleaseCtxErr = ctx.Err()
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
	h := requireIdempotency(logger, store, IdempotencyScopeTenant, "POST /api/v1/links", func(w http.ResponseWriter, r *http.Request) {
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

	h := requireIdempotency(logger, store, IdempotencyScopeTenant, "POST /api/v1/links", func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, _ := io.ReadAll(r.Body)
		seenBody = string(b)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Location", "/r/AbCd1234")
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("X-Content-Type-Options", "nosniff")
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
	if rec2.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("replayed X-Content-Type-Options = %q, want nosniff", rec2.Header().Get("X-Content-Type-Options"))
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

	// 同键同载荷但查询串不同也必须返回 422 IDEMPOTENCY_KEY_REUSED，下游零调用。
	reqQueryMismatch := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links?dry_run=1", strings.NewReader(payload)), 1)
	reqQueryMismatch.Header.Set(IdempotencyHeader, "idem-key-1")
	recQueryMismatch := httptest.NewRecorder()
	h(recQueryMismatch, reqQueryMismatch)
	if recQueryMismatch.Code != http.StatusUnprocessableEntity || calls != 1 {
		t.Fatalf("query mismatch = (code=%d calls=%d), want (422, 1)", recQueryMismatch.Code, calls)
	}
	if !strings.Contains(recQueryMismatch.Body.String(), `"code":"IDEMPOTENCY_KEY_REUSED"`) {
		t.Errorf("query mismatch body = %s", recQueryMismatch.Body.String())
	}

	// 同键同查询串应命中重放，不同查询串返回 422；即使存量快照未记录 X-Content-Type-Options 也补齐 nosniff。
	reqQueryFirst := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links?mode=a", strings.NewReader(payload)), 1)
	reqQueryFirst.Header.Set(IdempotencyHeader, "idem-query-key")
	recQueryFirst := httptest.NewRecorder()
	h(recQueryFirst, reqQueryFirst)
	if recQueryFirst.Code != http.StatusCreated || calls != 2 {
		t.Fatalf("query first = (code=%d calls=%d), want (201, 2)", recQueryFirst.Code, calls)
	}
	for _, entry := range store.entries {
		if entry.resp != nil {
			delete(entry.resp.Headers, "X-Content-Type-Options")
		}
	}
	reqQueryReplay := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links?mode=a", strings.NewReader(payload)), 1)
	reqQueryReplay.Header.Set(IdempotencyHeader, "idem-query-key")
	recQueryReplay := httptest.NewRecorder()
	h(recQueryReplay, reqQueryReplay)
	if recQueryReplay.Code != http.StatusCreated || calls != 2 || recQueryReplay.Header().Get(IdempotencyReplayedHeader) != "true" {
		t.Fatalf("query replay = (code=%d calls=%d replayed=%q)", recQueryReplay.Code, calls, recQueryReplay.Header().Get(IdempotencyReplayedHeader))
	}
	if recQueryReplay.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("legacy snapshot replay X-Content-Type-Options = %q, want nosniff", recQueryReplay.Header().Get("X-Content-Type-Options"))
	}
	reqQueryDiff := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links?mode=b", strings.NewReader(payload)), 1)
	reqQueryDiff.Header.Set(IdempotencyHeader, "idem-query-key")
	recQueryDiff := httptest.NewRecorder()
	h(recQueryDiff, reqQueryDiff)
	if recQueryDiff.Code != http.StatusUnprocessableEntity || calls != 2 {
		t.Fatalf("different query = (code=%d calls=%d), want (422, 2)", recQueryDiff.Code, calls)
	}

	// 不同租户复用同一幂等键互不冲突。
	reqTenant2 := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(payload)), 2)
	reqTenant2.Header.Set(IdempotencyHeader, "idem-key-1")
	recTenant2 := httptest.NewRecorder()
	h(recTenant2, reqTenant2)
	if recTenant2.Code != http.StatusCreated || calls != 3 || recTenant2.Header().Get(IdempotencyReplayedHeader) != "" {
		t.Fatalf("tenant2 = (code=%d calls=%d replayed=%q), want fresh 201", recTenant2.Code, calls, recTenant2.Header().Get(IdempotencyReplayedHeader))
	}
}

func TestRequireIdempotencyInProgressAndReleaseOn4xxOrPanic(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	store := newFakeIdempotencyStore()
	calls := 0
	shouldFail := true

	h := requireIdempotency(logger, store, IdempotencyScopeTenant, "POST /api/v1/links", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if shouldFail {
			httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, "INVALID_URL", "bad url")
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

	// 2. 处理中客户端断开随后 panic 时，仍通过 context.WithoutCancel 释放锁并继续抛出 panic；
	// 入口已取消的请求则直接退出、不调用 BeginIdempotency。
	preCancelCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	reqPreCanceled := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/tags", strings.NewReader(`{"name":"promo"}`)).WithContext(preCancelCtx), 1)
	reqPreCanceled.Header.Set(IdempotencyHeader, "precancel-key")
	prevBegin := store.beginCalls
	h(httptest.NewRecorder(), reqPreCanceled)
	if store.beginCalls != prevBegin {
		t.Fatalf("beginCalls on pre-canceled req = %d, want %d", store.beginCalls, prevBegin)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	panicHandler := requireIdempotency(logger, store, IdempotencyScopeTenant, "POST /api/v1/tags", func(http.ResponseWriter, *http.Request) {
		cancel()
		panic("boom")
	})
	reqPanic := httptest.NewRequest(http.MethodPost, "/api/v1/tags", strings.NewReader(`{"name":"promo"}`)).WithContext(cancelCtx)
	reqPanic = withTenantPrincipal(reqPanic, 1)
	reqPanic.Header.Set(IdempotencyHeader, "panic-key")
	prevRelease := store.releaseCalls
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic to propagate")
			}
		}()
		panicHandler(httptest.NewRecorder(), reqPanic)
	}()
	if store.releaseCalls != prevRelease+1 {
		t.Fatalf("releaseCalls after canceled panic = %d, want %d", store.releaseCalls, prevRelease+1)
	}
	if store.lastReleaseCtxErr != nil {
		t.Fatalf("release ctx err during ReleaseIdempotency = %v, want nil via context.WithoutCancel", store.lastReleaseCtxErr)
	}

	// 3. 并发 in_progress 返回 409 IDEMPOTENCY_IN_PROGRESS + Retry-After: 1 且不调下游。
	blockedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	concurrentCalls := 0
	slowHandler := requireIdempotency(logger, store, IdempotencyScopeTenant, "POST /api/v1/links", func(w http.ResponseWriter, _ *http.Request) {
		concurrentCalls++
		close(blockedCh)
		<-releaseCh
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"code":"slow"}`))
	})

	var wg sync.WaitGroup
	wg.Go(func() {
		req := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://slow.example"}`)), 1)
		req.Header.Set(IdempotencyHeader, "inflight-key")
		slowHandler(httptest.NewRecorder(), req)
	})
	<-blockedCh

	reqInFlight := withTenantPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/links", strings.NewReader(`{"url":"https://slow.example"}`)), 1)
	reqInFlight.Header.Set(IdempotencyHeader, "inflight-key")
	recInFlight := httptest.NewRecorder()
	slowHandler(recInFlight, reqInFlight)
	close(releaseCh)
	wg.Wait()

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

func TestServerModuleIdempotencyWiring(t *testing.T) {
	// 通过真实 Server + RouteRegistrar 校验 WrapModuleIdempotency 接入，同一键只执行一次写回调。
	idemStore := newFakeIdempotencyStore()
	calls := 0
	srv := New(slog.New(slog.DiscardHandler), 5*time.Second, newTestRegistry(), Options{
		Keys:        tenantKey{testAPIKey: {ID: 1}},
		Authorizer:  identity.NewMapAuthorizer(),
		Idempotency: idemStore,
		Modules: []Module{probeConsoleModule{
			writeIdem: true,
			onWrite: func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("ETag", `"v1"`)
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"seq":%d}`, calls)
			},
		}},
	})
	handler := srv.Routes()

	for i := range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/probe", strings.NewReader(`{"v":1}`))
		authorize(req)
		req.Header.Set(IdempotencyHeader, "srv-probe-key")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("attempt %d status = %d, body = %s", i, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out["seq"] != float64(1) {
			t.Fatalf("attempt %d seq = %v, want 1", i, out["seq"])
		}
		if i == 0 && rec.Header().Get(IdempotencyReplayedHeader) != "" {
			t.Fatalf("attempt 0 unexpectedly replayed")
		}
		if i == 1 && rec.Header().Get(IdempotencyReplayedHeader) != "true" {
			t.Fatalf("attempt 1 missing Idempotency-Replayed: true")
		}
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (replay must not invoke handler again)", calls)
	}
}
