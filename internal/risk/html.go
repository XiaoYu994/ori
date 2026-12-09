package risk

import (
	"errors"
	"io"
	"mime"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	// DefaultMaxExtractedTextBytes 限制流式提取出的网页可见正文上限，控制规则匹配与 LLM token 成本。
	DefaultMaxExtractedTextBytes = 4096

	maxTitleBytes             = 256
	maxDescBytes              = 512
	maxRawMetaRefreshes       = 8
	maxExtractedMetaRefreshes = 5
	maxRawFormActions         = 32
	maxExtractedFormActions   = 5
	maxRawScriptTargets       = 16
	maxExtractedScriptTargets = 5
	maxScriptScanBytes        = 32 * 1024
	maxExtractedInputHints    = 12
	maxExtractedImageAlts     = 5
	maxExtractedHintBytes     = 80
	maxExtractedURLBytes      = 1024
)

// PageContent 保存从目标页面抽取并净化的最小文本上下文与结构化表单/跳转信号，不包含原始 HTML 标签与脚本噪音。
type PageContent struct {
	FinalURL         string
	RedirectURLs     []string
	ContentType      string
	Title            string
	Description      string
	Text             string
	MetaRefresh      string
	MetaRefreshes    []string
	FormActions      []string
	ScriptTargets    []string
	InputHints       []string
	ImageAlts        []string
	HasForm          bool
	HasPasswordInput bool
	HasScript        bool
	SkippedBody      bool
}

// HasSignals 报告页面是否提取出可供 L3 LLM 研判的可见文本或结构化表单/跳转/品牌信号。
func (p PageContent) HasSignals() bool {
	return p.CombinedText() != "" ||
		p.MetaRefresh != "" ||
		len(p.MetaRefreshes) > 0 ||
		len(p.ScriptTargets) > 0 ||
		len(p.FormActions) > 0 ||
		p.HasPasswordInput ||
		len(p.InputHints) > 0 ||
		len(p.ImageAlts) > 0
}

// EmbeddedTargets 返回页面中提取出的去重外链目标（MetaRefresh 优先，其后依次为 ScriptTargets 与 FormActions）。
func (p PageContent) EmbeddedTargets() []string {
	total := len(p.MetaRefreshes) + len(p.ScriptTargets) + len(p.FormActions)
	if p.MetaRefresh != "" {
		total++
	}
	if total == 0 {
		return nil
	}
	seen := make(map[string]struct{}, total)
	targets := make([]string, 0, total)
	add := func(target string) {
		if target == "" {
			return
		}
		if _, dup := seen[target]; dup {
			return
		}
		seen[target] = struct{}{}
		targets = append(targets, target)
	}
	add(p.MetaRefresh)
	for _, refresh := range p.MetaRefreshes {
		add(refresh)
	}
	for _, target := range p.ScriptTargets {
		add(target)
	}
	for _, action := range p.FormActions {
		add(action)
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
ExtractPageContent 根据 Content-Type 跳过二进制响应，或从 HTML/纯文本响应流中抽取净文本与结构化信号。
HTML 路径在 maxRawBytes 读取上限内使用流式 Tokenizer 剥离 script/style/noscript/template/iframe/svg，
越过现代网页常见的大块内联 <head> 样式与脚本，分别提取 <title>、<meta description>、正文可见词、
表单/输入控件特征（含 password/placeholder/submit 与图片 alt）以及显式脚本重定向地址。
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
		skipStack         []skipFrame
		inTitle           bool
		inScript          bool
		scriptScanned     int
		titleBuf          strings.Builder
		descBuf           strings.Builder
		textBuf           strings.Builder
		metaRefreshes     []string
		seenMetaRefreshes map[string]struct{}
		formActions       []string
		seenFormActions   map[string]struct{}
		scriptTargets     []string
		seenScriptTargets map[string]struct{}
		inputHints        []string
		seenInputHints    map[string]struct{}
		imageAlts         []string
		seenImageAlts     map[string]struct{}
		hasForm           bool
		hasPasswordInput  bool
		hasScript         bool
	)

	addFormAction := func(action string) {
		if action == "" || len(formActions) >= maxRawFormActions {
			return
		}
		if seenFormActions == nil {
			seenFormActions = make(map[string]struct{})
		}
		if _, dup := seenFormActions[action]; !dup {
			seenFormActions[action] = struct{}{}
			formActions = append(formActions, action)
		}
	}

	buildPage := func() PageContent {
		page.Title = titleBuf.String()
		page.Description = descBuf.String()
		page.Text = textBuf.String()
		if len(metaRefreshes) > 0 {
			page.MetaRefresh = metaRefreshes[0]
			page.MetaRefreshes = metaRefreshes
		}
		page.FormActions = formActions
		page.ScriptTargets = scriptTargets
		page.InputHints = inputHints
		page.ImageAlts = imageAlts
		page.HasForm = hasForm
		page.HasPasswordInput = hasPasswordInput
		page.HasScript = hasScript
		return page
	}

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if err := z.Err(); err != nil && !errors.Is(err, io.EOF) {
				return PageContent{}, err
			}
			return buildPage(), nil

		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			active := len(skipStack) == 0 || skipStack[len(skipStack)-1] == frameForeignObject
			inSVGDirect := len(skipStack) > 0 && skipStack[len(skipStack)-1] == frameSVG

			if active {
				switch tok.DataAtom {
				case atom.Meta:
					if descBuf.Len() == 0 {
						if desc := extractMetaDescription(tok.Attr); desc != "" {
							appendNormalizedText(&descBuf, desc, maxDescBytes)
						}
					}
					if len(metaRefreshes) < maxRawMetaRefreshes {
						if refresh := extractMetaRefreshURL(tok.Attr); refresh != "" {
							if seenMetaRefreshes == nil {
								seenMetaRefreshes = make(map[string]struct{})
							}
							if _, dup := seenMetaRefreshes[refresh]; !dup {
								seenMetaRefreshes[refresh] = struct{}{}
								metaRefreshes = append(metaRefreshes, refresh)
							}
						}
					}
					continue
				case atom.Form:
					hasForm = true
					addFormAction(extractAttrURL(tok.Attr, "action"))
				case atom.Button:
					if action := extractAttrURL(tok.Attr, "formaction"); action != "" {
						hasForm = true
						addFormAction(action)
					}
				case atom.Input, atom.Textarea:
					if tok.DataAtom == atom.Input {
						if action := extractAttrURL(tok.Attr, "formaction"); action != "" {
							hasForm = true
							addFormAction(action)
						}
					}
					hint, isPassword := extractInputHint(tok.DataAtom, tok.Attr)
					if isPassword {
						hasPasswordInput = true
					}
					if hint != "" && len(inputHints) < maxExtractedInputHints {
						if seenInputHints == nil {
							seenInputHints = make(map[string]struct{})
						}
						if _, dup := seenInputHints[hint]; !dup {
							seenInputHints[hint] = struct{}{}
							inputHints = append(inputHints, hint)
						}
					}
				case atom.Img:
					if len(imageAlts) < maxExtractedImageAlts {
						if alt := extractImageAlt(tok.Attr); alt != "" {
							if seenImageAlts == nil {
								seenImageAlts = make(map[string]struct{})
							}
							if _, dup := seenImageAlts[alt]; !dup {
								seenImageAlts[alt] = struct{}{}
								imageAlts = append(imageAlts, alt)
							}
						}
					}
				case atom.Script:
					hasScript = true
				}
			} else if inSVGDirect && tok.DataAtom == atom.Script {
				// 浏览器会执行 <svg> 内的 <script>，即使处于 SVG 跳过帧也必须采集脚本重定向与 hasScript 信号。
				hasScript = true
			}

			if tt == html.StartTagToken {
				if inSVGDirect && strings.EqualFold(tok.Data, "foreignobject") {
					skipStack = append(skipStack, frameForeignObject)
					continue
				}
				if frame, ok := skipFrameForAtom(tok.DataAtom); ok {
					// 仅当当前未在不可执行容器（style/noscript/template/iframe）内时，进入 script 才开启脚本跳转提取。
					if frame == frameScript && (active || inSVGDirect) {
						inScript = true
					}
					skipStack = append(skipStack, frame)
					continue
				}
				if tok.DataAtom == atom.Title && active {
					inTitle = true
				}
			}

		case html.EndTagToken:
			tok := z.Token()
			var closeFrame skipFrame
			var hasClose bool
			if strings.EqualFold(tok.Data, "foreignobject") {
				closeFrame = frameForeignObject
				hasClose = true
			} else if f, ok := skipFrameForAtom(tok.DataAtom); ok {
				closeFrame = f
				hasClose = true
			}
			if hasClose && len(skipStack) > 0 {
				// 仅按标签类型匹配弹出栈帧，忽略孤立或错配的闭合标签（如 </style>），防止嵌套计数错乱逃逸。
				for i := len(skipStack) - 1; i >= 0; i-- {
					if skipStack[i] == closeFrame {
						skipStack = skipStack[:i]
						break
					}
				}
				inScript = len(skipStack) > 0 && skipStack[len(skipStack)-1] == frameScript
				continue
			}
			if tok.DataAtom == atom.Title {
				inTitle = false
			}

		case html.TextToken:
			if inScript {
				if scriptScanned < maxScriptScanBytes && len(scriptTargets) < maxRawScriptTargets {
					data := z.Token().Data
					if remain := maxScriptScanBytes - scriptScanned; len(data) > remain {
						data = data[:remain]
					}
					scriptScanned += len(data)
					for _, rawTarget := range extractScriptRedirectURLs(data, maxRawScriptTargets-len(scriptTargets)) {
						if seenScriptTargets == nil {
							seenScriptTargets = make(map[string]struct{})
						}
						if _, dup := seenScriptTargets[rawTarget]; !dup {
							seenScriptTargets[rawTarget] = struct{}{}
							scriptTargets = append(scriptTargets, rawTarget)
						}
					}
				}
				continue
			}
			if len(skipStack) > 0 && skipStack[len(skipStack)-1] != frameForeignObject {
				continue
			}
			data := z.Token().Data
			if inTitle {
				appendNormalizedText(&titleBuf, data, maxTitleBytes)
				continue
			}
			// 净文本达到 maxTextBytes 后只停止继续追加 textBuf，仍须扫完 maxRawBytes 以防前置填充文本屏蔽文末的钓鱼表单/跳转脚本。
			if textBuf.Len() < int(maxTextBytes) {
				appendNormalizedText(&textBuf, data, int(maxTextBytes))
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

type skipFrame uint8

const (
	frameNone skipFrame = iota
	frameScript
	frameStyle
	frameNoscript
	frameTemplate
	frameIframe
	frameSVG
	frameForeignObject
)

func skipFrameForAtom(a atom.Atom) (skipFrame, bool) {
	switch a {
	case atom.Script:
		return frameScript, true
	case atom.Style:
		return frameStyle, true
	case atom.Noscript:
		return frameNoscript, true
	case atom.Template:
		return frameTemplate, true
	case atom.Iframe:
		return frameIframe, true
	case atom.Svg:
		return frameSVG, true
	default:
		return frameNone, false
	}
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
		// WHATWG 允许以空白分隔秒数与目标 URL（例如 "0 url=https://evil.test"）。
		fields := strings.Fields(content)
		if len(fields) >= 2 {
			rest = strings.Join(fields[1:], " ")
			found = true
		}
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

func extractAttrURL(attrs []html.Attribute, attrName string) string {
	for _, attr := range attrs {
		if strings.EqualFold(strings.TrimSpace(attr.Key), attrName) {
			return sanitizeExtractedRawURL(attr.Val)
		}
	}
	return ""
}

/*
extractInputHint 从可见表单输入控件（排除 type="hidden"）抽取有界的语义摘要。
仅保留类型、name、placeholder、aria-label 以及提交按钮文案，不提取普通输入框的 value 以防采集预填噪声。
*/
func extractInputHint(tag atom.Atom, attrs []html.Attribute) (hint string, isPassword bool) {
	inputType := "text"
	if tag == atom.Textarea {
		inputType = "textarea"
	}
	var name, placeholder, ariaLabel, value string
	for _, attr := range attrs {
		key := strings.ToLower(strings.TrimSpace(attr.Key))
		switch key {
		case "type":
			if tag == atom.Input {
				if t := strings.ToLower(strings.TrimSpace(attr.Val)); t != "" {
					inputType = t
				}
			}
		case "name":
			name = normalizeHintText(attr.Val, 32)
		case "placeholder":
			placeholder = normalizeHintText(attr.Val, 48)
		case "aria-label":
			ariaLabel = normalizeHintText(attr.Val, 48)
		case "value":
			value = normalizeHintText(attr.Val, 48)
		}
	}
	if inputType == "hidden" {
		return "", false
	}
	if inputType == "password" {
		isPassword = true
	}
	if inputType == "submit" || inputType == "button" || inputType == "image" {
		label := value
		if label == "" {
			label = ariaLabel
		}
		if label == "" {
			return "", false
		}
		return truncateUTF8(inputType+"("+label+")", maxExtractedHintBytes), false
	}
	var parts []string
	if name != "" {
		parts = append(parts, "name="+name)
	}
	if placeholder != "" {
		parts = append(parts, "placeholder="+placeholder)
	} else if ariaLabel != "" {
		parts = append(parts, "label="+ariaLabel)
	}
	if len(parts) == 0 {
		if isPassword {
			return "password", true
		}
		return "", false
	}
	return truncateUTF8(inputType+"("+strings.Join(parts, ", ")+")", maxExtractedHintBytes), isPassword
}

func extractImageAlt(attrs []html.Attribute) string {
	for _, attr := range attrs {
		if strings.EqualFold(strings.TrimSpace(attr.Key), "alt") {
			alt := normalizeHintText(attr.Val, maxExtractedHintBytes)
			if utf8.RuneCountInString(alt) < 2 {
				return ""
			}
			return alt
		}
	}
	return ""
}

func normalizeHintText(raw string, maxBytes int) string {
	var b strings.Builder
	appendNormalizedText(&b, raw, maxBytes)
	return b.String()
}

/*
extractScriptRedirectURLs 对内联脚本做单遍线性扫描，仅提取显式的浏览器跳转目标字面量
（location.href = "..."、location.replace("...")、location.assign("...")、window/document/top/self.location = "..."）。
不执行 JS、不使用回溯正则，也不提取普通 CDN/API 资源链接，避免污染提示词与误报。
*/
func extractScriptRedirectURLs(script string, limit int) []string {
	if limit <= 0 || script == "" {
		return nil
	}
	type pattern struct {
		token string
		op    byte // '=' 或 '('
	}
	patterns := []pattern{
		{token: "location.href", op: '='},
		{token: "location.replace", op: '('},
		{token: "location.assign", op: '('},
		{token: "window.location", op: '='},
		{token: "document.location", op: '='},
		{token: "top.location", op: '='},
		{token: "self.location", op: '='},
	}

	var out []string
	for _, pat := range patterns {
		searchFrom := 0
		for len(out) < limit && searchFrom < len(script) {
			rel := strings.Index(script[searchFrom:], pat.token)
			if rel < 0 {
				break
			}
			idx := searchFrom + rel
			after := idx + len(pat.token)
			searchFrom = after

			// 确保前缀不是更长标识符的一部分（例如 mylocation.href）。
			if idx > 0 && isJSIdentChar(script[idx-1]) {
				continue
			}
			// 跳过空白并匹配期望运算符（对 '=' 排除 '==' / '===' 比较表达式）。
			pos := skipASCIISpace(script, after)
			if pos >= len(script) || script[pos] != pat.op {
				continue
			}
			if pat.op == '=' && pos+1 < len(script) && script[pos+1] == '=' {
				continue
			}
			pos = skipASCIISpace(script, pos+1)
			if pos >= len(script) {
				continue
			}
			quote := script[pos]
			if quote != '\'' && quote != '"' {
				continue
			}
			raw, nextPos, ok := readJSStringLiteral(script, pos, quote)
			if !ok {
				continue
			}
			searchFrom = nextPos
			if sanitized := sanitizeExtractedRawURL(raw); sanitized != "" {
				out = append(out, sanitized)
			}
		}
	}
	return out
}

func isJSIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$'
}

func skipASCIISpace(s string, pos int) int {
	for pos < len(s) {
		switch s[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func readJSStringLiteral(s string, quotePos int, quote byte) (string, int, bool) {
	var b strings.Builder
	maxEnd := min(len(s), quotePos+1+maxExtractedURLBytes*2)
	for i := quotePos + 1; i < maxEnd; i++ {
		c := s[i]
		if c == '\n' || c == '\r' {
			return "", i, false
		}
		if c == '\\' {
			if i+1 >= maxEnd {
				return "", i + 1, false
			}
			next := s[i+1]
			switch next {
			case '/', '\\', '\'', '"':
				b.WriteByte(next)
				i++
				continue
			default:
				return "", i + 1, false
			}
		}
		if c == quote {
			return b.String(), i + 1, true
		}
		b.WriteByte(c)
	}
	return "", maxEnd, false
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
  - ScriptTargets 与 FormActions 仅保留与当前落地页面不同 host 的跨域目标，去重并截断为最多 5 条，
    避免同域 SPA 导航或搜索表单污染提示词。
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

	rawRefreshes := page.MetaRefreshes
	if len(rawRefreshes) == 0 && page.MetaRefresh != "" {
		rawRefreshes = []string{page.MetaRefresh}
	}
	page.MetaRefresh = ""
	page.MetaRefreshes = nil
	if len(rawRefreshes) > 0 {
		seen := make(map[string]struct{}, len(rawRefreshes))
		resolvedList := make([]string, 0, min(len(rawRefreshes), maxExtractedMetaRefreshes))
		for _, raw := range rawRefreshes {
			resolved, _, ok := resolveHTTPTarget(base, raw)
			if !ok || resolved == baseSelf {
				continue
			}
			if _, dup := seen[resolved]; dup {
				continue
			}
			seen[resolved] = struct{}{}
			resolvedList = append(resolvedList, resolved)
			if len(resolvedList) >= maxExtractedMetaRefreshes {
				break
			}
		}
		if len(resolvedList) > 0 {
			page.MetaRefresh = resolvedList[0]
			page.MetaRefreshes = resolvedList
		}
	}

	page.ScriptTargets = resolveCrossHostTargets(page.ScriptTargets, base, baseHost, maxExtractedScriptTargets)
	page.FormActions = resolveCrossHostTargets(page.FormActions, base, baseHost, maxExtractedFormActions)
}

func resolveCrossHostTargets(rawList []string, base *url.URL, baseHost string, limit int) []string {
	if len(rawList) == 0 || limit <= 0 {
		return nil
	}
	filtered := make([]string, 0, min(len(rawList), limit))
	seen := make(map[string]struct{}, len(rawList))
	for _, raw := range rawList {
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
		if len(filtered) >= limit {
			break
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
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
	u.Host = formatNormalizedHostPort(host, port)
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
