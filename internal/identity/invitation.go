package identity

import (
	"fmt"
	"strings"
	"time"
	"unicode"
)

const (
	// MaxOrgNameBytes 限制组织名称长度，避免超长输入写入 tenants.name。
	MaxOrgNameBytes = 100
	// MaxAPIKeyNameBytes 限制 API Key 名称/备注的字节长度。
	MaxAPIKeyNameBytes = 100
	// DefaultMaxOwnedOrgs 是单用户通过自助接口作为 owner 创建组织的数量上限。
	DefaultMaxOwnedOrgs = 10
)

// Invitation 表示预先登记的组织成员邀请，对应 invitations 表。
// Email 为空串表示不限邮箱的直兑邀请链接。
type Invitation struct {
	ID         int64
	TenantID   int64
	Email      string
	Role       Role
	InvitedBy  *int64
	CreatedAt  time.Time
	ExpiresAt  *time.Time
	AcceptedAt *time.Time
	AcceptedBy *int64
	RevokedAt  *time.Time
}

// IssuedInvitation 包含新建邀请元信息与仅此一次返回明文的直兑令牌。
type IssuedInvitation struct {
	Invitation Invitation
	Token      string
}

// InvitationPreview 描述未登录或已登录用户打开直兑邀请链接时可安全展示的脱敏摘要。
type InvitationPreview struct {
	OrgID                   int64
	OrgName                 string
	Role                    Role
	RequiresEmail           bool
	MaskedEmail             string
	ExpiresAt               *time.Time
	Expired                 bool
	AlreadyAcceptedByViewer bool
}

// AcceptInvitationParams 是已登录用户凭直兑令牌加入组织的参数。
type AcceptInvitationParams struct {
	UserID       int64
	Token        string
	MaxOwnedOrgs int
}

// AcceptedInvitation 描述用户成功接受直兑邀请（或幂等确认已在组织中）的结果。
type AcceptedInvitation struct {
	OrgID         int64
	OrgName       string
	Role          Role
	AlreadyMember bool
}

// InvitationEmailTarget 描述后台发送成员邀请邮件时从数据库回表读取的实时邀请信息。
type InvitationEmailTarget struct {
	InvitationID int64
	TenantID     int64
	TenantName   string
	Email        string
	Role         string
	InviterName  string
	InviterEmail string
	CreatedAt    time.Time
	ExpiresAt    *time.Time
	AcceptedAt   *time.Time
	RevokedAt    *time.Time
	SupersededAt *time.Time
}

// Pending 报告该邀请在 now 时刻是否仍处于待兑现有效状态。
func (t InvitationEmailTarget) Pending(now time.Time) bool {
	if t.InvitationID <= 0 || t.Email == "" {
		return false
	}
	if t.AcceptedAt != nil || t.RevokedAt != nil || t.SupersededAt != nil {
		return false
	}
	if t.ExpiresAt != nil && !t.ExpiresAt.After(now) {
		return false
	}
	return true
}

// Status 按固定优先级派生邀请当前状态：accepted、revoked、expired、pending。
func (inv Invitation) Status(now time.Time) string {
	switch {
	case inv.AcceptedAt != nil:
		return "accepted"
	case inv.RevokedAt != nil:
		return "revoked"
	case inv.ExpiresAt != nil && !inv.ExpiresAt.After(now):
		return "expired"
	default:
		return "pending"
	}
}

// CreateInvitationParams 是通过管理接口创建组织邀请的领域参数。
type CreateInvitationParams struct {
	TenantID  int64
	Email     string
	Role      Role
	InvitedBy int64
	ExpiresAt *time.Time
}

// RevokeInvitationParams 是通过管理接口撤销组织邀请的领域参数。
type RevokeInvitationParams struct {
	TenantID     int64
	InvitationID int64
	ActorUserID  int64
}

// CreatedOrg 是自助创建或更新组织后的结果。
type CreatedOrg struct {
	ID        int64
	Name      string
	Role      Role
	CreatedAt time.Time
}

// UpdateOrgParams 是重命名组织的参数。
type UpdateOrgParams struct {
	TenantID    int64
	ActorUserID int64
	Name        string
}

// DeleteOrgParams 是解散（软删除）组织的参数，要求传入精确匹配的组织名称作二次确认。
type DeleteOrgParams struct {
	TenantID             int64
	ActorUserID          int64
	ConfirmName          string
	ProtectedExternalIDs []string
}

// AffectedLink 描述组织解散事务中被下线的短链定位键（Host 为空表示默认域名）。
type AffectedLink struct {
	Host string
	Code string
}

// DeleteOrgResult 返回组织解散事务内被软删除的活跃短链与自定义域名，用于同步清理跳转缓存。
type DeleteOrgResult struct {
	AffectedLinks       []AffectedLink
	AffectedDomainHosts []string
}

// TenantPurgePayload 是 tenant.purge 后台任务的 JSON 载荷。
type TenantPurgePayload struct {
	TenantID int64 `json:"tenant_id"`
}

// APIKeyInfo 是组织内 API Key 的只读元数据（不含明文与哈希）。
type APIKeyInfo struct {
	ID         int64
	TenantID   int64
	Name       string
	Scopes     []Perm
	CreatedBy  *int64
	CreatedAt  time.Time
	LastUsedAt *time.Time
	ExpiresAt  *time.Time
	RevokedAt  *time.Time
}

// Status 派生 API Key 当前状态：revoked、expired、active。
func (k APIKeyInfo) Status(now time.Time) string {
	switch {
	case k.RevokedAt != nil:
		return "revoked"
	case k.ExpiresAt != nil && !k.ExpiresAt.After(now):
		return "expired"
	default:
		return "active"
	}
}

// IssueOrgAPIKeyParams 是组织内自助签发 API Key 的参数。
type IssueOrgAPIKeyParams struct {
	TenantID  int64
	CreatedBy int64
	Name      string
	Scopes    []Perm
	ExpiresAt *time.Time
}

// IssuedOrgAPIKey 是组织内签发 API Key 的结果，Plaintext 只在签发响应返回一次。
type IssuedOrgAPIKey struct {
	Key       APIKeyInfo
	Plaintext string
}

// NormalizeAPIKeyName 去除首尾空白并校验 API Key 名称长度及非法控制字符；允许空字符串。
func NormalizeAPIKeyName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if len(name) > MaxAPIKeyNameBytes {
		return "", fmt.Errorf("%w: length must be at most %d bytes", ErrInvalidAPIKeyName, MaxAPIKeyNameBytes)
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", fmt.Errorf("%w: must not contain control characters", ErrInvalidAPIKeyName)
	}
	return name, nil
}

// NormalizeOrgName 去除首尾空白并校验组织名称长度及非法控制字符。
func NormalizeOrgName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if len(name) == 0 || len(name) > MaxOrgNameBytes {
		return "", fmt.Errorf("%w: length must be between 1 and %d bytes", ErrInvalidOrgName, MaxOrgNameBytes)
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", fmt.Errorf("%w: must not contain control characters", ErrInvalidOrgName)
	}
	return name, nil
}
