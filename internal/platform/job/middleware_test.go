package job

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestChainOrderAndNilHandling(t *testing.T) {
	if got := Chain(nil, func(next Handler) Handler { return next }); got != nil {
		t.Fatal("Chain(nil, ...) should return nil")
	}

	var trace []string
	mw := func(name string) Middleware {
		return func(next Handler) Handler {
			return func(ctx context.Context, j Job) error {
				trace = append(trace, name+":before")
				err := next(ctx, j)
				trace = append(trace, name+":after")
				return err
			}
		}
	}

	h := Chain(func(context.Context, Job) error {
		trace = append(trace, "handler")
		return nil
	}, mw("outer"), nil, mw("inner"))

	if err := h(context.Background(), Job{ID: 1}); err != nil {
		t.Fatalf("Chain handler error = %v", err)
	}
	want := []string{"outer:before", "inner:before", "handler", "inner:after", "outer:after"}
	if !slices.Equal(trace, want) {
		t.Fatalf("trace = %v, want %v", trace, want)
	}
}

func TestJSONHandler(t *testing.T) {
	type payload struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}

	t.Run("decodes valid json into typed payload", func(t *testing.T) {
		var got payload
		calls := 0
		h := JSONHandler(func(_ context.Context, j Job, p payload) error {
			calls++
			got = p
			if j.ID != 42 {
				t.Errorf("job.ID = %d, want 42", j.ID)
			}
			return nil
		})
		if err := h(context.Background(), Job{ID: 42, Kind: "demo.job", Payload: []byte(`{"id":7,"name":"ok"}`)}); err != nil {
			t.Fatalf("handler err = %v", err)
		}
		if calls != 1 || got != (payload{ID: 7, Name: "ok"}) {
			t.Fatalf("calls=%d got=%+v", calls, got)
		}
	})

	t.Run("returns permanent error on bad json without calling inner handler", func(t *testing.T) {
		calls := 0
		h := JSONHandler(func(context.Context, Job, payload) error {
			calls++
			return nil
		})
		err := h(context.Background(), Job{ID: 1, Kind: "demo.job", Payload: []byte(`{bad`)})
		if err == nil || !IsPermanent(err) {
			t.Fatalf("err = %v, want Permanent", err)
		}
		if calls != 0 {
			t.Fatalf("inner handler calls = %d, want 0", calls)
		}

		// Kind 为空时兜底前缀，不输出空任务名。
		errNoKind := h(context.Background(), Job{ID: 2, Payload: []byte(`{bad`)})
		if !IsPermanent(errNoKind) || errors.Unwrap(errNoKind) == nil {
			t.Fatalf("errNoKind = %v, want wrapped Permanent", errNoKind)
		}
		if calls != 0 {
			t.Fatalf("inner handler calls = %d, want 0", calls)
		}
	})
}
