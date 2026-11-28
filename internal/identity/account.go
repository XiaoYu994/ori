package identity

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxSessionUserAgentBytes 是 sessions.user_agent 列允许的最大 UTF-8 字节数（迁移 023）。
	MaxSessionUserAgentBytes = 512
	// MaxSessionIPBytes 是 sessions.last_ip 列允许的最大文本字节数（迁移 023）。
	MaxSessionIPBytes = 64
	// MaxUserNameBytes 是用户主动修改昵称允许的最大 UTF-8 字节数。
	MaxUserNameBytes = 100
)

var (
	// ErrInvalidUserName 表示用户昵称为空、超长或包含控制字符。
	ErrInvalidUserName = errors.New("invalid user name")
	// ErrUserNotFound 表示目标用户主档不存在。
	ErrUserNotFound = errors.New("user not found")
	// ErrIdentityAlreadyBound 表示外部凭据已绑定到平台内的另一个账号，拒绝自动合并（ADR 0039）。
	ErrIdentityAlreadyBound = errors.New("identity already bound to another account")
	// ErrIdentityNotFound 表示待解绑的身份凭据不存在或不属于当前用户。
	ErrIdentityNotFound = errors.New("identity not found")
	// ErrLastIdentity 表示账号至少须保留一种登录方式，禁止解绑最后一个凭据导致自我锁死。
	ErrLastIdentity = errors.New("account must keep at least one login method")
	// ErrSessionNotFound 表示待下线的活跃会话不存在、已过期、已吊销或不属于当前用户。
	ErrSessionNotFound = errors.New("session not found")
	// ErrCannotRevokeCurrentSession 表示禁止在设备列表接口踢出当前会话，应走统一登出路径。
	ErrCannotRevokeCurrentSession = errors.New("cannot revoke current session; use logout instead")
)

// SessionMeta 描述请求入口采集的客户端会话元信息（由 HTTP 中间件注入上下文）。
type SessionMeta struct {
	UserAgent string
	ClientIP  string
}

type sessionMetaContextKey struct{}

// WithSessionMeta 将请求采集的会话元信息存入 context。
func WithSessionMeta(ctx context.Context, meta SessionMeta) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionMetaContextKey{}, meta)
}

// SessionMetaFrom 从 context 取出请求会话元信息；未注入时返回零值。
func SessionMetaFrom(ctx context.Context) SessionMeta {
	if ctx == nil {
		return SessionMeta{}
	}
	meta, _ := ctx.Value(sessionMetaContextKey{}).(SessionMeta)
	return meta
}

/*
NormalizeSessionMeta 规范化会话客户端元信息，确保严格满足迁移 023 的表约束：
  - UserAgent 剔除非法 UTF-8 与控制字符、去除首尾空白，并按 UTF-8 rune 边界截断至 MaxSessionUserAgentBytes；
  - ClientIP 先用 netip.ParseAddr 校验并展开 IPv4-mapped IPv6（Unmap），非法、空值或超过 MaxSessionIPBytes 时置空串。
*/
func NormalizeSessionMeta(meta SessionMeta) SessionMeta {
	ua := sanitizeControlAndSpace(meta.UserAgent)
	ua = truncateUTF8Bytes(ua, MaxSessionUserAgentBytes)

	var ipStr string
	if rawIP := strings.TrimSpace(meta.ClientIP); rawIP != "" {
		if addr, err := netip.ParseAddr(rawIP); err == nil {
			normalized := addr.Unmap().String()
			if len(normalized) <= MaxSessionIPBytes {
				ipStr = normalized
			}
		}
	}
	return SessionMeta{
		UserAgent: ua,
		ClientIP:  ipStr,
	}
}

/*
NormalizeUserName 校验并规范化用户主动提交的展示昵称：
去首尾空白，禁止空串、禁止包含控制字符，且 UTF-8 字节数不超过 MaxUserNameBytes（100 字节）。
*/
func NormalizeUserName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxUserNameBytes {
		return "", fmt.Errorf("%w: must be 1..%d bytes", ErrInvalidUserName, MaxUserNameBytes)
	}
	if strings.ContainsFunc(trimmed, unicode.IsControl) {
		return "", fmt.Errorf("%w: contains control character", ErrInvalidUserName)
	}
	return trimmed, nil
}

func sanitizeControlAndSpace(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}

// UserIdentity 是 user_identities 表中挂载到当前账号的一条外部或验证码登录凭据。
type UserIdentity struct {
	ID            int64
	UserID        int64
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
	CreatedAt     time.Time
}

// BindIdentityResult 描述将外部/验证码身份绑定到当前用户主档的结果。
type BindIdentityResult struct {
	Identity     UserIdentity
	AlreadyBound bool
}

// ActiveSession 描述用户一条未过期、未吊销的服务端活跃会话（不含令牌明文与哈希）。
type ActiveSession struct {
	ID         int64
	UserAgent  string
	LastIP     string
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
}
