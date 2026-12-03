package link

import (
	"crypto/rand"
	"fmt"
	"strings"
)

// alphabet 是短码使用的字符集：0-9、A-Z、a-z，共 62 个。
const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// base 是 alphabet 的长度，用来把随机字节映射到字母表。
const base = len(alphabet)

// CodeLength 是随机短码的长度；8 位 Base62 约有 2.18e14 种组合。
const CodeLength = 8

// MinSlugLength 与 MaxSlugLength 限定自定义短码的长度范围（与数据库 ck_links_code_slug_format 一致）。
const (
	MinSlugLength = 3
	MaxSlugLength = 64
)

// maxUnbiasedByte 是拒绝采样的上界：256 % 62 = 8，248 及以上的字节会造成取模偏差。
const maxUnbiasedByte = 248

// reservedSlugs 拦截在自定义域名根路径 /{slug} 下与控制台/基础设施路由冲突的保留路径（统一小写比较）。
var reservedSlugs = map[string]struct{}{
	"r":            {},
	"api":          {},
	"healthz":      {},
	"readyz":       {},
	"metrics":      {},
	"debug":        {},
	"internal":     {},
	"favicon.ico":  {},
	"robots.txt":   {},
	"sitemap.xml":  {},
	"ads.txt":      {},
	"security.txt": {},
	".well-known":  {},
	"login":        {},
	"logout":       {},
	"auth":         {},
	"oauth":        {},
	"admin":        {},
	"console":      {},
	"app":          {},
	"assets":       {},
	"static":       {},
	"cdn-cgi":      {},
	"orgs":         {},
	"settings":     {},
	"onboarding":   {},
	"invite":       {},
	"invitations":  {},
}

/*
GenerateCode 生成 CodeLength 位随机短码，字符来自 Base62 字母表。
它用 crypto/rand 而不是 math/rand：短码对外公开，不能被预测。
*/
func GenerateCode() (string, error) {
	code := make([]byte, CodeLength)
	buf := make([]byte, CodeLength)
	pos := len(buf)
	for i := range code {
		for {
			if pos == len(buf) {
				if _, err := rand.Read(buf); err != nil {
					return "", fmt.Errorf("idgen: generate code: %w", err)
				}
				pos = 0
			}
			b := buf[pos]
			pos++
			if b < maxUnbiasedByte {
				code[i] = alphabet[b%byte(base)]
				break
			}
		}
	}
	return string(code), nil
}

// ValidCode 报告 code 是不是系统生成的 8 位 Base62 随机短码（用于 8 位精确搜索探针等场景）。
func ValidCode(code string) bool {
	if len(code) != CodeLength {
		return false
	}
	for i := range len(code) {
		if strings.IndexByte(alphabet, code[i]) < 0 {
			return false
		}
	}
	return true
}

func isBase62Byte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isSlugBodyByte(b byte) bool {
	return isBase62Byte(b) || b == '-' || b == '_'
}

// ValidSlug 报告 slug 是否满足自定义短码格式：3..64 位 ASCII，首尾为 Base62，中间允许 '-' 和 '_'。
func ValidSlug(slug string) bool {
	n := len(slug)
	if n < MinSlugLength || n > MaxSlugLength {
		return false
	}
	if !isBase62Byte(slug[0]) || !isBase62Byte(slug[n-1]) {
		return false
	}
	for i := 1; i < n-1; i++ {
		if !isSlugBodyByte(slug[i]) {
			return false
		}
	}
	return true
}

// ValidLookupCode 报告 code 在跳转或查询入口是否合法（同时兼容 8 位随机短码与 3..64 位自定义短码）。
func ValidLookupCode(code string) bool {
	return ValidSlug(code)
}

// IsReservedSlug 报告 slug（大小写不敏感）是否命中平台保留路径黑名单。
func IsReservedSlug(slug string) bool {
	if slug == "" {
		return false
	}
	_, ok := reservedSlugs[strings.ToLower(slug)]
	return ok
}

// ValidateCustomSlug 规范化并校验用户传入的自定义短码，拒绝非法格式与保留路径。
func ValidateCustomSlug(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !ValidSlug(trimmed) {
		return "", &ValidationError{
			Field:  "code",
			Reason: fmt.Sprintf("must be %d..%d chars of [0-9A-Za-z_-] starting and ending with alphanumeric", MinSlugLength, MaxSlugLength),
		}
	}
	if IsReservedSlug(trimmed) {
		return "", &ValidationError{
			Field:  "code",
			Reason: "reserved path is not allowed",
		}
	}
	return trimmed, nil
}
