package linkpg

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"ori/internal/audit"
	"ori/internal/link"
	"ori/internal/platform/pgdb"
	"ori/internal/tenant"
)

const (
	// ListTags 按大小写不敏感名称升序返回租户标签，仅统计未移入回收站（deleted_at IS NULL）的短链关联数。
	listTagsSQL = `SELECT t.id, t.tenant_id, t.name, t.color,
       COALESCE(COUNT(l.id), 0) AS link_count,
       t.created_at, t.updated_at
FROM tags t
LEFT JOIN link_tags lt ON lt.tenant_id = t.tenant_id AND lt.tag_id = t.id
LEFT JOIN links l ON l.id = lt.link_id AND l.tenant_id = lt.tenant_id AND l.deleted_at IS NULL
WHERE t.tenant_id = $1
GROUP BY t.id
ORDER BY lower(t.name) ASC, t.id ASC`

	lockTenantForTagCreateSQL = `SELECT id FROM tenants WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`
	countTagsByTenantSQL      = `SELECT count(*) FROM tags WHERE tenant_id = $1`

	insertTagSQL = `INSERT INTO tags (tenant_id, name, color)
VALUES ($1, $2, $3)
RETURNING id, tenant_id, name, color, 0::bigint, created_at, updated_at`

	lockTagForUpdateSQL = `SELECT id, name, color
FROM tags
WHERE id = $1 AND tenant_id = $2
FOR UPDATE`

	updateTagSQL = `UPDATE tags
SET name = COALESCE($1::text, name),
    color = COALESCE($2::text, color),
    updated_at = now()
WHERE id = $3 AND tenant_id = $4
RETURNING id, tenant_id, name, color, created_at, updated_at`

	countActiveLinksForTagSQL = `SELECT count(*)
FROM link_tags lt
JOIN links l ON l.id = lt.link_id AND l.tenant_id = lt.tenant_id AND l.deleted_at IS NULL
WHERE lt.tenant_id = $1 AND lt.tag_id = $2`

	// 所有 link_tags 删除路径统一经由 ORDER BY link_id ASC, tag_id ASC FOR UPDATE 锁定后再删，
	// 彻底消除 DeleteTag（原本逆序扫描二级索引）与 BulkAction(permanent_delete)/CleanupTrashedLinks 的 AB-BA 死锁。
	deleteLinkTagsByTagSQL = `WITH locked AS (
    SELECT link_id, tag_id
    FROM link_tags
    WHERE tenant_id = $1 AND tag_id = $2
    ORDER BY link_id ASC, tag_id ASC
    FOR UPDATE
)
DELETE FROM link_tags lt
USING locked
WHERE lt.tenant_id = $1 AND lt.link_id = locked.link_id AND lt.tag_id = locked.tag_id`

	deleteLinkTagsByLinkSQL = `WITH locked AS (
    SELECT link_id, tag_id
    FROM link_tags
    WHERE tenant_id = $1 AND link_id = $2
    ORDER BY link_id ASC, tag_id ASC
    FOR UPDATE
)
DELETE FROM link_tags lt
USING locked
WHERE lt.tenant_id = $1 AND lt.link_id = locked.link_id AND lt.tag_id = locked.tag_id`

	deleteLinkTagsByTenantLinksSQL = `WITH locked AS (
    SELECT link_id, tag_id
    FROM link_tags
    WHERE tenant_id = $1 AND link_id = ANY($2::bigint[])
    ORDER BY link_id ASC, tag_id ASC
    FOR UPDATE
)
DELETE FROM link_tags lt
USING locked
WHERE lt.tenant_id = $1 AND lt.link_id = locked.link_id AND lt.tag_id = locked.tag_id`

	deleteTagSQL = `DELETE FROM tags WHERE id = $1 AND tenant_id = $2`

	/*
		lockTagsForLinkSyncSQL 对已按升序归一化的 tag_id 集合加 FOR SHARE 行锁：
		阻止并发 DeleteTag 删除正在被绑定的标签（无外键下的引用一致性保护），同时全局升序锁序避免死锁。
	*/
	lockTagsForLinkSyncSQL = `SELECT id, name, color
FROM tags
WHERE tenant_id = $1 AND id = ANY($2::bigint[])
ORDER BY id ASC
FOR SHARE`

	insertLinkTagsBatchSQL = `INSERT INTO link_tags (tenant_id, link_id, tag_id)
SELECT $1, $2, tid
FROM unnest($3::bigint[]) AS tid
ON CONFLICT DO NOTHING`

	loadLinkTagsBatchSQL = `SELECT lt.link_id, t.id, t.name, t.color
FROM link_tags lt
JOIN tags t ON t.id = lt.tag_id AND t.tenant_id = lt.tenant_id
WHERE lt.tenant_id = $1 AND lt.link_id = ANY($2::bigint[])
ORDER BY lt.link_id ASC, lower(t.name) ASC, t.id ASC`

	// cleanupTrashedLinks 在表属主跨租户后台事务里分批删除过期链接，同批按统一主键升序锁序清理 link_tags。
	deleteLinkTagsByLinkIDsSQL = `WITH locked AS (
    SELECT link_id, tag_id
    FROM link_tags
    WHERE link_id = ANY($1::bigint[])
    ORDER BY link_id ASC, tag_id ASC
    FOR UPDATE
)
DELETE FROM link_tags lt
USING locked
WHERE lt.link_id = locked.link_id AND lt.tag_id = locked.tag_id`
)

func nullableTagColorParam(p *link.TagColor) any {
	if p == nil {
		return nil
	}
	return string(*p)
}

func scanTag(scanner rowScanner) (link.Tag, error) {
	var (
		got   link.Tag
		color string
	)
	if err := scanner.Scan(
		&got.ID, &got.TenantID, &got.Name, &color, &got.LinkCount, &got.CreatedAt, &got.UpdatedAt,
	); err != nil {
		return link.Tag{}, err
	}
	got.Color = link.TagColor(color)
	got.CreatedAt = got.CreatedAt.UTC()
	got.UpdatedAt = got.UpdatedAt.UTC()
	return got, nil
}

// ListTags 按名称大小写不敏感升序返回当前租户的全部标签及其非回收站短链关联计数。
func (s *Store) ListTags(ctx context.Context, tenantID int64) ([]link.Tag, error) {
	if tenantID <= 0 {
		return []link.Tag{}, nil
	}
	var out []link.Tag
	err := s.withTenantReadTx(ctx, tenantID, func(tx *sql.Tx) error {
		items, qErr := pgdb.QueryAll(ctx, tx, scanTag, listTagsSQL, tenantID)
		if qErr != nil {
			return fmt.Errorf("list tags: %w", qErr)
		}
		if items == nil {
			items = []link.Tag{}
		}
		out = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

/*
CreateTag 在租户事务内先锁 tenants 父行校验租户标签上限，再创建标签并写必选审计日志。
同租户下大小写不敏感重名返回 link.ErrTagConflict；超过上限返回 link.ErrTagLimitExceeded。
*/
func (s *Store) CreateTag(ctx context.Context, tenantID int64, rawName string, rawColor link.TagColor) (*link.Tag, error) {
	name, err := link.ValidateTagName(rawName)
	if err != nil {
		return nil, err
	}
	color, err := link.ValidateTagColor(string(rawColor))
	if err != nil {
		return nil, err
	}
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return nil, fmt.Errorf("create tag: %w", err)
	}
	if tenantID <= 0 {
		return nil, tenant.ErrNotFound
	}

	var created link.Tag
	err = s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		var dummyID int64
		if err := tx.QueryRowContext(ctx, lockTenantForTagCreateSQL, tenantID).Scan(&dummyID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return tenant.ErrNotFound
			}
			return fmt.Errorf("create tag: lock tenant: %w", err)
		}

		var count int
		if err := tx.QueryRowContext(ctx, countTagsByTenantSQL, tenantID).Scan(&count); err != nil {
			return fmt.Errorf("create tag: count tags: %w", err)
		}
		if count >= tenant.DefaultEntitlements().MaxTags {
			return link.ErrTagLimitExceeded
		}

		got, err := scanTag(tx.QueryRowContext(ctx, insertTagSQL, tenantID, name, string(color)))
		if err != nil {
			if isUniqueConstraintViolation(err, "uq_tags_tenant_lower_name") {
				return link.ErrTagConflict
			}
			return fmt.Errorf("create tag: %w", err)
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionTagCreate, audit.TargetTag, strconv.FormatInt(got.ID, 10), map[string]any{
			"tag_id": got.ID,
			"name":   got.Name,
			"color":  string(got.Color),
		}); err != nil {
			return fmt.Errorf("create tag: %w", err)
		}
		created = got
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// UpdateTag 更新指定租户标签的名称与/或配色；重名返回 link.ErrTagConflict，不存在或跨租户返回 link.ErrTagNotFound。
func (s *Store) UpdateTag(ctx context.Context, tenantID, tagID int64, u link.TagUpdate) (*link.Tag, error) {
	if u.Empty() {
		return nil, fmt.Errorf("update tag: no fields to update")
	}
	if u.Name != nil {
		validName, err := link.ValidateTagName(*u.Name)
		if err != nil {
			return nil, err
		}
		u.Name = &validName
	}
	if u.Color != nil {
		validColor, err := link.ValidateTagColor(string(*u.Color))
		if err != nil {
			return nil, err
		}
		u.Color = &validColor
	}
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return nil, fmt.Errorf("update tag: %w", err)
	}
	if tenantID <= 0 || tagID <= 0 {
		return nil, link.ErrTagNotFound
	}

	var updated link.Tag
	err := s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		var id int64
		var oldName, oldClr string
		if err := tx.QueryRowContext(ctx, lockTagForUpdateSQL, tagID, tenantID).
			Scan(&id, &oldName, &oldClr); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return link.ErrTagNotFound
			}
			return fmt.Errorf("update tag: lock: %w", err)
		}

		var colorStr string
		if err := tx.QueryRowContext(ctx, updateTagSQL,
			nullableTextParam(u.Name), nullableTagColorParam(u.Color), tagID, tenantID,
		).Scan(&updated.ID, &updated.TenantID, &updated.Name, &colorStr, &updated.CreatedAt, &updated.UpdatedAt); err != nil {
			if isUniqueConstraintViolation(err, "uq_tags_tenant_lower_name") {
				return link.ErrTagConflict
			}
			return fmt.Errorf("update tag: %w", err)
		}
		updated.Color = link.TagColor(colorStr)
		updated.CreatedAt = updated.CreatedAt.UTC()
		updated.UpdatedAt = updated.UpdatedAt.UTC()

		if err := tx.QueryRowContext(ctx, countActiveLinksForTagSQL, tenantID, tagID).Scan(&updated.LinkCount); err != nil {
			return fmt.Errorf("update tag: count links: %w", err)
		}

		fields := make([]string, 0, 2)
		meta := map[string]any{"tag_id": updated.ID}
		if u.Name != nil {
			fields = append(fields, "name")
			meta["name"] = updated.Name
		}
		if u.Color != nil {
			fields = append(fields, "color")
			meta["color"] = string(updated.Color)
		}
		meta["fields"] = fields
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionTagUpdate, audit.TargetTag, strconv.FormatInt(updated.ID, 10), meta); err != nil {
			return fmt.Errorf("update tag: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// DeleteTag 同事务删除 link_tags 关联行与 tags 行，绝不修改或删除已关联的 links 记录。
func (s *Store) DeleteTag(ctx context.Context, tenantID, tagID int64) error {
	if _, _, _, err := requireAuditMeta(ctx); err != nil {
		return fmt.Errorf("delete tag: %w", err)
	}
	if tenantID <= 0 || tagID <= 0 {
		return link.ErrTagNotFound
	}
	return s.withTenantTx(ctx, tenantID, nil, func(tx *sql.Tx) error {
		var id int64
		var name, color string
		if err := tx.QueryRowContext(ctx, lockTagForUpdateSQL, tagID, tenantID).
			Scan(&id, &name, &color); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return link.ErrTagNotFound
			}
			return fmt.Errorf("delete tag: lock: %w", err)
		}

		if _, err := tx.ExecContext(ctx, deleteLinkTagsByTagSQL, tenantID, tagID); err != nil {
			return fmt.Errorf("delete tag: delete link_tags: %w", err)
		}
		if _, err := tx.ExecContext(ctx, deleteTagSQL, tagID, tenantID); err != nil {
			return fmt.Errorf("delete tag: %w", err)
		}
		if err := insertAuditLogTx(ctx, tx, tenantID, 0, audit.ActionTagDelete, audit.TargetTag, strconv.FormatInt(tagID, 10), map[string]any{
			"tag_id": id,
			"name":   name,
			"color":  color,
		}); err != nil {
			return fmt.Errorf("delete tag: %w", err)
		}
		return nil
	})
}

func scanTagSummary(scanner rowScanner) (link.TagSummary, error) {
	var (
		s     link.TagSummary
		color string
	)
	if err := scanner.Scan(&s.ID, &s.Name, &color); err != nil {
		return link.TagSummary{}, err
	}
	s.Color = link.TagColor(color)
	return s, nil
}

func scanLockedTagSummariesTx(ctx context.Context, tx *sql.Tx, tenantID int64, tagIDs []int64) ([]link.TagSummary, error) {
	summaries, err := pgdb.QueryAll(ctx, tx, scanTagSummary, lockTagsForLinkSyncSQL, tenantID, tagIDs)
	if err != nil {
		return nil, fmt.Errorf("lock tags: %w", err)
	}
	return summaries, nil
}

/*
syncLinkTagsTx 在写事务内同步短链关联标签：
先对升序去重后的目标 tags 行加 FOR SHARE 锁并验证全部属于当前租户（否则立即返回 ErrInvalidTagIDs），
再按需清空旧关联并批量写入 link_tags。
*/
func syncLinkTagsTx(ctx context.Context, tx *sql.Tx, tenantID, linkID int64, tagIDs []int64, clearExisting bool) ([]link.TagSummary, error) {
	var locked []link.TagSummary
	if len(tagIDs) > 0 {
		var err error
		locked, err = scanLockedTagSummariesTx(ctx, tx, tenantID, tagIDs)
		if err != nil {
			return nil, err
		}
		if len(locked) != len(tagIDs) {
			return nil, link.ErrInvalidTagIDs
		}
	}
	if clearExisting {
		if _, err := tx.ExecContext(ctx, deleteLinkTagsByLinkSQL, tenantID, linkID); err != nil {
			return nil, fmt.Errorf("clear link tags: %w", err)
		}
	}
	if len(tagIDs) == 0 {
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx, insertLinkTagsBatchSQL, tenantID, linkID, tagIDs); err != nil {
		return nil, fmt.Errorf("insert link tags: %w", err)
	}
	slices.SortFunc(locked, func(a, b link.TagSummary) int {
		if c := cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return locked, nil
}

func loadLinkTagsBatchTx(ctx context.Context, tx *sql.Tx, tenantID int64, linkIDs []int64) (map[int64][]link.TagSummary, error) {
	if len(linkIDs) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, loadLinkTagsBatchSQL, tenantID, linkIDs)
	if err != nil {
		return nil, fmt.Errorf("load link tags: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64][]link.TagSummary, len(linkIDs))
	for rows.Next() {
		var (
			linkID int64
			tag    link.TagSummary
			color  string
		)
		if err := rows.Scan(&linkID, &tag.ID, &tag.Name, &color); err != nil {
			return nil, fmt.Errorf("load link tags: %w", err)
		}
		tag.Color = link.TagColor(color)
		out[linkID] = append(out[linkID], tag)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load link tags: %w", err)
	}
	return out, nil
}

// hydrateAdminLinksTagsTx 批量查一次 link_tags + tags 并装配到列表中，避免 N+1 查询。
func hydrateAdminLinksTagsTx(ctx context.Context, tx *sql.Tx, tenantID int64, items []link.AdminLink) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]int64, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	byLinkID, err := loadLinkTagsBatchTx(ctx, tx, tenantID, ids)
	if err != nil {
		return err
	}
	for i := range items {
		if tags := byLinkID[items[i].ID]; len(tags) > 0 {
			items[i].Tags = tags
		}
	}
	return nil
}
