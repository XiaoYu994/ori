package risk

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"ori/internal/link"
	"ori/internal/platform/logx"
)

const (
	// FeedFormatURL 表示逐行完整 HTTP(S) URL 列表（例如 OpenPhish feed.txt）。
	FeedFormatURL = "url"
	// FeedFormatHost 表示逐行域名或 hosts 文件格式黑名单（例如 Phishing Army blocklist）。
	FeedFormatHost = "host"

	// DefaultFeedRefreshInterval 是远程威胁情报源的默认周期刷新间隔。
	DefaultFeedRefreshInterval = time.Hour
	// MinFeedRefreshInterval 防止高频拉取打爆上游免费威胁情报源或触发限流封禁。
	MinFeedRefreshInterval = time.Minute
	// DefaultFeedTimeout 是单次拉取单个远程威胁情报源的默认超时（须小于 job.DefaultPeriodicTimeout）。
	DefaultFeedTimeout = 20 * time.Second
	// DefaultFeedMaxEntries 限制全部情报源合并后的内存条目总上限，防单机容器 OOM。
	DefaultFeedMaxEntries = 200_000

	maxFeedBodyBytes    = 16 << 20 // 单源最大读取 16 MiB
	maxFeedLineBytes    = 64 * 1024
	feedScannerInitSize = 4096
)

// FeedSource 描述一条可配置的远程文本威胁情报源（仅来自运维 YAML，不接受用户输入）。
type FeedSource struct {
	Name   string
	URL    string
	Format string
	Reason link.BanReason
}

// FeedStoreOptions 配置 L1 内存威胁情报快照库的拉取源、超时、内存上限与 HTTP 客户端。
type FeedStoreOptions struct {
	Sources    []FeedSource
	Timeout    time.Duration
	MaxEntries int
	HTTPClient *http.Client
	Logger     *slog.Logger
}

type feedMatch struct {
	source string
	reason link.BanReason
}

type sourceEntries struct {
	urls  []string
	hosts []string
}

type feedSnapshot struct {
	urls  map[string]feedMatch
	hosts map[string]feedMatch
}

/*
NormalizeFeedSources 校验并规范化威胁情报源列表（单一事实来源，供配置加载与 FeedStore 构造共用）：
- 名称去空白并小写且唯一，禁止空白或控制字符；
- URL 仅允许不带 userinfo 与 fragment 的 http/https 绝对地址（允许查询参数，日志输出统一脱敏）；
- format 仅取 "url" 或 "host"；reason 留空默认 phishing；
- 按名称升序排列，保证合并优先级与缓存规则指纹稳定确定。
*/
func NormalizeFeedSources(raw []FeedSource) ([]FeedSource, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]FeedSource, 0, len(raw))
	for i, src := range raw {
		name := strings.ToLower(strings.TrimSpace(src.Name))
		if name == "" || strings.ContainsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return nil, fmt.Errorf("sources[%d].name must be a non-empty token without whitespace", i)
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("duplicate feed source name %q", name)
		}
		seen[name] = struct{}{}

		rawURL := strings.TrimSpace(src.URL)
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
			return nil, fmt.Errorf("sources[%d].url must be a valid http or https URL without userinfo or fragment", i)
		}

		format := strings.ToLower(strings.TrimSpace(src.Format))
		if format != FeedFormatURL && format != FeedFormatHost {
			return nil, fmt.Errorf("sources[%d].format must be %q or %q, got %q", i, FeedFormatURL, FeedFormatHost, src.Format)
		}

		reason := link.BanReason(strings.ToLower(strings.TrimSpace(string(src.Reason))))
		if reason == "" {
			reason = link.BanReasonPhishing
		}
		if !reason.Valid() {
			return nil, fmt.Errorf("sources[%d].reason is invalid: %q", i, src.Reason)
		}

		out = append(out, FeedSource{
			Name:   name,
			URL:    rawURL,
			Format: format,
			Reason: reason,
		})
	}
	slices.SortFunc(out, func(a, b FeedSource) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

/*
FeedStore 在进程内维护由远程文本威胁情报源定期同步的只读内存快照（L1 本地威胁情报层）。
读路径通过 atomic.Pointer 无锁 O(1) 查询，写路径按源保留最近一次成功快照并在单源偶发故障时优雅降级，
避免上游 CDN 短暂抖动清空已有拦截库。
*/
type FeedStore struct {
	sources    []FeedSource
	timeout    time.Duration
	maxEntries int
	client     *http.Client
	logger     *slog.Logger

	mu        sync.Mutex
	perSource map[string]sourceEntries
	snap      atomic.Pointer[feedSnapshot]
}

// NewFeedStore 构造 L1 威胁情报快照库；至少需要 1 个合法情报源。
func NewFeedStore(opts FeedStoreOptions) (*FeedStore, error) {
	sources, err := NormalizeFeedSources(opts.Sources)
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, errors.New("at least one risk feed source is required")
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultFeedTimeout
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultFeedMaxEntries
	}
	client := opts.HTTPClient
	if client == nil {
		// 使用标准 http.Client 自动协商 gzip 压缩；源地址来自受信任的运维 YAML 配置。
		client = &http.Client{Timeout: timeout}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	s := &FeedStore{
		sources:    sources,
		timeout:    timeout,
		maxEntries: maxEntries,
		client:     client,
		logger:     logger,
		perSource:  make(map[string]sourceEntries, len(sources)),
	}
	s.snap.Store(&feedSnapshot{})
	return s, nil
}

// Refresh 并发拉取所有情报源并原子替换合并后的只读快照。
// 部分源失败时保留其最近一次成功数据并返回 nil；全部源均失败时保留旧快照并返回聚合错误。
func (s *FeedStore) Refresh(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	type fetchResult struct {
		entries sourceEntries
		err     error
	}
	results := make([]fetchResult, len(s.sources))
	var wg sync.WaitGroup
	for i, src := range s.sources {
		wg.Go(func() {
			entries, err := s.fetchSource(ctx, src)
			results[i] = fetchResult{entries: entries, err: err}
		})
	}
	wg.Wait()

	type failedSource struct {
		src FeedSource
		err error
	}
	var (
		succeeded int
		errs      []error
		failed    []failedSource
	)
	for i, src := range s.sources {
		res := results[i]
		if res.err != nil {
			errs = append(errs, fmt.Errorf("feed %s: %w", src.Name, res.err))
			failed = append(failed, failedSource{src: src, err: res.err})
			continue
		}
		s.perSource[src.Name] = res.entries
		succeeded++
	}
	if succeeded == 0 {
		// 全部源均失败时将聚合错误交由上层统一记录与处理，避免同错双打日志。
		return 0, errors.Join(errs...)
	}
	if ctx.Err() == nil {
		for _, f := range failed {
			s.logger.WarnContext(ctx, "risk feed refresh failed for source; keeping previous entries",
				"source", f.src.Name,
				"url", logx.RedactURL(f.src.URL),
				"err", f.err,
			)
		}
	}

	next := &feedSnapshot{
		urls:  make(map[string]feedMatch),
		hosts: make(map[string]feedMatch),
	}
	total := 0
	truncated := false
	for _, src := range s.sources {
		entries := s.perSource[src.Name]
		match := feedMatch{source: src.Name, reason: src.Reason}
		for _, u := range entries.urls {
			if _, exists := next.urls[u]; exists {
				continue
			}
			if total >= s.maxEntries {
				truncated = true
				break
			}
			next.urls[u] = match
			total++
		}
		if truncated {
			break
		}
		for _, h := range entries.hosts {
			if _, exists := next.hosts[h]; exists {
				continue
			}
			if total >= s.maxEntries {
				truncated = true
				break
			}
			next.hosts[h] = match
			total++
		}
		if truncated {
			break
		}
	}
	if truncated {
		s.logger.WarnContext(ctx, "risk feed entries capped at max_entries",
			"max_entries", s.maxEntries,
			"urls", len(next.urls),
			"hosts", len(next.hosts),
		)
	}
	s.snap.Store(next)
	// 汇总字段交由外层 periodic task completed 宽日志统一输出，避免每小时双打两条 INFO。
	logx.AddJobAttrs(ctx,
		slog.Int("sources_succeeded", succeeded),
		slog.Int("sources_total", len(s.sources)),
		slog.Int("urls", len(next.urls)),
		slog.Int("hosts", len(next.hosts)),
	)
	return int64(total), nil
}

func (s *FeedStore) fetchSource(ctx context.Context, src FeedSource) (sourceEntries, error) {
	if err := ctx.Err(); err != nil {
		return sourceEntries{}, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, src.URL, nil)
	if err != nil {
		return sourceEntries{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", "ori-risk-feed/1.0")

	resp, err := s.client.Do(req)
	if err != nil {
		if uerr, ok := errors.AsType[*url.Error](err); ok {
			copied := *uerr
			copied.URL = logx.RedactURL(uerr.URL)
			return sourceEntries{}, fmt.Errorf("fetch: %w", &copied)
		}
		return sourceEntries{}, fmt.Errorf("fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return sourceEntries{}, fmt.Errorf("unexpected http status %d", resp.StatusCode)
	}
	return parseFeedEntries(resp.Body, src.Format, s.maxEntries)
}

func parseFeedEntries(r io.Reader, format string, limit int) (sourceEntries, error) {
	return parseFeedEntriesWithMaxBytes(r, format, limit, maxFeedBodyBytes)
}

func parseFeedEntriesWithMaxBytes(r io.Reader, format string, limit int, maxBytes int64) (sourceEntries, error) {
	lr := &io.LimitedReader{R: r, N: maxBytes + 1}
	scanner := bufio.NewScanner(lr)
	scanner.Buffer(make([]byte, 0, feedScannerInitSize), maxFeedLineBytes)

	var (
		out         sourceEntries
		lastKind    uint8 // 0=none, 1=url, 2=host
		hitEntryCap bool
	)
	seen := make(map[string]struct{})
	for scanner.Scan() {
		lastKind = 0
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if idx := strings.IndexAny(line, "#;"); idx > 0 && unicode.IsSpace(rune(line[idx-1])) {
			line = strings.TrimSpace(line[:idx])
			if line == "" {
				continue
			}
		}

		switch format {
		case FeedFormatURL:
			norm, err := NormalizeURL(line)
			if err != nil {
				continue
			}
			if !strings.HasPrefix(norm, "http://") && !strings.HasPrefix(norm, "https://") {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			out.urls = append(out.urls, norm)
			lastKind = 1
		case FeedFormatHost:
			host, ok := parseFeedHostLine(line)
			if !ok {
				continue
			}
			if _, dup := seen[host]; dup {
				continue
			}
			seen[host] = struct{}{}
			out.hosts = append(out.hosts, host)
			lastKind = 2
		}
		if limit > 0 && len(seen) >= limit {
			hitEntryCap = true
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return sourceEntries{}, fmt.Errorf("scan feed body: %w", err)
	}
	// 若因触达单源字节上限截断，最后一行可能被拦腰切断（如域名截成半截后缀），保守丢弃末尾半行。
	if !hitEntryCap && lr.N == 0 {
		switch lastKind {
		case 1:
			out.urls = out.urls[:len(out.urls)-1]
		case 2:
			out.hosts = out.hosts[:len(out.hosts)-1]
		}
	}
	return out, nil
}

func parseFeedHostLine(line string) (string, bool) {
	fields := strings.Fields(line)
	var candidate string
	switch len(fields) {
	case 1:
		candidate = fields[0]
	case 2:
		// 兼容 hosts 文件格式（如 "0.0.0.0 evil.example" / "127.0.0.1 evil.example"）。
		if _, err := netip.ParseAddr(fields[0]); err != nil {
			return "", false
		}
		candidate = fields[1]
	default:
		return "", false
	}

	if strings.HasPrefix(candidate, "[") && strings.HasSuffix(candidate, "]") {
		candidate = candidate[1 : len(candidate)-1]
	}
	host := normalizeHost(candidate)
	if host == "" || host == "localhost" {
		return "", false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.IsLoopback() || addr.IsUnspecified() {
			return "", false
		}
		return addr.String(), true
	}
	if strings.Contains(host, ":") {
		return "", false
	}
	// 拒绝单段主机名（如误配顶级域 "com"/"dev"）、连续点以及含非法路径符的条目。
	if !strings.Contains(host, ".") || strings.Contains(host, "..") || strings.ContainsAny(host, "/?@\\") || strings.HasPrefix(host, ".") {
		return "", false
	}
	return host, true
}

// CheckURL 无锁查询单条 URL 是否命中内存威胁情报快照（先精确 URL，再精确主机及父域后缀）。
func (s *FeedStore) CheckURL(rawURL string) (Verdict, bool) {
	if s == nil {
		return Verdict{}, false
	}
	snap := s.snap.Load()
	if snap == nil || (len(snap.urls) == 0 && len(snap.hosts) == 0) {
		return Verdict{}, false
	}
	norm, err := NormalizeURL(rawURL)
	if err != nil {
		return Verdict{}, false
	}

	if m, ok := snap.urls[norm]; ok {
		return Verdict{
			Unsafe:  true,
			Reason:  m.reason,
			Detail:  "threat feed url (" + m.source + ")",
			Stage:   StageFeed,
			Outcome: OutcomeUnsafe,
		}, true
	}

	if len(snap.hosts) == 0 {
		return Verdict{}, false
	}
	u, err := url.Parse(norm)
	if err != nil {
		return Verdict{}, false
	}
	host := normalizeHost(u.Hostname())
	if host == "" {
		return Verdict{}, false
	}
	isIP := false
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.String()
		isIP = true
	}
	if m, ok := snap.hosts[host]; ok {
		return Verdict{
			Unsafe:  true,
			Reason:  m.reason,
			Detail:  "threat feed host (" + m.source + "): " + host,
			Stage:   StageFeed,
			Outcome: OutcomeUnsafe,
		}, true
	}
	// 域名按点分层向上匹配父域后缀，且至少保留两段（永不匹配单段顶级域）。
	if !isIP {
		candidate := host
		for {
			dot := strings.IndexByte(candidate, '.')
			if dot < 0 {
				break
			}
			candidate = candidate[dot+1:]
			if !strings.Contains(candidate, ".") {
				break
			}
			if m, ok := snap.hosts[candidate]; ok {
				return Verdict{
					Unsafe:  true,
					Reason:  m.reason,
					Detail:  "threat feed host (" + m.source + "): " + candidate,
					Stage:   StageFeed,
					Outcome: OutcomeUnsafe,
				}, true
			}
		}
	}
	return Verdict{}, false
}

// CheckBatch 批量核对重定向落地页与内嵌目标 URL，命中首条即短路返回。
func (s *FeedStore) CheckBatch(rawURLs []string) (Verdict, bool) {
	if s == nil || len(rawURLs) == 0 {
		return Verdict{}, false
	}
	for _, raw := range rawURLs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if v, matched := s.CheckURL(raw); matched {
			return v, true
		}
	}
	return Verdict{}, false
}

// FingerprintEntries 返回用于缓存规则指纹的脱敏情报源描述切片（不含查询串凭据）。
func (s *FeedStore) FingerprintEntries() []string {
	if s == nil || len(s.sources) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.sources))
	for _, src := range s.sources {
		out = append(out, fmt.Sprintf("%s|%s|%s|%s", src.Name, logx.RedactURL(src.URL), src.Format, src.Reason))
	}
	return out
}

// Stats 返回当前内存快照中的 URL 与主机条目数。
func (s *FeedStore) Stats() (urls, hosts int) {
	if s == nil {
		return 0, 0
	}
	snap := s.snap.Load()
	if snap == nil {
		return 0, 0
	}
	return len(snap.urls), len(snap.hosts)
}
