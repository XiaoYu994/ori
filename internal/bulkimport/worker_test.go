package bulkimport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"ori/internal/platform/events"
	"ori/internal/platform/job"
	"ori/internal/tenant"
)

type stubWorkerStore struct {
	getFn  func(ctx context.Context, jobID int64) (ImportJob, []byte, error)
	procFn func(ctx context.Context, tenantID, jobID int64, chunk []ParsedRow, isFinal bool, now time.Time) (ImportJob, ChunkOutcome, error)
	failFn func(ctx context.Context, tenantID, jobID int64, errMsg string) (ImportJob, bool, error)
}

func (s *stubWorkerStore) GetImportJobForWorker(ctx context.Context, jobID int64) (ImportJob, []byte, error) {
	return s.getFn(ctx, jobID)
}

func (s *stubWorkerStore) ProcessChunk(ctx context.Context, tenantID, jobID int64, chunk []ParsedRow, isFinal bool, now time.Time) (ImportJob, ChunkOutcome, error) {
	return s.procFn(ctx, tenantID, jobID, chunk, isFinal, now)
}

func (s *stubWorkerStore) FailImportJob(ctx context.Context, tenantID, jobID int64, errMsg string) (ImportJob, bool, error) {
	return s.failFn(ctx, tenantID, jobID, errMsg)
}

type recordingPublisher struct {
	events []events.Event
}

func (p *recordingPublisher) Publish(_ context.Context, ev events.Event) error {
	p.events = append(p.events, ev)
	return nil
}

func discardTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func metricCounterValue(t *testing.T, reg *prometheus.Registry, name, labelKey, labelVal string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == labelKey && lp.GetValue() == labelVal {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func makeJobPayload(t *testing.T, jobID, tenantID int64) job.Job {
	t.Helper()
	raw, err := json.Marshal(JobPayload{ImportJobID: jobID, TenantID: tenantID})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return job.Job{
		ID:       99,
		Kind:     job.KindLinkBulkImport,
		TenantID: &tenantID,
		Payload:  raw,
	}
}

func TestWorkerHandlerChunkResumeDeferAndMetrics(t *testing.T) {
	var b strings.Builder
	b.WriteString("url\n")
	for i := range 5 {
		b.WriteString("https://example.com/" + string(rune('a'+i)) + "\n")
	}
	rawCSV := []byte(b.String())

	pub := &recordingPublisher{}
	reg := prometheus.NewRegistry()
	lastRow := 1
	var chunkStarts []int

	store := &stubWorkerStore{
		getFn: func(_ context.Context, jobID int64) (ImportJob, []byte, error) {
			return ImportJob{
				ID:               jobID,
				TenantID:         1,
				Filename:         "batch.csv",
				Status:           StatusRunning,
				TotalRows:        5,
				ProcessedRows:    lastRow,
				SucceededRows:    lastRow,
				LastProcessedRow: lastRow,
			}, rawCSV, nil
		},
		procFn: func(_ context.Context, tenantID, jobID int64, chunk []ParsedRow, isFinal bool, _ time.Time) (ImportJob, ChunkOutcome, error) {
			chunkStarts = append(chunkStarts, chunk[0].RowNumber)
			lastRow = chunk[len(chunk)-1].RowNumber
			status := StatusRunning
			if isFinal {
				status = StatusCompleted
			}
			return ImportJob{
				ID:               jobID,
				TenantID:         tenantID,
				Filename:         "batch.csv",
				Status:           status,
				TotalRows:        5,
				ProcessedRows:    lastRow,
				SucceededRows:    lastRow,
				LastProcessedRow: lastRow,
			}, ChunkOutcome{
				Processed:    len(chunk),
				Succeeded:    len(chunk),
				Completed:    isFinal,
				Transitioned: isFinal,
			}, nil
		},
	}

	h := NewWorkerHandler(WorkerHandlerOptions{
		Store:           store,
		Events:          pub,
		ChunkSize:       2,
		MaxChunksPerRun: 1,
		DeferDelay:      25 * time.Millisecond,
		Registry:        reg,
		Logger:          discardTestLogger(),
	})

	// Run 1: already processed row 1 -> handles chunk [2,3], yields with job.Defer.
	err := h(context.Background(), makeJobPayload(t, 10, 1))
	delay, deferred := job.DeferDelay(err)
	if !deferred || delay != 25*time.Millisecond {
		t.Fatalf("run 1 err = %v, want job.Defer(25ms)", err)
	}
	if len(chunkStarts) != 1 || chunkStarts[0] != 2 {
		t.Fatalf("chunkStarts after run 1 = %v, want [2]", chunkStarts)
	}
	if len(pub.events) != 1 || pub.events[0].Type != events.EventLinkBulkImportProgress {
		t.Fatalf("events after run 1 = %+v", pub.events)
	}

	// Run 2: handles final chunk [4,5], completes job and increments metrics.
	if err := h(context.Background(), makeJobPayload(t, 10, 1)); err != nil {
		t.Fatalf("run 2 err = %v", err)
	}
	if len(chunkStarts) != 2 || chunkStarts[1] != 4 {
		t.Fatalf("chunkStarts after run 2 = %v, want [2, 4]", chunkStarts)
	}
	if len(pub.events) != 2 || pub.events[1].Type != events.EventLinkBulkImportCompleted {
		t.Fatalf("events after run 2 = %+v", pub.events)
	}
	if got := metricCounterValue(t, reg, jobsMetricName, "status", "completed"); got != 1 {
		t.Fatalf("completed jobs metric = %v, want 1", got)
	}
	if got := metricCounterValue(t, reg, rowsMetricName, "outcome", "succeeded"); got != 4 {
		t.Fatalf("succeeded rows metric = %v, want 4", got)
	}
	var _ dto.MetricFamily
}

func TestWorkerHandlerSkipsTerminalAndMarksCorruptOrPermanentFailures(t *testing.T) {
	pub := &recordingPublisher{}
	reg := prometheus.NewRegistry()

	store := &stubWorkerStore{
		getFn: func(_ context.Context, _ int64) (ImportJob, []byte, error) {
			return ImportJob{ID: 1, TenantID: 1, Status: StatusCompleted}, nil, nil
		},
	}
	h := NewWorkerHandler(WorkerHandlerOptions{Store: store, Events: pub, Registry: reg, Logger: discardTestLogger()})
	if err := h(context.Background(), makeJobPayload(t, 1, 1)); !job.IsSkipped(err) {
		t.Fatalf("terminal job err = %v, want job.Skip", err)
	}

	failCalled := false
	store.getFn = func(_ context.Context, _ int64) (ImportJob, []byte, error) {
		return ImportJob{ID: 2, TenantID: 1, Filename: "bad.csv", Status: StatusPending, TotalRows: 2}, []byte("url\nhttps://a.com\n"), nil
	}
	store.failFn = func(_ context.Context, tenantID, jobID int64, msg string) (ImportJob, bool, error) {
		failCalled = true
		return ImportJob{ID: jobID, TenantID: tenantID, Filename: "bad.csv", Status: StatusFailed, ErrorMessage: msg}, true, nil
	}
	err := h(context.Background(), makeJobPayload(t, 2, 1))
	if !failCalled || !job.IsPermanent(err) {
		t.Fatalf("mismatched row count: failCalled=%v err=%v", failCalled, err)
	}
	if len(pub.events) != 1 || pub.events[0].Type != events.EventLinkBulkImportFailed {
		t.Fatalf("expected failed SSE event, got %+v", pub.events)
	}

	// Store chunk returning tenant.ErrNotFound should transition job failed + job.Permanent.
	failCalled = false
	store.getFn = func(_ context.Context, _ int64) (ImportJob, []byte, error) {
		return ImportJob{ID: 3, TenantID: 1, Filename: "ok.csv", Status: StatusPending, TotalRows: 1}, []byte("url\nhttps://a.com\n"), nil
	}
	store.procFn = func(context.Context, int64, int64, []ParsedRow, bool, time.Time) (ImportJob, ChunkOutcome, error) {
		return ImportJob{}, ChunkOutcome{}, tenant.ErrNotFound
	}
	err = h(context.Background(), makeJobPayload(t, 3, 1))
	if !failCalled || !job.IsPermanent(err) {
		t.Fatalf("tenant gone: failCalled=%v err=%v", failCalled, err)
	}

	// Idempotent replay with Completed=true & Transitioned=false must NOT double emit terminal SSE or metric.
	pub.events = nil
	regReplay := prometheus.NewRegistry()
	hReplay := NewWorkerHandler(WorkerHandlerOptions{
		Store: &stubWorkerStore{
			getFn: func(_ context.Context, _ int64) (ImportJob, []byte, error) {
				return ImportJob{ID: 4, TenantID: 1, Filename: "ok.csv", Status: StatusRunning, TotalRows: 1}, []byte("url\nhttps://a.com\n"), nil
			},
			procFn: func(context.Context, int64, int64, []ParsedRow, bool, time.Time) (ImportJob, ChunkOutcome, error) {
				return ImportJob{ID: 4, TenantID: 1, Filename: "ok.csv", Status: StatusCompleted, TotalRows: 1, ProcessedRows: 1}, ChunkOutcome{Completed: true, Transitioned: false}, nil
			},
		},
		Events:   pub,
		Registry: regReplay,
		Logger:   discardTestLogger(),
	})
	if err := hReplay(context.Background(), makeJobPayload(t, 4, 1)); err != nil {
		t.Fatalf("replay err = %v", err)
	}
	if len(pub.events) != 0 {
		t.Fatalf("expected 0 SSE events on non-transitioned terminal outcome, got %+v", pub.events)
	}
	if got := metricCounterValue(t, regReplay, jobsMetricName, "status", "completed"); got != 0 {
		t.Fatalf("completed metric = %v, want 0", got)
	}
}

func TestWorkerHandlerMarksFailedOnlyOnFinalNonShutdownAttempt(t *testing.T) {
	transientErr := errors.New("temporary db hiccup")

	t.Run("non-final attempt skips FailImportJob", func(t *testing.T) {
		failCalled := false
		store := &stubWorkerStore{
			getFn: func(_ context.Context, _ int64) (ImportJob, []byte, error) {
				return ImportJob{ID: 10, TenantID: 1, Filename: "a.csv", Status: StatusRunning, TotalRows: 1}, []byte("url\nhttps://a.com\n"), nil
			},
			procFn: func(context.Context, int64, int64, []ParsedRow, bool, time.Time) (ImportJob, ChunkOutcome, error) {
				return ImportJob{}, ChunkOutcome{}, transientErr
			},
			failFn: func(_ context.Context, tenantID, jobID int64, msg string) (ImportJob, bool, error) {
				failCalled = true
				return ImportJob{}, false, nil
			},
		}
		h := NewWorkerHandler(WorkerHandlerOptions{Store: store, Logger: discardTestLogger()})
		j := makeJobPayload(t, 10, 1)
		j.Attempts = 2
		j.MaxAttempts = 5
		if err := h(context.Background(), j); !errors.Is(err, transientErr) {
			t.Fatalf("err = %v, want %v", err, transientErr)
		}
		if failCalled {
			t.Fatal("FailImportJob should not be called on non-final attempt")
		}
	})

	t.Run("shutdown context.Canceled skips FailImportJob even on final attempt", func(t *testing.T) {
		failCalled := false
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		store := &stubWorkerStore{
			getFn: func(_ context.Context, _ int64) (ImportJob, []byte, error) {
				return ImportJob{}, nil, ctx.Err()
			},
			failFn: func(context.Context, int64, int64, string) (ImportJob, bool, error) {
				failCalled = true
				return ImportJob{}, false, nil
			},
		}
		h := NewWorkerHandler(WorkerHandlerOptions{Store: store, Logger: discardTestLogger()})
		j := makeJobPayload(t, 11, 1)
		j.Attempts = 5
		j.MaxAttempts = 5
		if err := h(ctx, j); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if failCalled {
			t.Fatal("FailImportJob should not be called when ctx is canceled")
		}
	})

	t.Run("final attempt marks failed with non-canceled ctx even on DeadlineExceeded", func(t *testing.T) {
		var (
			failCtxErr error
			failMsg    string
			failCalled bool
		)
		pub := &recordingPublisher{}
		reg := prometheus.NewRegistry()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		store := &stubWorkerStore{
			getFn: func(_ context.Context, _ int64) (ImportJob, []byte, error) {
				return ImportJob{}, nil, context.DeadlineExceeded
			},
			failFn: func(fctx context.Context, tenantID, jobID int64, msg string) (ImportJob, bool, error) {
				failCalled = true
				failCtxErr = fctx.Err()
				failMsg = msg
				return ImportJob{ID: jobID, TenantID: tenantID, Filename: "timeout.csv", Status: StatusFailed, ErrorMessage: msg}, true, nil
			},
		}
		h := NewWorkerHandler(WorkerHandlerOptions{Store: store, Events: pub, Registry: reg, Logger: discardTestLogger()})
		j := makeJobPayload(t, 12, 1)
		j.Attempts = 5
		j.MaxAttempts = 5
		err := h(ctx, j)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if !failCalled || failCtxErr != nil || !strings.Contains(failMsg, "deadline exceeded") {
			t.Fatalf("failCalled=%v failCtxErr=%v failMsg=%q", failCalled, failCtxErr, failMsg)
		}
		if got := metricCounterValue(t, reg, jobsMetricName, "status", "failed"); got != 1 {
			t.Fatalf("failed metric = %v, want 1", got)
		}
		if len(pub.events) != 1 || pub.events[0].Type != events.EventLinkBulkImportFailed {
			t.Fatalf("events = %+v, want 1 failed event", pub.events)
		}
	})
}

type stubCleanupStore struct {
	staleBefore   time.Time
	expiredBefore time.Time
	limit         int
	staleOut      int64
	expiredOut    int64
	err           error
}

func (s *stubCleanupStore) CleanupStaleImportJobs(_ context.Context, before time.Time, limit int) (int64, error) {
	s.staleBefore = before
	s.limit = limit
	return s.staleOut, s.err
}

func (s *stubCleanupStore) CleanupExpiredImportJobs(_ context.Context, before time.Time, limit int) (int64, error) {
	s.expiredBefore = before
	s.limit = limit
	if s.err != nil {
		return 0, s.err
	}
	return s.expiredOut, nil
}

func TestCleanupPeriodicTask(t *testing.T) {
	fixedNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	cs := &stubCleanupStore{staleOut: 2, expiredOut: 5}
	task := NewCleanupTask(cs, CleanupOptions{Now: func() time.Time { return fixedNow }})
	if task.Name != "import_jobs.cleanup" {
		t.Fatalf("task.Name = %q", task.Name)
	}
	n, err := task.Run(context.Background())
	if err != nil || n != 7 {
		t.Fatalf("Run = (%d, %v), want (7, nil)", n, err)
	}
	if !cs.staleBefore.Equal(fixedNow.Add(-DefaultStaleTimeout)) || !cs.expiredBefore.Equal(fixedNow.Add(-DefaultRetention)) {
		t.Fatalf("cutoffs = (%v, %v)", cs.staleBefore, cs.expiredBefore)
	}

	cs.err = errors.New("boom")
	if _, err := task.Run(context.Background()); err == nil {
		t.Fatal("expected cleanup error")
	}
}
