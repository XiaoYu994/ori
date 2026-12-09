package logx

import (
	"log/slog"
	"net/url"
	"regexp"
	"strings"
)

// Redacted 是敏感字段与凭据脱敏后的统一占位符。
const Redacted = "[REDACTED]"

var (
	oriTokenPattern      = regexp.MustCompile(`\b(?:orik|oris|orii|whsec)_[A-Za-z0-9_-]+`)
	bearerTokenPattern   = regexp.MustCompile(`(?i)\bBearer\s+[^\s"',;]+`)
	urlCredsPattern      = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s"'@]*):([^/\s"'@]*)@`)
	sensitiveQueryRegexp = regexp.MustCompile(`(?i)([?&](?:password|passwd|secret|token|access_token|refresh_token|api_key|apikey|key|auth)=)([^&\s"']+)`)
)

// redactedError 保持 error 类型语义，使 tint 文本模式仍能高亮错误同时 JSON/文本均输出脱敏文本。
type redactedError string

func (e redactedError) Error() string { return string(e) }

// RedactSecret 对非空敏感字符串返回固定占位符，保留空值以便区分“未配置”与“已配置”。
func RedactSecret(s string) string {
	if s == "" {
		return ""
	}
	return Redacted
}

/*
RedactPhone 脱敏手机号中间位（如 +8613800138000 -> +86****8000），
供日志与用户默认展示名共用，作为全仓库手机号脱敏的单一事实来源。
*/
func RedactPhone(phone string) string {
	n := len(phone)
	switch {
	case n <= 5:
		return "****"
	case n <= 9:
		return phone[:2] + "****" + phone[n-2:]
	default:
		return phone[:3] + "****" + phone[n-4:]
	}
}

// URLHost 仅提取 URL 的小写主机名用于业务日志（dest_host），绝不输出查询串、路径参数或 userinfo。
// 对常规 ASCII http:// / https:// URL 走零分配切片快速路径，含转义、IPv6 或非常规格式回退 url.Parse。
func URLHost(raw string) string {
	if raw == "" {
		return ""
	}
	if host, ok := fastHTTPURLHost(raw); ok {
		return host
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// fastHTTPURLHost 对常规无转义、无 userinfo、无 IPv6 方括号的纯 ASCII http/https URL 做零分配 host 提取；
// authority 中一旦出现主机名/端口以外的字符（含 '@'、'^'、'{'、'%'、方括号、空白或控制符）即回退 url.Parse。
func fastHTTPURLHost(raw string) (string, bool) {
	var rest string
	switch {
	case strings.HasPrefix(raw, "https://"):
		rest = raw[len("https://"):]
	case strings.HasPrefix(raw, "http://"):
		rest = raw[len("http://"):]
	default:
		return "", false
	}
	// 截取 authority（到首个 '/'、'?'、'#' 为止），仅接受合法主机名与端口字符。
	end := len(rest)
	for i := range len(rest) {
		c := rest[i]
		if c == '/' || c == '?' || c == '#' {
			end = i
			break
		}
		if !isFastHostAuthorityByte(c) {
			return "", false
		}
	}
	authority := rest[:end]
	// 校验剩余路径不含 ASCII 控制符与百分号转义，确保与 url.Parse 的非法字符/非法转义报错语义一致。
	for i := end; i < len(rest); i++ {
		if rest[i] < 0x20 || rest[i] == 0x7f || rest[i] == '%' {
			return "", false
		}
	}
	host := authority
	if colon := strings.IndexByte(authority, ':'); colon >= 0 {
		// 多个冒号交由 url.Parse 报错。
		if strings.IndexByte(authority[colon+1:], ':') >= 0 {
			return "", false
		}
		// 端口须为纯数字（允许空端口，与 url.Parse 一致）。
		for i := colon + 1; i < len(authority); i++ {
			if authority[i] < '0' || authority[i] > '9' {
				return "", false
			}
		}
		host = authority[:colon]
	}
	if host == "" {
		return "", true
	}
	for i := range len(host) {
		if host[i] >= 'A' && host[i] <= 'Z' {
			return strings.ToLower(host), true
		}
	}
	return host, true
}

func isFastHostAuthorityByte(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '.' || c == '-' || c == ':'
}

/*
RedactURL 对数据库连接串、Redis URL 或带查询凭据的 URL 做脱敏：
 1. 借 url.URL.Redacted() 将 userinfo 中的密码掩码为 xxxxx；
 2. 对常见敏感查询参数（如 password、token、secret、api_key）将值替换为 REDACTED，
    仅在确实命中敏感参数时重写 RawQuery，保证 sslmode=disable 等安全参数原样保留；
 3. 同步做值级凭据兜底脱敏，防止路径或片段中夹带内置令牌前缀；
 4. 解析失败时返回 Redacted，防止畸形串携带未转义密码泄漏。
*/
func RedactURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Redacted
	}
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k := range q {
			if isSensitiveQueryParam(k) {
				q.Set(k, "REDACTED")
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	return RedactText(u.Redacted())
}

/*
RedactText 对错误文本或 URL 类字符串做值级纵深脱敏：
清除意外混入的 ori 令牌前缀（orik_/oris_/orii_/whsec_）、Bearer 凭据、URL 内嵌密码及敏感查询参数。
正常无敏感标记的短字符串走快速路径零分配返回。
*/
func RedactText(s string) string {
	if s == "" {
		return ""
	}
	hasScheme := strings.Contains(s, "://")
	hasOriToken := containsOriTokenPrefix(s)
	hasQuery := strings.ContainsAny(s, "?&") && strings.IndexByte(s, '=') >= 0
	hasBearer := containsBearerFold(s)
	if !hasScheme && !hasOriToken && !hasQuery && !hasBearer {
		return s
	}

	out := s
	if hasScheme && strings.IndexByte(out, '@') >= 0 {
		out = urlCredsPattern.ReplaceAllString(out, "${1}${2}:xxxxx@")
	}
	if hasQuery {
		out = sensitiveQueryRegexp.ReplaceAllString(out, "${1}REDACTED")
	}
	if hasBearer {
		out = bearerTokenPattern.ReplaceAllString(out, "Bearer "+Redacted)
	}
	if hasOriToken {
		out = oriTokenPattern.ReplaceAllString(out, Redacted)
	}
	return out
}

func containsOriTokenPrefix(s string) bool {
	if strings.IndexByte(s, '_') < 0 {
		return false
	}
	return strings.Contains(s, "orik_") ||
		strings.Contains(s, "oris_") ||
		strings.Contains(s, "orii_") ||
		strings.Contains(s, "whsec_")
}

// containsBearerFold 零分配 ASCII 大小写无关检测 s 是否包含 "bearer" 后跟空白字符，
// 避免 strings.ToLower 对含大写字母的热路径字符串（如 LINK_NOT_FOUND）产生堆分配。
func containsBearerFold(s string) bool {
	const needle = "bearer"
	if len(s) < len(needle)+1 {
		return false
	}
	limit := len(s) - len(needle) - 1
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c != 'b' && c != 'B' {
			continue
		}
		if (s[i+1]|0x20) == 'e' &&
			(s[i+2]|0x20) == 'a' &&
			(s[i+3]|0x20) == 'r' &&
			(s[i+4]|0x20) == 'e' &&
			(s[i+5]|0x20) == 'r' &&
			isASCIIWhitespace(s[i+6]) {
			return true
		}
	}
	return false
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

func isSensitiveQueryParam(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "password", "passwd", "secret", "token", "access_token", "refresh_token",
		"api_key", "apikey", "key", "auth":
		return true
	default:
		return false
	}
}

func normalizeAttrKey(key string) string {
	k := strings.ToLower(strings.TrimSpace(key))
	if strings.IndexByte(k, '-') >= 0 {
		k = strings.ReplaceAll(k, "-", "_")
	}
	return k
}

func hasSafeMetadataSuffix(kn string) bool {
	for _, suffix := range []string{
		"_count", "_ttl", "_mode", "_enabled", "_id", "_ids", "_prefix", "_at", "_ms", "_seconds",
	} {
		if strings.HasSuffix(kn, suffix) {
			return true
		}
	}
	return false
}

func isSensitiveKey(kn string) bool {
	// 刻意保留 Redis 缓存键名 "key" 及数值/布尔/元数据后缀字段。
	if kn == "" || kn == "key" || hasSafeMetadataSuffix(kn) {
		return false
	}
	for _, kw := range []string{
		"password",
		"passwd",
		"secret",
		"token",
		"api_key",
		"apikey",
		"authorization",
		"cookie",
		"set_cookie",
		"visitor_salt",
		"ori_session",
		"private_key",
		"x_api_key",
		"csrf",
	} {
		if strings.Contains(kn, kw) {
			return true
		}
	}
	return false
}

func isStrictURLKey(kn string) bool {
	return kn == "database_url" || kn == "redis_url" || kn == "dsn" || strings.HasSuffix(kn, "_dsn")
}

func isURLKey(kn string) bool {
	return isStrictURLKey(kn) || kn == "url" || kn == "endpoint" ||
		strings.HasSuffix(kn, "_url") || strings.HasSuffix(kn, "_endpoint")
}

func isScalarMetadataKind(k slog.Kind) bool {
	switch k {
	case slog.KindBool, slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindDuration, slog.KindTime:
		return true
	default:
		return false
	}
}

/*
replaceAttr 作为 slog.HandlerOptions.ReplaceAttr 的全局脱敏防线：
 1. 键名级：按归一化关键字拦截密码/密钥/令牌/会话/CSRF 等字段，放行缓存键 "key" 与数值/布尔元数据字段；
 2. URL 类键名：走 RedactURL 保留安全参数并隐藏 userinfo 密码与敏感 query；
 3. 值级纵深：对任意键名的 error 值以及含 URL 模式、内置令牌前缀（orik_/oris_/orii_/whsec_）或 Bearer 凭据的字符串做脱敏，
    热路径普通字符串走零分配快速判断直接放行。
*/
func replaceAttr(_ []string, a slog.Attr) slog.Attr {
	if a.Value.Kind() == slog.KindGroup {
		return a
	}
	kn := normalizeAttrKey(a.Key)
	if kn == "" {
		return a
	}

	if isURLKey(kn) {
		if a.Value.Kind() == slog.KindString {
			val := a.Value.String()
			if val == "" {
				return a
			}
			if isStrictURLKey(kn) || strings.Contains(val, "://") {
				return slog.String(a.Key, RedactURL(val))
			}
			if scrubbed := RedactText(val); scrubbed != val {
				return slog.String(a.Key, scrubbed)
			}
		}
		return a
	}

	if !isScalarMetadataKind(a.Value.Kind()) && isSensitiveKey(kn) {
		if a.Value.String() != "" {
			return slog.String(a.Key, Redacted)
		}
		return a
	}

	if a.Value.Kind() == slog.KindAny {
		if err, ok := a.Value.Any().(error); ok && err != nil {
			orig := err.Error()
			if scrubbed := RedactText(orig); scrubbed != orig {
				return slog.Any(a.Key, redactedError(scrubbed))
			}
		}
		return a
	}

	if a.Value.Kind() == slog.KindString {
		orig := a.Value.String()
		if kn == "err" || kn == "error" ||
			strings.Contains(orig, "://") ||
			containsOriTokenPrefix(orig) ||
			containsBearerFold(orig) {
			if scrubbed := RedactText(orig); scrubbed != orig {
				return slog.String(a.Key, scrubbed)
			}
		}
	}
	return a
}
