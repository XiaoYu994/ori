package webmeta

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"

	"ori/internal/platform/safehttp"
)

func TestFetchTitlePriorityAndHeadStop(t *testing.T) {
	tests := []struct {
		name string
		html string
		want string
	}{
		{
			name: "og:title wins over twitter and title",
			html: `<!doctype html><html><head>
				<title>Doc Title</title>
				<meta name="twitter:title" content="Twitter Title">
				<meta property="og:title" content="  OG   Title  ">
			</head><body><title>Body Title</title></body></html>`,
			want: "OG Title",
		},
		{
			name: "twitter:title wins when og:title empty",
			html: `<html><head>
				<meta property="og:title" content="   ">
				<meta name="twitter:title" content="Twitter &amp; Co">
				<title>Doc Title</title>
			</head></html>`,
			want: "Twitter & Co",
		},
		{
			name: "falls back to title and strips control chars",
			html: "<html><head><title>\n\tHello\x00 \r\n World\x07!  </title></head><body><h1>Ignored</h1></body></html>",
			want: "Hello World!",
		},
		{
			name: "ignores titles after </head> or in <body>",
			html: `<html><head><meta charset="utf-8"></head><body><meta property="og:title" content="Late OG"><title>Late</title></body></html>`,
			want: "",
		},
		{
			name: "handles unclosed title before </head>",
			html: `<html><head><title>Unclosed Title</head></html>`,
			want: "Unclosed Title",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = io.WriteString(w, tt.html)
			}))
			defer srv.Close()

			f := NewFetcher(Options{AllowedHostPorts: []string{srv.Listener.Addr().String()}})
			got, err := f.FetchTitle(context.Background(), srv.URL)
			if err != nil {
				t.Fatalf("FetchTitle: %v", err)
			}
			if got != tt.want {
				t.Fatalf("FetchTitle = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFetchTitleGBKCharsetAndUTF8Truncation(t *testing.T) {
	gbkHTML, err := simplifiedchinese.GBK.NewEncoder().String(`<html><head><meta charset="gbk"><title>中文测试标题 · 欢迎访问</title></head></html>`)
	if err != nil {
		t.Fatalf("encode gbk: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gbk":
			w.Header().Set("Content-Type", "text/html; charset=gbk")
			_, _ = w.Write([]byte(gbkHTML))
		case "/long":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			// 70 个汉字 = 210 字节，超过 200 字节上限，必须按 rune 安全截断且保持合法 UTF-8。
			_, _ = io.WriteString(w, `<html><head><title>`+strings.Repeat("短", 70)+`</title></head></html>`)
		}
	}))
	defer srv.Close()

	f := NewFetcher(Options{AllowedHostPorts: []string{srv.Listener.Addr().String()}})

	gotGBK, err := f.FetchTitle(context.Background(), srv.URL+"/gbk")
	if err != nil {
		t.Fatalf("FetchTitle gbk: %v", err)
	}
	if gotGBK != "中文测试标题 · 欢迎访问" {
		t.Fatalf("gbk title = %q, want %q", gotGBK, "中文测试标题 · 欢迎访问")
	}

	gotLong, err := f.FetchTitle(context.Background(), srv.URL+"/long")
	if err != nil {
		t.Fatalf("FetchTitle long: %v", err)
	}
	if !utf8.ValidString(gotLong) {
		t.Fatalf("truncated title is not valid UTF-8: %q", gotLong)
	}
	if len(gotLong) > DefaultMaxTitleBytes {
		t.Fatalf("len(gotLong) = %d, want <= %d", len(gotLong), DefaultMaxTitleBytes)
	}
	// 每个“短”占 3 字节，200/3 = 66 个 = 198 字节。
	if len(gotLong) != 198 {
		t.Fatalf("len(gotLong) = %d, want 198", len(gotLong))
	}
}

func TestFetchTitleRespects64KiBCapAndNonHTMLSkip(t *testing.T) {
	var bodyReads atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			// 先填充 > 64 KiB 注释，再放 <title>，应被 64 KiB 上限截断而忽略后面的 <title>。
			padding := "<!-- " + strings.Repeat("x", 66*1024) + " -->"
			_, _ = io.WriteString(w, "<html><head>"+padding+"<title>Too Late</title></head></html>")
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"title":"<title>Not HTML</title>"}`)
		case "/pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.4 <title>PDF</title>"))
		case "/large-non-html":
			bodyReads.Add(1)
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(bytes.Repeat([]byte("A"), 1024))
		}
	}))
	defer srv.Close()

	f := NewFetcher(Options{AllowedHostPorts: []string{srv.Listener.Addr().String()}})

	gotLarge, err := f.FetchTitle(context.Background(), srv.URL+"/large")
	if err != nil {
		t.Fatalf("FetchTitle /large: %v", err)
	}
	if gotLarge != "" {
		t.Fatalf("FetchTitle /large = %q, want empty (exceeds 64 KiB cap)", gotLarge)
	}

	for _, path := range []string{"/json", "/pdf", "/large-non-html"} {
		got, err := f.FetchTitle(context.Background(), srv.URL+path)
		if err != nil {
			t.Fatalf("FetchTitle %s: %v", path, err)
		}
		if got != "" {
			t.Fatalf("FetchTitle %s = %q, want empty for non-HTML", path, got)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestFetchTitleSSRFBlockedAndCanceledContextZeroSideEffects(t *testing.T) {
	var calls atomic.Int32
	stubClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/html"}},
				Body:       io.NopCloser(strings.NewReader("<title>Should Not Reach</title>")),
			}, nil
		}),
	}

	limiter := safehttp.NewHostLimiter(1)
	f := NewFetcher(Options{
		HTTPClient:  stubClient,
		HostLimiter: limiter,
	})

	// 1. 已取消的 ctx 不得触发任何出站请求，也不得消耗 HostLimiter 令牌。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.FetchTitle(canceledCtx, "https://example.com/page"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("calls after canceled ctx = %d, want 0", calls.Load())
	}

	// 2. SSRF 内网地址与非白名单端口被拦截，同样不得触发底层 HTTP 请求（calls 仍为 0）。
	for _, blocked := range []string{
		"http://127.0.0.1/admin",
		"http://localhost/meta",
		"http://169.254.169.254/latest/meta-data/",
		"https://example.com:8443/custom-port",
		"https://user:pass@example.com/",
	} {
		if _, err := f.FetchTitle(context.Background(), blocked); err == nil {
			t.Fatalf("expected SSRF/validation error for %q", blocked)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("calls after blocked URLs = %d, want 0", calls.Load())
	}

	// 3. 确认前面的 canceled ctx 没有耗尽 example.com 的 1 req/s 令牌：第一次合法请求放行，第二次立即被限流且不再发起 HTTP 调用。
	got, err := f.FetchTitle(context.Background(), "https://example.com/page#anchor")
	if err != nil || got != "Should Not Reach" {
		t.Fatalf("first valid FetchTitle = (%q, %v), want (%q, nil)", got, err, "Should Not Reach")
	}
	if _, err := f.FetchTitle(context.Background(), "https://example.com/second"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("second rapid FetchTitle err = %v, want ErrRateLimited", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls after rate limit = %d, want 1", calls.Load())
	}
}

func TestFetchTitleEnforcesMaxRedirectsAndTimeout(t *testing.T) {
	var hops atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/loop":
			hops.Add(1)
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/slow":
			time.Sleep(150 * time.Millisecond)
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<title>Slow</title>")
		}
	}))
	defer srv.Close()

	f := NewFetcher(Options{
		Timeout:          50 * time.Millisecond,
		MaxRedirects:     3,
		AllowedHostPorts: []string{srv.Listener.Addr().String()},
	})

	if _, err := f.FetchTitle(context.Background(), srv.URL+"/loop"); err == nil {
		t.Fatal("expected redirect limit error")
	}
	if hops.Load() > 3 {
		t.Fatalf("redirect hops = %d, want <= 3", hops.Load())
	}

	if _, err := f.FetchTitle(context.Background(), srv.URL+"/slow"); err == nil {
		t.Fatal("expected timeout error")
	}
}

func TestFetchTitleChecksRedirectPolicyAndHostRateLimit(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<title>Secret</title>")
	}))
	defer target.Close()

	hop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/secret", http.StatusFound)
	}))
	defer hop.Close()

	// 1. 3xx 跳转命中自定义策略校验拒绝时，绝不能向目标站发起二次请求。
	sentinel := errors.New("redirect target blocked")
	f := NewFetcher(Options{
		AllowedHostPorts: []string{hop.Listener.Addr().String(), target.Listener.Addr().String()},
	})
	_, err := f.FetchTitleWithCheck(context.Background(), hop.URL+"/start", func(u *url.URL) error {
		if u.Host == target.Listener.Addr().String() {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("FetchTitleWithCheck err = %v, want %v", err, sentinel)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("targetHits = %d, want 0 after blocked redirect", targetHits.Load())
	}

	// 2. 跨主机 3xx 重定向也必须经过目标主机 HostLimiter，防止通过中转域名绕过目标站限流。
	var stubTargetHits atomic.Int32
	stubClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "allowed.example" {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"https://victim.example/page"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
			stubTargetHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/html"}},
				Body:       io.NopCloser(strings.NewReader("<title>Victim</title>")),
				Request:    req,
			}, nil
		}),
	}
	limiter := safehttp.NewHostLimiter(1)
	// 先耗尽 victim.example 的令牌。
	if _, ok := limiter.Allow("victim.example"); !ok {
		t.Fatal("expected initial victim.example token")
	}
	fLimited := NewFetcher(Options{
		HTTPClient:  stubClient,
		HostLimiter: limiter,
	})
	if _, err := fLimited.FetchTitle(context.Background(), "https://allowed.example/bounce"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("redirect to rate-limited host err = %v, want ErrRateLimited", err)
	}
	if stubTargetHits.Load() != 0 {
		t.Fatalf("stubTargetHits = %d, want 0 when redirect host is rate limited", stubTargetHits.Load())
	}
}
