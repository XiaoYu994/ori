package linkpg

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"ori/internal/audit"
	"ori/internal/link"
	"ori/internal/platform/pgdb"
)

const (
	peekActiveBulkLinkDomainIDsSQL = `SELECT DISTINCT l.domain_id
FROM links l
WHERE l.tenant_id = $1
  AND l.code = ANY($2::text[])
  AND l.domain_id IS NOT NULL
  AND l.deleted_at IS NULL
ORDER BY l.domain_id ASC`

	peekTrashedBulkLinkDomainIDsSQL = `SELECT DISTINCT l.domain_id
FROM links l
WHERE l.tenant_id = $1
  AND l.code = ANY($2::text[])
  AND l.domain_id IS NOT NULL
  AND (l.deleted_at IS NOT NULL OR l.banned_at IS NOT NULL)
ORDER BY l.domain_id ASC`

	lockTenantDomainsForShareSQL = `SELECT id, host, status, (deleted_at IS NOT NULL)
FROM domains
WHERE tenant_id = $1
  AND id = ANY($2::bigint[])
ORDER BY id ASC
FOR SHARE`

	lockLinksByCodesForBulkBaseSQL = `SELECT ` + aliasedLinkColumns + `
FROM links l` + domainJoin + `
WHERE l.tenant_id = $1 AND l.code = ANY($2::text[])`

	loadExistingLinkTagIDsSQL = `SELECT link_id, tag_id
FROM link_tags
WHERE tenant_id = $1 AND link_id = ANY($2::bigint[])
ORDER BY link_id ASC, tag_id ASC`

	bulkToggleDisabledSQL = `WITH upd AS (
    UPDATE links
    SET disabled_at = CASE WHEN $1 THEN COALESCE(disabled_at, now()) ELSE NULL END,
        version = version + 1,
        updated_at = now()
    WHERE id = $2 AND deleted_at IS NULL AND banned_at IS NULL
    RETURNING ` + linkColumns + `, updated_at
)
SELECT ` + aliasedLinkColumns + `, l.updated_at
FROM upd l` + domainJoin

	bulkBumpLinkVersionSQL = `WITH upd AS (
    UPDATE links
    SET version = version + 1,
        updated_at = now()
    WHERE id = $1 AND deleted_at IS NULL AND banned_at IS NULL
    RETURNING ` + linkColumns + `, updated_at
)
SELECT ` + aliasedLinkColumns + `, l.updated_at
FROM upd l` + domainJoin

	bulkRestoreLinkSQL = `WITH upd AS (
    UPDATE links
    SET deleted_at = NULL,
        version = version + 1,
        updated_at = now()
    WHERE id = $1 AND deleted_at IS NOT NULL AND banned_at IS NULL
    RETURNING ` + linkColumns + `, updated_at
)
SELECT ` + aliasedLinkColumns + `, l.updated_at
FROM upd l` + domainJoin

	deleteSpecificLinkTagsSQL = `DELETE FROM link_tags
WHERE tenant_id = $1 AND link_id = $2 AND tag_id = ANY($3::bigint[])`
)

/*
BulkAction 在单个租户 RLS 事务内按 id ASC 全局锁序对最多 100 条短链执行批量状态切换、回收站清理或标签调整：
  - tag_ids 不合法或存在越权标签时整笔事务回滚并返回 link.ErrInvalidTagIDs；
  - 支持可选 req.DomainID 作用域过滤；未传 domain_id 且跨域名同名时将对应短码记入 Failed（link.ErrAmbiguousCode）；
  - 单条短链遇不存在、已封禁、状态不匹配或合并标签超限时记入 Failed 并继续处理其余合规短链，返回部分成功结果。
*/
func (s *Store) BulkAction(ctx context.Context, tenantID int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return nil, fmt.Errorf("bulk link action: %w", err)
	}
	codes, normTagIDs, err := link.NormalizeBulkRequest(req)
	if err != nil {
		return nil, err
	}
	if tenantID <= 0 || (req.DomainID != nil && *req.DomainID < 0) {
		res := &link.BulkActionResult{
			Action:    req.Action,
			Requested: len(codes),
			Failed:    make([]link.BulkActionFailure, 0, len(codes)),
		}
		for _, c := range codes {
			res.Failed = append(res.Failed, link.BulkActionFailure{Code: c, Err: link.ErrNotFound})
		}
		return res, nil
	}

	res := &link.BulkActionResult{
		Action:    req.Action,
		Requested: len(codes),
	}

	err = s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		trashed := isTrashedBulkAction(req.Action)
		// 严格按 domains (id ASC) FOR SHARE -> links (id ASC) FOR UPDATE 锁序加锁，与 Create / DeleteDomain 对齐防 AB-BA 死锁。
		lockedDomains, domErr := lockDomainsForBulkTx(ctx, tx, tenantID, codes, req.DomainID, trashed)
		if domErr != nil {
			return domErr
		}
		lockedByCode, ambiguousCodes, lockedIDs, lockErr := lockLinksForBulkTx(ctx, tx, tenantID, codes, req.DomainID, trashed)
		if lockErr != nil {
			return lockErr
		}

		var existingTagSets map[int64]map[int64]struct{}
		if req.Action.NeedsTags() {
			lockedTags, tagErr := scanLockedTagSummariesTx(ctx, tx, tenantID, normTagIDs)
			if tagErr != nil {
				return fmt.Errorf("bulk link action: %w", tagErr)
			}
			if len(lockedTags) != len(normTagIDs) {
				return link.ErrInvalidTagIDs
			}
			if len(lockedIDs) > 0 {
				var loadErr error
				existingTagSets, loadErr = loadExistingLinkTagSetsTx(ctx, tx, tenantID, lockedIDs)
				if loadErr != nil {
					return loadErr
				}
			}
		}

		var purgedLinkIDs []int64
		for _, code := range codes {
			if _, isAmbiguous := ambiguousCodes[code]; isAmbiguous {
				res.Failed = append(res.Failed, link.BulkActionFailure{Code: code, Err: link.ErrAmbiguousCode})
				continue
			}
			cur, ok := lockedByCode[code]
			if !ok {
				res.Failed = append(res.Failed, link.BulkActionFailure{Code: code, Err: link.ErrNotFound})
				continue
			}
			if cur.Ban != nil {
				res.Failed = append(res.Failed, link.BulkActionFailure{Code: code, Err: link.ErrBanned})
				continue
			}
			if isTrashedBulkAction(req.Action) {
				if cur.DeletedAt == nil {
					res.Failed = append(res.Failed, link.BulkActionFailure{Code: code, Err: link.ErrNotFound})
					continue
				}
			} else if cur.DeletedAt != nil {
				res.Failed = append(res.Failed, link.BulkActionFailure{Code: code, Err: link.ErrNotFound})
				continue
			}
			auditHost := cur.DomainHost
			if cur.DomainID != nil {
				domState, locked := lockedDomains[*cur.DomainID]
				if req.Action == link.BulkActionRestore || req.Action == link.BulkActionEnable {
					if !locked {
						res.Failed = append(res.Failed, link.BulkActionFailure{Code: code, Err: link.ErrDomainNotFound})
						continue
					}
					if domErr := domState.verifyActive(); domErr != nil {
						res.Failed = append(res.Failed, link.BulkActionFailure{Code: code, Err: domErr})
						continue
					}
				}
				if locked {
					// 保留未删域名主机供审计记录使用，同时仅对 verified 域名保留 cur.DomainHost 供缓存定位。
					if !domState.deleted && domState.host != "" {
						auditHost = domState.host
					} else {
						auditHost = ""
					}
					if host, ok := domState.cacheHost(); ok {
						cur.DomainHost = host
					} else {
						cur.DomainHost = ""
					}
				} else {
					auditHost = ""
					cur.DomainHost = ""
				}
			}

			updated, itemFailErr, execErr := s.applyBulkItemTx(ctx, tx, tenantID, req.Action, cur, auditHost, normTagIDs, existingTagSets[cur.ID])
			if execErr != nil {
				return execErr
			}
			if itemFailErr != nil {
				res.Failed = append(res.Failed, link.BulkActionFailure{Code: code, Err: itemFailErr})
				continue
			}
			if req.Action == link.BulkActionPermanentDelete {
				purgedLinkIDs = append(purgedLinkIDs, cur.ID)
			}
			res.Succeeded = append(res.Succeeded, updated)
		}
		if len(purgedLinkIDs) > 0 {
			if _, err := tx.ExecContext(ctx, deleteLinkTagsByTenantLinksSQL, tenantID, purgedLinkIDs); err != nil {
				return fmt.Errorf("bulk link action (permanent_delete): delete link_tags: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func isTrashedBulkAction(action link.BulkAction) bool {
	return action == link.BulkActionRestore || action == link.BulkActionPermanentDelete
}

func scanInt64Column(scanner rowScanner) (int64, error) {
	var v int64
	if err := scanner.Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

func lockDomainsForBulkTx(ctx context.Context, tx *sql.Tx, tenantID int64, codes []string, domainID *int64, trashed bool) (map[int64]lockedDomainState, error) {
	var domainIDs []int64
	switch {
	case domainID != nil && *domainID == 0:
		return nil, nil
	case domainID != nil && *domainID > 0:
		domainIDs = []int64{*domainID}
	default:
		peekSQL := peekActiveBulkLinkDomainIDsSQL
		if trashed {
			peekSQL = peekTrashedBulkLinkDomainIDsSQL
		}
		ids, err := pgdb.QueryAll(ctx, tx, scanInt64Column, peekSQL, tenantID, codes)
		if err != nil {
			return nil, fmt.Errorf("bulk link action: peek domains: %w", err)
		}
		domainIDs = ids
	}
	if len(domainIDs) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, lockTenantDomainsForShareSQL, tenantID, domainIDs)
	if err != nil {
		return nil, fmt.Errorf("bulk link action: lock domains: %w", err)
	}
	defer func() { _ = rows.Close() }()

	locked := make(map[int64]lockedDomainState, len(domainIDs))
	for rows.Next() {
		var (
			id      int64
			host    string
			status  string
			deleted bool
		)
		if scanErr := rows.Scan(&id, &host, &status, &deleted); scanErr != nil {
			return nil, fmt.Errorf("bulk link action: scan locked domain: %w", scanErr)
		}
		locked[id] = lockedDomainState{
			found:   true,
			deleted: deleted,
			host:    host,
			status:  link.DomainStatus(status),
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("bulk link action: iterate locked domains: %w", err)
	}
	return locked, nil
}

func buildLockLinksForBulkQuery(tenantID int64, codes []string, domainID *int64, trashed bool) (string, []any, error) {
	var b strings.Builder
	b.WriteString(lockLinksByCodesForBulkBaseSQL)
	if trashed {
		b.WriteString(" AND (l.deleted_at IS NOT NULL OR l.banned_at IS NOT NULL)")
	} else {
		b.WriteString(" AND l.deleted_at IS NULL")
	}
	args := []any{tenantID, codes}
	if err := appendDomainIDFilter(&b, &args, domainID); err != nil {
		return "", nil, fmt.Errorf("bulk link action: %w", err)
	}
	b.WriteString("\nORDER BY l.id ASC\nFOR UPDATE OF l")
	return b.String(), args, nil
}

func lockLinksForBulkTx(ctx context.Context, tx *sql.Tx, tenantID int64, codes []string, domainID *int64, trashed bool) (map[string]link.Link, map[string]struct{}, []int64, error) {
	query, args, err := buildLockLinksForBulkQuery(tenantID, codes, domainID, trashed)
	if err != nil {
		return nil, nil, nil, err
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bulk link action: lock links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	primaryByCode := make(map[string]link.Link, len(codes))
	var primaryAmbiguous map[string]struct{}
	var bannedFallback map[string]link.Link
	var bannedAmbiguous map[string]struct{}

	recordMatch := func(target map[string]link.Link, amb *map[string]struct{}, item link.Link) {
		if domainID == nil {
			if _, dup := (*amb)[item.Code]; dup {
				return
			}
			if _, exists := target[item.Code]; exists {
				if *amb == nil {
					*amb = make(map[string]struct{})
				}
				(*amb)[item.Code] = struct{}{}
				delete(target, item.Code)
				return
			}
		}
		target[item.Code] = item
	}

	for rows.Next() {
		l, scanErr := scanLink(rows)
		if scanErr != nil {
			return nil, nil, nil, fmt.Errorf("bulk link action: scan link: %w", scanErr)
		}
		if trashed && l.DeletedAt == nil {
			if bannedFallback == nil {
				bannedFallback = make(map[string]link.Link)
			}
			recordMatch(bannedFallback, &bannedAmbiguous, *l)
			continue
		}
		recordMatch(primaryByCode, &primaryAmbiguous, *l)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("bulk link action: iterate locked links: %w", err)
	}

	byCode := primaryByCode
	ambiguous := primaryAmbiguous
	if trashed {
		for code, l := range bannedFallback {
			if _, hasTrashed := byCode[code]; hasTrashed {
				continue
			}
			if _, isAmb := ambiguous[code]; isAmb {
				continue
			}
			byCode[code] = l
		}
		for code := range bannedAmbiguous {
			if _, hasTrashed := byCode[code]; hasTrashed {
				continue
			}
			if ambiguous == nil {
				ambiguous = make(map[string]struct{})
			}
			ambiguous[code] = struct{}{}
		}
	}

	ids := make([]int64, 0, len(byCode))
	for _, code := range codes {
		if l, ok := byCode[code]; ok {
			ids = append(ids, l.ID)
		}
	}
	return byCode, ambiguous, ids, nil
}

func loadExistingLinkTagSetsTx(ctx context.Context, tx *sql.Tx, tenantID int64, linkIDs []int64) (map[int64]map[int64]struct{}, error) {
	rows, err := tx.QueryContext(ctx, loadExistingLinkTagIDsSQL, tenantID, linkIDs)
	if err != nil {
		return nil, fmt.Errorf("bulk link action: load link tags: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64]map[int64]struct{}, len(linkIDs))
	for rows.Next() {
		var linkID, tagID int64
		if err := rows.Scan(&linkID, &tagID); err != nil {
			return nil, fmt.Errorf("bulk link action: scan link tag: %w", err)
		}
		set := out[linkID]
		if set == nil {
			set = make(map[int64]struct{})
			out[linkID] = set
		}
		set[tagID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("bulk link action: iterate link tags: %w", err)
	}
	return out, nil
}

func scanBulkUpdatedLink(scanner rowScanner) (*link.Link, time.Time, error) {
	var updatedAt time.Time
	l, err := scanLink(scanner, &updatedAt)
	if err != nil {
		return nil, time.Time{}, err
	}
	return l, updatedAt.UTC(), nil
}

func (s *Store) applyBulkItemTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	action link.BulkAction,
	cur link.Link,
	auditHost string,
	normTagIDs []int64,
	existingTags map[int64]struct{},
) (updated link.Link, itemErr error, txErr error) {
	switch action {
	case link.BulkActionEnable, link.BulkActionDisable:
		disable := action == link.BulkActionDisable
		rowLink, updatedAt, err := scanBulkUpdatedLink(tx.QueryRowContext(ctx, bulkToggleDisabledSQL, disable, cur.ID))
		if err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (%s %s): %w", action, cur.Code, err)
		}
		// 仅保留已通过 domState.cacheHost() 鉴权的已验证主机名，防止 failed 域名的 BulkActionDisable 污染他租户接管后的缓存。
		if cur.DomainID != nil {
			rowLink.DomainHost = cur.DomainHost
		}
		auditMeta := map[string]any{
			"link_id":  rowLink.ID,
			"fields":   []string{"disabled"},
			"disabled": disable,
			"version":  rowLink.Version,
			"bulk":     true,
		}
		if rowLink.DomainID != nil {
			auditMeta["domain_id"] = *rowLink.DomainID
			if auditHost != "" {
				auditMeta["host"] = auditHost
			}
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionLinkUpdate, audit.TargetLink, cur.Code, auditMeta); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (%s %s): %w", action, cur.Code, err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.UpdatedEvent{
			Link:          *rowLink,
			URLChanged:    false,
			ChangedFields: []string{"disabled"},
			UpdatedAt:     updatedAt,
		}); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (%s %s): %w", action, cur.Code, err)
		}
		return *rowLink, nil, nil

	case link.BulkActionDelete:
		var deletedAt time.Time
		if err := tx.QueryRowContext(ctx, softDeleteLinkRowSQL, cur.ID).Scan(&deletedAt); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (delete %s): %w", cur.Code, err)
		}
		deletedAt = deletedAt.UTC()
		auditMeta := map[string]any{
			"link_id": cur.ID,
			"url":     cur.URL,
			"soft":    true,
			"bulk":    true,
		}
		if cur.DomainID != nil {
			auditMeta["domain_id"] = *cur.DomainID
			if auditHost != "" {
				auditMeta["host"] = auditHost
			}
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionLinkDelete, audit.TargetLink, cur.Code, auditMeta); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (delete %s): %w", cur.Code, err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.DeletedEvent{
			TenantID:   tenantID,
			LinkID:     cur.ID,
			DomainID:   cur.DomainID,
			DomainHost: cur.DomainHost,
			Code:       cur.Code,
			URL:        cur.URL,
			DeletedAt:  deletedAt,
		}); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (delete %s): %w", cur.Code, err)
		}
		cur.DeletedAt = &deletedAt
		return cur, nil, nil

	case link.BulkActionRestore:
		rowLink, updatedAt, err := scanBulkUpdatedLink(tx.QueryRowContext(ctx, bulkRestoreLinkSQL, cur.ID))
		if err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (restore %s): %w", cur.Code, err)
		}
		auditMeta := map[string]any{
			"link_id": rowLink.ID,
			"url":     rowLink.URL,
			"version": rowLink.Version,
			"bulk":    true,
		}
		if rowLink.DomainID != nil {
			auditMeta["domain_id"] = *rowLink.DomainID
			if rowLink.DomainHost != "" {
				auditMeta["host"] = rowLink.DomainHost
			}
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionLinkRestore, audit.TargetLink, cur.Code, auditMeta); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (restore %s): %w", cur.Code, err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.RestoredEvent{
			Link:       *rowLink,
			RestoredAt: updatedAt,
		}); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (restore %s): %w", cur.Code, err)
		}
		return *rowLink, nil, nil

	case link.BulkActionPermanentDelete:
		var purgedAt time.Time
		if err := tx.QueryRowContext(ctx, permanentDeleteLinkRowSQL, cur.ID).Scan(&purgedAt); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (permanent_delete %s): %w", cur.Code, err)
		}
		purgedAt = purgedAt.UTC()
		auditMeta := map[string]any{
			"link_id": cur.ID,
			"url":     cur.URL,
			"trigger": "manual",
			"bulk":    true,
		}
		if cur.DomainID != nil {
			auditMeta["domain_id"] = *cur.DomainID
			if auditHost != "" {
				auditMeta["host"] = auditHost
			}
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionLinkPurge, audit.TargetLink, cur.Code, auditMeta); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (permanent_delete %s): %w", cur.Code, err)
		}
		if err := s.dispatchTxHooks(ctx, tx, link.PurgedEvent{
			TenantID:   tenantID,
			LinkID:     cur.ID,
			DomainID:   cur.DomainID,
			DomainHost: cur.DomainHost,
			Code:       cur.Code,
			URL:        cur.URL,
			PurgedAt:   purgedAt,
		}); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (permanent_delete %s): %w", cur.Code, err)
		}
		return cur, nil, nil

	case link.BulkActionAddTags:
		merged := make(map[int64]struct{}, len(existingTags)+len(normTagIDs))
		for id := range existingTags {
			merged[id] = struct{}{}
		}
		for _, id := range normTagIDs {
			merged[id] = struct{}{}
		}
		if len(merged) > link.MaxTagsPerLink {
			return link.Link{}, &link.ValidationError{
				Field:  "tag_ids",
				Reason: fmt.Sprintf("cannot exceed %d items", link.MaxTagsPerLink),
			}, nil
		}
		if _, err := tx.ExecContext(ctx, insertLinkTagsBatchSQL, tenantID, cur.ID, normTagIDs); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (add_tags %s): %w", cur.Code, err)
		}
		return s.finishBulkTagUpdateTx(ctx, tx, tenantID, action, cur, sortedSetKeys(merged))

	case link.BulkActionRemoveTags:
		remaining := make(map[int64]struct{}, len(existingTags))
		for id := range existingTags {
			remaining[id] = struct{}{}
		}
		for _, id := range normTagIDs {
			delete(remaining, id)
		}
		if _, err := tx.ExecContext(ctx, deleteSpecificLinkTagsSQL, tenantID, cur.ID, normTagIDs); err != nil {
			return link.Link{}, nil, fmt.Errorf("bulk link action (remove_tags %s): %w", cur.Code, err)
		}
		return s.finishBulkTagUpdateTx(ctx, tx, tenantID, action, cur, sortedSetKeys(remaining))

	default:
		return link.Link{}, nil, fmt.Errorf("bulk link action: unsupported action %q", action)
	}
}

func (s *Store) finishBulkTagUpdateTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	action link.BulkAction,
	cur link.Link,
	finalTagIDs []int64,
) (link.Link, error, error) {
	rowLink, updatedAt, err := scanBulkUpdatedLink(tx.QueryRowContext(ctx, bulkBumpLinkVersionSQL, cur.ID))
	if err != nil {
		return link.Link{}, nil, fmt.Errorf("bulk link action (%s %s): %w", action, cur.Code, err)
	}
	rowLink.TagIDs = finalTagIDs
	auditMeta := map[string]any{
		"link_id": rowLink.ID,
		"fields":  []string{"tags"},
		"tag_ids": finalTagIDs,
		"version": rowLink.Version,
		"bulk":    true,
	}
	if rowLink.DomainID != nil {
		auditMeta["domain_id"] = *rowLink.DomainID
		auditMeta["host"] = rowLink.DomainHost
	}
	if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionLinkUpdate, audit.TargetLink, cur.Code, auditMeta); err != nil {
		return link.Link{}, nil, fmt.Errorf("bulk link action (%s %s): %w", action, cur.Code, err)
	}
	if err := s.dispatchTxHooks(ctx, tx, link.UpdatedEvent{
		Link:          *rowLink,
		URLChanged:    false,
		ChangedFields: []string{"tags"},
		UpdatedAt:     updatedAt,
	}); err != nil {
		return link.Link{}, nil, fmt.Errorf("bulk link action (%s %s): %w", action, cur.Code, err)
	}
	return *rowLink, nil, nil
}

func sortedSetKeys(set map[int64]struct{}) []int64 {
	if len(set) == 0 {
		return []int64{}
	}
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}
