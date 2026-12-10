package console

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"ori/internal/identity"
)

const maxReturnToBytes = 256

// AuthFlowKind 标识登录插件的前端交互形态，避免前端按提供方名称硬编码。
type AuthFlowKind string

const (
	// AuthFlowRedirect 表示浏览器跳转型授权登录（OIDC、GitHub、Google、飞书等）。
	AuthFlowRedirect AuthFlowKind = "redirect"
	// AuthFlowPhoneOTP 表示手机号短信验证码登录插件。
	AuthFlowPhoneOTP AuthFlowKind = "phone_otp"
	// AuthFlowEmailOTP 表示邮箱一次性验证码登录插件。
	AuthFlowEmailOTP AuthFlowKind = "email_otp"
	// AuthFlowDemo 表示显式开启的演示模式一键登录插件。
	AuthFlowDemo AuthFlowKind = "demo"
)

// DemoPersonaDescriptor 描述演示模式一键登录可选的角色账号摘要。
type DemoPersonaDescriptor struct {
	Role        string `json:"role"`
	Email       string `json:"email"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// DemoPersonaProvider 是可选接口，供演示登录插件向 /api/v1/capabilities 提供角色摘要列表。
type DemoPersonaProvider interface {
	DemoPersonas() []DemoPersonaDescriptor
}

// AuthMethodDescriptor 随 GET /api/v1/capabilities 下发，供前端动态渲染登录入口与已登录绑定入口。
type AuthMethodDescriptor struct {
	ID            string       `json:"id"`
	Kind          AuthFlowKind `json:"kind"`
	LoginURL      string       `json:"login_url,omitempty"`
	LinkURL       string       `json:"link_url,omitempty"`
	SendCodeURL   string       `json:"send_code_url,omitempty"`
	VerifyCodeURL string       `json:"verify_code_url,omitempty"`
	BindURL       string       `json:"bind_url,omitempty"`
}

// IdentityBinder 定义在已登录会话下把新的外部或验证码凭据绑定到当前用户的能力。
type IdentityBinder interface {
	BindIdentityToUser(ctx context.Context, userID int64, id identity.ExternalIdentity) (identity.BindIdentityResult, error)
}

// IssueSessionOptions 控制认证成功后的会话 Cookie 安全属性、可选站内重定向及注册门禁附带上下文。
type IssueSessionOptions struct {
	SecureCookie bool
	ReturnTo     string
	// ProviderID 在跳转型 OAuth/OIDC 回调中传入，用于浏览器 HTML 请求遇到注册关闭时跳回 /login 展示友好提示。
	ProviderID string
	// InviteToken 由 OTP 核验等非跳转登录方式可选传入，用于在 invite_only 模式下核验无邮箱直兑邀请令牌。
	InviteToken string
}

/*
SessionIssuer 把“凭证核验通过后的统一建会话、审计上下文与种 Cookie”收敛到认证底座。
各登录插件（OAuth 跳转、手机号验证码等）只负责前半段核验并产出 identity.ExternalIdentity。
*/
type SessionIssuer interface {
	IssueSession(w http.ResponseWriter, r *http.Request, id identity.ExternalIdentity, opts IssueSessionOptions)
}

// AuthToolkit 向 AuthMethod 插件提供受控的路由注册与通用底座依赖。
type AuthToolkit struct {
	Mux         *http.ServeMux
	IPRateLimit func(http.Handler) http.Handler
	CSRF        *http.CrossOriginProtection
	Issuer      SessionIssuer
	Sessions    SessionManager
	Binder      IdentityBinder
	Logger      *slog.Logger
}

/*
AuthMethod 是所有用户登录方式的统一插件接口。
跳转型 OAuth/OIDC 通过 NewOAuthAuthMethod 适配，表单/验证码型（如手机号 OTP）直接实现本接口。
*/
type AuthMethod interface {
	Descriptor() AuthMethodDescriptor
	SecureCookies() bool
	RegisterRoutes(tk AuthToolkit)
}

// ValidAuthMethodID 校验登录插件 ID 格式（1–32 字节小写字母/数字/连字符/下划线）。
func ValidAuthMethodID(id string) bool {
	if id == "" || len(id) > 32 || strings.TrimSpace(id) != id {
		return false
	}
	for i := range len(id) {
		c := id[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

/*
ValidateReturnTo 只允许空串或站内前端相对路径，防止开放重定向攻击。
拒绝协议相对路径（//evil.com）、反斜杠、控制字符、fragment（#，避免 net/http.Redirect 仅按 ? 切分导致 path.Clean 穿越）、
百分号编码绕过（如 /%72/、/%2e%2e/、/%2f、/%23），以及清洗后指向 /api/ 或 /r/ 的路径。
*/
func ValidateReturnTo(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	if len(raw) > maxReturnToBytes || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "", false
	}
	for i := range len(raw) {
		c := raw[i]
		if c < 0x20 || c == 0x7f || c == '\\' || c == '#' {
			return "", false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil {
		return "", false
	}

	// 与 net/http.Redirect 一致仅按 '?' 拆分路径，避免 fragment 与 '..' 组合在 path.Clean 时绕过前缀黑名单。
	pathOnly := raw
	if idx := strings.IndexByte(pathOnly, '?'); idx >= 0 {
		pathOnly = pathOnly[:idx]
	}
	if !hasSafePercentEscapes(pathOnly) {
		return "", false
	}
	unescaped, err := url.PathUnescape(pathOnly)
	if err != nil || strings.HasPrefix(unescaped, "//") {
		return "", false
	}
	for i := range len(unescaped) {
		c := unescaped[i]
		if c < 0x20 || c == 0x7f || c == '\\' || c == '#' {
			return "", false
		}
	}

	if isBlockedReturnToPath(pathOnly) || isBlockedReturnToPath(unescaped) {
		return "", false
	}
	return raw, true
}

func hasSafePercentEscapes(p string) bool {
	for i := 0; i < len(p); i++ {
		if p[i] != '%' {
			continue
		}
		if i+2 >= len(p) {
			return false
		}
		v, err := strconv.ParseUint(p[i+1:i+3], 16, 8)
		if err != nil {
			return false
		}
		b := byte(v)
		if b < 0x20 || b == 0x7f || b == '/' || b == '\\' || b == '.' || b == '%' || b == '#' {
			return false
		}
		i += 2
	}
	return true
}

func isBlockedReturnToPath(p string) bool {
	clean := strings.ToLower(path.Clean(p))
	return clean == "/api" || strings.HasPrefix(clean, "/api/") || clean == "/r" || strings.HasPrefix(clean, "/r/")
}

// AcceptsHTML 解析 Accept 请求头，判断客户端是否接受 text/html 且未以 q=0 显式拒绝。
func AcceptsHTML(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, headerVal := range r.Header.Values("Accept") {
		for rawRange := range strings.SplitSeq(headerVal, ",") {
			parts := strings.Split(rawRange, ";")
			mediaType := strings.ToLower(strings.TrimSpace(parts[0]))
			if mediaType != "text/html" {
				continue
			}
			rejected := false
			for _, param := range parts[1:] {
				k, v, ok := strings.Cut(param, "=")
				if !ok || strings.ToLower(strings.TrimSpace(k)) != "q" {
					continue
				}
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
					rejected = true
				}
			}
			if !rejected {
				return true
			}
		}
	}
	return false
}
