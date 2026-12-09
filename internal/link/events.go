package link

import "time"

// CreatedEvent 在新建短链主行成功插入后触发（事务内事件）。
type CreatedEvent struct {
	Link Link
}

// TxEventName 返回领域事件标识。
func (CreatedEvent) TxEventName() string { return "link.created" }

// BulkCreatedEvent 在 CSV 批量导入分块成功写入一批短链后触发（事务内事件）。
type BulkCreatedEvent struct {
	TenantID int64
	Links    []Link
}

// TxEventName 返回领域事件标识。
func (BulkCreatedEvent) TxEventName() string { return "link.bulk_created" }

// UpdatedEvent 在短链修改成功落库后触发（事务内事件）。
type UpdatedEvent struct {
	Link          Link
	URLChanged    bool
	ChangedFields []string
	UpdatedAt     time.Time
}

// TxEventName 返回领域事件标识。
func (UpdatedEvent) TxEventName() string { return "link.updated" }

// DeletedEvent 在短链软删除移入回收站后触发（事务内事件）。
type DeletedEvent struct {
	TenantID   int64
	LinkID     int64
	DomainID   *int64
	DomainHost string
	Code       string
	URL        string
	DeletedAt  time.Time
}

// TxEventName 返回领域事件标识。
func (DeletedEvent) TxEventName() string { return "link.deleted" }

// RestoredEvent 在短链从回收站恢复后触发（事务内事件）。
type RestoredEvent struct {
	Link       Link
	RestoredAt time.Time
}

// TxEventName 返回领域事件标识。
func (RestoredEvent) TxEventName() string { return "link.restored" }

// PurgedEvent 在回收站短链物理删除（手动彻底删除或 worker 过期清理）后触发（事务内事件）。
type PurgedEvent struct {
	TenantID   int64
	LinkID     int64
	DomainID   *int64
	DomainHost string
	Code       string
	URL        string
	PurgedAt   time.Time
}

// TxEventName 返回领域事件标识。
func (PurgedEvent) TxEventName() string { return "link.purged" }

// BannedEvent 在平台封禁执行完成后触发（事务内事件）。
// 幂等重跑已封禁链接时 NewlyBanned 为 false，外围 Webhook 仅在首次封禁时扇出。
type BannedEvent struct {
	Link        Link
	NewlyBanned bool
}

// TxEventName 返回领域事件标识。
func (BannedEvent) TxEventName() string { return "link.banned" }

// UnbannedEvent 在平台解封执行完成后触发（事务内事件）。
// 幂等重跑未封禁链接时 WasBanned 为 false，外围 Webhook 仅在实际解封时扇出。
type UnbannedEvent struct {
	Link           Link
	WasBanned      bool
	PreviousReason BanReason
	PreviousSource BanSource
	UnbannedAt     time.Time
}

// TxEventName 返回领域事件标识。
func (UnbannedEvent) TxEventName() string { return "link.unbanned" }

// DomainVerifyRequestedEvent 在创建自定义域名或用户点击重新验证时触发（事务内事件）。
type DomainVerifyRequestedEvent struct {
	TenantID    int64
	DomainID    int64
	Host        string
	RequestedAt time.Time
	Manual      bool
}

// TxEventName 返回领域事件标识。
func (DomainVerifyRequestedEvent) TxEventName() string { return "domain.verify_requested" }
