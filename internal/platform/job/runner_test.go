package job

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/platform/logx"
)

type fakeQueue struct {
	mu             sync.Mutex
	jobs           []Job
	nextID         int64
	reaped         []ReapedRecord
	reapErr        error
	ages           map[string]time.Duration
	agesErr        error
	lastClaimKinds []string

	claimedCount atomic.Int32
	claimCalls   atomic.Int32
}

func newFakeQueue() *fakeQueue {
	return &fakeQueue{
		ages: make(map[string]time.Duration),
	}
}

func (q *fakeQueue) add(j Job) int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.nextID++
	j.ID = q.nextID
	if j.Status == "" {
		j.Status = StatusPending
	}
	if j.MaxAttempts <= 0 {
		j.MaxAttempts = DefaultMaxAttempts
	}
	if j.RunAt.IsZero() {
		j.RunAt = time.Now()
	}
	q.jobs = append(q.jobs, j)
	return j.ID
}

func (q *fakeQueue) get(id int64) (Job, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.jobs {
		if j.ID == id {
			return j, true
		}
	}
	return Job{}, false
}

func (q *fakeQueue) Claim(_ context.Context, p ClaimParams) ([]Job, error) {
	q.claimCalls.Add(1)
	q.mu.Lock()
	defer q.mu.Unlock()

	q.lastClaimKinds = slices.Clone(p.Kinds)
	if len(p.Kinds) == 0 {
		return nil, nil
	}
	allowed := make(map[string]struct{}, len(p.Kinds))
	for _, k := range p.Kinds {
		if k != "" {
			allowed[k] = struct{}{}
		}
	}

	now := time.Now()
	runningByTenant := make(map[int64]int)
	if p.MaxPerTenant > 0 {
		for i := range q.jobs {
			if q.jobs[i].Status == StatusRunning && q.jobs[i].TenantID != nil {
				runningByTenant[*q.jobs[i].TenantID]++
			}
		}
	}
	var out []Job
	for i := range q.jobs {
		if len(out) >= p.Limit {
			break
		}
		j := &q.jobs[i]
		if j.Status != StatusPending || j.RunAt.After(now) {
			continue
		}
		if _, ok := allowed[j.Kind]; !ok {
			continue
		}
		if p.MaxPerTenant > 0 && j.TenantID != nil && runningByTenant[*j.TenantID] >= p.MaxPerTenant {
			continue
		}
		j.Status = StatusRunning
		if j.TenantID != nil {
			runningByTenant[*j.TenantID]++
		}
		j.Attempts++
		j.LockVersion++
		j.LockedBy = p.LockedBy
		lockedAt := now
		lockedUntil := now.Add(p.Lease)
		j.LockedAt = &lockedAt
		j.LockedUntil = &lockedUntil
		out = append(out, *j)
		q.claimedCount.Add(1)
	}
	return out, nil
}

func (q *fakeQueue) Complete(_ context.Context, id int64, lockedBy string, lockVersion int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.jobs {
		if q.jobs[i].ID == id && q.jobs[i].Status == StatusRunning &&
			q.jobs[i].LockedBy == lockedBy && q.jobs[i].LockVersion == lockVersion {
			now := time.Now()
			q.jobs[i].Status = StatusDone
			q.jobs[i].LockedBy = ""
			q.jobs[i].LockedAt = nil
			q.jobs[i].LockedUntil = nil
			q.jobs[i].LastError = ""
			q.jobs[i].FinishedAt = &now
			return nil
		}
	}
	return ErrLeaseLost
}

func (q *fakeQueue) Retry(_ context.Context, p RetryParams) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.jobs {
		if q.jobs[i].ID == p.ID && q.jobs[i].Status == StatusRunning &&
			q.jobs[i].LockedBy == p.LockedBy && q.jobs[i].LockVersion == p.LockVersion {
			j := &q.jobs[i]
			j.Status = StatusPending
			if !p.ConsumeAttempt && j.Attempts > 0 {
				j.Attempts--
			}
			j.RunAt = time.Now().Add(p.Delay)
			j.LockedBy = ""
			j.LockedAt = nil
			j.LockedUntil = nil
			j.LastError = p.LastError
			return nil
		}
	}
	return ErrLeaseLost
}

func (q *fakeQueue) Dead(_ context.Context, id int64, lockedBy string, lockVersion int64, lastError string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.jobs {
		if q.jobs[i].ID == id && q.jobs[i].Status == StatusRunning &&
			q.jobs[i].LockedBy == lockedBy && q.jobs[i].LockVersion == lockVersion {
			now := time.Now()
			q.jobs[i].Status = StatusDead
			q.jobs[i].LockedBy = ""
			q.jobs[i].LockedAt = nil
			q.jobs[i].LockedUntil = nil
			q.jobs[i].LastError = lastError
			q.jobs[i].FinishedAt = &now
			return nil
		}
	}
	return ErrLeaseLost
}

func (q *fakeQueue) ReapExpired(_ context.Context, retryDelay time.Duration, limit int) ([]ReapedRecord, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.reapErr != nil {
		return nil, q.reapErr
	}
	if limit <= 0 {
		limit = DefaultReapBatchSize
	}
	now := time.Now()
	var records []ReapedRecord
	for i := range q.jobs {
		if len(records) >= limit {
			break
		}
		j := &q.jobs[i]
		if j.Status != StatusRunning || j.LockedUntil == nil || j.LockedUntil.After(now) {
			continue
		}
		j.LockedAt = nil
		j.LockedUntil = nil
		j.LockedBy = ""
		if j.Attempts >= j.MaxAttempts {
			j.Status = StatusDead
			j.FinishedAt = &now
			j.LastError = "lease expired"
		} else {
			j.Status = StatusPending
			j.RunAt = now.Add(retryDelay)
			j.LastError = "lease expired"
		}
		records = append(records, ReapedRecord{ID: j.ID, Kind: j.Kind, Status: j.Status})
	}
	q.reaped = append(q.reaped, records...)
	return records, nil
}

func (q *fakeQueue) OldestPendingAges(_ context.Context) (map[string]time.Duration, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.agesErr != nil {
		return nil, q.agesErr
	}
	out := make(map[string]time.Duration, len(q.ages))
	for k, v := range q.ages {
		out[k] = v
	}
	return out, nil
}

func TestBackoffBounds(t *testing.T) {
	base := 2 * time.Second
	maxDelay := 10 * time.Second

	tests := []struct {
		attempt int
		wantMin time.Duration
		wantMax time.Duration
	}{
		{attempt: 1, wantMin: 1600 * time.Millisecond, wantMax: 2 * time.Second},
		{attempt: 2, wantMin: 3200 * time.Millisecond, wantMax: 4 * time.Second},
		{attempt: 3, wantMin: 6400 * time.Millisecond, wantMax: 8 * time.Second},
		{attempt: 4, wantMin: 8 * time.Second, wantMax: 10 * time.Second},
		{attempt: 20, wantMin: 8 * time.Second, wantMax: 10 * time.Second},
	}
	for _, tt := range tests {
		got := Backoff(tt.attempt, base, maxDelay)
		if got < tt.wantMin || got > tt.wantMax {
			t.Errorf("Backoff(%d) = %v, want in [%v, %v]", tt.attempt, got, tt.wantMin, tt.wantMax)
		}
	}
}

func TestRunnerLifecycleOutcomes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		idOK := q.add(Job{Kind: "ok"})
		idSkip := q.add(Job{Kind: "skip"})
		idPerm := q.add(Job{Kind: "perm"})
		idPanic := q.add(Job{Kind: "panic", MaxAttempts: 1})
		idUnknown := q.add(Job{Kind: "unknown"})

		reg := prometheus.NewRegistry()
		runner := New(q, map[string]Handler{
			"ok":    func(context.Context, Job) error { return nil },
			"skip":  func(context.Context, Job) error { return Skip("url changed") },
			"perm":  func(context.Context, Job) error { return Permanent(errors.New("bad json")) },
			"panic": func(context.Context, Job) error { panic("boom") },
		}, nil, reg, Options{
			Concurrency:     4,
			PollInterval:    50 * time.Millisecond,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()

		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned error: %v", err)
		}

		assertStatus := func(id int64, want string) {
			t.Helper()
			j, ok := q.get(id)
			if !ok {
				t.Fatalf("job %d missing", id)
			}
			if j.Status != want {
				t.Errorf("job %d status = %q, want %q", id, j.Status, want)
			}
		}
		assertStatus(idOK, StatusDone)
		assertStatus(idSkip, StatusDone)
		assertStatus(idPerm, StatusDead)
		assertStatus(idPanic, StatusDead)

		// 未注册的任务类型不得被 Claim 抢走或打进 dead，应原样留在 pending。
		jUnknown, ok := q.get(idUnknown)
		if !ok || jUnknown.Status != StatusPending || jUnknown.Attempts != 0 {
			t.Fatalf("unknown job = %+v (ok=%v), want pending with 0 attempts", jUnknown, ok)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("unknown", resultDead)); got != 0 {
			t.Errorf("processed{unknown,dead} = %v, want 0", got)
		}

		if got := testutil.ToFloat64(runner.processed.WithLabelValues("ok", resultDone)); got != 1 {
			t.Errorf("processed{ok,done} = %v, want 1", got)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("skip", resultSkipped)); got != 1 {
			t.Errorf("processed{skip,skipped} = %v, want 1", got)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("perm", resultDead)); got != 1 {
			t.Errorf("processed{perm,dead} = %v, want 1", got)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("panic", resultDead)); got != 1 {
			t.Errorf("processed{panic,dead} = %v, want 1", got)
		}
	})
}

func TestRunnerRetryBackoffAndDead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		id := q.add(Job{Kind: "flaky", MaxAttempts: 3})

		var attempts atomic.Int32
		reg := prometheus.NewRegistry()
		runner := New(q, map[string]Handler{
			"flaky": func(context.Context, Job) error {
				attempts.Add(1)
				return errors.New("temporary network error")
			},
		}, nil, reg, Options{
			Concurrency:     1,
			PollInterval:    50 * time.Millisecond,
			BaseBackoff:     time.Second,
			MaxBackoff:      5 * time.Second,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()

		// 第 1 次立即执行 -> 退避约 1s -> 第 2 次 -> 退避约 2s -> 第 3 次进入 dead。
		time.Sleep(5 * time.Second)
		synctest.Wait()

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned error: %v", err)
		}

		if got := attempts.Load(); got != 3 {
			t.Errorf("attempts = %d, want 3", got)
		}
		j, _ := q.get(id)
		if j.Status != StatusDead {
			t.Errorf("status = %q, want dead", j.Status)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("flaky", resultRetry)); got != 2 {
			t.Errorf("retry count = %v, want 2", got)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("flaky", resultDead)); got != 1 {
			t.Errorf("dead count = %v, want 1", got)
		}
	})
}

func TestRunnerDeferDoesNotConsumeAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		id := q.add(Job{Kind: "throttled", MaxAttempts: 1})

		var calls atomic.Int32
		runner := New(q, map[string]Handler{
			"throttled": func(context.Context, Job) error {
				if calls.Add(1) < 3 {
					return Defer(200*time.Millisecond, "host rate limited")
				}
				return nil
			},
		}, nil, prometheus.NewRegistry(), Options{
			Concurrency:     1,
			PollInterval:    50 * time.Millisecond,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()

		time.Sleep(time.Second)
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned error: %v", err)
		}

		j, _ := q.get(id)
		if j.Status != StatusDone {
			t.Fatalf("status = %q, want done (MaxAttempts=1 should not dead on Defer)", j.Status)
		}
		if j.Attempts != 1 {
			t.Errorf("attempts = %d, want 1", j.Attempts)
		}
	})
}

func TestRunnerReaperAndPeriodicTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		expired := time.Now().Add(-time.Second)
		q.add(Job{
			Kind:        KindLinkRiskScan,
			Status:      StatusRunning,
			Attempts:    1,
			MaxAttempts: 3,
			LockedAt:    &expired,
			LockedUntil: &expired,
			LockedBy:    "crashed-worker",
		})

		var handled atomic.Int32
		var cleaned atomic.Int32
		reg := prometheus.NewRegistry()
		runner := New(q, map[string]Handler{
			KindLinkRiskScan: func(context.Context, Job) error {
				handled.Add(1)
				return nil
			},
		}, nil, reg, Options{
			Concurrency:     2,
			PollInterval:    100 * time.Millisecond,
			BaseBackoff:     100 * time.Millisecond,
			ReapInterval:    500 * time.Millisecond,
			MetricsInterval: time.Hour,
			PeriodicTasks: []PeriodicTask{
				{
					Name:     "session-cleanup",
					Interval: 400 * time.Millisecond,
					Run: func(context.Context) (int64, error) {
						cleaned.Add(1)
						return 5, nil
					},
				},
			},
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()

		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned error: %v", err)
		}

		if got := testutil.ToFloat64(runner.reaped.WithLabelValues(KindLinkRiskScan)); got != 1 {
			t.Errorf("reaped = %v, want 1", got)
		}
		if got := handled.Load(); got != 1 {
			t.Errorf("reaped job handled = %d, want 1", got)
		}
		if got := cleaned.Load(); got < 3 {
			t.Errorf("periodic task runs = %d, want >= 3", got)
		}
	})
}

func TestRunnerGracefulShutdownWaitsAndTimesOut(t *testing.T) {
	t.Run("drains in-flight job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			q := newFakeQueue()
			id := q.add(Job{Kind: "slow"})
			q.add(Job{Kind: "slow"}) // 第二条不应在取消后被抢占

			started := make(chan struct{})
			release := make(chan struct{})
			runner := New(q, map[string]Handler{
				"slow": func(context.Context, Job) error {
					close(started)
					<-release
					return nil
				},
			}, nil, prometheus.NewRegistry(), Options{
				Concurrency:     1,
				PollInterval:    50 * time.Millisecond,
				ShutdownTimeout: 2 * time.Second,
				ReapInterval:    time.Hour,
				MetricsInterval: time.Hour,
			})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- runner.Run(ctx) }()

			<-started
			cancel()
			synctest.Wait()

			close(release)
			if err := <-done; err != nil {
				t.Fatalf("Run returned error: %v", err)
			}
			j, _ := q.get(id)
			if j.Status != StatusDone {
				t.Errorf("in-flight job status = %q, want done", j.Status)
			}
			if got := q.claimedCount.Load(); got != 1 {
				t.Errorf("claimedCount = %d, want 1 (should not claim after cancel)", got)
			}
		})
	})

	t.Run("cancels stuck job after shutdown timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			q := newFakeQueue()
			q.add(Job{Kind: "stuck"})

			started := make(chan struct{})
			runner := New(q, map[string]Handler{
				"stuck": func(ctx context.Context, _ Job) error {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				},
			}, nil, prometheus.NewRegistry(), Options{
				Concurrency:     1,
				PollInterval:    50 * time.Millisecond,
				ShutdownTimeout: 300 * time.Millisecond,
				JobTimeout:      time.Minute,
				ReapInterval:    time.Hour,
				MetricsInterval: time.Hour,
			})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- runner.Run(ctx) }()

			<-started
			cancel()
			err := <-done
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Run error = %v, want DeadlineExceeded", err)
			}
		})
	})

	t.Run("shutdown timeout on last attempt does not mark dead", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			q := newFakeQueue()
			id := q.add(Job{Kind: "stuck-last", MaxAttempts: 1})

			started := make(chan struct{})
			runner := New(q, map[string]Handler{
				"stuck-last": func(ctx context.Context, _ Job) error {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				},
			}, nil, prometheus.NewRegistry(), Options{
				Concurrency:     1,
				PollInterval:    50 * time.Millisecond,
				ShutdownTimeout: 300 * time.Millisecond,
				JobTimeout:      time.Minute,
				ReapInterval:    time.Hour,
				MetricsInterval: time.Hour,
			})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- runner.Run(ctx) }()

			<-started
			cancel()
			err := <-done
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Run error = %v, want DeadlineExceeded", err)
			}
			j, ok := q.get(id)
			if !ok {
				t.Fatalf("job %d missing", id)
			}
			if j.Status != StatusPending {
				t.Errorf("status = %q, want pending (must not move to dead on shutdown)", j.Status)
			}
			if j.Attempts != 0 {
				t.Errorf("attempts = %d, want 0 (must not consume attempt on shutdown)", j.Attempts)
			}
		})
	})
}

func TestRunnerStaleLeaseLostDoesNotOverwriteSameWorkerReclaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		id := q.add(Job{Kind: "aba", MaxAttempts: 3})

		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondStarted := make(chan struct{})
		releaseSecond := make(chan struct{})
		var calls atomic.Int32

		reg := prometheus.NewRegistry()
		runner := New(q, map[string]Handler{
			"aba": func(context.Context, Job) error {
				switch calls.Add(1) {
				case 1:
					close(firstStarted)
					<-releaseFirst
					return nil
				case 2:
					close(secondStarted)
					<-releaseSecond
					return nil
				default:
					return nil
				}
			},
		}, nil, reg, Options{
			WorkerID:        "same-worker",
			Concurrency:     2,
			PollInterval:    50 * time.Millisecond,
			LeaseDuration:   200 * time.Millisecond,
			JobTimeout:      10 * time.Second,
			ReapInterval:    100 * time.Millisecond,
			BaseBackoff:     50 * time.Millisecond,
			MetricsInterval: time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()

		<-firstStarted
		// 等第一个租约超时被同一进程 Reaper 回收并被同一 WorkerID 再次抢占。
		<-secondStarted

		// 第一个陈旧协程此时返回成功，必须被 Fencing Token 拦下，不能覆盖第二个协程的 running 状态也不能记 done 指标。
		close(releaseFirst)
		synctest.Wait()

		j, _ := q.get(id)
		if j.Status != StatusRunning || j.LockVersion != 2 {
			t.Fatalf("after stale completion: status=%q lockVersion=%d, want running v2", j.Status, j.LockVersion)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("aba", resultDone)); got != 0 {
			t.Fatalf("processed{done} after stale completion = %v, want 0", got)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("aba", resultLeaseLost)); got != 1 {
			t.Fatalf("processed{lease_lost} after stale completion = %v, want 1", got)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("aba", resultCommitError)); got != 0 {
			t.Fatalf("processed{commit_error} after stale completion = %v, want 0 (must not fire critical commit error alert on lease loss)", got)
		}

		close(releaseSecond)
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned error: %v", err)
		}

		j, _ = q.get(id)
		if j.Status != StatusDone || j.LockVersion != 2 {
			t.Fatalf("final job: status=%q lockVersion=%d, want done v2", j.Status, j.LockVersion)
		}
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("aba", resultDone)); got != 1 {
			t.Errorf("final processed{done} = %v, want 1", got)
		}
	})
}

func TestRunnerReaperDrainsAcrossBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		expired := time.Now().Add(-time.Second)
		for range 5 {
			q.add(Job{
				Kind:        KindLinkRiskScan,
				Status:      StatusRunning,
				Attempts:    1,
				MaxAttempts: 3,
				LockedAt:    &expired,
				LockedUntil: &expired,
				LockedBy:    "crashed-worker",
				LockVersion: 1,
			})
		}

		reg := prometheus.NewRegistry()
		runner := New(q, map[string]Handler{}, nil, reg, Options{
			Concurrency:     1,
			PollInterval:    time.Hour,
			ReapInterval:    100 * time.Millisecond,
			ReapBatchSize:   2,
			BaseBackoff:     time.Hour,
			MetricsInterval: time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()

		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned error: %v", err)
		}

		if got := testutil.ToFloat64(runner.reaped.WithLabelValues(KindLinkRiskScan)); got != 5 {
			t.Errorf("reaped = %v, want 5 across batches", got)
		}
	})
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func TestRunnerInjectsJobContextIntoLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf lockedBuffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo, Service: "console-worker"})
		downstream := logger.With("component", "verdict_cache")

		q := newFakeQueue()
		tenantID := int64(42)
		jobID := q.add(Job{Kind: KindLinkRiskScan, TenantID: &tenantID, MaxAttempts: 2})

		doneCh := make(chan struct{})
		runner := New(q, map[string]Handler{
			KindLinkRiskScan: func(ctx context.Context, _ Job) error {
				downstream.WarnContext(ctx, "downstream cache miss")
				close(doneCh)
				return errors.New("temporary fetch failure")
			},
		}, logger, prometheus.NewRegistry(), Options{
			Concurrency:     1,
			PollInterval:    20 * time.Millisecond,
			BaseBackoff:     time.Second,
			MetricsInterval: time.Hour,
			ReapInterval:    time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- runner.Run(ctx) }()

		<-doneCh
		synctest.Wait()
		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("Run error = %v", err)
		}

		var sawHandler, sawRetry bool
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatalf("decode log: %v\n%s", err, line)
			}
			switch entry["msg"] {
			case "downstream cache miss":
				sawHandler = true
				if entry["job_id"] != float64(jobID) || entry["job_kind"] != KindLinkRiskScan ||
					entry["tenant_id"] != float64(42) || entry["service"] != "console-worker" {
					t.Errorf("handler log = %+v", entry)
				}
			case "job":
				if entry["result"] == resultRetry {
					sawRetry = true
					if entry["job_id"] != float64(jobID) || entry["job_kind"] != KindLinkRiskScan || entry["tenant_id"] != float64(42) {
						t.Errorf("retry log = %+v", entry)
					}
					if _, ok := entry["duration_ms"]; !ok {
						t.Errorf("retry log missing duration_ms: %+v", entry)
					}
				}
			}
		}
		if !sawHandler || !sawRetry {
			t.Fatalf("sawHandler=%v sawRetry=%v\n%s", sawHandler, sawRetry, string(buf.Bytes()))
		}
	})
}

func TestRunnerRetryAfterOverridesBackoffAndMarksDeadOnExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		jobID := q.add(Job{Kind: KindWebhookDeliver, MaxAttempts: 2})

		var attempts atomic.Int32
		customDelay := 12 * time.Second

		runner := New(q, map[string]Handler{
			KindWebhookDeliver: func(_ context.Context, _ Job) error {
				attempts.Add(1)
				return RetryAfter(customDelay, errors.New("upstream 503"))
			},
		}, nil, prometheus.NewRegistry(), Options{
			Concurrency:     1,
			PollInterval:    20 * time.Millisecond,
			BaseBackoff:     time.Second,
			MaxBackoff:      2 * time.Second,
			MetricsInterval: time.Hour,
			ReapInterval:    time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- runner.Run(ctx) }()

		// 第一次尝试失败后，RunAt 应至少推迟 customDelay（远大于 MaxBackoff=2s）。
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()

		j1, ok := q.get(jobID)
		if !ok || j1.Status != StatusPending || j1.Attempts != 1 {
			t.Fatalf("after 1st attempt = %+v, want pending attempt 1", j1)
		}
		if remaining := time.Until(j1.RunAt); remaining < 11*time.Second {
			t.Fatalf("remaining backoff = %v, want ~%v", remaining, customDelay)
		}

		// 等待超过 customDelay，第二次尝试也失败，耗尽 MaxAttempts=2 进入 dead。
		time.Sleep(customDelay)
		synctest.Wait()

		j2, _ := q.get(jobID)
		if j2.Status != StatusDead || j2.Attempts != 2 || attempts.Load() != 2 {
			t.Fatalf("after 2nd attempt = %+v (calls=%d), want dead with 2 attempts", j2, attempts.Load())
		}

		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("Run error = %v", err)
		}
	})
}

func TestRunnerTracingConsumerSpanLinkAndLogCorrelation(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(t.Context())
		otel.SetTracerProvider(noop.NewTracerProvider())
	})

	var buf lockedBuffer
	logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo, Service: "console-worker"})

	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		tenantID := int64(42)
		const sourceTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		idDone := q.add(Job{Kind: KindLinkRiskScan, TenantID: &tenantID, Traceparent: sourceTraceparent})
		idRetry := q.add(Job{Kind: KindWebhookDeliver, TenantID: &tenantID, MaxAttempts: 2, Traceparent: "malformed-traceparent"})
		idSkip := q.add(Job{Kind: KindLinkPurgeStats, TenantID: &tenantID})

		var handled atomic.Int32
		allHandled := make(chan struct{})
		var closeOnce sync.Once
		markHandled := func() {
			if handled.Add(1) == 3 {
				closeOnce.Do(func() { close(allHandled) })
			}
		}

		runner := New(q, map[string]Handler{
			KindLinkRiskScan: func(ctx context.Context, _ Job) error {
				logger.InfoContext(ctx, "job running")
				markHandled()
				return nil
			},
			KindWebhookDeliver: func(ctx context.Context, _ Job) error {
				markHandled()
				return errors.New("upstream 500")
			},
			KindLinkPurgeStats: func(ctx context.Context, _ Job) error {
				markHandled()
				return Skip("already purged")
			},
		}, logger, prometheus.NewRegistry(), Options{
			Concurrency:     3,
			PollInterval:    10 * time.Millisecond,
			BaseBackoff:     time.Minute,
			MetricsInterval: time.Hour,
			ReapInterval:    time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- runner.Run(ctx) }()

		<-allHandled
		// 等待 3 个任务协程全部完成状态写回并重新进入空闲等待。
		synctest.Wait()
		j1, _ := q.get(idDone)
		j2, _ := q.get(idRetry)
		j3, _ := q.get(idSkip)
		if j1.Status != StatusDone || j2.Status != StatusPending || j3.Status != StatusDone {
			t.Fatalf("job statuses = (%s, %s, %s), want (done, pending, done)", j1.Status, j2.Status, j3.Status)
		}
		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("Run error = %v", err)
		}
	})

	spans := exp.GetSpans()
	byName := make(map[string]tracetest.SpanStub, len(spans))
	for _, sp := range spans {
		byName[sp.Name] = sp
	}

	doneSpan, ok := byName["job.process "+KindLinkRiskScan]
	if !ok {
		t.Fatalf("missing done span in %+v", spans)
	}
	if doneSpan.SpanKind != trace.SpanKindConsumer {
		t.Errorf("span kind = %v, want consumer", doneSpan.SpanKind)
	}
	if doneSpan.Parent.IsValid() {
		t.Errorf("consumer span should start a new root, got parent %+v", doneSpan.Parent)
	}
	if doneSpan.SpanContext.TraceID().String() == "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Error("consumer span reused producer trace_id instead of new root + link")
	}
	if len(doneSpan.Links) != 1 ||
		doneSpan.Links[0].SpanContext.TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" ||
		doneSpan.Links[0].SpanContext.SpanID().String() != "00f067aa0ba902b7" {
		t.Fatalf("done span links = %+v, want source traceparent link", doneSpan.Links)
	}
	if doneSpan.Status.Code != codes.Unset {
		t.Errorf("done span status = %v, want Unset", doneSpan.Status.Code)
	}
	doneAttrs := jobAttrMap(doneSpan.Attributes)
	if doneAttrs["ori.job.result"] != resultDone ||
		doneAttrs["ori.job.source_trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("done span attrs = %+v", doneAttrs)
	}

	retrySpan, ok := byName["job.process "+KindWebhookDeliver]
	if !ok {
		t.Fatalf("missing retry span in %+v", spans)
	}
	if len(retrySpan.Links) != 0 {
		t.Errorf("malformed traceparent should produce 0 links, got %+v", retrySpan.Links)
	}
	if retrySpan.Status.Code != codes.Error {
		t.Errorf("retry span status = %v, want Error", retrySpan.Status.Code)
	}

	skipSpan, ok := byName["job.process "+KindLinkPurgeStats]
	if !ok {
		t.Fatalf("missing skip span in %+v", spans)
	}
	if skipSpan.Status.Code != codes.Unset || jobAttrMap(skipSpan.Attributes)["ori.job.result"] != resultSkipped {
		t.Errorf("skip span = (%v, %+v)", skipSpan.Status.Code, skipSpan.Attributes)
	}

	var sawJobLog, sawRetryLog bool
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("decode log: %v", err)
		}
		switch entry["msg"] {
		case "job running":
			sawJobLog = true
			if entry["trace_id"] != doneSpan.SpanContext.TraceID().String() ||
				entry["span_id"] != doneSpan.SpanContext.SpanID().String() {
				t.Errorf("handler log trace mismatch: %+v vs %s/%s",
					entry, doneSpan.SpanContext.TraceID(), doneSpan.SpanContext.SpanID())
			}
		case "job":
			if entry["result"] == resultRetry {
				sawRetryLog = true
				if entry["trace_id"] != retrySpan.SpanContext.TraceID().String() {
					t.Errorf("retry log trace_id = %v, want %s", entry["trace_id"], retrySpan.SpanContext.TraceID())
				}
			}
		}
	}
	if !sawJobLog || !sawRetryLog {
		t.Fatalf("sawJobLog=%v sawRetryLog=%v", sawJobLog, sawRetryLog)
	}
}

type misbehavingKindQueue struct {
	mu      sync.Mutex
	claimed bool
	retried int
	dead    int
}

func (q *misbehavingKindQueue) Claim(_ context.Context, _ ClaimParams) ([]Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.claimed {
		return nil, nil
	}
	q.claimed = true
	return []Job{{
		ID:          999,
		Kind:        "unexpected.new_kind",
		Status:      StatusRunning,
		Attempts:    1,
		MaxAttempts: 5,
		LockVersion: 1,
	}}, nil
}

func (q *misbehavingKindQueue) Complete(context.Context, int64, string, int64) error { return nil }

func (q *misbehavingKindQueue) Retry(_ context.Context, _ RetryParams) error {
	q.mu.Lock()
	q.retried++
	q.mu.Unlock()
	return nil
}

func (q *misbehavingKindQueue) Dead(_ context.Context, _ int64, _ string, _ int64, _ string) error {
	q.mu.Lock()
	q.dead++
	q.mu.Unlock()
	return nil
}

func (q *misbehavingKindQueue) ReapExpired(context.Context, time.Duration, int) ([]ReapedRecord, error) {
	return nil, nil
}

func (q *misbehavingKindQueue) OldestPendingAges(context.Context) (map[string]time.Duration, error) {
	return nil, nil
}

func TestRunnerKindFilteringRollingUpgradeAndDefenseInDepth(t *testing.T) {
	t.Run("rolling upgrade isolates unknown kind until new worker starts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			q := newFakeQueue()
			idOld := q.add(Job{Kind: "old.kind"})
			// 即便新任务 run_at 更早，旧 worker 也绝不能抢占。
			idNew := q.add(Job{Kind: "export.csv", RunAt: time.Now().Add(-time.Hour)})

			oldRunner := New(q, map[string]Handler{
				"old.kind": func(context.Context, Job) error { return nil },
			}, nil, prometheus.NewRegistry(), Options{
				Concurrency:     2,
				PollInterval:    20 * time.Millisecond,
				ReapInterval:    time.Hour,
				MetricsInterval: time.Hour,
			})

			ctx1, cancel1 := context.WithCancel(context.Background())
			done1 := make(chan error, 1)
			go func() { done1 <- oldRunner.Run(ctx1) }()

			synctest.Wait()
			time.Sleep(80 * time.Millisecond)
			synctest.Wait()
			cancel1()
			if err := <-done1; err != nil {
				t.Fatalf("oldRunner.Run: %v", err)
			}

			jOld, _ := q.get(idOld)
			if jOld.Status != StatusDone {
				t.Fatalf("old job status = %q, want done", jOld.Status)
			}
			jNewBefore, _ := q.get(idNew)
			if jNewBefore.Status != StatusPending || jNewBefore.Attempts != 0 || jNewBefore.LockVersion != 0 {
				t.Fatalf("new job after old worker = %+v, want untouched pending", jNewBefore)
			}

			// 启动新版 worker（注册了 export.csv），新任务被正常消费完成。
			newRunner := New(q, map[string]Handler{
				"old.kind":   func(context.Context, Job) error { return nil },
				"export.csv": func(context.Context, Job) error { return nil },
			}, nil, prometheus.NewRegistry(), Options{
				Concurrency:     2,
				PollInterval:    20 * time.Millisecond,
				ReapInterval:    time.Hour,
				MetricsInterval: time.Hour,
			})

			ctx2, cancel2 := context.WithCancel(context.Background())
			done2 := make(chan error, 1)
			go func() { done2 <- newRunner.Run(ctx2) }()

			synctest.Wait()
			time.Sleep(80 * time.Millisecond)
			synctest.Wait()
			cancel2()
			if err := <-done2; err != nil {
				t.Fatalf("newRunner.Run: %v", err)
			}

			jNewAfter, _ := q.get(idNew)
			if jNewAfter.Status != StatusDone {
				t.Fatalf("new job after new worker = %+v, want done", jNewAfter)
			}
		})
	})

	t.Run("empty handler map makes zero claim calls", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			q := newFakeQueue()
			id := q.add(Job{Kind: "export.csv"})

			emptyRunner := New(q, map[string]Handler{}, nil, prometheus.NewRegistry(), Options{
				Concurrency:     2,
				PollInterval:    10 * time.Millisecond,
				ReapInterval:    time.Hour,
				MetricsInterval: time.Hour,
			})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- emptyRunner.Run(ctx) }()

			time.Sleep(60 * time.Millisecond)
			synctest.Wait()
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("emptyRunner.Run: %v", err)
			}

			if calls := q.claimCalls.Load(); calls != 0 {
				t.Fatalf("claimCalls = %d, want 0 when no handlers registered", calls)
			}
			j, _ := q.get(id)
			if j.Status != StatusPending {
				t.Fatalf("pending job status = %q, want pending", j.Status)
			}
		})
	})

	t.Run("unfiltered queue unknown kind schedules retry instead of immediate dead", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			q := &misbehavingKindQueue{}
			reg := prometheus.NewRegistry()
			runner := New(q, map[string]Handler{
				"known.kind": func(context.Context, Job) error { return nil },
			}, nil, reg, Options{
				Concurrency:     1,
				PollInterval:    20 * time.Millisecond,
				BaseBackoff:     time.Second,
				ReapInterval:    time.Hour,
				MetricsInterval: time.Hour,
			})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- runner.Run(ctx) }()

			synctest.Wait()
			time.Sleep(50 * time.Millisecond)
			synctest.Wait()
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("runner.Run: %v", err)
			}

			q.mu.Lock()
			retried, dead := q.retried, q.dead
			q.mu.Unlock()
			if retried != 1 || dead != 0 {
				t.Fatalf("retried=%d dead=%d, want retried=1 dead=0", retried, dead)
			}
			if got := testutil.ToFloat64(runner.processed.WithLabelValues("unexpected.new_kind", resultRetry)); got != 1 {
				t.Errorf("processed{retry} = %v, want 1", got)
			}
			if got := testutil.ToFloat64(runner.processed.WithLabelValues("unexpected.new_kind", resultDead)); got != 0 {
				t.Errorf("processed{dead} = %v, want 0", got)
			}
		})
	})
}

func jobAttrMap(attrs []attribute.KeyValue) map[string]any {
	out := make(map[string]any, len(attrs))
	for _, a := range attrs {
		out[string(a.Key)] = a.Value.AsInterface()
	}
	return out
}

func TestRunnerCanonicalJobLogAndBusinessAttrs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf lockedBuffer
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		q := newFakeQueue()
		tid := int64(7)
		doneID := q.add(Job{Kind: KindLinkRiskScan, TenantID: &tid, MaxAttempts: 5})
		skipID := q.add(Job{Kind: KindLinkPurgeStats, TenantID: &tid, MaxAttempts: 5})
		deferID := q.add(Job{Kind: KindLinkBulkImport, TenantID: &tid, MaxAttempts: 5})
		panicID := q.add(Job{Kind: KindWebhookDeliver, TenantID: &tid, MaxAttempts: 1})

		var count atomic.Int32
		allDone := make(chan struct{})
		mark := func() {
			if count.Add(1) == 4 {
				close(allDone)
			}
		}

		runner := New(q, map[string]Handler{
			KindLinkRiskScan: func(ctx context.Context, _ Job) error {
				logx.AddJobAttrs(ctx,
					slog.String("code", "AbC123xy"),
					slog.String("verdict_outcome", "safe"),
					// 保留字段名应被过滤，不覆盖外层 canonical 字段。
					slog.String("result", "spoofed"),
				)
				mark()
				return nil
			},
			KindLinkPurgeStats: func(ctx context.Context, _ Job) error {
				logx.AddJobAttrs(ctx, slog.Int64("link_id", 99))
				mark()
				return Skip("already purged")
			},
			KindLinkBulkImport: func(ctx context.Context, _ Job) error {
				logx.AddJobAttrs(ctx, slog.Int64("import_job_id", 15), slog.Int("processed_rows", 200))
				mark()
				return Defer(time.Hour, "more chunks")
			},
			KindWebhookDeliver: func(ctx context.Context, _ Job) error {
				logx.AddJobAttrs(ctx, slog.Int64("webhook_id", 3))
				defer mark()
				panic("boom-worker")
			},
		}, logger, prometheus.NewRegistry(), Options{
			WorkerID:        "worker-test-1",
			Concurrency:     4,
			PollInterval:    20 * time.Millisecond,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- runner.Run(ctx) }()

		<-allDone
		synctest.Wait()
		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("Run error = %v", err)
		}

		byJobID := make(map[int64][]map[string]any)
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatalf("decode log: %v\n%s", err, line)
			}
			if entry["msg"] != "job" {
				continue
			}
			id := int64(entry["job_id"].(float64))
			byJobID[id] = append(byJobID[id], entry)
		}

		for _, id := range []int64{doneID, skipID, deferID, panicID} {
			if len(byJobID[id]) != 1 {
				t.Fatalf("job %d expected 1 canonical job log, got %d:\n%s", id, len(byJobID[id]), string(buf.Bytes()))
			}
		}

		doneLog := byJobID[doneID][0]
		if doneLog["level"] != "INFO" || doneLog["result"] != resultDone || doneLog["code"] != "AbC123xy" || doneLog["verdict_outcome"] != "safe" || doneLog["worker_id"] != "worker-test-1" {
			t.Errorf("done canonical log = %+v", doneLog)
		}
		if _, ok := doneLog["duration_ms"]; !ok {
			t.Errorf("done canonical log missing duration_ms: %+v", doneLog)
		}

		skipLog := byJobID[skipID][0]
		if skipLog["level"] != "INFO" || skipLog["result"] != resultSkipped || skipLog["skip_reason"] != "already purged" || skipLog["link_id"] != float64(99) {
			t.Errorf("skip canonical log = %+v", skipLog)
		}

		deferLog := byJobID[deferID][0]
		if deferLog["level"] != "DEBUG" || deferLog["result"] != resultDeferred || deferLog["import_job_id"] != float64(15) || deferLog["processed_rows"] != float64(200) {
			t.Errorf("defer canonical log = %+v", deferLog)
		}

		panicLog := byJobID[panicID][0]
		if panicLog["level"] != "ERROR" || panicLog["result"] != resultDead || panicLog["panic"] != true || panicLog["webhook_id"] != float64(3) {
			t.Errorf("panic canonical log = %+v", panicLog)
		}
		if stack, _ := panicLog["stack"].(string); !strings.Contains(stack, "TestRunnerCanonicalJobLogAndBusinessAttrs") {
			t.Errorf("panic canonical log missing stack trace: %+v", panicLog)
		}
	})
}

type failingClaimQueue struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (q *failingClaimQueue) Claim(_ context.Context, _ ClaimParams) ([]Job, error) {
	q.mu.Lock()
	q.calls++
	err := q.err
	q.mu.Unlock()
	return nil, err
}

func (q *failingClaimQueue) Complete(context.Context, int64, string, int64) error { return nil }
func (q *failingClaimQueue) Retry(context.Context, RetryParams) error             { return nil }
func (q *failingClaimQueue) Dead(context.Context, int64, string, int64, string) error {
	return nil
}
func (q *failingClaimQueue) ReapExpired(context.Context, time.Duration, int) ([]ReapedRecord, error) {
	return nil, nil
}
func (q *failingClaimQueue) OldestPendingAges(context.Context) (map[string]time.Duration, error) {
	return map[string]time.Duration{}, nil
}

func TestRunnerClaimErrorBackoffAndThrottle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf lockedBuffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		q := &failingClaimQueue{err: errors.New("pg down")}

		runner := New(q, map[string]Handler{
			KindLinkRiskScan: func(context.Context, Job) error { return nil },
		}, logger, prometheus.NewRegistry(), Options{
			Concurrency:     1,
			PollInterval:    200 * time.Millisecond,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- runner.Run(ctx) }()

		// 经过 15 秒：退避序列为 0.2, 0.4, 0.8, 1.6, 3.2, 5, 5...，远少于无退避时的 75 次；
		// 节流窗口 10s，15s 内最多记 2 条 ERROR 且第 2 条带 suppressed > 0。
		time.Sleep(15 * time.Second)
		synctest.Wait()
		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("Run error = %v", err)
		}

		q.mu.Lock()
		calls := q.calls
		q.mu.Unlock()
		if calls < 5 || calls > 15 {
			t.Fatalf("claim calls during 15s outage = %d, want exponential backoff between 5 and 15", calls)
		}

		var claimLogs []map[string]any
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatalf("decode log: %v\n%s", err, line)
			}
			if entry["msg"] == "claim jobs" {
				claimLogs = append(claimLogs, entry)
			}
		}
		if len(claimLogs) != 2 {
			t.Fatalf("claim error logs in 15s = %d, want 2 (10s throttle):\n%s", len(claimLogs), string(buf.Bytes()))
		}
		if sup, _ := claimLogs[1]["suppressed"].(float64); sup <= 0 {
			t.Errorf("second throttled claim log missing suppressed > 0: %+v", claimLogs[1])
		}
	})
}

func TestRunnerPeriodicTaskLogsDurationMS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf lockedBuffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		q := newFakeQueue()

		var runs atomic.Int32
		done := make(chan struct{})
		runner := New(q, map[string]Handler{}, logger, prometheus.NewRegistry(), Options{
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
			PeriodicTasks: []PeriodicTask{
				{
					Name:     "cleanup.test",
					Interval: 100 * time.Millisecond,
					Run: func(_ context.Context) (int64, error) {
						n := runs.Add(1)
						if n == 1 {
							return 3, nil
						}
						if n == 2 {
							close(done)
							return 0, errors.New("cleanup boom")
						}
						return 0, nil
					},
				},
			},
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- runner.Run(ctx) }()

		<-done
		synctest.Wait()
		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("Run error = %v", err)
		}

		var sawCompleted, sawFailed bool
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatalf("decode log: %v\n%s", err, line)
			}
			switch entry["msg"] {
			case "periodic task completed":
				sawCompleted = true
				if _, ok := entry["duration_ms"]; !ok {
					t.Errorf("periodic completed log missing duration_ms: %+v", entry)
				}
			case "periodic task failed":
				sawFailed = true
				if _, ok := entry["duration_ms"]; !ok {
					t.Errorf("periodic failed log missing duration_ms: %+v", entry)
				}
			}
		}
		if !sawCompleted || !sawFailed {
			t.Fatalf("sawCompleted=%v sawFailed=%v\n%s", sawCompleted, sawFailed, string(buf.Bytes()))
		}
	})
}

func TestRunnerImmediateWakeupOnSingleTenantCapAndNoIdleSpin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		tenantID := int64(42)
		const totalJobs = 10
		for range totalJobs {
			q.add(Job{Kind: "ok", TenantID: &tenantID})
		}

		var handled atomic.Int32
		allDone := make(chan struct{})
		runner := New(q, map[string]Handler{
			"ok": func(context.Context, Job) error {
				if handled.Add(1) == totalJobs {
					close(allDone)
				}
				return nil
			},
		}, nil, prometheus.NewRegistry(), Options{
			Concurrency:     8,
			MaxPerTenant:    2,
			PollInterval:    time.Hour,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- runner.Run(ctx) }()

		// PollInterval 为 1 小时，若受 MaxPerTenant(2) < Concurrency(8) 截断后强睡 PollInterval，
		// 10 个任务绝不可能在几毫秒虚拟时间内全部消化完。
		<-allDone
		synctest.Wait()

		// 排空后再等待 10 分钟（仍远小于 1 小时 PollInterval），确认空闲时不会自旋刷 Claim。
		claimsAfterDrain := q.claimCalls.Load()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if got := q.claimCalls.Load(); got != claimsAfterDrain {
			t.Errorf("idle claim calls increased from %d to %d before PollInterval", claimsAfterDrain, got)
		}

		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("Run error = %v", err)
		}
		if got := handled.Load(); got != totalJobs {
			t.Fatalf("handled = %d, want %d", got, totalJobs)
		}
	})
}

type failingAfterFirstClaimQueue struct {
	*fakeQueue
	failAfter atomic.Int32
	calls     atomic.Int32
}

func (q *failingAfterFirstClaimQueue) Claim(ctx context.Context, p ClaimParams) ([]Job, error) {
	n := q.calls.Add(1)
	if n > q.failAfter.Load() {
		return nil, errors.New("db temporarily down")
	}
	return q.fakeQueue.Claim(ctx, p)
}

func TestRunnerSlotFreedDoesNotBypassClaimErrorBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := newFakeQueue()
		tenantID := int64(7)
		base.add(Job{Kind: "slow", TenantID: &tenantID})
		q := &failingAfterFirstClaimQueue{fakeQueue: base}
		q.failAfter.Store(1)

		releaseJob := make(chan struct{})
		jobStarted := make(chan struct{})
		runner := New(q, map[string]Handler{
			"slow": func(context.Context, Job) error {
				close(jobStarted)
				<-releaseJob
				return nil
			},
		}, nil, prometheus.NewRegistry(), Options{
			Concurrency:     4,
			MaxPerTenant:    1,
			PollInterval:    200 * time.Millisecond,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- runner.Run(ctx) }()

		<-jobStarted
		// 推进一次 PollInterval 触发第 2 次 Claim 失败，进入 claimErrBackoff=200ms 退避窗口。
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if got := q.calls.Load(); got != 2 {
			t.Fatalf("claim calls after first failure = %d, want 2", got)
		}

		// 在退避期内让在途任务结束并释放槽位，验证 slotFreed 不会绕过退避立刻重试 Claim。
		close(releaseJob)
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		if got := q.calls.Load(); got != 2 {
			t.Fatalf("slotFreed bypassed claim error backoff: calls = %d, want 2", got)
		}

		// 退避期满后应正常触发第 3 次 Claim。
		time.Sleep(160 * time.Millisecond)
		synctest.Wait()
		if got := q.calls.Load(); got < 3 {
			t.Fatalf("claim calls after backoff elapsed = %d, want >= 3", got)
		}

		cancel()
		if err := <-errCh; err != nil {
			t.Fatalf("Run error = %v", err)
		}
	})
}

func TestRunnerPeriodicTaskMetrics(t *testing.T) {
	okTask := PeriodicTask{
		Name:     "ok-task",
		Interval: time.Minute,
		Run:      func(context.Context) (int64, error) { return 3, nil },
	}
	slowTask := PeriodicTask{
		Name:     "demo-reset",
		Interval: 6 * time.Hour,
		Run:      func(context.Context) (int64, error) { return 0, nil },
	}
	errTask := PeriodicTask{
		Name:     "err-task",
		Interval: time.Minute,
		Run:      func(context.Context) (int64, error) { return 0, errors.New("boom") },
	}
	panicTask := PeriodicTask{
		Name:     "panic-task",
		Interval: time.Minute,
		Run:      func(context.Context) (int64, error) { panic("unexpected panic") },
	}
	invalidTasks := []PeriodicTask{
		{Name: "", Interval: time.Minute, Run: func(context.Context) (int64, error) { return 0, nil }},
		{Name: "zero-interval", Interval: 0, Run: func(context.Context) (int64, error) { return 0, nil }},
		{Name: "nil-run", Interval: time.Minute, Run: nil},
	}

	reg := prometheus.NewRegistry()
	runner := New(newFakeQueue(), nil, nil, reg, Options{
		PeriodicTasks: append([]PeriodicTask{okTask, slowTask, errTask, panicTask}, invalidTasks...),
	})

	// Pre-warmed zero last-success and configured interval series exist on /metrics before any run.
	if got := testutil.ToFloat64(runner.periodicLastSuccess.WithLabelValues("ok-task")); got != 0 {
		t.Fatalf("pre-warmed last_success = %v, want 0", got)
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("reg.Gather: %v", err)
	}
	intervals := make(map[string]float64)
	for _, mf := range families {
		if mf.GetName() != periodicIntervalMetricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "task" {
					intervals[lp.GetValue()] = m.GetGauge().GetValue()
				}
			}
		}
	}
	wantIntervals := map[string]float64{
		"ok-task":    60,
		"demo-reset": (6 * time.Hour).Seconds(),
		"err-task":   60,
		"panic-task": 60,
	}
	if len(intervals) != len(wantIntervals) {
		t.Fatalf("%s series = %v, want %v (invalid tasks must not be exposed)", periodicIntervalMetricName, intervals, wantIntervals)
	}
	for taskName, wantSec := range wantIntervals {
		if got, ok := intervals[taskName]; !ok || got != wantSec {
			t.Errorf("%s{task=%q} = %v (present=%v), want %v", periodicIntervalMetricName, taskName, got, ok, wantSec)
		}
	}

	runner.runPeriodicTask(context.Background(), okTask)
	if got := testutil.ToFloat64(runner.periodicRuns.WithLabelValues("ok-task", "success")); got != 1 {
		t.Fatalf("ok success = %v, want 1", got)
	}
	if got := testutil.ToFloat64(runner.periodicLastSuccess.WithLabelValues("ok-task")); got <= 0 {
		t.Fatalf("ok last_success = %v, want > 0", got)
	}

	runner.runPeriodicTask(context.Background(), errTask)
	if got := testutil.ToFloat64(runner.periodicRuns.WithLabelValues("err-task", "error")); got != 1 {
		t.Fatalf("err count = %v, want 1", got)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	runner.runPeriodicTask(canceledCtx, errTask)
	if got := testutil.ToFloat64(runner.periodicRuns.WithLabelValues("err-task", "error")); got != 1 {
		t.Fatalf("err count after shutdown cancel = %v, want 1", got)
	}

	runner.runPeriodicTask(context.Background(), panicTask)
	if got := testutil.ToFloat64(runner.periodicRuns.WithLabelValues("panic-task", "panic")); got != 1 {
		t.Fatalf("panic count = %v, want 1", got)
	}
}

type commitFailingQueue struct {
	*fakeQueue
	completeErr error
	retryErr    error
	deadErr     error
}

func (q *commitFailingQueue) Complete(ctx context.Context, id int64, lockedBy string, lockVersion int64) error {
	if q.completeErr != nil {
		return q.completeErr
	}
	return q.fakeQueue.Complete(ctx, id, lockedBy, lockVersion)
}

func (q *commitFailingQueue) Retry(ctx context.Context, p RetryParams) error {
	if q.retryErr != nil {
		return q.retryErr
	}
	return q.fakeQueue.Retry(ctx, p)
}

func (q *commitFailingQueue) Dead(ctx context.Context, id int64, lockedBy string, lockVersion int64, lastError string) error {
	if q.deadErr != nil {
		return q.deadErr
	}
	return q.fakeQueue.Dead(ctx, id, lockedBy, lockVersion, lastError)
}

func TestRunnerCommitErrorIncrementsMetricAndLogsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf lockedBuffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))

		base := newFakeQueue()
		base.add(Job{Kind: "complete.fail", MaxAttempts: 2})
		base.add(Job{Kind: "retry.fail", MaxAttempts: 3})
		base.add(Job{Kind: "dead.fail", MaxAttempts: 1})

		q := &commitFailingQueue{
			fakeQueue:   base,
			completeErr: errors.New("pg connection reset"),
			retryErr:    errors.New("pg pool timeout"),
			deadErr:     errors.New("pg read-only"),
		}

		reg := prometheus.NewRegistry()
		runner := New(q, map[string]Handler{
			"complete.fail": func(context.Context, Job) error { return nil },
			"retry.fail":    func(context.Context, Job) error { return errors.New("upstream 500") },
			"dead.fail":     func(context.Context, Job) error { return Permanent(errors.New("bad payload")) },
		}, logger, reg, Options{
			Concurrency:     3,
			PollInterval:    20 * time.Millisecond,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
		})

		// 验证预热的 commit_error 零值序列已注册到 Registry（启动即可被 Prometheus 采集到 0 基线）。
		if got := testutil.ToFloat64(runner.processed.WithLabelValues("complete.fail", resultCommitError)); got != 0 {
			t.Fatalf("pre-warmed commit_error = %v, want 0", got)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()

		synctest.Wait()
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run error = %v", err)
		}

		for _, kind := range []string{"complete.fail", "retry.fail", "dead.fail"} {
			if got := testutil.ToFloat64(runner.processed.WithLabelValues(kind, resultCommitError)); got != 1 {
				t.Errorf("processed{%s,commit_error} = %v, want 1", kind, got)
			}
			if got := testutil.ToFloat64(runner.processed.WithLabelValues(kind, resultLeaseLost)); got != 0 {
				t.Errorf("processed{%s,lease_lost} = %v, want 0", kind, got)
			}
			if got := testutil.ToFloat64(runner.processed.WithLabelValues(kind, resultDone)); got != 0 {
				t.Errorf("processed{%s,done} = %v, want 0", kind, got)
			}
		}

		// 确认从 Registry 实际 Gather 出的指标名与标签完全对齐 deploy/alerts.yml 的 OriJobCommitErrors。
		families, err := reg.Gather()
		if err != nil {
			t.Fatalf("reg.Gather: %v", err)
		}
		commitErrTotal := 0.0
		for _, mf := range families {
			if mf.GetName() != processedMetricName {
				continue
			}
			for _, m := range mf.GetMetric() {
				for _, lp := range m.GetLabel() {
					if lp.GetName() == "result" && lp.GetValue() == resultCommitError {
						commitErrTotal += m.GetCounter().GetValue()
					}
				}
			}
		}
		if commitErrTotal != 3 {
			t.Errorf("gathered %s{result=%q} sum = %v, want 3", processedMetricName, resultCommitError, commitErrTotal)
		}

		var errorLogs int
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var entry map[string]any
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatalf("decode log: %v\n%s", err, line)
			}
			if entry["msg"] == "job" && entry["result"] == resultCommitError && entry["level"] == "ERROR" {
				errorLogs++
			}
		}
		if errorLogs != 3 {
			t.Errorf("ERROR commit_error logs = %d, want 3\n%s", errorLogs, string(buf.Bytes()))
		}
	})
}

func TestRunnerPeriodicTaskRunOnStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		reg := prometheus.NewRegistry()

		var immediateCalls atomic.Int32
		var deferredCalls atomic.Int32
		immediateDone := make(chan struct{})

		runner := New(q, map[string]Handler{
			"noop": func(context.Context, Job) error { return nil },
		}, nil, reg, Options{
			Concurrency:     1,
			PollInterval:    time.Hour,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
			PeriodicTasks: []PeriodicTask{
				{
					Name:       "immediate.task",
					Interval:   time.Hour,
					RunOnStart: true,
					Run: func(context.Context) (int64, error) {
						if immediateCalls.Add(1) == 1 {
							close(immediateDone)
						}
						return 5, nil
					},
				},
				{
					Name:     "deferred.task",
					Interval: time.Hour,
					Run: func(context.Context) (int64, error) {
						deferredCalls.Add(1)
						return 1, nil
					},
				},
			},
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()

		<-immediateDone
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run error = %v", err)
		}

		if got := immediateCalls.Load(); got != 1 {
			t.Errorf("immediateCalls = %d, want 1", got)
		}
		if got := deferredCalls.Load(); got != 0 {
			t.Errorf("deferredCalls = %d, want 0 (must wait jittered interval)", got)
		}
		if got := testutil.ToFloat64(runner.periodicRuns.WithLabelValues("immediate.task", "success")); got != 1 {
			t.Errorf("periodicRuns{immediate.task,success} = %v, want 1", got)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		q := newFakeQueue()
		var calls atomic.Int32
		runner := New(q, map[string]Handler{
			"noop": func(context.Context, Job) error { return nil },
		}, nil, nil, Options{
			Concurrency:     1,
			PollInterval:    time.Hour,
			ReapInterval:    time.Hour,
			MetricsInterval: time.Hour,
			PeriodicTasks: []PeriodicTask{
				{
					Name:       "cancelled.task",
					Interval:   time.Hour,
					RunOnStart: true,
					Run: func(context.Context) (int64, error) {
						calls.Add(1)
						return 0, nil
					},
				},
			},
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := runner.Run(ctx); err != nil {
			t.Fatalf("Run with cancelled ctx = %v", err)
		}
		if got := calls.Load(); got != 0 {
			t.Errorf("calls after pre-cancelled ctx = %d, want 0", got)
		}
	})
}

func TestRunnerDeadLevelSourceTraceIDReapDetailsAndMetricsThrottle(t *testing.T) {
	t.Run("permanent dead logs ERROR, retry logs WARN, and source_trace_id propagates without tracing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var buf lockedBuffer
			logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
			q := newFakeQueue()
			deadID := q.add(Job{
				Kind:        "perm",
				MaxAttempts: 3,
				Traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			})
			retryID := q.add(Job{
				Kind:        "flaky",
				MaxAttempts: 3,
			})

			var done atomic.Int32
			runner := New(q, map[string]Handler{
				"perm": func(context.Context, Job) error {
					done.Add(1)
					return Permanent(errors.New("bad payload"))
				},
				"flaky": func(context.Context, Job) error {
					done.Add(1)
					return errors.New("temporary outage")
				},
			}, logger, nil, Options{
				Concurrency:     2,
				PollInterval:    5 * time.Millisecond,
				BaseBackoff:     time.Hour,
				ReapInterval:    time.Hour,
				MetricsInterval: time.Hour,
			})

			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() { errCh <- runner.Run(ctx) }()

			for done.Load() < 2 {
				time.Sleep(time.Millisecond)
			}
			synctest.Wait()
			cancel()
			if err := <-errCh; err != nil {
				t.Fatalf("Run error = %v", err)
			}

			byID := make(map[int64]map[string]any)
			for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				var entry map[string]any
				if err := json.Unmarshal(line, &entry); err != nil {
					t.Fatalf("decode log: %v\n%s", err, line)
				}
				if entry["msg"] != "job" {
					continue
				}
				byID[int64(entry["job_id"].(float64))] = entry
			}

			deadLog := byID[deadID]
			if deadLog == nil || deadLog["level"] != "ERROR" || deadLog["result"] != resultDead ||
				deadLog["source_trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" {
				t.Errorf("dead job log = %+v, want ERROR result=dead with source_trace_id", deadLog)
			}
			retryLog := byID[retryID]
			if retryLog == nil || retryLog["level"] != "WARN" || retryLog["result"] != resultRetry {
				t.Errorf("retry job log = %+v, want WARN result=retry", retryLog)
			}
		})
	})

	t.Run("reapOnce logs by_kind, dead count, and sample_job_ids", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		q := newFakeQueue()
		past := time.Now().Add(-time.Minute)
		id1 := q.add(Job{Kind: "webhook.deliver", Status: StatusRunning, Attempts: 1, MaxAttempts: 5, LockedUntil: &past})
		id2 := q.add(Job{Kind: "link.risk_scan", Status: StatusRunning, Attempts: 5, MaxAttempts: 5, LockedUntil: &past})
		runner := New(q, map[string]Handler{"webhook.deliver": func(context.Context, Job) error { return nil }}, logger, nil, Options{})

		runner.reapOnce(context.Background())

		var entry map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
			t.Fatalf("decode reap log: %v\n%s", err, buf.String())
		}
		if entry["msg"] != "reaped expired job leases" || entry["count"] != float64(2) || entry["dead"] != float64(1) {
			t.Fatalf("reap log = %+v", entry)
		}
		byKind, _ := entry["by_kind"].(map[string]any)
		if byKind["webhook.deliver"] != float64(1) || byKind["link.risk_scan"] != float64(1) {
			t.Errorf("by_kind = %+v, want 1 each", byKind)
		}
		ids, _ := entry["sample_job_ids"].([]any)
		if len(ids) != 2 || int64(ids[0].(float64)) != id1 || int64(ids[1].(float64)) != id2 {
			t.Errorf("sample_job_ids = %+v, want [%d %d]", ids, id1, id2)
		}
	})

	t.Run("reapOnce still logs summary for succeeded batches when later batch fails", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		q := &partialFailReapQueue{
			firstBatch: []ReapedRecord{
				{ID: 71, Kind: "webhook.deliver", Status: StatusPending},
				{ID: 72, Kind: "link.risk_scan", Status: StatusDead},
			},
			secondErr: errors.New("db hiccup"),
		}
		runner := New(q, nil, logger, nil, Options{ReapBatchSize: 2})

		runner.reapOnce(context.Background())

		var sawErr, sawSummary bool
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var e map[string]any
			if err := json.Unmarshal(line, &e); err != nil {
				t.Fatalf("decode log: %v\n%s", err, line)
			}
			if e["msg"] == "reap expired jobs" && e["level"] == "ERROR" {
				sawErr = true
			}
			if e["msg"] == "reaped expired job leases" && e["count"] == float64(2) && e["dead"] == float64(1) {
				sawSummary = true
			}
		}
		if !sawErr || !sawSummary {
			t.Fatalf("expected both batch error and prior summary (err=%v summary=%v):\n%s", sawErr, sawSummary, buf.String())
		}
	})

	t.Run("refreshOldestPending throttles repeated warnings and reports suppressed count", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var buf bytes.Buffer
			logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
			q := newFakeQueue()
			q.agesErr = errors.New("db unavailable")
			runner := New(q, nil, logger, nil, Options{})
			throttle := logx.NewThrottler(metricsErrLogInterval)

			runner.refreshOldestPending(context.Background(), throttle)
			runner.refreshOldestPending(context.Background(), throttle)
			runner.refreshOldestPending(context.Background(), throttle)
			time.Sleep(metricsErrLogInterval)
			runner.refreshOldestPending(context.Background(), throttle)

			lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
			if len(lines) != 2 {
				t.Fatalf("expected 2 throttled warn lines, got %d:\n%s", len(lines), buf.String())
			}
			var second map[string]any
			if err := json.Unmarshal(lines[1], &second); err != nil {
				t.Fatalf("decode second warn: %v", err)
			}
			if second["suppressed"] != float64(2) {
				t.Errorf("second warn suppressed = %v, want 2 (entry=%+v)", second["suppressed"], second)
			}
		})
	})
}

type partialFailReapQueue struct {
	failingClaimQueue
	calls      int
	firstBatch []ReapedRecord
	secondErr  error
}

func (q *partialFailReapQueue) ReapExpired(context.Context, time.Duration, int) ([]ReapedRecord, error) {
	q.calls++
	if q.calls == 1 {
		return q.firstBatch, nil
	}
	return nil, q.secondErr
}

func TestRunnerPeriodicTaskAttachesJobAttrsAndFiltersReservedKeys(t *testing.T) {
	var buf bytes.Buffer
	logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
	runner := New(newFakeQueue(), nil, logger, nil, Options{})

	runner.runPeriodicTask(context.Background(), PeriodicTask{
		Name:     "demo.reset",
		Interval: 6 * time.Hour,
		Run: func(ctx context.Context) (int64, error) {
			logx.AddJobAttrs(ctx,
				slog.Int("deleted_targets", 25),
				slog.String("reset_interval", "6h0m0s"),
				slog.String("task", "spoofed"),
				slog.Int64("affected", 999),
			)
			return 25, nil
		},
	})

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 1 {
		t.Fatalf("expected 1 canonical periodic log, got %d:\n%s", len(lines), buf.String())
	}
	var entry map[string]any
	if err := json.Unmarshal(lines[0], &entry); err != nil {
		t.Fatalf("decode periodic log: %v", err)
	}
	if entry["level"] != "INFO" || entry["msg"] != "periodic task completed" ||
		entry["task"] != "demo.reset" || entry["affected"] != float64(25) ||
		entry["deleted_targets"] != float64(25) || entry["reset_interval"] != "6h0m0s" {
		t.Errorf("periodic log = %+v", entry)
	}

	buf.Reset()
	runner.runPeriodicTask(context.Background(), PeriodicTask{
		Name:     "feeds.refresh",
		Interval: time.Hour,
		Run: func(ctx context.Context) (int64, error) {
			logx.AddJobAttrs(ctx, slog.Int("sources_total", 3))
			return 0, errors.New("all sources failed")
		},
	})
	var errEntry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &errEntry); err != nil {
		t.Fatalf("decode periodic err log: %v", err)
	}
	if errEntry["level"] != "ERROR" || errEntry["msg"] != "periodic task failed" ||
		errEntry["task"] != "feeds.refresh" || errEntry["sources_total"] != float64(3) ||
		errEntry["err"] != "all sources failed" {
		t.Errorf("periodic err log = %+v", errEntry)
	}
}
