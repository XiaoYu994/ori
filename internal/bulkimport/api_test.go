package bulkimport

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/tenant"
)

type stubAPIStore struct {
	createFn func(ctx context.Context, tenantID int64, filename string, sourceCSV []byte, totalRows int) (ImportJob, error)
	getFn    func(ctx context.Context, tenantID, jobID int64) (ImportJob, error)
	listFn   func(ctx context.Context, opts ListJobsOptions) ([]ImportJob, error)
	errsFn   func(ctx context.Context, tenantID, jobID int64, afterRow, limit int) ([]ImportJobError, error)
}

func (s *stubAPIStore) CreateImportJob(ctx context.Context, tenantID int64, filename string, sourceCSV []byte, totalRows int) (ImportJob, error) {
	if s.createFn != nil {
		return s.createFn(ctx, tenantID, filename, sourceCSV, totalRows)
	}
	return ImportJob{}, nil
}

func (s *stubAPIStore) GetImportJob(ctx context.Context, tenantID, jobID int64) (ImportJob, error) {
	if s.getFn != nil {
		return s.getFn(ctx, tenantID, jobID)
	}
	return ImportJob{}, ErrNotFound
}

func (s *stubAPIStore) ListImportJobs(ctx context.Context, opts ListJobsOptions) ([]ImportJob, error) {
	if s.listFn != nil {
		return s.listFn(ctx, opts)
	}
	return nil, nil
}

func (s *stubAPIStore) ListImportJobErrors(ctx context.Context, tenantID, jobID int64, afterRow, limit int) ([]ImportJobError, error) {
	if s.errsFn != nil {
		return s.errsFn(ctx, tenantID, jobID, afterRow, limit)
	}
	return nil, nil
}

type memIdempotencyStore struct {
	mu    sync.Mutex
	next  int64
	items map[string]*memIdemRecord
}

type memIdemRecord struct {
	id        int64
	reqHash   []byte
	completed bool
	resp      *console.IdempotencyResponse
}

func newMemIdempotencyStore() *memIdempotencyStore {
	return &memIdempotencyStore{items: make(map[string]*memIdemRecord)}
}

func (m *memIdempotencyStore) BeginIdempotency(_ context.Context, p console.IdempotencyBeginParams) (console.IdempotencyBeginResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := fmt.Sprintf("%s:%d:%s:%x", p.ScopeKind, p.ScopeID, p.MethodRoute, p.KeyHash)
	if existing, ok := m.items[k]; ok {
		if !bytes.Equal(existing.reqHash, p.RequestHash) {
			return console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeHashMismatch}, nil
		}
		if existing.completed {
			return console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeCompleted, RecordID: existing.id, Response: existing.resp}, nil
		}
		return console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeInProgress}, nil
	}
	m.next++
	m.items[k] = &memIdemRecord{id: m.next, reqHash: bytes.Clone(p.RequestHash)}
	return console.IdempotencyBeginResult{Outcome: console.IdempotencyOutcomeAcquired, RecordID: m.next}, nil
}

func (m *memIdempotencyStore) CompleteIdempotency(_ context.Context, _ console.IdempotencyScope, _, recordID int64, resp console.IdempotencyResponse, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range m.items {
		if rec.id == recordID {
			rec.completed = true
			cp := resp
			cp.Body = bytes.Clone(resp.Body)
			rec.resp = &cp
			return nil
		}
	}
	return nil
}

func (m *memIdempotencyStore) ReleaseIdempotency(_ context.Context, _ console.IdempotencyScope, _, recordID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, rec := range m.items {
		if rec.id == recordID && !rec.completed {
			delete(m.items, k)
			return nil
		}
	}
	return nil
}

const apiTestKey = "orik_00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

type allowAPIKey struct{}

func (allowAPIKey) Authenticate(_ context.Context, tok string) (identity.Principal, error) {
	if tok == apiTestKey {
		return identity.Principal{
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   1,
			Scopes:    identity.AllAPIKeyScopes(),
		}, nil
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}

func newAPITestServer(store APIStore, idem console.IdempotencyStore, requestTimeout time.Duration) *console.Server {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector())
	return console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), requestTimeout, reg, console.Options{
		Keys:        allowAPIKey{},
		Authorizer:  identity.NewMapAuthorizer(),
		Idempotency: idem,
		Modules:     []console.Module{NewConsoleModule(store)},
	})
}

func TestBulkImportAPICreateIdempotencyAndErrors(t *testing.T) {
	var createCalls atomic.Int32
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	store := &stubAPIStore{
		createFn: func(_ context.Context, tenantID int64, filename string, _ []byte, totalRows int) (ImportJob, error) {
			createCalls.Add(1)
			return ImportJob{
				ID:        77,
				TenantID:  tenantID,
				ActorKind: "api_key",
				Filename:  filename,
				Status:    StatusPending,
				TotalRows: totalRows,
				CreatedAt: now,
				UpdatedAt: now,
			}, nil
		},
	}
	idem := newMemIdempotencyStore()
	srv := newAPITestServer(store, idem, 5*time.Second)

	doCSVPost := func(ct, key string, body []byte, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, console.APIV1Prefix+"/link-imports"+query, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiTestKey)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if key != "" {
			req.Header.Set(console.IdempotencyHeader, key)
		}
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)
		return rec
	}

	// Valid CSV with Idempotency-Key -> 202 Accepted, second identical call replays without calling CreateImportJob again.
	csvBody := []byte("url,title\nhttps://example.com/1,One\nhttps://example.com/2,Two\n")
	rec1 := doCSVPost("text/csv; charset=utf-8", "idem-key-1", csvBody, "?filename=spring.csv")
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("create status = %d, want 202; body=%s", rec1.Code, rec1.Body.String())
	}
	rec2 := doCSVPost("text/csv; charset=utf-8", "idem-key-1", csvBody, "?filename=spring.csv")
	if rec2.Code != http.StatusAccepted || rec2.Header().Get(console.IdempotencyReplayedHeader) != "true" {
		t.Fatalf("replay status=%d replayed=%q", rec2.Code, rec2.Header().Get(console.IdempotencyReplayedHeader))
	}
	if createCalls.Load() != 1 {
		t.Fatalf("createCalls = %d, want 1", createCalls.Load())
	}

	// Different CSV body with same Idempotency-Key -> 422 IDEMPOTENCY_KEY_REUSED.
	recReuse := doCSVPost("text/csv", "idem-key-1", []byte("url\nhttps://other.com\n"), "")
	if recReuse.Code != http.StatusUnprocessableEntity {
		t.Fatalf("reuse status = %d, want 422", recReuse.Code)
	}

	// Wrong Content-Type -> 400 INVALID_IMPORT_CSV.
	recCT := doCSVPost("application/json", "", csvBody, "")
	if recCT.Code != http.StatusBadRequest || !strings.Contains(recCT.Body.String(), CodeInvalidImportCSV) {
		t.Fatalf("bad Content-Type = (%d, %s)", recCT.Code, recCT.Body.String())
	}

	// Payload > 2 MiB -> 413 PAYLOAD_TOO_LARGE.
	tooBig := make([]byte, MaxCSVBytes+1)
	copy(tooBig, "url\n")
	recBig := doCSVPost("text/csv", "idem-big", tooBig, "")
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized payload status = %d, want 413", recBig.Code)
	}

	// Row count > 5000 -> 400 IMPORT_ROW_LIMIT_EXCEEDED.
	var many strings.Builder
	many.WriteString("url\n")
	for range tenant.DefaultMaxImportRows + 1 {
		many.WriteString("https://a.com\n")
	}
	recRows := doCSVPost("text/csv", "", []byte(many.String()), "")
	if recRows.Code != http.StatusBadRequest || !strings.Contains(recRows.Body.String(), CodeImportRowLimitExceeded) {
		t.Fatalf("row limit = (%d, %s)", recRows.Code, recRows.Body.String())
	}

	// Active concurrency limit -> 429 IMPORT_ACTIVE_LIMIT_EXCEEDED.
	store.createFn = func(context.Context, int64, string, []byte, int) (ImportJob, error) {
		return ImportJob{}, ErrActiveLimitExceeded
	}
	recActive := doCSVPost("text/csv", "", csvBody, "")
	if recActive.Code != http.StatusTooManyRequests || !strings.Contains(recActive.Body.String(), CodeImportActiveLimitExceeded) {
		t.Fatalf("active limit = (%d, %s)", recActive.Code, recActive.Body.String())
	}
}

func TestBulkImportAPIListGetErrorsAndCSVStream(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	var listErrCalls atomic.Int32
	canceledCh := make(chan struct{})

	store := &stubAPIStore{
		listFn: func(_ context.Context, opts ListJobsOptions) ([]ImportJob, error) {
			if opts.Limit != 2 {
				return nil, fmt.Errorf("unexpected limit %d", opts.Limit)
			}
			return []ImportJob{
				{ID: 12, TenantID: opts.TenantID, Filename: "a.csv", Status: StatusCompleted, ActorKind: "user", TotalRows: 2, ProcessedRows: 2, SucceededRows: 2, CreatedAt: now, UpdatedAt: now},
				{ID: 11, TenantID: opts.TenantID, Filename: "b.csv", Status: StatusFailed, ActorKind: "user", TotalRows: 1, ProcessedRows: 0, ErrorMessage: "bad", CreatedAt: now, UpdatedAt: now},
			}, nil
		},
		getFn: func(_ context.Context, _ int64, jobID int64) (ImportJob, error) {
			if jobID == 404 {
				return ImportJob{}, ErrNotFound
			}
			return ImportJob{ID: jobID, TenantID: 1, Filename: "a.csv", Status: StatusCompleted, ActorKind: "user", TotalRows: 2, ProcessedRows: 2, SucceededRows: 1, FailedRows: 1, CreatedAt: now, UpdatedAt: now}, nil
		},
		errsFn: func(ctx context.Context, _ int64, jobID int64, afterRow, limit int) ([]ImportJobError, error) {
			if jobID == 404 {
				return nil, ErrNotFound
			}
			call := listErrCalls.Add(1)
			if limit == importErrorsCSVBatchSize+1 {
				if afterRow == 0 {
					// Sleep slightly over console requestTimeout (40ms) on page 1 to verify StreamRouteProvider exemption.
					time.Sleep(60 * time.Millisecond)
					batch := make([]ImportJobError, 0, importErrorsCSVBatchSize+1)
					for i := range importErrorsCSVBatchSize + 1 {
						rowNum := i + 1
						batch = append(batch, ImportJobError{
							ID:           int64(rowNum),
							TenantID:     1,
							ImportJobID:  jobID,
							RowNumber:    rowNum,
							RawURL:       "https://bad.com/" + strings.Repeat("u", 80),
							RawTitle:     "=evil",
							ErrorCode:    "INVALID_URL",
							ErrorMessage: "+formula",
							CreatedAt:    now,
						})
					}
					return batch, nil
				}
				if call == 2 && jobID == 999 {
					<-ctx.Done()
					close(canceledCh)
					return nil, ctx.Err()
				}
				return []ImportJobError{{
					ID:           int64(importErrorsCSVBatchSize + 1),
					RowNumber:    importErrorsCSVBatchSize + 1,
					RawURL:       "ftp://last",
					ErrorCode:    "INVALID_URL",
					ErrorMessage: "bad",
					CreatedAt:    now,
				}}, nil
			}
			return []ImportJobError{
				{ID: 1, RowNumber: 2, RawURL: "bad", ErrorCode: "INVALID_URL", ErrorMessage: "invalid url", CreatedAt: now},
				{ID: 2, RowNumber: 5, RawURL: "https://x.com", RawTags: "missing", ErrorCode: "TAG_NOT_FOUND", ErrorMessage: "tag not found", CreatedAt: now},
			}, nil
		},
	}

	srv := newAPITestServer(store, nil, 5*time.Second)

	doGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, console.APIV1Prefix+path, nil)
		req.Header.Set("Authorization", "Bearer "+apiTestKey)
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)
		return rec
	}

	recList := doGet("/link-imports?limit=1")
	if recList.Code != http.StatusOK {
		t.Fatalf("list status = %d", recList.Code)
	}
	var lr listImportJobsResponse
	if err := json.Unmarshal(recList.Body.Bytes(), &lr); err != nil || len(lr.Items) != 1 || lr.NextCursor != "12" {
		t.Fatalf("list resp = (%+v, %v)", lr, err)
	}

	if rec404 := doGet("/link-imports/404"); rec404.Code != http.StatusNotFound || !strings.Contains(rec404.Body.String(), CodeImportJobNotFound) {
		t.Fatalf("get 404 = (%d, %s)", rec404.Code, rec404.Body.String())
	}

	recErrs := doGet("/link-imports/7/errors?limit=1")
	if recErrs.Code != http.StatusOK {
		t.Fatalf("errors list = %d", recErrs.Code)
	}
	if badCursor := doGet("/link-imports/7/errors?cursor=9999999999"); badCursor.Code != http.StatusBadRequest {
		t.Fatalf("errors list cursor>int32 = %d %s, want 400", badCursor.Code, badCursor.Body.String())
	}
	var er listImportJobErrorsResponse
	if err := json.Unmarshal(recErrs.Body.Bytes(), &er); err != nil || len(er.Items) != 1 || er.NextCursor != "2" {
		t.Fatalf("errors resp = (%+v, %v)", er, err)
	}

	recCSV := doGet("/link-imports/7/errors.csv")
	if recCSV.Code != http.StatusOK {
		t.Fatalf("errors.csv status = %d; body=%s", recCSV.Code, recCSV.Body.String())
	}
	if cd := recCSV.Header().Get("Content-Disposition"); cd != `attachment; filename="import-7-errors.csv"` {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	records, err := csv.NewReader(strings.NewReader(recCSV.Body.String())).ReadAll()
	if err != nil || len(records) != importErrorsCSVBatchSize+2 {
		t.Fatalf("errors.csv rows = (%d, %v)", len(records), err)
	}
	if records[1][2] != "'=evil" || records[1][6] != "'+formula" {
		t.Fatalf("errors.csv formula escaping failed: %v", records[1])
	}

	// Test client disconnect cancels errors.csv paging with short requestTimeout (40ms).
	listErrCalls.Store(0)
	srvShort := newAPITestServer(store, nil, 40*time.Millisecond)
	ts := httptest.NewServer(srvShort.Routes())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+console.APIV1Prefix+"/link-imports/999/errors.csv", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiTestKey)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	buf := make([]byte, 128)
	if _, err := resp.Body.Read(buf); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("read csv chunk: %v", err)
	}
	_ = resp.Body.Close()

	select {
	case <-canceledCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for errors.csv client disconnect cancellation")
	}
	if got := listErrCalls.Load(); got != 2 {
		t.Fatalf("ListImportJobErrors calls = %d, want 2", got)
	}
}

type demoSandboxKeyAuth struct {
	token string
	extID string
}

func (a demoSandboxKeyAuth) Authenticate(_ context.Context, tok string) (identity.Principal, error) {
	if tok != a.token {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return identity.Principal{
		ActorKind: identity.ActorAPIKey,
		ActorID:   1,
		Tenant:    tenant.Tenant{ID: 7, ExternalID: a.extID},
		Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermLinksWrite},
	}, nil
}

func TestBulkImportDemoSandboxGuard(t *testing.T) {
	var createCalls atomic.Int32
	store := &stubAPIStore{
		createFn: func(_ context.Context, tenantID int64, filename string, _ []byte, totalRows int) (ImportJob, error) {
			createCalls.Add(1)
			return ImportJob{ID: 1, TenantID: tenantID, Filename: filename, Status: StatusPending, TotalRows: totalRows}, nil
		},
	}
	sandbox := console.NewDemoSandboxPolicy(console.DemoSandboxOptions{
		OrgExternalIDs:     []string{"demo:team"},
		AllowedTargetHosts: []string{"go.dev", "github.com"},
	})
	const key = "orik_dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, prometheus.NewRegistry(), console.Options{
		Keys:        demoSandboxKeyAuth{token: key, extID: "demo:team"},
		Authorizer:  identity.NewMapAuthorizer(),
		DemoSandbox: sandbox,
		Modules:     []console.Module{NewConsoleModule(store, WithDemoSandbox(sandbox))},
	})
	h := srv.Routes()

	postCSV := func(csvBody string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, console.APIV1Prefix+"/link-imports?filename=demo.csv", strings.NewReader(csvBody))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "text/csv; charset=utf-8")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// CSV 含任意非白名单目标必须同步拦截且不得创建导入任务。
	recBlocked := postCSV("url,title\nhttps://go.dev/doc/,ok\nhttps://evil.example/phish,bad\n")
	if recBlocked.Code != http.StatusForbidden || !bytes.Contains(recBlocked.Body.Bytes(), []byte(console.CodeDemoSandboxRestricted)) {
		t.Fatalf("blocked csv = %d %s, want 403 %s", recBlocked.Code, recBlocked.Body.String(), console.CodeDemoSandboxRestricted)
	}
	if createCalls.Load() != 0 {
		t.Fatalf("createCalls = %d, want 0 after sandbox block", createCalls.Load())
	}

	// 全部命中白名单域名的 CSV 放行。
	recOK := postCSV("url,title\nhttps://pkg.go.dev/std,go\nhttps://github.com/XiaoYu994/ori,ori\n")
	if recOK.Code != http.StatusAccepted || createCalls.Load() != 1 {
		t.Fatalf("allowlisted csv = %d %s (calls=%d), want 202 and 1 call", recOK.Code, recOK.Body.String(), createCalls.Load())
	}
}
