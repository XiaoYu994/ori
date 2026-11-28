package pgtx

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"ori/internal/audit"
)

const insertAuditLogSQL = `INSERT INTO audit_logs (tenant_id, actor_kind, actor_id, action, target_type, target_id, request_id, metadata)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb)`

func auditMetaTuple(m audit.Meta) (string, sql.NullInt64, string) {
	var actorID sql.NullInt64
	if m.ActorID != nil {
		actorID = sql.NullInt64{Int64: *m.ActorID, Valid: true}
	}
	return string(m.ActorKind), actorID, audit.SanitizeRequestID(m.RequestID)
}

// RequireAuditMeta 强制校验 ctx 携带合法审计元数据（fail-closed）。
func RequireAuditMeta(ctx context.Context) (string, sql.NullInt64, string, error) {
	m, ok := audit.MetaFrom(ctx)
	if !ok {
		return "", sql.NullInt64{}, "", audit.ErrMissingMeta
	}
	if err := audit.ValidateMeta(m); err != nil {
		return "", sql.NullInt64{}, "", err
	}
	kind, actorID, reqID := auditMetaTuple(m)
	return kind, actorID, reqID, nil
}

/*
RequireAuditMetaOrUser 优先校验 ctx 中的审计元数据；
当方法签名已显式传入操作者 userID（如成员变更、自助建组织、带发起人的邀请、邀请兑现）
且 ctx 未注入审计元数据时，回退到显式 userID，绝不伪造 system 或 operator。
*/
func RequireAuditMetaOrUser(ctx context.Context, userID int64) (string, sql.NullInt64, string, error) {
	if m, ok := audit.MetaFrom(ctx); ok {
		if err := audit.ValidateMeta(m); err != nil {
			return "", sql.NullInt64{}, "", err
		}
		kind, actorID, reqID := auditMetaTuple(m)
		return kind, actorID, reqID, nil
	}
	if userID > 0 {
		kind, actorID, reqID := auditMetaTuple(audit.UserMeta(userID, ""))
		return kind, actorID, reqID, nil
	}
	return "", sql.NullInt64{}, "", audit.ErrMissingMeta
}

func marshalAuditMetadata(fields map[string]any) ([]byte, error) {
	if len(fields) == 0 {
		return []byte("{}"), nil
	}
	return json.Marshal(fields)
}

// InsertAuditLog 在当前租户写事务内落盘不可变审计日志；缺少有效审计主体时 fail-closed 拒绝。
func InsertAuditLog(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	explicitUserID int64,
	action audit.Action,
	targetType audit.TargetType,
	targetID string,
	metadata map[string]any,
) error {
	if tenantID <= 0 {
		return fmt.Errorf("insert audit log: invalid tenant_id %d", tenantID)
	}
	if !action.Valid() {
		return fmt.Errorf("insert audit log: invalid action %q", action)
	}
	if !targetType.Valid() {
		return fmt.Errorf("insert audit log: invalid target_type %q", targetType)
	}
	if targetID == "" {
		return fmt.Errorf("insert audit log: empty target_id")
	}
	actorKind, actorID, reqID, err := RequireAuditMetaOrUser(ctx, explicitUserID)
	if err != nil {
		return fmt.Errorf("insert audit log: %w", err)
	}
	metaJSON, err := marshalAuditMetadata(metadata)
	if err != nil {
		return fmt.Errorf("insert audit log: marshal metadata: %w", err)
	}
	if _, err := tx.ExecContext(ctx, insertAuditLogSQL,
		tenantID, actorKind, actorID, string(action), string(targetType), targetID, reqID, string(metaJSON),
	); err != nil {
		return fmt.Errorf("insert audit log: %w", err)
	}
	return nil
}
