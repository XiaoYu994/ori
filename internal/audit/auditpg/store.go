// Package auditpg 提供审计日志检索与 audit_logs 按月分区治理的 PostgreSQL 实现。
package auditpg

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"ori/internal/audit"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
)

const (
	// searchCandidateLimit 限制安全探针单次返回的最大候选主键数；超过说明命中过宽，自动回退外层既有排序索引。
	searchCandidateLimit = 1000

	auditLogColumns = `a.id, a.tenant_id, a.actor_kind, a.actor_id,
       COALESCE(u.email, ''), COALESCE(NULLIF(u.name, ''), NULLIF(ak.name, ''), ''),
       a.action, a.target_type, a.target_id, a.request_id, a.metadata, a.created_at`

	probeSearchAuditLogIDsSQL = `SELECT id, created_at FROM ori_search_audit_log_ids($1, $2, $3::jsonb, $4)`
)

var auditPartitionSpecs = []pgtx.PartitionSpec{
	pgtx.NewPartitionSpec("audit_logs", pgtx.PartitionKeyTimestamptz),
}

// Store 实现审计日志查询与 audit_logs 月分区维护。
type Store struct {
	db *sql.DB
}

// NewStore 构造审计日志 PostgreSQL 仓储。
func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

// EnsureAuditPartitions 为审计日志分区表 audit_logs 预创建从当月起到未来 monthsAhead 个月的月分区。
func (s *Store) EnsureAuditPartitions(ctx context.Context, now time.Time, monthsAhead int) (int, error) {
	return pgtx.EnsureMonthlyPartitions(ctx, s.db, auditPartitionSpecs, now, monthsAhead)
}

// DropExpiredAuditPartitions 按天数保留期整月 DROP TABLE 过期审计分区（audit_logs）。
func (s *Store) DropExpiredAuditPartitions(ctx context.Context, now time.Time, retentionDays int) (int64, error) {
	return pgtx.DropExpiredMonthlyPartitions(ctx, s.db, auditPartitionSpecs, now, retentionDays)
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
	if err := pgtx.WithTenantReadTx(ctx, s.db, opts.TenantID, func(tx *sql.Tx) error {
		var (
			candidateIDs   []int64
			candidateTimes []time.Time
			useCandidates  bool
		)
		if len(metaJSON) > 0 && !opts.SkipSearchProbe {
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
	if opts.ActorKind != "" && !opts.ActorKind.Valid() {
		return nil, nil, fmt.Errorf("list audit logs: invalid actor_kind %q", opts.ActorKind)
	}
	if opts.ActorID != nil {
		if opts.ActorKind != audit.ActorUser && opts.ActorKind != audit.ActorAPIKey {
			return nil, nil, fmt.Errorf("list audit logs: actor_id requires actor_kind user or api_key")
		}
		if *opts.ActorID <= 0 {
			return nil, nil, fmt.Errorf("list audit logs: actor_id must be positive")
		}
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
	b.WriteString("\nLEFT JOIN users u ON a.actor_kind = 'user' AND u.id = a.actor_id\nLEFT JOIN api_keys ak ON a.actor_kind = 'api_key' AND ak.id = a.actor_id\nWHERE a.tenant_id = $1")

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
	if opts.ActorKind != "" {
		args = append(args, string(opts.ActorKind))
		fmt.Fprintf(&b, "\n  AND a.actor_kind = $%d", len(args))
	}
	if opts.ActorID != nil {
		args = append(args, *opts.ActorID)
		fmt.Fprintf(&b, "\n  AND a.actor_id = $%d", len(args))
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
		// 显式携带部分索引谓词 a.request_id <> ''，确保 PostgreSQL 在复用 generic prepared plan 时仍命中 idx_audit_logs_tenant_request_id。
		args = append(args, opts.RequestID)
		fmt.Fprintf(&b, "\n  AND a.request_id <> '' AND a.request_id = $%d", len(args))
	}
	if len(metaJSON) > 0 {
		args = append(args, string(metaJSON))
		fmt.Fprintf(&b, "\n  AND a.metadata @> $%d::jsonb", len(args))
	}

	args = append(args, opts.Limit)
	fmt.Fprintf(&b, "\nORDER BY a.created_at DESC, a.id DESC\nLIMIT $%d", len(args))
	return b.String(), args
}

func queryAuditLogs(ctx context.Context, q pgdb.Querier, query string, args ...any) ([]audit.Event, error) {
	events, err := pgdb.QueryAll(ctx, q, scanAuditEvent, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list audit logs: %w", err)
	}
	if events == nil {
		events = []audit.Event{}
	}
	return events, nil
}

func scanAuditEvent(scanner pgdb.RowScanner) (audit.Event, error) {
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
