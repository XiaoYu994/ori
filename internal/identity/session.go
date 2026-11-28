package identity

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultSessionTTL 是 OIDC 登录签发服务端会话的默认有效期。
	DefaultSessionTTL = 7 * 24 * time.Hour

	maxIssuerBytes  = 512
	maxSubjectBytes = 255
	maxEmailBytes   = 320
	maxNameBytes    = 255
)

var (
	// ErrInvalidExternalIdentity 表示外部身份声明缺少必填字段或超出数据库约束长度。
	ErrInvalidExternalIdentity = errors.New("invalid external identity")
	// ErrInvalidSessionTTL 表示会话有效期不是正时长（至少 1 微秒）。
	ErrInvalidSessionTTL = errors.New("session ttl must be at least 1 microsecond")
	// ErrOrgNotFound 表示用户会话有效，但目标组织不存在或当前用户不是其成员。
	ErrOrgNotFound = errors.New("organization not found")
)

// User 是平台用户主档，对应 users 表。
type User struct {
	ID        int64
	Email     string
	Name      string
	CreatedAt time.Time
}

/*
Session 是服务端会话的持久状态，不含明文 token 和哈希。
RevokedAt 非空表示已主动登出或被吊销。
*/
type Session struct {
	ID        int64
	UserID    int64
	CreatedAt time.Time
	ExpiresAt time.Time
	RevokedAt *time.Time
}

// IssuedSession 是登录成功后的会话签发结果；Token 只在这一次交给调用方写入 HttpOnly Cookie。
type IssuedSession struct {
	User    User
	Session Session
	Token   string
	/*
		CookieMaxAge 是数据库时钟下 expires_at 与 now() 的差。
		浏览器在同时收到 Max-Age 和 Expires 时只认 Max-Age，这个值让 Cookie 寿命跟 sessions 行对齐。
	*/
	CookieMaxAge time.Duration
}

// UserOrg 表示用户所属的一个组织、在该组织中的角色与当月短链配额概览。
type UserOrg struct {
	ID        int64
	Name      string
	Role      Role
	LinkUsage int64
	LinkQuota int64
}

// SessionInfo 是当前有效会话关联的会话编号、用户、到期时刻与所属组织列表。
type SessionInfo struct {
	SessionID int64
	User      User
	ExpiresAt time.Time
	Orgs      []UserOrg
}

/*
ExternalIdentity 是从身份提供方校验或查询后提取的用户身份声明（支持 OIDC、GitHub OAuth 与手机/邮箱 OTP）。
默认情况下用户身份以 (Issuer, Subject) 为唯一键，不同外部 IdP 即使邮箱相同也不自动合并（ADR 0018）；
仅当 LinkByVerifiedEmail 为 true 且携带了非空已验证邮箱时（如 Email OTP 强证实收件箱控制权），
才允许在首次登录时挂载到既有同邮箱且 email_verified=true 的用户主档（ADR 0037）。
*/
type ExternalIdentity struct {
	Issuer              string
	Subject             string
	Email               string
	EmailVerified       bool
	Name                string
	LinkByVerifiedEmail bool
}

/*
Normalize 规范化并校验外部身份声明，使其满足 users 和 user_identities 的表约束：
Issuer 与 Subject 必填且不能含首尾空白；Email 去首尾空白并转小写；
空邮箱不能标为已验证；LinkByVerifiedEmail 仅在 EmailVerified 为真时保留；各字段长度不超过数据库上限。
*/
func (id ExternalIdentity) Normalize() (ExternalIdentity, error) {
	if id.Issuer == "" || len(id.Issuer) > maxIssuerBytes || strings.TrimSpace(id.Issuer) != id.Issuer {
		return ExternalIdentity{}, fmt.Errorf("%w: invalid issuer", ErrInvalidExternalIdentity)
	}
	if id.Subject == "" || len(id.Subject) > maxSubjectBytes || strings.TrimSpace(id.Subject) != id.Subject {
		return ExternalIdentity{}, fmt.Errorf("%w: invalid subject", ErrInvalidExternalIdentity)
	}
	email := strings.ToLower(strings.TrimSpace(id.Email))
	if len(email) > maxEmailBytes {
		return ExternalIdentity{}, fmt.Errorf("%w: email exceeds %d bytes", ErrInvalidExternalIdentity, maxEmailBytes)
	}
	name := strings.TrimSpace(id.Name)
	if len(name) > maxNameBytes {
		return ExternalIdentity{}, fmt.Errorf("%w: name exceeds %d bytes", ErrInvalidExternalIdentity, maxNameBytes)
	}
	emailVerified := id.EmailVerified && email != ""
	return ExternalIdentity{
		Issuer:              id.Issuer,
		Subject:             id.Subject,
		Email:               email,
		EmailVerified:       emailVerified,
		Name:                name,
		LinkByVerifiedEmail: id.LinkByVerifiedEmail && emailVerified,
	}, nil
}
