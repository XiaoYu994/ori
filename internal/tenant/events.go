package tenant

import "context"

// DeletedEvent 在组织解散事务软删除 tenants 主表与身份凭据后、提交前触发。
// 外围业务域可通过 pgtx.TxHook 在同一事务内停用本域资源，并经 OnAfterCommit 注册
// 仅在事务成功提交后执行的幂等副作用（如失效跳转缓存）；事务回滚时回调不会运行。
type DeletedEvent struct {
	TenantID    int64
	afterCommit *[]func(context.Context)
}

// NewDeletedEvent 创建组织解散领域事件及关联的提交后回调收集器。
func NewDeletedEvent(tenantID int64) (DeletedEvent, *[]func(context.Context)) {
	var callbacks []func(context.Context)
	return DeletedEvent{TenantID: tenantID, afterCommit: &callbacks}, &callbacks
}

// OnAfterCommit 注册一个仅在当前解散事务提交成功后按注册顺序执行的回调（nil 会被忽略）。
func (e DeletedEvent) OnAfterCommit(fn func(context.Context)) {
	if fn == nil || e.afterCommit == nil {
		return
	}
	*e.afterCommit = append(*e.afterCommit, fn)
}

// TxEventName 返回领域事件标识。
func (DeletedEvent) TxEventName() string { return "tenant.deleted" }
