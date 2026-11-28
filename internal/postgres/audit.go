package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"ori/internal/audit"
	"ori/internal/pgdb"
)

const (
	insertAuditLogSQL = `INSERT INTO audit_logs (tenant_id, actor_kind, actor_id, action, target_type, target_id, request_id, metadata)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb)`

	auditLogColumns = `a.id, a.tenant_id, a.actor_kind, a.actor_id,
       COALESCE(u.email, ''), COALESCE(u.name, ''),
       a.action, a.target_type, a.target_id, a.request_id, a.metadata, a.created_at`

	probeSearchAuditLogIDsSQL = `SELECT id, created_at FROM ori_search_audit_log_ids($1, $2, $3::jsonb, $4)`
)

func auditMetaTuple(m audit.Meta) (string, sql.NullInt64, string) {
	var actorID sql.NullInt64
	if m.ActorID != nil {
		actorID = sql.NullInt64{Int64: *m.ActorID, Valid: true}
	}
	return string(m.ActorKind), actorID, audit.SanitizeRequestID(m.RequestID)
}

// requireAuditMeta 强制校验 ctx 携带合法审计元数据（fail-closed，见 ADR 0025）。
func requireAuditMeta(ctx context.Context) (string, sql.NullInt64, string, error) {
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
requireAuditMetaOrUser 优先校验 ctx 中的审计元数据；
当方法签名已显式传入操作者 userID（如成员变更、自助建组织、带发起人的邀请、邀请兑现）
且 ctx 未注入审计元数据时，回退到显式 userID，绝不伪造 system 或 operator。
*/
func requireAuditMetaOrUser(ctx context.Context, userID int64) (string, sql.NullInt64, string, error) {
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

func insertAuditLogTx(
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
	actorKind, actorID, reqID, err := requireAuditMetaOrUser(ctx, explicitUserID)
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

// ListAuditLogs 按 (created_at DESC, id DESC) 返回指定租户的审计日志，支持时间窗（月分区裁剪）、动作、目标对象、请求编号、受控元数据及复合游标分页。
func (s *Store) ListAuditLogs(ctx context.Context, opts audit.ListOptions) ([]audit.Event, error) {
	metaJSON, upperBound, err := prepareAuditListQuery(opts)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var events []audit.Event
	if err := s.withTenantReadTx(ctx, opts.TenantID, func(tx *sql.Tx) error {
		var (
			candidateIDs   []int64
			candidateTimes []time.Time
			useCandidates  bool
		)
		if len(metaJSON) > 0 {
			var pErr error
			candidateIDs, candidateTimes, useCandidates, pErr = probeSearchAuditLogIDsTx(ctx, tx, opts.From, upperBound, metaJSON)
			if pErr != nil {
				return pErr
			}
			if useCandidates && len(candidateIDs) == 0 {
				events = []audit.Event{}
				return nil
			}
		}
		query, args := buildListAuditLogsQuery(opts, upperBound, metaJSON, candidateIDs, candidateTimes, useCandidates)
		got, err := queryAuditLogs(ctx, tx, query, args...)
		if err != nil {
			return err
		}
		events = got
		return nil
	}); err != nil {
		return nil, err
	}
	return events, nil
}

func prepareAuditListQuery(opts audit.ListOptions) (metaJSON []byte, upperBound *time.Time, err error) {
	if opts.TenantID <= 0 {
		return nil, nil, fmt.Errorf("list audit logs: tenant id must be positive")
	}
	if opts.Limit <= 0 {
		return nil, nil, fmt.Errorf("list audit logs: limit must be positive")
	}
	if opts.Action != "" && !opts.Action.Valid() {
		return nil, nil, fmt.Errorf("list audit logs: invalid action %q", opts.Action)
	}
	if opts.TargetType != "" && !opts.TargetType.Valid() {
		return nil, nil, fmt.Errorf("list audit logs: invalid target_type %q", opts.TargetType)
	}
	if opts.TargetID != "" && opts.TargetType == "" {
		return nil, nil, fmt.Errorf("list audit logs: target_id requires target_type")
	}
	if len(opts.TargetID) > audit.MaxTargetIDLen || strings.ContainsFunc(opts.TargetID, unicode.IsControl) {
		return nil, nil, fmt.Errorf("list audit logs: invalid target_id")
	}
	if len(opts.RequestID) > audit.MaxRequestIDLen || strings.ContainsFunc(opts.RequestID, unicode.IsControl) {
		return nil, nil, fmt.Errorf("list audit logs: invalid request_id")
	}
	if (opts.MetaKey == "") != (opts.MetaValue == "") {
		return nil, nil, fmt.Errorf("list audit logs: meta_key and meta_value must be set together")
	}
	if opts.MetaKey != "" {
		if !opts.MetaKey.Valid() {
			return nil, nil, fmt.Errorf("list audit logs: invalid meta_key %q", opts.MetaKey)
		}
		if len(opts.MetaValue) > audit.MaxMetaValueLen || strings.ContainsFunc(opts.MetaValue, unicode.IsControl) {
			return nil, nil, fmt.Errorf("list audit logs: invalid meta_value")
		}
		raw, err := json.Marshal(map[string]string{string(opts.MetaKey): opts.MetaValue})
		if err != nil {
			return nil, nil, fmt.Errorf("list audit logs: marshal meta filter: %w", err)
		}
		metaJSON = raw
	}
	if opts.From != nil && opts.To != nil && opts.From.After(*opts.To) {
		return nil, nil, fmt.Errorf("list audit logs: from must not be after to")
	}
	if opts.Cursor != nil {
		if opts.Cursor.ID <= 0 || opts.Cursor.CreatedAt.IsZero() {
			return nil, nil, fmt.Errorf("list audit logs: cursor must have non-zero created_at and positive id")
		}
	}

	if opts.To != nil {
		t := opts.To.UTC()
		upperBound = &t
	}
	if opts.Cursor != nil {
		c := opts.Cursor.CreatedAt.UTC()
		if upperBound == nil || c.Before(*upperBound) {
			upperBound = &c
		}
	}
	return metaJSON, upperBound, nil
}

func probeSearchAuditLogIDsTx(ctx context.Context, tx *sql.Tx, from, upperBound *time.Time, metaJSON []byte) ([]int64, []time.Time, bool, error) {
	var pFrom, pTo sql.NullTime
	if from != nil {
		pFrom = sql.NullTime{Time: from.UTC(), Valid: true}
	}
	if upperBound != nil {
		pTo = sql.NullTime{Time: upperBound.UTC(), Valid: true}
	}
	rows, err := tx.QueryContext(ctx, probeSearchAuditLogIDsSQL, pFrom, pTo, string(metaJSON), searchCandidateLimit+1)
	if err != nil {
		return nil, nil, false, fmt.Errorf("list audit logs: search candidate probe: %w", err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]int64, 0, 32)
	times := make([]time.Time, 0, 32)
	for rows.Next() {
		var (
			id        int64
			createdAt time.Time
		)
		if err := rows.Scan(&id, &createdAt); err != nil {
			return nil, nil, false, fmt.Errorf("list audit logs: scan candidate key: %w", err)
		}
		ids = append(ids, id)
		times = append(times, createdAt.UTC())
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, fmt.Errorf("list audit logs: iterate candidate keys: %w", err)
	}
	if len(ids) > searchCandidateLimit {
		return nil, nil, false, nil
	}
	return ids, times, true, nil
}

func buildListAuditLogsQuery(
	opts audit.ListOptions,
	upperBound *time.Time,
	metaJSON []byte,
	candidateIDs []int64,
	candidateTimes []time.Time,
	useCandidates bool,
) (string, []any) {
	var b strings.Builder
	b.WriteString("SELECT ")
	b.WriteString(auditLogColumns)
	b.WriteString("\nFROM audit_logs a")

	args := []any{opts.TenantID}
	if useCandidates && len(candidateIDs) > 0 {
		args = append(args, candidateIDs, candidateTimes)
		fmt.Fprintf(&b, "\nJOIN unnest($%d::bigint[], $%d::timestamptz[]) AS c(id, created_at) ON a.id = c.id AND a.created_at = c.created_at", len(args)-1, len(args))
	}
	b.WriteString("\nLEFT JOIN users u ON a.actor_kind = 'user' AND u.id = a.actor_id\nWHERE a.tenant_id = $1")

	if opts.From != nil {
		args = append(args, opts.From.UTC())
		fmt.Fprintf(&b, "\n  AND a.created_at >= $%d", len(args))
	}
	if upperBound != nil {
		args = append(args, upperBound.UTC())
		fmt.Fprintf(&b, "\n  AND a.created_at <= $%d", len(args))
	}
	if opts.Cursor != nil {
		args = append(args, opts.Cursor.CreatedAt.UTC(), opts.Cursor.ID)
		fmt.Fprintf(&b, "\n  AND (a.created_at, a.id) < ($%d, $%d)", len(args)-1, len(args))
	}
	if opts.Action != "" {
		args = append(args, string(opts.Action))
		fmt.Fprintf(&b, "\n  AND a.action = $%d", len(args))
	}
	if opts.TargetType != "" {
		args = append(args, string(opts.TargetType))
		fmt.Fprintf(&b, "\n  AND a.target_type = $%d", len(args))
	}
	if opts.TargetID != "" {
		args = append(args, opts.TargetID)
		fmt.Fprintf(&b, "\n  AND a.target_id = $%d", len(args))
	}
	if opts.RequestID != "" {
		args = append(args, opts.RequestID)
		fmt.Fprintf(&b, "\n  AND a.request_id = $%d", len(args))
	}
	if len(metaJSON) > 0 {
		args = append(args, string(metaJSON))
		fmt.Fprintf(&b, "\n  AND a.metadata @> $%d::jsonb", len(args))
	}

	args = append(args, opts.Limit)
	fmt.Fprintf(&b, "\nORDER BY a.created_at DESC, a.id DESC\nLIMIT $%d", len(args))
	return b.String(), args
}

func queryAuditLogs(ctx context.Context, q queryContexter, query string, args ...any) ([]audit.Event, error) {
	events, err := pgdb.QueryAll(ctx, q, scanAuditEvent, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list audit logs: %w", err)
	}
	if events == nil {
		events = []audit.Event{}
	}
	return events, nil
}

func scanAuditEvent(scanner rowScanner) (audit.Event, error) {
	var (
		ev          audit.Event
		actorKind   string
		actorID     sql.NullInt64
		action      string
		targetType  string
		rawMetadata []byte
	)
	if err := scanner.Scan(
		&ev.ID, &ev.TenantID, &actorKind, &actorID,
		&ev.ActorEmail, &ev.ActorName,
		&action, &targetType, &ev.TargetID, &ev.RequestID, &rawMetadata, &ev.CreatedAt,
	); err != nil {
		return audit.Event{}, err
	}
	ev.ActorKind = audit.ActorKind(actorKind)
	if actorID.Valid {
		v := actorID.Int64
		ev.ActorID = &v
	}
	ev.Action = audit.Action(action)
	ev.TargetType = audit.TargetType(targetType)
	if len(rawMetadata) == 0 {
		ev.Metadata = json.RawMessage("{}")
	} else {
		ev.Metadata = json.RawMessage(rawMetadata)
	}
	ev.CreatedAt = ev.CreatedAt.UTC()
	return ev, nil
}
