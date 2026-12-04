package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ori/internal/mcpserver"
)

const testSecretKey = "orik_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func mapEnv(vals map[string]string) func(string) string {
	return func(k string) string { return vals[k] }
}

func TestVersionFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	served := false

	code := run(context.Background(), []string{"--version"}, mapEnv(nil), &stdout, &stderr, func(context.Context, *mcp.Server) error {
		served = true
		return nil
	})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if served {
		t.Fatal("serve must not be invoked when --version is passed")
	}
	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr, got %q", stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "ori-mcp ") {
		t.Errorf("stdout = %q, want prefix 'ori-mcp '", stdout.String())
	}
}

func TestMissingAPIKeyFailsFast(t *testing.T) {
	var stdout, stderr bytes.Buffer
	served := false

	code := run(context.Background(), nil, mapEnv(map[string]string{
		"ORI_API_KEY": "   ",
	}), &stdout, &stderr, func(context.Context, *mcp.Server) error {
		served = true
		return nil
	})
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if served {
		t.Fatal("serve must not be invoked when ORI_API_KEY is missing")
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout must stay empty in stdio mode, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "ORI_API_KEY") {
		t.Errorf("stderr %q missing ORI_API_KEY hint", stderr.String())
	}
}

func TestRejectAPIKeyFlagAndInvalidOptions(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{
			name: "reject_api_key_flag",
			args: []string{"--api-key", testSecretKey},
			env:  map[string]string{"ORI_API_KEY": testSecretKey},
		},
		{
			name: "reject_positional_args",
			args: []string{"serve"},
			env:  map[string]string{"ORI_API_KEY": testSecretKey},
		},
		{
			name: "reject_zero_timeout",
			args: []string{"--timeout", "0s"},
			env:  map[string]string{"ORI_API_KEY": testSecretKey},
		},
		{
			name: "reject_negative_timeout",
			args: []string{"--timeout", "-5s"},
			env:  map[string]string{"ORI_API_KEY": testSecretKey},
		},
		{
			name: "reject_invalid_api_url",
			args: []string{"--api-url", "ftp://invalid"},
			env:  map[string]string{"ORI_API_KEY": testSecretKey},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			served := false

			code := run(context.Background(), tc.args, mapEnv(tc.env), &stdout, &stderr, func(context.Context, *mcp.Server) error {
				served = true
				return nil
			})
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (stderr=%q)", code, stderr.String())
			}
			if served {
				t.Fatal("serve must not be invoked on invalid options")
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout must stay empty on error, got %q", stdout.String())
			}
			if tc.name != "reject_api_key_flag" && strings.Contains(stderr.String(), testSecretKey) {
				t.Fatalf("API key leaked into stderr: %q", stderr.String())
			}
		})
	}
}

func TestParseOptionsPrecedence(t *testing.T) {
	var stderr bytes.Buffer

	opts, help, err := parseOptions(nil, mapEnv(map[string]string{
		"ORI_API_KEY": testSecretKey,
	}), &stderr)
	if err != nil || help {
		t.Fatalf("default parseOptions: err=%v help=%v", err, help)
	}
	if opts.apiURL != mcpserver.DefaultAPIURL {
		t.Errorf("default apiURL = %q, want %q", opts.apiURL, mcpserver.DefaultAPIURL)
	}
	if opts.timeout != mcpserver.DefaultTimeout {
		t.Errorf("default timeout = %v, want %v", opts.timeout, mcpserver.DefaultTimeout)
	}

	opts, _, err = parseOptions(nil, mapEnv(map[string]string{
		"ORI_API_KEY": testSecretKey,
		"ORI_API_URL": "https://ori.internal:8443",
	}), &stderr)
	if err != nil {
		t.Fatalf("env parseOptions: %v", err)
	}
	if opts.apiURL != "https://ori.internal:8443" {
		t.Errorf("env apiURL = %q, want https://ori.internal:8443", opts.apiURL)
	}

	opts, _, err = parseOptions([]string{"--api-url", "http://127.0.0.1:18081", "--timeout", "30s"}, mapEnv(map[string]string{
		"ORI_API_KEY": testSecretKey,
		"ORI_API_URL": "https://ori.internal:8443",
	}), &stderr)
	if err != nil {
		t.Fatalf("flag override parseOptions: %v", err)
	}
	if opts.apiURL != "http://127.0.0.1:18081" {
		t.Errorf("flag apiURL = %q, want http://127.0.0.1:18081", opts.apiURL)
	}
	if opts.timeout != 30*time.Second {
		t.Errorf("flag timeout = %v, want 30s", opts.timeout)
	}
}

func TestRunGracefulShutdownAndStdioCleanliness(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer api.Close()

	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())

	code := run(ctx, []string{"--api-url", api.URL}, mapEnv(map[string]string{
		"ORI_API_KEY": testSecretKey,
	}), &stdout, &stderr, func(ctx context.Context, srv *mcp.Server) error {
		clientTransport, serverTransport := mcp.NewInMemoryTransports()

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.Run(ctx, serverTransport)
		}()

		client := mcp.NewClient(&mcp.Implementation{Name: "cli-test", Version: "0.1.0"}, nil)
		session, err := client.Connect(ctx, clientTransport, nil)
		if err != nil {
			cancel()
			return err
		}
		defer func() { _ = session.Close() }()

		tools, err := session.ListTools(ctx, nil)
		if err != nil {
			cancel()
			return err
		}
		if len(tools.Tools) != 6 {
			cancel()
			return errors.New("expected 6 tools")
		}

		// 模拟收到 SIGINT/SIGTERM，验证优雅退出且返回码为 0。
		cancel()
		return <-errCh
	})

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout must stay completely clean in stdio mode, got %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on graceful shutdown, got %q", stderr.String())
	}
}
