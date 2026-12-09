// Package webmeta 提供防 SSRF、受限流且流式限长的网页标题（og:title / twitter:title / <title>）抓取能力。
package webmeta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"

	"ori/internal/platform/safehttp"
)

const (
	// DefaultTimeout 限制单次网页标题抓取的总超时（含建连、重定向与读取响应头/正文）。
	DefaultTimeout = 2500 * time.Millisecond
	// DefaultMaxRedirects 限制允许跟随的最大重定向跳数。
	DefaultMaxRedirects = 3
	// DefaultMaxBodyBytes 限制读取 HTML 响应体的最大字节数（64 KiB）。
	DefaultMaxBodyBytes int64 = 64 * 1024
	// DefaultMaxTitleBytes 限制返回标题的最大 UTF-8 字节数（与短链 title 上限对齐）。
	DefaultMaxTitleBytes = 200
	// DefaultHostRateLimit 限制对同一目标主机的默认每秒抓取次数。
	DefaultHostRateLimit = 5
	// maxRawTitleCollectBytes 防止畸形超大 <title> 在单次 64 KiB 预算内反复扩容。
	maxRawTitleCollectBytes = 4096
)

// ErrRateLimited 表示同一目标主机请求过于频繁，已被进程内 HostLimiter 限流。
var ErrRateLimited = errors.New("webmeta: target host rate limited")

// Options 配置网页标题抓取器的超时、重定向、正文上限、SSRF 白名单与主机限流策略。
type Options struct {
	Timeout          time.Duration
	MaxRedirects     int
	MaxBodyBytes     int64
	MaxTitleBytes    int
	HostRateLimit    int // <= 0 时使用默认值；若显式传入负数则关闭主机限流
	AllowedPorts     []int
	AllowedHostPorts []string
	HTTPClient       *http.Client
	HostLimiter      *safehttp.HostLimiter
	Resolver         safehttp.HostResolver
}

// Fetcher 是零业务依赖的网页元数据抓取器，内部复用 safehttp 客户端与主机限流器。
type Fetcher struct {
	client       *http.Client
	limiter      *safehttp.HostLimiter
	urlOpts      safehttp.URLValidationOptions
	timeout      time.Duration
	maxRedirects int
	maxBodyBytes int64
	maxTitleByte int
}

// NewFetcher 构造安全网页标题抓取器。
func NewFetcher(opts Options) *Fetcher {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	maxRedirects := opts.MaxRedirects
	if maxRedirects <= 0 {
		maxRedirects = DefaultMaxRedirects
	}
	maxBodyBytes := opts.MaxBodyBytes
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	maxTitleBytes := opts.MaxTitleBytes
	if maxTitleBytes <= 0 {
		maxTitleBytes = DefaultMaxTitleBytes
	}

	client := opts.HTTPClient
	if client == nil {
		client = safehttp.NewClient(safehttp.ClientOptions{
			Timeout:          timeout,
			MaxRedirects:     maxRedirects,
			AllowedPorts:     opts.AllowedPorts,
			AllowedHostPorts: opts.AllowedHostPorts,
			Resolver:         opts.Resolver,
		})
	}

	limiter := opts.HostLimiter
	if limiter == nil {
		perSec := opts.HostRateLimit
		if perSec == 0 {
			perSec = DefaultHostRateLimit
		}
		if perSec > 0 {
			limiter = safehttp.NewHostLimiter(perSec)
		}
	}

	return &Fetcher{
		client:  client,
		limiter: limiter,
		urlOpts: safehttp.URLValidationOptions{
			AllowedPorts:     opts.AllowedPorts,
			AllowedHostPorts: opts.AllowedHostPorts,
		},
		timeout:      timeout,
		maxRedirects: maxRedirects,
		maxBodyBytes: maxBodyBytes,
		maxTitleByte: maxTitleBytes,
	}
}

/*
FetchTitle 抓取目标网页标题，优先级为 og:title > twitter:title > <title>。
会在调用限流器与发起网络请求前优先检查 ctx.Err()，并通过 safehttp.ValidateURL 阻断 SSRF 地址；
非 HTML 响应或非 2xx 状态返回空标题与 nil error，不阻塞调用方。
*/
func (f *Fetcher) FetchTitle(ctx context.Context, rawURL string) (string, error) {
	return f.FetchTitleWithCheck(ctx, rawURL, nil)
}

/*
FetchTitleWithCheck 抓取目标网页标题，并在首次请求及每一次 3xx 重定向跳转前执行可选的 URL 校验（如演示沙盒白名单）
与按主机粒度的进程内限流，防止允许域名通过 3xx 跳板访问受限域名或绕过目标主机限流。
*/
func (f *Fetcher) FetchTitleWithCheck(ctx context.Context, rawURL string, checkURL func(*url.URL) error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	targetURL, err := normalizeFetchTarget(rawURL)
	if err != nil {
		return "", err
	}
	parsed, err := safehttp.ValidateURL(targetURL, f.urlOpts)
	if err != nil {
		return "", err
	}
	if checkURL != nil {
		if err := checkURL(parsed); err != nil {
			return "", err
		}
	}

	seenHosts := map[string]struct{}{
		strings.ToLower(parsed.Hostname()): {},
	}
	if f.limiter != nil {
		if _, allowed := f.limiter.Allow(parsed.Hostname()); !allowed {
			return "", ErrRateLimited
		}
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}

	fetchCtx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", fmt.Errorf("webmeta: build request: %w", err)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.1")
	req.Header.Set("User-Agent", "Ori-LinkPreview/1.0")

	// 浅拷贝 http.Client 复用连接池与安全 Transport，按次包裹 CheckRedirect 以逐跳校验自定义策略与主机限流。
	client := *f.client
	baseCheckRedirect := f.client.CheckRedirect
	client.CheckRedirect = func(redirectReq *http.Request, via []*http.Request) error {
		if baseCheckRedirect != nil {
			if err := baseCheckRedirect(redirectReq, via); err != nil {
				return err
			}
		} else if len(via) >= f.maxRedirects {
			return fmt.Errorf("webmeta: stopped after %d redirects", f.maxRedirects)
		}
		if checkURL != nil {
			if err := checkURL(redirectReq.URL); err != nil {
				return err
			}
		}
		if f.limiter != nil {
			host := strings.ToLower(redirectReq.URL.Hostname())
			if _, seen := seenHosts[host]; !seen {
				if _, allowed := f.limiter.Allow(host); !allowed {
					return ErrRateLimited
				}
				seenHosts[host] = struct{}{}
			}
		}
		return nil
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("webmeta: fetch %s: %w", parsed.Hostname(), err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil
	}

	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	body := io.LimitReader(resp.Body, f.maxBodyBytes)
	if ct != "" {
		if !isHTMLContentType(ct) {
			return "", nil
		}
	} else {
		sniffLen := min(512, int(f.maxBodyBytes))
		buf := make([]byte, sniffLen)
		n, readErr := io.ReadFull(body, buf)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return "", fmt.Errorf("webmeta: sniff body: %w", readErr)
		}
		buf = buf[:n]
		if n == 0 {
			return "", nil
		}
		sniffed := http.DetectContentType(buf)
		if !isHTMLContentType(sniffed) {
			return "", nil
		}
		ct = sniffed
		body = io.MultiReader(bytes.NewReader(buf), body)
	}

	utf8Reader, err := charset.NewReader(body, ct)
	if err != nil {
		return "", fmt.Errorf("webmeta: decode charset: %w", err)
	}

	rawTitle := extractHeadTitle(utf8Reader)
	return normalizeAndTruncateTitle(rawTitle, f.maxTitleByte), nil
}

// normalizeFetchTarget 保留原始路径与查询串，仅剥离仅在客户端生效的 #fragment，
// 避免带锚点的合法短链目标被 safehttp.ValidateURL 的禁止 fragment 规则误伤。
func normalizeFetchTarget(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", safehttp.ErrInvalidURL
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %w", safehttp.ErrInvalidURL, err)
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u.String(), nil
}

func isHTMLContentType(ct string) bool {
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return mediaType == "text/html" || mediaType == "application/xhtml+xml"
}

func extractHeadTitle(r io.Reader) string {
	z := html.NewTokenizer(r)
	var (
		ogTitle      string
		twitterTitle string
		docTitle     string
		inTitle      bool
		titleBuf     strings.Builder
	)

	finalize := func() string {
		if inTitle && docTitle == "" {
			// html.Tokenizer 在 <title> 内进入 RCDATA 模式，缺失 </title> 时会把后续 </head>/<body> 吞为文本。
			docTitle = cleanTitleWhitespace(stripUnclosedTitleMarkup(titleBuf.String()))
		}
		return pickBestTitle(ogTitle, twitterTitle, docTitle)
	}

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return finalize()

		case html.StartTagToken, html.SelfClosingTagToken:
			tn, hasAttr := z.TagName()
			tag := string(tn)
			if tag == "body" {
				return finalize()
			}
			if tag == "title" {
				if tt == html.StartTagToken && docTitle == "" {
					inTitle = true
					titleBuf.Reset()
				}
				continue
			}
			if tag == "meta" && hasAttr {
				prop, name, content := readMetaAttrs(z)
				switch {
				case strings.EqualFold(prop, "og:title"):
					if ogTitle == "" {
						if cleaned := cleanTitleWhitespace(content); cleaned != "" {
							ogTitle = cleaned
						}
					}
				case strings.EqualFold(name, "twitter:title") || strings.EqualFold(prop, "twitter:title"):
					if twitterTitle == "" {
						if cleaned := cleanTitleWhitespace(content); cleaned != "" {
							twitterTitle = cleaned
						}
					}
				}
			}

		case html.TextToken:
			if inTitle && titleBuf.Len() < maxRawTitleCollectBytes {
				text := z.Text()
				remain := maxRawTitleCollectBytes - titleBuf.Len()
				if len(text) > remain {
					text = text[:remain]
				}
				titleBuf.Write(text)
			}

		case html.EndTagToken:
			tn, _ := z.TagName()
			tag := string(tn)
			if tag == "title" && inTitle {
				inTitle = false
				if docTitle == "" {
					docTitle = cleanTitleWhitespace(titleBuf.String())
				}
				titleBuf.Reset()
			} else if tag == "head" {
				return finalize()
			}
		}
	}
}

func readMetaAttrs(z *html.Tokenizer) (prop, name, content string) {
	for {
		k, v, more := z.TagAttr()
		switch string(k) {
		case "property":
			prop = string(v)
		case "name":
			name = string(v)
		case "content":
			content = string(v)
		}
		if !more {
			return prop, name, content
		}
	}
}

func stripUnclosedTitleMarkup(raw string) string {
	lower := strings.ToLower(raw)
	for _, marker := range []string{"</head", "<body"} {
		if idx := strings.Index(lower, marker); idx >= 0 {
			raw = raw[:idx]
			lower = lower[:idx]
		}
	}
	return raw
}

func pickBestTitle(ogTitle, twitterTitle, docTitle string) string {
	if ogTitle != "" {
		return ogTitle
	}
	if twitterTitle != "" {
		return twitterTitle
	}
	return docTitle
}

// cleanTitleWhitespace 剥离控制字符并将连续空白折叠为单个空格。
func cleanTitleWhitespace(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	pendingSpace := false
	for _, r := range raw {
		if r == utf8.RuneError {
			continue
		}
		if unicode.IsSpace(r) {
			if b.Len() > 0 {
				pendingSpace = true
			}
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

func normalizeAndTruncateTitle(raw string, maxBytes int) string {
	cleaned := cleanTitleWhitespace(raw)
	if cleaned == "" || maxBytes <= 0 {
		return ""
	}
	if len(cleaned) <= maxBytes {
		return cleaned
	}
	cut := 0
	for i, r := range cleaned {
		w := utf8.RuneLen(r)
		if i+w > maxBytes {
			break
		}
		cut = i + w
	}
	return strings.TrimSpace(cleaned[:cut])
}
