package tenant

import "errors"

// ErrQuotaExceeded 表示租户当月短链创建配额已用尽。
var ErrQuotaExceeded = errors.New("monthly link quota exceeded")

// 默认租户权益常量：当前阶段尚未引入付费套餐，全部组织共享同一组默认上限，
// 后续接入套餐订阅时只需调整 Tenant.Entitlements 解析来源，消费侧无需改动。
const (
	DefaultMonthlyLinkQuota = 1000
	DefaultMaxDomains       = 10
	DefaultMaxTags          = 100
	DefaultMaxWebhooks      = 5
	DefaultMaxActiveImports = 3
	DefaultMaxImportRows    = 5000
)

/*
Entitlements 表示单个租户的业务权益与资源配额策略快照。
将其收敛为不可变值对象，避免各业务包散落硬编码常量并在后续套餐订阅演进时产生分叉。
*/
type Entitlements struct {
	MonthlyLinkQuota int64
	MaxDomains       int
	MaxTags          int
	MaxWebhooks      int
	MaxActiveImports int
	MaxImportRows    int
}

// DefaultEntitlements 返回默认单租户权益配置。
func DefaultEntitlements() Entitlements {
	return Entitlements{
		MonthlyLinkQuota: DefaultMonthlyLinkQuota,
		MaxDomains:       DefaultMaxDomains,
		MaxTags:          DefaultMaxTags,
		MaxWebhooks:      DefaultMaxWebhooks,
		MaxActiveImports: DefaultMaxActiveImports,
		MaxImportRows:    DefaultMaxImportRows,
	}
}
