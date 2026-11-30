package pgtx

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"ori/internal/audit"
	"ori/internal/platform/pgdb"
)

func TestRequireAuditMetaFailClosedAndFallback(t *testing.T) {
	ctx := context.Background()

	if _, _, _, err := RequireAuditMeta(ctx); !errors.Is(err, audit.ErrMissingMeta) {
		t.Fatalf("RequireAuditMeta(empty) = %v, want ErrMissingMeta", err)
	}

	invalidCtx := audit.WithMeta(ctx, audit.Meta{ActorKind: audit.ActorKind("rogue")})
	if _, _, _, err := RequireAuditMeta(invalidCtx); err == nil {
		t.Fatal("RequireAuditMeta(invalid) = nil, want error")
	}

	userCtx := audit.WithMeta(ctx, audit.UserMeta(42, "req-1"))
	kind, actorID, reqID, err := RequireAuditMeta(userCtx)
	if err != nil || kind != string(audit.ActorUser) || !actorID.Valid || actorID.Int64 != 42 || reqID != "req-1" {
		t.Fatalf("RequireAuditMeta(user) = (%q, %+v, %q, %v)", kind, actorID, reqID, err)
	}

	// RequireAuditMetaOrUser 仅在 ctx 无元数据时回退到显式 userID；ctx 中非法元数据绝不回退掩盖。
	if _, _, _, err := RequireAuditMetaOrUser(invalidCtx, 42); err == nil {
		t.Fatal("RequireAuditMetaOrUser(invalid ctx, explicit user) = nil, want error")
	}
	if _, _, _, err := RequireAuditMetaOrUser(ctx, 0); !errors.Is(err, audit.ErrMissingMeta) {
		t.Fatalf("RequireAuditMetaOrUser(empty, 0) = %v, want ErrMissingMeta", err)
	}
	fbKind, fbID, fbReq, err := RequireAuditMetaOrUser(ctx, 99)
	if err != nil || fbKind != string(audit.ActorUser) || !fbID.Valid || fbID.Int64 != 99 || fbReq != "" {
		t.Fatalf("RequireAuditMetaOrUser(fallback) = (%q, %+v, %q, %v)", fbKind, fbID, fbReq, err)
	}
}

type testTxEvent string

func (e testTxEvent) TxEventName() string { return string(e) }

func TestDispatchHooksOrderShortCircuitAndNil(t *testing.T) {
	var order []string
	wantErr := errors.New("boom")

	err := DispatchHooks(context.Background(), nil, []TxHook{
		nil,
		func(_ context.Context, _ *sql.Tx, ev TxEvent) error {
			order = append(order, "h1:"+ev.TxEventName())
			return nil
		},
		func(_ context.Context, _ *sql.Tx, _ TxEvent) error {
			order = append(order, "h2")
			return wantErr
		},
		func(_ context.Context, _ *sql.Tx, _ TxEvent) error {
			order = append(order, "h3")
			return nil
		},
	}, testTxEvent("link.created"))

	if !errors.Is(err, wantErr) {
		t.Fatalf("DispatchHooks err = %v, want %v", err, wantErr)
	}
	if len(order) != 2 || order[0] != "h1:link.created" || order[1] != "h2" {
		t.Fatalf("DispatchHooks execution order = %v, want [h1:link.created h2]", order)
	}
}

func TestParseMonthlyPartitionEndProtectsDefaultAndBadNames(t *testing.T) {
	spec := NewPartitionSpec("audit_logs", PartitionKeyTimestamptz)

	for _, skip := range []string{
		"audit_logs_default",
		"audit_logs_2026_00",
		"audit_logs_2026_13",
		"audit_logs_2026_1",
		"other_2026_11",
		"audit_logs_2026_11_extra",
	} {
		if _, ok := parseMonthlyPartitionEnd(spec.pattern, skip); ok {
			t.Errorf("parseMonthlyPartitionEnd(%q) = true, want false", skip)
		}
	}

	gotDec, ok := parseMonthlyPartitionEnd(spec.pattern, "audit_logs_2026_12")
	wantDec := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	if !ok || !gotDec.Equal(wantDec) {
		t.Fatalf("parseMonthlyPartitionEnd(2026_12) = (%v, %v), want (%v, true)", gotDec, ok, wantDec)
	}
}

func TestEnqueueJobsBatchValidation(t *testing.T) {
	ctx := context.Background()
	if err := EnqueueJobsBatch[int](ctx, nil, "link.risk_scan", 1, nil); err != nil {
		t.Fatalf("empty EnqueueJobsBatch = %v, want nil", err)
	}
	if err := EnqueueJobsBatch(ctx, nil, "link.risk_scan", 1, []int{1}); err == nil {
		t.Fatal("nil tx with non-empty payloads = nil, want error")
	}
}

func TestPartitionValidationAndConcurrency(t *testing.T) {
	ctx := context.Background()
	specs := []PartitionSpec{NewPartitionSpec("audit_logs", PartitionKeyTimestamptz)}
	now := time.Now().UTC()

	if _, err := EnsureMonthlyPartitions(ctx, nil, specs, now, -1); err == nil {
		t.Fatal("EnsureMonthlyPartitions(-1) = nil, want error")
	}
	if _, err := DropExpiredMonthlyPartitions(ctx, nil, specs, now, 0); err == nil {
		t.Fatal("DropExpiredMonthlyPartitions(0) = nil, want error")
	}

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		return
	}
	db, err := pgdb.Open(ctx, dsn, pgdb.PoolConfig{ApplicationName: "pgtx-test"})
	if err != nil {
		t.Fatalf("pgdb.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	release, err := pgdb.HoldTestDBLock(ctx, db)
	if err != nil {
		t.Fatalf("hold test db lock: %v", err)
	}
	defer release()

	// EnsureMonthlyPartitions 应允许多个并发副本同时调用而不会触发建表竞争错误。
	const workers = 4
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Go(func() {
			<-start
			_, ensureErr := EnsureMonthlyPartitions(ctx, db, specs, now.AddDate(0, 1, 0), 2)
			errCh <- ensureErr
		})
	}
	close(start)
	wg.Wait()
	close(errCh)

	for ensureErr := range errCh {
		if ensureErr != nil {
			t.Fatalf("concurrent EnsureMonthlyPartitions error: %v", ensureErr)
		}
	}
}
