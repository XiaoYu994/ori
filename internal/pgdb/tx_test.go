package pgdb

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestWithTxCanceledContextReturnsEarly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	calls := 0
	// db 为 nil 时若未在入口拦截 ctx.Err()，BeginTx 会立即 panic。
	err := WithTx(ctx, nil, nil, func(*sql.Tx) error {
		calls++
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WithTx(canceled) = %v, want context.Canceled", err)
	}
	if calls != 0 {
		t.Fatalf("callback calls = %d, want 0", calls)
	}
}
