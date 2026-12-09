package oauth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type stubNetTimeoutError struct{ msg string }

func (e stubNetTimeoutError) Error() string   { return e.msg }
func (e stubNetTimeoutError) Timeout() bool   { return true }
func (e stubNetTimeoutError) Temporary() bool { return true }

func TestRetryDialContext(t *testing.T) {
	t.Run("retries timed out dial on fresh attempt and succeeds", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls int
			dial := newRetryDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) {
				calls++
				if calls == 1 {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				c1, c2 := net.Pipe()
				t.Cleanup(func() {
					_ = c1.Close()
					_ = c2.Close()
				})
				return c1, nil
			}, 3, 2500*time.Millisecond)

			conn, err := dial(context.Background(), "tcp", "github.com:443")
			if err != nil {
				t.Fatalf("dial = %v, want nil", err)
			}
			if conn == nil {
				t.Fatal("dial returned nil conn")
			}
			if calls != 2 {
				t.Fatalf("calls = %d, want 2", calls)
			}
		})
	})

	t.Run("does not retry when parent context is canceled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parentCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				time.Sleep(50 * time.Millisecond)
				cancel()
			}()

			var calls int
			dial := newRetryDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) {
				calls++
				<-ctx.Done()
				return nil, ctx.Err()
			}, 3, 2500*time.Millisecond)

			conn, err := dial(parentCtx, "tcp", "github.com:443")
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if conn != nil {
				t.Fatalf("conn = %v, want nil", conn)
			}
			if calls != 1 {
				t.Fatalf("calls = %d, want 1 (must not retry after parent cancellation)", calls)
			}
		})
	})

	t.Run("does not retry on non-timeout dial error", func(t *testing.T) {
		var calls int
		dial := newRetryDialContext(func(context.Context, string, string) (net.Conn, error) {
			calls++
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}, 3, 2500*time.Millisecond)

		_, err := dial(context.Background(), "tcp", "127.0.0.1:1")
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("err = %v, want ECONNREFUSED", err)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1", calls)
		}
	})

	t.Run("stops after maxAttempts timeouts and returns deadline error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var calls int
			dial := newRetryDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) {
				calls++
				<-ctx.Done()
				return nil, ctx.Err()
			}, 3, 2500*time.Millisecond)

			_, err := dial(context.Background(), "tcp", "github.com:443")
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", err)
			}
			if calls != 3 {
				t.Fatalf("calls = %d, want 3", calls)
			}
		})
	})

	t.Run("stops immediately when parent deadline expires before attemptTimeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parentCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			var calls int
			dial := newRetryDialContext(func(ctx context.Context, _, _ string) (net.Conn, error) {
				calls++
				<-ctx.Done()
				return nil, ctx.Err()
			}, 3, 2500*time.Millisecond)

			_, err := dial(parentCtx, "tcp", "github.com:443")
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", err)
			}
			if calls != 1 {
				t.Fatalf("calls = %d, want 1", calls)
			}
		})
	})
}

func TestDefaultProviderHTTPClientClonesTransport(t *testing.T) {
	client := defaultProviderHTTPClient()
	if client == nil {
		t.Fatal("defaultProviderHTTPClient() = nil")
	}
	if client.Timeout != defaultProviderHTTPTimeout {
		t.Errorf("Timeout = %s, want %s", client.Timeout, defaultProviderHTTPTimeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("Transport = %T, want non-nil *http.Transport", client.Transport)
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok && tr == base {
		t.Fatal("Transport aliases http.DefaultTransport; must clone before customizing DialContext")
	}
	if tr.Proxy == nil {
		t.Error("Transport.Proxy = nil, want ProxyFromEnvironment preserved")
	}
	if tr.DialContext == nil {
		t.Error("Transport.DialContext = nil, want retry dialer installed")
	}
}

func TestWrapProviderContextErrorPreservesDetails(t *testing.T) {
	t.Run("parent deadline exceeded preserves underlying dial error", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		raw := &net.OpError{Op: "dial", Net: "tcp", Err: stubNetTimeoutError{msg: "i/o timeout"}}
		wrapped, ok := wrapProviderContextError("exchange github code", ctx, raw)
		if !ok {
			t.Fatal("wrapProviderContextError ok = false, want true")
		}
		if !errors.Is(wrapped, context.DeadlineExceeded) {
			t.Errorf("wrapped = %v, want errors.Is(context.DeadlineExceeded)", wrapped)
		}
		if !strings.Contains(wrapped.Error(), "dial tcp") || !strings.Contains(wrapped.Error(), "i/o timeout") {
			t.Errorf("wrapped = %q, want underlying dial detail preserved", wrapped.Error())
		}
	})

	t.Run("non-context net timeout maps to DeadlineExceeded", func(t *testing.T) {
		raw := stubNetTimeoutError{msg: "net/http: TLS handshake timeout"}
		wrapped, ok := wrapProviderContextError("github api /user", context.Background(), raw)
		if !ok {
			t.Fatal("wrapProviderContextError ok = false, want true")
		}
		if !errors.Is(wrapped, context.DeadlineExceeded) {
			t.Errorf("wrapped = %v, want errors.Is(context.DeadlineExceeded)", wrapped)
		}
		if !strings.Contains(wrapped.Error(), "TLS handshake timeout") {
			t.Errorf("wrapped = %q, want TLS timeout detail preserved", wrapped.Error())
		}
	})

	t.Run("non-timeout error is left for domain classification", func(t *testing.T) {
		if wrapped, ok := wrapProviderContextError("github api /user", context.Background(), syscall.ECONNREFUSED); ok || wrapped != nil {
			t.Fatalf("wrapProviderContextError = (%v, %v), want (nil, false)", wrapped, ok)
		}
	})
}
