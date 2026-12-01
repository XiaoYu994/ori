package risk

import (
	"errors"
	"io"
	"mime"
	"net"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	// DefaultMaxExtractedTextBytes 限制流式提取出的网页可见正文上限，控制规则匹配与 LLM token 成本。
	DefaultMaxExtractedTextBytes = 4096

	maxTitleBytes           = 256
	maxDescBytes            = 512
	maxRawFormActions       = 32
	maxExtractedFormActions = 5
	maxExtractedURLBytes    = 1024
)

// PageContent 保存从目标页面抽取并净化的最小文本上下文与结构化跳转信号，不包含原始 HTML 标签与脚本噪音。
type PageContent struct {
	FinalURL    string
	ContentType string
	Title       string
	Description string
	Text        string
	MetaRefresh string
	FormActions []string
	SkippedBody bool
}

// HasSignals 报告页面是否提取出可供 L3 LLM 研判的可见文本或结构化跳转/表单信号。
func (p PageContent) HasSignals() bool {
	return p.CombinedText() != "" || p.MetaRefresh != "" || len(p.FormActions) > 0
}

// EmbeddedTargets 返回页面中提取出的去重外链目标（MetaRefresh 优先，其后为 FormActions）。
func (p PageContent) EmbeddedTargets() []string {
	if p.MetaRefresh == "" && len(p.FormActions) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, 1+len(p.FormActions))
	targets := make([]string, 0, 1+len(p.FormActions))
	if p.MetaRefresh != "" {
		seen[p.MetaRefresh] = struct{}{}
		targets = append(targets, p.MetaRefresh)
	}
	for _, action := range p.FormActions {
		if action == "" {
			continue
		}
		if _, dup := seen[action]; dup {
			continue
		}
		seen[action] = struct{}{}
		targets = append(targets, action)
	}
	if len(targets) == 0 {
		return nil
	}
	return targets
}

// CombinedText 拼接页面标题、摘要描述和正文可见文本，供本地关键词规则统一匹配。
func (p PageContent) CombinedText() string {
	parts := make([]string, 0, 3)
	if p.Title != "" {
		parts = append(parts, p.Title)
	}
	if p.Description != "" {
		parts = append(parts, p.Description)
	}
	if p.Text != "" {
		parts = append(parts, p.Text)
	}
	return strings.Join(parts, "\n")
}

/*
ExtractPageContent 根据 Content-Type 跳过二进制响应，或从 HTML/纯文本响应流中抽取净文本。
HTML 路径在 maxRawBytes 读取上限内使用流式 Tokenizer 剥离 script/style/noscript/template/iframe/svg，
越过现代网页常见的大块内联 <head> 样式与脚本，分别提取 <title>、<meta description> 与正文可见词。
*/
func ExtractPageContent(contentType string, r io.Reader, maxRawBytes, maxTextBytes int64) (PageContent, error) {
	if maxRawBytes <= 0 {
		maxRawBytes = DefaultMaxBodyBytes
	}
	if maxTextBytes <= 0 {
		maxTextBytes = DefaultMaxExtractedTextBytes
	}

	page := PageContent{ContentType: strings.TrimSpace(contentType)}
	isText, isHTML := classifyContentType(page.ContentType)
	if !isText {
		page.SkippedBody = true
		return page, nil
	}

	if !isHTML {
		raw, err := io.ReadAll(io.LimitReader(r, maxRawBytes))
		if err != nil {
			return PageContent{}, err
		}
		var b strings.Builder
		appendNormalizedText(&b, string(raw), int(maxTextBytes))
		page.Text = b.String()
		return page, nil
	}

	z := html.NewTokenizer(io.LimitReader(r, maxRawBytes))
	var (
		skipDepth       int
		inTitle         bool
		titleBuf        strings.Builder
		descBuf         strings.Builder
		textBuf         strings.Builder
		metaRefresh     string
		formActions     []string
		seenFormActions map[string]struct{}
	)

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if err := z.Err(); err != nil && !errors.Is(err, io.EOF) {
				return PageContent{}, err
			}
			page.Title = titleBuf.String()
			page.Description = descBuf.String()
			page.Text = textBuf.String()
			page.MetaRefresh = metaRefresh
			page.FormActions = formActions
			return page, nil

		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			if tok.DataAtom == atom.Meta {
				if skipDepth == 0 {
					if descBuf.Len() == 0 {
						if desc := extractMetaDescription(tok.Attr); desc != "" {
							appendNormalizedText(&descBuf, desc, maxDescBytes)
						}
					}
					if metaRefresh == "" {
						metaRefresh = extractMetaRefreshURL(tok.Attr)
					}
				}
				continue
			}
			if tok.DataAtom == atom.Form && skipDepth == 0 && len(formActions) < maxRawFormActions {
				if action := extractFormActionURL(tok.Attr); action != "" {
					if seenFormActions == nil {
						seenFormActions = make(map[string]struct{})
					}
					if _, dup := seenFormActions[action]; !dup {
						seenFormActions[action] = struct{}{}
						formActions = append(formActions, action)
					}
				}
			}
			if tt == html.StartTagToken {
				if isSkippedAtom(tok.DataAtom) {
					skipDepth++
					continue
				}
				if tok.DataAtom == atom.Title && skipDepth == 0 {
					inTitle = true
				}
			}

		case html.EndTagToken:
			tok := z.Token()
			if isSkippedAtom(tok.DataAtom) && skipDepth > 0 {
				skipDepth--
				continue
			}
			if tok.DataAtom == atom.Title {
				inTitle = false
			}

		case html.TextToken:
			if skipDepth > 0 {
				continue
			}
			data := z.Token().Data
			if inTitle {
				appendNormalizedText(&titleBuf, data, maxTitleBytes)
				continue
			}
			appendNormalizedText(&textBuf, data, int(maxTextBytes))
			if textBuf.Len() >= int(maxTextBytes) {
				page.Title = titleBuf.String()
				page.Description = descBuf.String()
				page.Text = textBuf.String()
				page.MetaRefresh = metaRefresh
				page.FormActions = formActions
				return page, nil
			}
		}
	}
}

func classifyContentType(contentType string) (isText, isHTML bool) {
	if contentType == "" {
		return true, true
	}
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		base, _, _ := strings.Cut(contentType, ";")
		mt = strings.ToLower(strings.TrimSpace(base))
	} else {
		mt = strings.ToLower(mt)
	}

	switch {
	case mt == "text/html", mt == "application/xhtml+xml":
		return true, true
	case strings.HasPrefix(mt, "text/"),
		mt == "application/json",
		mt == "application/xml",
		strings.HasSuffix(mt, "+xml"),
		strings.HasSuffix(mt, "+json"):
		return true, false
	default:
		return false, false
	}
}

func isSkippedAtom(a atom.Atom) bool {
	return slices.Contains([]atom.Atom{
		atom.Script,
		atom.Style,
		atom.Noscript,
		atom.Template,
		atom.Iframe,
		atom.Svg,
	}, a)
}

func extractMetaDescription(attrs []html.Attribute) string {
	var isDesc bool
	var content string
	for _, attr := range attrs {
		key := strings.ToLower(strings.TrimSpace(attr.Key))
		val := strings.TrimSpace(attr.Val)
		switch key {
		case "name":
			if strings.EqualFold(val, "description") {
				isDesc = true
			}
		case "property":
			if strings.EqualFold(val, "og:description") {
				isDesc = true
			}
		case "content":
			content = val
		}
	}
	if !isDesc {
		return ""
	}
	return content
}

func extractMetaRefreshURL(attrs []html.Attribute) string {
	var isRefresh bool
	var content string
	for _, attr := range attrs {
		key := strings.ToLower(strings.TrimSpace(attr.Key))
		val := strings.TrimSpace(attr.Val)
		switch key {
		case "http-equiv":
			if strings.EqualFold(val, "refresh") {
				isRefresh = true
			}
		case "content":
			content = val
		}
	}
	if !isRefresh || content == "" {
		return ""
	}

	_, rest, found := strings.Cut(content, ";")
	if !found {
		_, rest, found = strings.Cut(content, ",")
	}
	if !found {
		return ""
	}
	rest = strings.TrimSpace(rest)
	if len(rest) >= 3 && strings.EqualFold(rest[:3], "url") {
		afterURL := strings.TrimSpace(rest[3:])
		if afterEq, ok := strings.CutPrefix(afterURL, "="); ok {
			rest = strings.TrimSpace(afterEq)
		}
	}
	if rest == "" {
		return ""
	}
	if quote := rest[0]; quote == '\'' || quote == '"' {
		rest = rest[1:]
		if end := strings.IndexByte(rest, quote); end >= 0 {
			rest = rest[:end]
		}
	}
	return sanitizeExtractedRawURL(rest)
}

func extractFormActionURL(attrs []html.Attribute) string {
	for _, attr := range attrs {
		if strings.EqualFold(strings.TrimSpace(attr.Key), "action") {
			return sanitizeExtractedRawURL(attr.Val)
		}
	}
	return ""
}

func sanitizeExtractedRawURL(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(raw, ""))
	trimmed := strings.TrimSpace(cleaned)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return ""
	}
	if colon := strings.IndexByte(trimmed, ':'); colon >= 0 {
		sep := strings.IndexAny(trimmed, "/?#")
		if sep < 0 || colon < sep {
			scheme := trimmed[:colon]
			if !strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https") {
				return ""
			}
		}
	}
	return truncateUTF8(trimmed, maxExtractedURLBytes)
}

/*
resolvePageTargets 将提取出的相对/绝对跳转与表单地址按最终页面 URL 归一化：
- 仅保留合法 http/https 绝对 URL（剥离 fragment）；
- MetaRefresh 丢弃指向当前页自身的自刷新；
- FormActions 仅保留与当前落地页面不同 host 的跨域提交地址，去重并截断为最多 5 条，避免同域搜索表单污染提示词。
*/
func resolvePageTargets(page *PageContent, base *url.URL) {
	if page == nil {
		return
	}
	baseHost := ""
	baseSelf := ""
	if base != nil {
		baseHost = normalizeHost(base.Hostname())
		if resolvedBase, _, ok := resolveHTTPTarget(base, base.String()); ok {
			baseSelf = resolvedBase
		}
	} else if page.FinalURL != "" {
		if resolvedBase, _, ok := resolveHTTPTarget(nil, page.FinalURL); ok {
			baseSelf = resolvedBase
		}
	}

	if page.MetaRefresh != "" {
		if resolved, _, ok := resolveHTTPTarget(base, page.MetaRefresh); ok && resolved != baseSelf {
			page.MetaRefresh = resolved
		} else {
			page.MetaRefresh = ""
		}
	}

	if len(page.FormActions) == 0 {
		return
	}
	filtered := make([]string, 0, min(len(page.FormActions), maxExtractedFormActions))
	seen := make(map[string]struct{}, len(page.FormActions))
	for _, raw := range page.FormActions {
		resolved, targetU, ok := resolveHTTPTarget(base, raw)
		if !ok {
			continue
		}
		targetHost := normalizeHost(targetU.Hostname())
		if baseHost != "" && targetHost == baseHost {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		filtered = append(filtered, resolved)
		if len(filtered) >= maxExtractedFormActions {
			break
		}
	}
	if len(filtered) == 0 {
		page.FormActions = nil
		return
	}
	page.FormActions = filtered
}

func resolveHTTPTarget(base *url.URL, raw string) (string, *url.URL, bool) {
	trimmed := sanitizeExtractedRawURL(raw)
	if trimmed == "" {
		return "", nil, false
	}
	var (
		u   *url.URL
		err error
	)
	if base != nil {
		u, err = base.Parse(trimmed)
	} else {
		u, err = url.Parse(trimmed)
	}
	if err != nil {
		return "", nil, false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", nil, false
	}
	host := normalizeHost(u.Hostname())
	if host == "" {
		return "", nil, false
	}
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	switch {
	case port != "":
		u.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	u.Fragment = ""
	return truncateUTF8(u.String(), maxExtractedURLBytes), u, true
}

func appendNormalizedText(dst *strings.Builder, raw string, maxBytes int) {
	if maxBytes <= 0 || dst.Len() >= maxBytes {
		return
	}
	clean := strings.ToValidUTF8(raw, "")
	for field := range strings.FieldsFuncSeq(clean, unicode.IsSpace) {
		remaining := maxBytes - dst.Len()
		if remaining <= 0 {
			return
		}
		if dst.Len() > 0 {
			if remaining <= 1 {
				return
			}
			dst.WriteByte(' ')
			remaining--
		}
		chunk := truncateUTF8(field, remaining)
		if chunk == "" {
			return
		}
		dst.WriteString(chunk)
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	for i, r := range s {
		if i+utf8.RuneLen(r) > maxBytes {
			return s[:i]
		}
	}
	return s
}
