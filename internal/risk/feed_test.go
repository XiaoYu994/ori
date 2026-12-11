package risk

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ori/internal/link"
	"ori/internal/platform/logx"
)

func TestNormalizeFeedSources(t *testing.T) {
	t.Run("normalizes defaults and sorts by name", func(t *testing.T) {
		got, err := NormalizeFeedSources([]FeedSource{
			{Name: " Phishing-Army ", URL: " https://phishing.army/blocklist.txt ", Format: " HOST "},
			{Name: "OpenPhish", URL: "https://cdn.example.com/feed.txt?v=1", Format: "URL", Reason: "MALWARE"},
		})
		if err != nil {
			t.Fatalf("NormalizeFeedSources: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2", len(got))
		}
		if got[0].Name != "openphish" || got[0].Format != FeedFormatURL || got[0].Reason != link.BanReasonMalware {
			t.Errorf("got[0] = %+v, want normalized openphish/url/malware", got[0])
		}
		if got[1].Name != "phishing-army" || got[1].Format != FeedFormatHost || got[1].Reason != link.BanReasonPhishing {
			t.Errorf("got[1] = %+v, want normalized phishing-army/host/phishing", got[1])
		}
	})

	invalidCases := []struct {
		name    string
		sources []FeedSource
		wantErr string
	}{
		{
			name:    "empty name",
			sources: []FeedSource{{Name: " ", URL: "https://feed.example/a.txt", Format: "url"}},
			wantErr: "name",
		},
		{
			name:    "whitespace in name",
			sources: []FeedSource{{Name: "open phish", URL: "https://feed.example/a.txt", Format: "url"}},
			wantErr: "name",
		},
		{
			name: "duplicate name case-insensitive",
			sources: []FeedSource{
				{Name: "OpenPhish", URL: "https://feed.example/a.txt", Format: "url"},
				{Name: "openphish", URL: "https://feed.example/b.txt", Format: "url"},
			},
			wantErr: "duplicate",
		},
		{
			name:    "invalid url scheme",
			sources: []FeedSource{{Name: "bad", URL: "ftp://feed.example/a.txt", Format: "url"}},
			wantErr: "url",
		},
		{
			name:    "url with userinfo",
			sources: []FeedSource{{Name: "bad", URL: "https://user:pass@feed.example/a.txt", Format: "url"}},
			wantErr: "url",
		},
		{
			name:    "url with fragment",
			sources: []FeedSource{{Name: "bad", URL: "https://feed.example/a.txt#frag", Format: "url"}},
			wantErr: "url",
		},
		{
			name:    "invalid format",
			sources: []FeedSource{{Name: "bad", URL: "https://feed.example/a.txt", Format: "csv"}},
			wantErr: "format",
		},
		{
			name:    "invalid reason",
			sources: []FeedSource{{Name: "bad", URL: "https://feed.example/a.txt", Format: "url", Reason: "bogus"}},
			wantErr: "reason",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NormalizeFeedSources(tc.sources); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("NormalizeFeedSources error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestFeedStoreRefreshLookupAndResilience(t *testing.T) {
	var failURLFeed atomic.Bool
	var failHostFeed atomic.Bool
	var urlCalls atomic.Int32
	var hostCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/urls.txt":
			urlCalls.Add(1)
			if failURLFeed.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(strings.Join([]string{
				"# OpenPhish style comment",
				"",
				"https://Phish.Example:443/login?id=1#frag",
				"http://drop.example:80/payload # inline comment",
				"ftp://ignored.example/file",
				"not a url",
			}, "\n")))
		case "/hosts.txt":
			hostCalls.Add(1)
			if failHostFeed.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(strings.Join([]string{
				"# Phishing Army & hosts file style",
				"; semicolon comment",
				"0.0.0.0 evil-bank.example.",
				"127.0.0.1 localhost",
				"127.0.0.1 127.0.0.1",
				"com",
				"bad..domain.example",
				"sub.scam.pages.dev # inline",
				"[2001:db8::9]",
			}, "\n")))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	store, err := NewFeedStore(FeedStoreOptions{
		Sources: []FeedSource{
			{Name: "urls", URL: srv.URL + "/urls.txt?token=super-secret-token", Format: FeedFormatURL, Reason: link.BanReasonPhishing},
			{Name: "hosts", URL: srv.URL + "/hosts.txt", Format: FeedFormatHost, Reason: link.BanReasonMalware},
		},
		Timeout:    2 * time.Second,
		MaxEntries: 100,
		HTTPClient: srv.Client(),
		Logger:     slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	if err != nil {
		t.Fatalf("NewFeedStore: %v", err)
	}

	// 1. 预取消的 context 不得触发任何出站 HTTP 请求。
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Refresh(cancelledCtx); !isContextCanceled(err) {
		t.Fatalf("Refresh(cancelled) err = %v, want context.Canceled", err)
	}
	if urlCalls.Load() != 0 || hostCalls.Load() != 0 {
		t.Fatalf("cancelled Refresh made HTTP calls: urls=%d hosts=%d, want 0/0", urlCalls.Load(), hostCalls.Load())
	}

	// 2. 首次成功刷新并验证 URL / Host / 子域匹配与安全边界，同时断言刷新摘要写入 JobEvent 而不重复打 INFO 日志。
	logBuf.Reset()
	infoStore, err := NewFeedStore(FeedStoreOptions{
		Sources: []FeedSource{
			{Name: "urls", URL: srv.URL + "/urls.txt?token=super-secret-token", Format: FeedFormatURL, Reason: link.BanReasonPhishing},
			{Name: "hosts", URL: srv.URL + "/hosts.txt", Format: FeedFormatHost, Reason: link.BanReasonMalware},
		},
		Timeout:    2 * time.Second,
		MaxEntries: 100,
		HTTPClient: srv.Client(),
		Logger:     slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})),
	})
	if err != nil {
		t.Fatalf("NewFeedStore(info): %v", err)
	}
	evCtx, jobEv := logx.WithJobEvent(context.Background())
	if _, err := infoStore.Refresh(evCtx); err != nil {
		t.Fatalf("infoStore.Refresh: %v", err)
	}
	if logBuf.Len() != 0 {
		t.Errorf("successful Refresh must not emit duplicate INFO log, got: %s", logBuf.String())
	}
	gotAttrs := make(map[string]any, 4)
	for _, a := range jobEv.Attrs() {
		gotAttrs[a.Key] = a.Value.Any()
	}
	if gotAttrs["sources_succeeded"] != int64(2) || gotAttrs["sources_total"] != int64(2) ||
		gotAttrs["urls"] != int64(2) || gotAttrs["hosts"] != int64(3) {
		t.Errorf("Refresh JobEvent attrs = %+v, want sources_succeeded=2 sources_total=2 urls=2 hosts=3", gotAttrs)
	}

	n, err := store.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	urlsCount, hostsCount := store.Stats()
	if n != 5 || urlsCount != 2 || hostsCount != 3 {
		t.Fatalf("stats = (n=%d, urls=%d, hosts=%d), want (5, 2, 3)", n, urlsCount, hostsCount)
	}

	if v, ok := store.CheckURL("https://phish.example/login?id=1"); !ok || !v.Unsafe || v.Stage != StageFeed || v.Reason != link.BanReasonPhishing {
		t.Errorf("exact URL check = (%+v, %v), want unsafe/feed/phishing", v, ok)
	}
	if v, ok := store.CheckURL("https://www.evil-bank.example/verify"); !ok || !v.Unsafe || v.Stage != StageFeed || v.Reason != link.BanReasonMalware {
		t.Errorf("subdomain host check = (%+v, %v), want unsafe/feed/malware", v, ok)
	}
	if v, ok := store.CheckURL("https://sub.scam.pages.dev/a"); !ok || !v.Unsafe {
		t.Errorf("exact shared-hosting subdomain check = (%+v, %v), want unsafe", v, ok)
	}
	if v, ok := store.CheckURL("https://other.pages.dev/a"); ok || v.Unsafe {
		t.Errorf("sibling pages.dev subdomain must not match: (%+v, %v)", v, ok)
	}
	if v, ok := store.CheckURL("https://not-evil-bank.example/"); ok || v.Unsafe {
		t.Errorf("lookalike suffix without dot boundary must not match: (%+v, %v)", v, ok)
	}
	if v, ok := store.CheckURL("https://example.com/"); ok || v.Unsafe {
		t.Errorf("single-label TLD entry 'com' must never match: (%+v, %v)", v, ok)
	}
	if v, ok := store.CheckURL("http://[2001:db8::9]/x"); !ok || !v.Unsafe || v.Reason != link.BanReasonMalware {
		t.Errorf("ipv6 host check = (%+v, %v), want unsafe/malware", v, ok)
	}
	if v, ok := store.CheckURL("http://[2001:0db8::0009]/x"); !ok || !v.Unsafe || v.Reason != link.BanReasonMalware {
		t.Errorf("non-canonical ipv6 host check = (%+v, %v), want unsafe/malware", v, ok)
	}

	// 3. 部分源失败：hosts 失败时应保留其旧数据，Refresh 返回 nil 并记录 1 条降级告警。
	failHostFeed.Store(true)
	logBuf.Reset()
	if _, err := store.Refresh(context.Background()); err != nil {
		t.Fatalf("partial failure Refresh err = %v, want nil", err)
	}
	if !strings.Contains(logBuf.String(), "risk feed refresh failed for source") || !strings.Contains(logBuf.String(), `"source":"hosts"`) {
		t.Errorf("partial failure expected source warn log, got: %s", logBuf.String())
	}
	if v, ok := store.CheckURL("https://evil-bank.example/"); !ok || !v.Unsafe {
		t.Errorf("previous host snapshot lost on partial failure: (%+v, %v)", v, ok)
	}

	// 4. 全部源失败：返回聚合错误且不泄露 URL 查询凭据，同时不重复打 WarnContext，保留原有快照。
	failURLFeed.Store(true)
	logBuf.Reset()
	if _, err := store.Refresh(context.Background()); err == nil {
		t.Fatal("all-failed Refresh = nil, want error")
	} else if strings.Contains(err.Error(), "super-secret-token") {
		t.Errorf("Refresh error leaked secret query token: %v", err)
	}
	if logBuf.Len() != 0 {
		t.Errorf("all-failed Refresh must not double-log warnings while returning error, got: %s", logBuf.String())
	}
	if v, ok := store.CheckURL("https://phish.example/login?id=1"); !ok || !v.Unsafe {
		t.Errorf("previous URL snapshot lost on total failure: (%+v, %v)", v, ok)
	}
}

func TestFeedStoreMaxEntriesCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("a.example\nb.example\nc.example\nd.example\n"))
	}))
	defer srv.Close()

	store, err := NewFeedStore(FeedStoreOptions{
		Sources:    []FeedSource{{Name: "capped", URL: srv.URL, Format: FeedFormatHost}},
		MaxEntries: 2,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewFeedStore: %v", err)
	}
	n, err := store.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if n != 2 {
		t.Errorf("capped count = %d, want 2", n)
	}

	// 单源超出字节上限被截断时，应丢弃可能被拦腰切断的末尾半行域名，防止错误后缀入库。
	body := "first.example\nsecond.example.com\n"
	got, err := parseFeedEntriesWithMaxBytes(strings.NewReader(body), FeedFormatHost, 100, int64(len("first.example\nsecond.ex")))
	if err != nil {
		t.Fatalf("parseFeedEntriesWithMaxBytes: %v", err)
	}
	if len(got.hosts) != 1 || got.hosts[0] != "first.example" {
		t.Errorf("truncated hosts = %v, want only [first.example]", got.hosts)
	}
}

func isContextCanceled(err error) bool {
	return err != nil && strings.Contains(err.Error(), context.Canceled.Error())
}
