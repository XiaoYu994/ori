package link

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxRequestHostBytes 遵循 DNS 全域名最大长度上限（用于解析入站 HTTP Host 头）。
	MaxRequestHostBytes = 253
	// VerifyTXTParentPrefix 是所有权校验 DNS TXT 记录的固定子域前缀。
	VerifyTXTParentPrefix = "_ori-verify."
	// MaxDomainHostBytes 限制可注册自定义域名最大字节数，确保拼接 _ori-verify.<host> 后仍不超过 253 字节 DNS 上限。
	MaxDomainHostBytes = MaxRequestHostBytes - len(VerifyTXTParentPrefix)
	// VerifyTokenPrefix 是 DNS TXT 记录值前缀。
	VerifyTokenPrefix = "ori-verify="
)

var (
	// ErrCodeConflict 表示同域名作用域下自定义短码已被占用（HTTP 409）。
	ErrCodeConflict = errors.New("short code already exists")
	// ErrAmbiguousCode 表示租户内多个域名存在相同短码而未指定 domain_id（HTTP 409）。
	ErrAmbiguousCode = errors.New("short code is ambiguous across domains; specify domain_id")
	// ErrDomainNotFound 表示自定义域名不存在、已删除或不属于当前租户（HTTP 404）。
	ErrDomainNotFound = errors.New("domain not found")
	// ErrDomainNotVerified 表示自定义域名尚未完成 DNS 所有权验证，禁止绑定新短链（HTTP 409）。
	ErrDomainNotVerified = errors.New("domain is not verified")
	// ErrDomainConflict 表示该域名已被绑定（HTTP 409）。
	ErrDomainConflict = errors.New("domain host already registered")
	// ErrDomainLimitExceeded 表示租户绑定的活跃自定义域名已达上限（HTTP 403）。
	ErrDomainLimitExceeded = errors.New("domain limit exceeded")
	// ErrDomainInUse 表示域名下仍存在活跃短链且未显式强制删除（HTTP 409）。
	ErrDomainInUse = errors.New("domain still has active links")
	// ErrDomainReserved 表示该域名属于平台保留域名，禁止作为租户自定义域名绑定（HTTP 400）。
	ErrDomainReserved = errors.New("domain host is reserved")
)

// DomainStatus 表示自定义域名 DNS 所有权验证状态。
type DomainStatus string

const (
	DomainStatusPending  DomainStatus = "pending"
	DomainStatusVerified DomainStatus = "verified"
	DomainStatusFailed   DomainStatus = "failed"
)

// Valid 报告 s 是否属于系统定义的域名验证状态。
func (s DomainStatus) Valid() bool {
	switch s {
	case DomainStatusPending, DomainStatusVerified, DomainStatusFailed:
		return true
	default:
		return false
	}
}

// Domain 描述租户绑定的自定义品牌域名。
type Domain struct {
	ID                int64
	TenantID          int64
	Host              string
	Status            DomainStatus
	VerificationToken string
	LastError         string
	VerifiedAt        *time.Time
	LastCheckedAt     *time.Time
	CreatedBy         *int64
	CreatedAt         time.Time
	UpdatedAt         time.Time
	DeletedAt         *time.Time
	ActiveLinkCount   int64
}

// CacheTarget 标识缓存失效或删除的一条短链键（Host 为空表示默认平台域）。
type CacheTarget struct {
	Host string
	Code string
}

/*
DeleteResult 描述软删或彻底删除短链后的精确缓存失效目标：
仅当 Cacheable 为 true（默认平台域或仍处于 verified 状态的自定义域名）时允许写负缓存，
防止已软删或已降级 failed 的自定义域名污染他租户接管后的同名主机缓存或默认域键。
*/
type DeleteResult struct {
	Target    CacheTarget
	Cacheable bool
}

/*
DeleteDomainResult 描述软删自定义品牌域名后的主机名、删除前是否持有全局 verified 资格及受影响短码：
仅当 WasVerified 为 true 时调用方才允许失效全局域名与短链缓存，防止未验证或失败域名触发跨租户 DoS。
*/
type DeleteDomainResult struct {
	Host          string
	WasVerified   bool
	AffectedCodes []string
}

// DomainVerificationParams 描述后台 DNS 校验回写域名状态所需的入参。
type DomainVerificationParams struct {
	DomainID          int64
	ExpectedUpdatedAt time.Time // 仅在 Verified=false 且非零值时执行 updated_at 乐观并发守卫
	Verified          bool
	LastError         string
}

// DomainVerificationResult 描述域名 DNS 校验回写后的最新状态与缓存联动信息。
type DomainVerificationResult struct {
	Domain      *Domain
	ActiveCodes []string // 仅在 verified -> failed 降级时返回需同步失效的活跃短码
	WasVerified bool     // 变更前是否持有全局 verified 资格（仅此时允许失效全局域名与短链缓存）
	Applied     bool     // false 表示被更新后的验证态覆盖，未执行本次回写
}

// VerifyTXTRecordHost 返回租户需要配置 TXT 记录的完整主机名（_ori-verify.<host>）。
func VerifyTXTRecordHost(host string) string {
	if host == "" {
		return ""
	}
	return VerifyTXTParentPrefix + host
}

// GenerateVerificationToken 生成带固定前缀的 32 位十六进制随机所有权校验令牌。
func GenerateVerificationToken() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("domain: generate verification token: %w", err)
	}
	return VerifyTokenPrefix + hex.EncodeToString(buf[:]), nil
}

// NormalizeHost 规范化并严格校验用户注册的自定义域名主机名，拒绝 IP、端口、路径、单标签及保留内网后缀。
func NormalizeHost(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Field: "host", Reason: "must be valid UTF-8"}
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", &ValidationError{Field: "host", Reason: "must not be empty"}
	}
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", &ValidationError{Field: "host", Reason: "must not contain whitespace or control characters"}
	}
	if strings.ContainsAny(s, "/?#@:\\") {
		return "", &ValidationError{Field: "host", Reason: "must be a bare hostname without scheme, port, or path"}
	}

	s = strings.ToLower(s)
	s = strings.TrimSuffix(s, ".")
	if len(s) < 4 || len(s) > MaxDomainHostBytes {
		return "", &ValidationError{Field: "host", Reason: fmt.Sprintf("must be 4..%d bytes", MaxDomainHostBytes)}
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return "", &ValidationError{Field: "host", Reason: "ip address is not allowed"}
	}
	if !strings.Contains(s, ".") {
		return "", &ValidationError{Field: "host", Reason: "must be a valid domain name with at least two labels"}
	}
	if isReservedHostName(s) {
		return "", &ValidationError{Field: "host", Reason: "localhost or internal suffix is not allowed"}
	}
	if !validDNSLabels(s) {
		return "", &ValidationError{Field: "host", Reason: "invalid domain hostname"}
	}
	return s, nil
}

func isReservedHostName(host string) bool {
	if host == "localhost" {
		return true
	}
	return strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".arpa")
}

/*
IsCustomDomainHost 报告已经 NormalizeRequestHost 规范化的主机名是否可能是租户自定义公开域名。
拒绝 IP、单标签（如 localhost / 内部服务名）与保留后缀（.local/.localhost/.internal/.arpa），用于识别本机或保留地址走默认域名前缀路由。
*/
func IsCustomDomainHost(normHost string) bool {
	n := len(normHost)
	if n < 4 || n > MaxDomainHostBytes {
		return false
	}
	if !strings.ContainsRune(normHost, '.') || strings.ContainsRune(normHost, ':') {
		return false
	}
	if isReservedHostName(normHost) {
		return false
	}
	if last := normHost[n-1]; last >= '0' && last <= '9' {
		if _, err := netip.ParseAddr(normHost); err == nil {
			return false
		}
	}
	return true
}

func validDNSLabels(host string) bool {
	start := 0
	labels := 0
	lastHasAlpha := false
	for i := 0; i <= len(host); i++ {
		if i < len(host) && host[i] != '.' {
			continue
		}
		label := host[start:i]
		if !validDNSLabel(label) {
			return false
		}
		labels++
		if i == len(host) {
			for j := range len(label) {
				if label[j] >= 'a' && label[j] <= 'z' {
					lastHasAlpha = true
					break
				}
			}
		}
		start = i + 1
	}
	return labels >= 2 && lastHasAlpha
}

func validDNSLabel(label string) bool {
	n := len(label)
	if n == 0 || n > 63 {
		return false
	}
	if !isLowerAlnum(label[0]) || !isLowerAlnum(label[n-1]) {
		return false
	}
	for i := 1; i < n-1; i++ {
		b := label[i]
		if !isLowerAlnum(b) && b != '-' {
			return false
		}
	}
	return true
}

func isLowerAlnum(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z')
}

/*
NormalizeRequestHost 从 HTTP 请求 Host 头提取规范化小写主机名（剥离可选端口与单尾点）。
常规已是规范小写、无端口无尾点的 Host 走零分配快路径直接返回原串；非法或畸形 Host 返回空串。
*/
func NormalizeRequestHost(raw string) string {
	n := len(raw)
	if n == 0 || n > 260 {
		return ""
	}
	// 快路径：已是规范小写纯主机名（不含端口、大写、空白、首尾点/连字符、相邻 .-/-. 或超过 63 字节的标签）直接返回零分配切片。
	if n <= MaxRequestHostBytes && raw[0] != '.' && raw[n-1] != '.' && raw[0] != '-' && raw[n-1] != '-' {
		fastOK := true
		prevDot := false
		prevHyphen := false
		labelLen := 0
		for i := range n {
			b := raw[i]
			switch {
			case b == '.':
				if prevDot || prevHyphen {
					fastOK = false
				}
				prevDot = true
				prevHyphen = false
				labelLen = 0
			case b == '-':
				if prevDot {
					fastOK = false
				}
				prevDot = false
				prevHyphen = true
				labelLen++
				if labelLen > 63 {
					fastOK = false
				}
			case isLowerAlnum(b):
				prevDot = false
				prevHyphen = false
				labelLen++
				if labelLen > 63 {
					fastOK = false
				}
			default:
				fastOK = false
			}
			if !fastOK {
				break
			}
		}
		if fastOK {
			return raw
		}
	}

	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n/?#@\\") {
		return ""
	}
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end <= 1 {
			return ""
		}
		addrPart := s[1:end]
		rest := s[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") || !validPortDigits(rest[1:]) {
				return ""
			}
		}
		addr, err := netip.ParseAddr(addrPart)
		if err != nil {
			return ""
		}
		return addr.String()
	}

	if colon := strings.IndexByte(s, ':'); colon >= 0 {
		// 裸 IPv6（含多个 ':'）无端口直接按 IP 解析。
		if strings.IndexByte(s[colon+1:], ':') >= 0 {
			addr, err := netip.ParseAddr(s)
			if err != nil {
				return ""
			}
			return addr.String()
		}
		if !validPortDigits(s[colon+1:]) {
			return ""
		}
		s = s[:colon]
	}

	s = strings.ToLower(strings.TrimSuffix(s, "."))
	if s == "" || len(s) > MaxRequestHostBytes {
		return ""
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.String()
	}
	if s == "localhost" {
		return s
	}
	if !validHostLabelsAnyTLD(s) {
		return ""
	}
	return s
}

func validHostLabelsAnyTLD(host string) bool {
	start := 0
	for i := 0; i <= len(host); i++ {
		if i < len(host) && host[i] != '.' {
			continue
		}
		if !validDNSLabel(host[start:i]) {
			return false
		}
		start = i + 1
	}
	return true
}

func validPortDigits(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	val := 0
	for i := range len(p) {
		b := p[i]
		if b < '0' || b > '9' {
			return false
		}
		val = val*10 + int(b-'0')
	}
	return val >= 1 && val <= 65535
}
