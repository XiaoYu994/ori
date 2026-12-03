package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseHealthcheckCommand(t *testing.T) {
	t.Run("valid url uses default timeout", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, ok, err := parseHealthcheckCommand([]string{"--url", "http://127.0.0.1:9090/readyz"}, &stderr)
		if err != nil || !ok {
			t.Fatalf("parseHealthcheckCommand = (%+v, %v, %v), want ok", opts, ok, err)
		}
		if opts.url != "http://127.0.0.1:9090/readyz" {
			t.Fatalf("url = %q, want http://127.0.0.1:9090/readyz", opts.url)
		}
		if opts.timeout != defaultHealthcheckTimeout {
			t.Fatalf("timeout = %s, want %s", opts.timeout, defaultHealthcheckTimeout)
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %s", stderr.String())
		}
	})

	t.Run("custom timeout", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, ok, err := parseHealthcheckCommand([]string{"--url", "https://127.0.0.1:9090/readyz", "--timeout", "750ms"}, &stderr)
		if err != nil || !ok {
			t.Fatalf("parseHealthcheckCommand = (%+v, %v, %v), want ok", opts, ok, err)
		}
		if opts.timeout != 750*time.Millisecond {
			t.Fatalf("timeout = %s, want 750ms", opts.timeout)
		}
	})

	t.Run("help returns ok=false and nil error", func(t *testing.T) {
		var stderr bytes.Buffer
		_, ok, err := parseHealthcheckCommand([]string{"--help"}, &stderr)
		if ok || err != nil {
			t.Fatalf("parseHealthcheckCommand(--help) = (%v, %v), want (false, nil)", ok, err)
		}
	})

	invalidCases := []struct {
		name string
		args []string
	}{
		{name: "missing url", args: nil},
		{name: "non-http scheme", args: []string{"--url", "file:///etc/passwd"}},
		{name: "missing host", args: []string{"--url", "http:///readyz"}},
		{name: "zero timeout", args: []string{"--url", "http://127.0.0.1:9090/readyz", "--timeout", "0s"}},
		{name: "negative timeout", args: []string{"--url", "http://127.0.0.1:9090/readyz", "--timeout", "-1s"}},
		{name: "unexpected positional arg", args: []string{"--url", "http://127.0.0.1:9090/readyz", "extra"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			_, ok, err := parseHealthcheckCommand(tc.args, &stderr)
			if ok || !errors.Is(err, errUsage) {
				t.Fatalf("parseHealthcheckCommand(%v) = (%v, %v), want (false, errUsage)", tc.args, ok, err)
			}
		})
	}
}

func TestRunHealthcheck(t *testing.T) {
	t.Run("200 succeeds without opening stores", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Method != http.MethodGet || r.URL.Path != "/readyz" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer srv.Close()

		var stdout, stderr bytes.Buffer
		err := run(
			[]string{"healthcheck", "--url", srv.URL + "/readyz"},
			&stdout, &stderr, failAdminOpen(t), failLinkOpen(t),
		)
		if err != nil {
			t.Fatalf("run(healthcheck) = %v, want nil", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("hits = %d, want 1", hits.Load())
		}
		if stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("expected silent output, got stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("503 fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		err := runHealthcheck(context.Background(), healthcheckOptions{
			url:     srv.URL,
			timeout: time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "503") {
			t.Fatalf("runHealthcheck = %v, want error mentioning 503", err)
		}
	})

	t.Run("302 does not follow redirect", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer redirector.Close()

		err := runHealthcheck(context.Background(), healthcheckOptions{
			url:     redirector.URL,
			timeout: time.Second,
		})
		if err == nil || !strings.Contains(err.Error(), "302") {
			t.Fatalf("runHealthcheck = %v, want error mentioning 302", err)
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target was called %d times, want 0", targetHits.Load())
		}
	})

	t.Run("timeout fails promptly", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			<-release
			w.WriteHeader(http.StatusOK)
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		err := runHealthcheck(context.Background(), healthcheckOptions{
			url:     srv.URL,
			timeout: 50 * time.Millisecond,
		})
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("runHealthcheck = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("canceled parent ctx short-circuits without dialing", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := runHealthcheck(ctx, healthcheckOptions{
			url:     srv.URL,
			timeout: time.Second,
		})
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("runHealthcheck = %v, want context.Canceled", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("server hits = %d, want 0", hits.Load())
		}
	})
}
