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
	softDeleteTenantDomainsSQL = `UPDATE domains
SET deleted_at = now(),
    updated_at = now()
WHERE tenant_id = $1
  AND deleted_at IS NULL
RETURNING host`

	softDeleteTenantLinksSQL = `UPDATE links AS l
SET deleted_at = now(),
    version = l.version + 1,
    updated_at = now()
FROM (
    SELECT l2.id, COALESCE(d.host, '') AS domain_host
    FROM links l2
    LEFT JOIN domains d ON d.id = l2.domain_id AND d.tenant_id = l2.tenant_id
    WHERE l2.tenant_id = $1
      AND l2.deleted_at IS NULL
      AND l2.banned_at IS NULL
) AS target
WHERE l.id = target.id
RETURNING target.domain_host, l.code`

	purgeTenantLinkTagsBatchSQL = `DELETE FROM link_tags
WHERE tenant_id = $1
  AND (link_id, tag_id) IN (
    SELECT link_id, tag_id FROM link_tags WHERE tenant_id = $1 LIMIT $2
)`

	purgeTenantTagsBatchSQL = `DELETE FROM tags
WHERE id IN (
    SELECT id FROM tags WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`

	purgeTenantDomainsBatchSQL = `DELETE FROM domains
WHERE id IN (
    SELECT id FROM domains WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`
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
		affectedDomains, err := softDeleteTenantDomainsTx(ctx, tx, e.TenantID)
		if err != nil {
			return err
		}
		affectedTargets, err := softDeleteTenantLinksTx(ctx, tx, e.TenantID)
		if err != nil {
			return err
		}
		if cache != nil && (len(affectedTargets) > 0 || len(affectedDomains) > 0) {
			e.OnAfterCommit(func(postCtx context.Context) {
				if len(affectedTargets) > 0 {
					cache.InvalidateTargets(postCtx, affectedTargets)
				}
				for _, host := range affectedDomains {
					cache.InvalidateDomain(postCtx, host, nil)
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

func softDeleteTenantDomainsTx(ctx context.Context, tx *sql.Tx, tenantID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, softDeleteTenantDomainsSQL, tenantID)
	if err != nil {
		return nil, fmt.Errorf("soft delete domains: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var hosts []string
	for rows.Next() {
		var host string
		if err := rows.Scan(&host); err != nil {
			return nil, fmt.Errorf("soft delete domains: %w", err)
		}
		hosts = append(hosts, host)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("soft delete domains: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("soft delete domains: %w", err)
	}
	return hosts, nil
}

func softDeleteTenantLinksTx(ctx context.Context, tx *sql.Tx, tenantID int64) ([]link.CacheTarget, error) {
	rows, err := tx.QueryContext(ctx, softDeleteTenantLinksSQL, tenantID)
	if err != nil {
		return nil, fmt.Errorf("soft delete links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var targets []link.CacheTarget
	for rows.Next() {
		var item link.CacheTarget
		if err := rows.Scan(&item.Host, &item.Code); err != nil {
			return nil, fmt.Errorf("soft delete links: %w", err)
		}
		targets = append(targets, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("soft delete links: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("soft delete links: %w", err)
	}
	return targets, nil
}
