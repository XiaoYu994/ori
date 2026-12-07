/*
Package redirect 实现公开短链跳转进程（cmd/redirector）所需的只读查询与异步点击批量写入。

本包仅依赖 pgdb、link 与 click，彻底隔离管理、身份鉴权、任务队列和审计日志依赖。
postgres.Store 通过嵌入 *pgredirect.Store 复用同一套 SQL 与扫码/写库逻辑。
*/
package redirect

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"ori/internal/link"
	"ori/internal/platform/pgdb"
)

const (
	/*
		过期、停用和封禁的行都留在表里，短码继续占着。查询把它们看成找不到。
		到期时刻本身算过期，界限是 expires_at > now()；
		disabled_at 和 banned_at 的过滤和 link.Servable 是同一组条件。
	*/
	getDefaultLinkSQL = `SELECT l.id, l.code, l.domain_id, ''::text, l.url, l.expires_at, l.created_at, l.tenant_id
FROM links l
JOIN tenants t ON t.id = l.tenant_id
WHERE COALESCE(l.domain_id, 0) = 0
  AND l.code = $1
  AND (l.expires_at IS NULL OR l.expires_at > now())
  AND l.disabled_at IS NULL
  AND l.banned_at IS NULL
  AND l.deleted_at IS NULL
  AND t.deleted_at IS NULL`

	getDomainLinkSQL = `SELECT l.id, l.code, l.domain_id, d.host, l.url, l.expires_at, l.created_at, l.tenant_id
FROM domains d
JOIN links l ON COALESCE(l.domain_id, 0) = d.id AND l.code = $2
JOIN tenants t ON t.id = l.tenant_id
WHERE d.host = $1
  AND d.status = 'verified'
  AND d.deleted_at IS NULL
  AND (l.expires_at IS NULL OR l.expires_at > now())
  AND l.disabled_at IS NULL
  AND l.banned_at IS NULL
  AND l.deleted_at IS NULL
  AND t.deleted_at IS NULL`

	isVerifiedDomainSQL = `SELECT EXISTS (
    SELECT 1
    FROM domains d
    JOIN tenants t ON t.id = d.tenant_id
    WHERE d.host = $1
      AND d.status = 'verified'
      AND d.deleted_at IS NULL
      AND t.deleted_at IS NULL
)`
)

// Store 实现公开短链跳转的 GetByCode 与点击批次写出 RecordClicks。
type Store struct {
	db          *sql.DB
	asyncCommit bool
}

// StoreOption 配置公开跳转 PostgreSQL 存储的可选行为。
type StoreOption func(*Store)

/*
WithAsyncCommit 控制 RecordClicks 事务是否开启局部 SET LOCAL synchronous_commit = off。
仅影响点击统计写入事务（不改变连接池上其他事务的 ACID 同步刷盘级别），
省去单批提交等待磁盘 WAL fsync 的开销；即使操作系统崩溃也绝不损坏数据库页。
*/
func WithAsyncCommit(enabled bool) StoreOption {
	return func(s *Store) {
		s.asyncCommit = enabled
	}
}

// NewStore 包装已打开的数据库连接池。
func NewStore(db *sql.DB, opts ...StoreOption) *Store {
	s := &Store{db: db}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

/*
GetByHostCode 按作用域域名（host 为空表示平台默认域）和短码查找可跳转链接。
找不到、未验证域名、已过期、已停用或已封禁都返回 link.ErrNotFound。
*/
func (s *Store) GetByHostCode(ctx context.Context, host, code string) (*link.Link, error) {
	var (
		l          link.Link
		domainID   sql.NullInt64
		domainHost string
		expiresAt  sql.NullTime
	)
	var row *sql.Row
	if host == "" {
		row = s.db.QueryRowContext(ctx, getDefaultLinkSQL, code)
	} else {
		row = s.db.QueryRowContext(ctx, getDomainLinkSQL, host, code)
	}
	err := row.Scan(&l.ID, &l.Code, &domainID, &domainHost, &l.URL, &expiresAt, &l.CreatedAt, &l.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, link.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get link: %w", err)
	}
	if domainID.Valid {
		id := domainID.Int64
		l.DomainID = &id
	}
	l.DomainHost = domainHost
	l.ExpiresAt = pgdb.NullTimeUTC(expiresAt)
	l.CreatedAt = l.CreatedAt.UTC()
	return &l, nil
}

// IsVerifiedDomain 报告指定自定义域名是否已在活跃租户下完成 DNS 所有权验证。
func (s *Store) IsVerifiedDomain(ctx context.Context, host string) (bool, error) {
	if host == "" {
		return false, nil
	}
	var verified bool
	if err := s.db.QueryRowContext(ctx, isVerifiedDomainSQL, host).Scan(&verified); err != nil {
		return false, fmt.Errorf("check verified domain: %w", err)
	}
	return verified, nil
}
