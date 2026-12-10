package linkpg

import (
	"context"
	"database/sql"
	"fmt"

	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/tenant"
)

const (
	// 所有批量软删/物理清理语句统一按主键严格升序加 FOR UPDATE 行锁，消除与 BulkAction / RecordClicks / CleanupTrashedLinks / DeleteTag 的 AB-BA 死锁。
	softDeleteTenantDomainsSQL = `WITH locked AS (
    SELECT id
    FROM domains
    WHERE tenant_id = $1
      AND deleted_at IS NULL
    ORDER BY id ASC
    FOR UPDATE
)
UPDATE domains AS d
SET deleted_at = now(),
    updated_at = now()
FROM locked
WHERE d.id = locked.id
RETURNING d.id, d.host, d.status`

	softDeleteTenantLinksSQL = `WITH locked AS (
    SELECT id
    FROM links
    WHERE tenant_id = $1
      AND deleted_at IS NULL
      AND banned_at IS NULL
    ORDER BY id ASC
    FOR UPDATE
)
UPDATE links AS l
SET deleted_at = now(),
    version = l.version + 1,
    updated_at = now()
FROM locked
WHERE l.id = locked.id
RETURNING l.domain_id, l.code`

	purgeTenantLinkTagsBatchSQL = `WITH locked AS (
    SELECT link_id, tag_id
    FROM link_tags
    WHERE tenant_id = $1
    ORDER BY link_id ASC, tag_id ASC
    LIMIT $2
    FOR UPDATE
)
DELETE FROM link_tags lt
USING locked
WHERE lt.tenant_id = $1
  AND lt.link_id = locked.link_id
  AND lt.tag_id = locked.tag_id`

	purgeTenantTagsBatchSQL = `WITH locked AS (
    SELECT id
    FROM tags
    WHERE tenant_id = $1
    ORDER BY id ASC
    LIMIT $2
    FOR UPDATE
)
DELETE FROM tags t
USING locked
WHERE t.id = locked.id`

	purgeTenantDomainsBatchSQL = `WITH locked AS (
    SELECT id
    FROM domains
    WHERE tenant_id = $1
    ORDER BY id ASC
    LIMIT $2
    FOR UPDATE
)
DELETE FROM domains d
USING locked
WHERE d.id = locked.id`
)

// LinkCacheInvalidator 定义组织解散提交后需要清理跳转负缓存与域名验证缓存的能力。
type LinkCacheInvalidator interface {
	InvalidateTargets(ctx context.Context, targets []link.CacheTarget)
	InvalidateDomain(ctx context.Context, host string, activeCodes []string)
}

/*
TenantDeleteHook 返回处理 tenant.DeletedEvent 的事务内生命周期钩子：
在组织解散事务内软删除租户的自定义域名（释放活跃域名全局唯一约束）与非封禁活跃短链
（保留 banned_at IS NULL 互斥约束），并通过 OnAfterCommit 在事务提交成功后失效对应跳转缓存。
未启用 Redis 缓存时可传入 untyped nil。
*/
func TenantDeleteHook(cache LinkCacheInvalidator) pgtx.TxHook {
	return func(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
		e, ok := ev.(tenant.DeletedEvent)
		if !ok {
			return nil
		}
		affectedDomains, deletedDomainHostsByID, err := softDeleteTenantDomainsTx(ctx, tx, e.TenantID)
		if err != nil {
			return err
		}
		affectedTargets, err := softDeleteTenantLinksTx(ctx, tx, e.TenantID, deletedDomainHostsByID)
		if err != nil {
			return err
		}
		if cache != nil && (len(affectedTargets) > 0 || len(affectedDomains) > 0) {
			e.OnAfterCommit(func(postCtx context.Context) {
				// 先关闭域名验证门禁并广播 L1 失效，再批量将短链覆写为负缓存，避免在途流量回填已解散域名的正缓存。
				for _, host := range affectedDomains {
					cache.InvalidateDomain(postCtx, host, nil)
				}
				if len(affectedTargets) > 0 {
					cache.InvalidateTargets(postCtx, affectedTargets)
				}
			})
		}
		return nil
	}
}

// PurgeTenantBatch 分批物理清理已解散租户在短链/标签/域名域下的外围控制面记录
// （刻意保留 links 行，交由保留期清理与封禁记录追溯）。
// 调用方须先通过 identitypg.EnsureTenantSoftDeleted 校验目标组织已软删。
func (s *Store) PurgeTenantBatch(ctx context.Context, tenantID int64, limit int) (int64, error) {
	return pgtx.PurgeTenantBatchSQL(ctx, s.db, "purge link tenant batch", []string{
		purgeTenantLinkTagsBatchSQL,
		purgeTenantTagsBatchSQL,
		purgeTenantDomainsBatchSQL,
	}, tenantID, limit)
}

func softDeleteTenantDomainsTx(ctx context.Context, tx *sql.Tx, tenantID int64) ([]string, map[int64]string, error) {
	rows, err := tx.QueryContext(ctx, softDeleteTenantDomainsSQL, tenantID)
	if err != nil {
		return nil, nil, fmt.Errorf("soft delete domains: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		hosts []string
		byID  map[int64]string
	)
	for rows.Next() {
		var (
			id     int64
			host   string
			status string
		)
		if err := rows.Scan(&id, &host, &status); err != nil {
			return nil, nil, fmt.Errorf("soft delete domains: %w", err)
		}
		// 仅对删除前处于 verified 状态的域名触发全局域缓存与短链缓存失效，
		// 防止解散含 pending/failed 域名的组织时误打瘫他租户已验证的同名品牌域。
		if link.DomainStatus(status) != link.DomainStatusVerified {
			continue
		}
		hosts = append(hosts, host)
		if byID == nil {
			byID = make(map[int64]string)
		}
		byID[id] = host
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("soft delete domains: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("soft delete domains: %w", err)
	}
	return hosts, byID, nil
}

func softDeleteTenantLinksTx(ctx context.Context, tx *sql.Tx, tenantID int64, activeDomainHosts map[int64]string) ([]link.CacheTarget, error) {
	rows, err := tx.QueryContext(ctx, softDeleteTenantLinksSQL, tenantID)
	if err != nil {
		return nil, fmt.Errorf("soft delete links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var targets []link.CacheTarget
	for rows.Next() {
		var (
			domainCol sql.NullInt64
			code      string
		)
		if err := rows.Scan(&domainCol, &code); err != nil {
			return nil, fmt.Errorf("soft delete links: %w", err)
		}
		if !domainCol.Valid {
			targets = append(targets, link.CacheTarget{Host: "", Code: code})
			continue
		}
		// 仅对本事务刚刚软删的已验证域名写负缓存，未验证/失败或历史已软删域名可能已被他租户验证占用，绝不污染全局缓存键。
		if host, ok := activeDomainHosts[domainCol.Int64]; ok {
			targets = append(targets, link.CacheTarget{Host: host, Code: code})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("soft delete links: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("soft delete links: %w", err)
	}
	return targets, nil
}
