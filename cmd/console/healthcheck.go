package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultHealthcheckTimeout = 2 * time.Second

type healthcheckOptions struct {
	url     string
	timeout time.Duration
}

func parseHealthcheckCommand(args []string, stderr io.Writer) (healthcheckOptions, bool, error) {
	fs := newFlagSet("healthcheck", stderr)
	urlFlag := fs.String("url", "", "健康检查探测 URL（http/https）")
	timeoutFlag := fs.Duration("timeout", defaultHealthcheckTimeout, "单次探测超时时间")
	ok, err := parseFlags(fs, args, stderr)
	if !ok {
		return healthcheckOptions{}, false, err
	}

	rawURL := strings.TrimSpace(*urlFlag)
	if rawURL == "" {
		_, _ = fmt.Fprintln(stderr, "console healthcheck: --url is required")
		writeUsage(stderr)
		return healthcheckOptions{}, false, errUsage
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		_, _ = fmt.Fprintf(stderr, "console healthcheck: invalid --url %q (must be http or https with host)\n", rawURL)
		return healthcheckOptions{}, false, errUsage
	}
	if *timeoutFlag <= 0 {
		_, _ = fmt.Fprintf(stderr, "console healthcheck: --timeout must be positive, got %s\n", *timeoutFlag)
		return healthcheckOptions{}, false, errUsage
	}
	return healthcheckOptions{
		url:     rawURL,
		timeout: *timeoutFlag,
	}, true, nil
}

/*
runHealthcheck 供 scratch 容器编排（Docker Compose healthcheck）替代 wget 探测本地 /readyz 或 /healthz。
刻意禁用代理与自动重定向，避免容器环境代理变量或意外 3xx 把未就绪服务误判为健康。
*/
func runHealthcheck(ctx context.Context, opts healthcheckOptions) error {
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = defaultHealthcheckTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	transport := &http.Transport{
		Proxy: nil,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, opts.url, nil)
	if err != nil {
		return fmt.Errorf("healthcheck build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck %s: %w", opts.url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("healthcheck %s: unexpected status %d", opts.url, resp.StatusCode)
	}
	return nil
}
