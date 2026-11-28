package pgtx

import (
	"context"
	"database/sql"
)

/*
TxEvent 表示核心写事务已落盘主表后发出的领域事件。
具体事件值类型由各自领域包（如 link、identity）定义，由外围模块的 TxHook 按类型断言消费，
避免核心事务层反向依赖可选业务模块。
*/
type TxEvent interface {
	TxEventName() string
}

// TxHook 在主业务写与必选审计日志写入完成后、同一数据库事务提交前执行。
// 任意 Hook 返回错误都会触发整笔事务原子回滚；Hook 内不得执行外网 I/O。
type TxHook func(ctx context.Context, tx *sql.Tx, ev TxEvent) error

// DispatchHooks 按注册顺序在当前事务内执行所有非 nil 钩子，任意钩子失败立即返回错误触发回滚。
func DispatchHooks(ctx context.Context, tx *sql.Tx, hooks []TxHook, ev TxEvent) error {
	for _, hook := range hooks {
		if hook == nil {
			continue
		}
		if err := hook(ctx, tx, ev); err != nil {
			return err
		}
	}
	return nil
}
