/*
Package linkpg 是存储层的 PostgreSQL 实现。

使用 database/sql 加 pgx 驱动，表名按 PostgreSQL 习惯用复数 links。
公开跳转与点击写出由 pgredirect 实现并嵌入 Store，管理写、鉴权、任务与审计收敛在本包。
id 由数据库自增，只作内部主键；对外短码由 link.GenerateCode 随机生成，遇到唯一约束冲突时重试。
*/
package linkpg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"ori/internal/audit"
	"ori/internal/link"
	"ori/internal/link/redirect"
	"ori/internal/pgtx"
	"ori/internal/platform/pgdb"
	"ori/internal/tenant"
)

const (
	linksTable = "links"

	currentMonthSQL = pgtx.CurrentMonthSQL

	effectiveUsageSQL = pgtx.EffectiveLinkUsageSQL

	/*
		claimLinkQuotaSQL 在租户事务内原子占一个本月配额，并同步推进用量月份。
		租户不存在或本月配额已满时返回 0 行，由 checkCreateQuotaTx 区分原因，
		在无数据库外键约束下守住应用层引用完整性。
	*/
	claimLinkQuotaSQL = `UPDATE tenants
SET link_usage = (` + effectiveUsageSQL + `) + 1,
    link_usage_month = GREATEST(link_usage_month, ` + currentMonthSQL + `)
WHERE id = $1
  AND (` + effectiveUsageSQL + `) < link_quota`

	insertLinkRowSQL = `INSERT INTO links (domain_id, code, url, title, expires_at, tenant_id, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id, version, created_at`

	lockVerifiedDomainForShareSQL = `SELECT host, status
FROM domains
WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL
FOR SHARE`

	// quotaExceededSQL 只在扣配额返回 0 行时执行，用同一有效已用量表达式区分配额不足与租户不存在。
	quotaExceededSQL = `SELECT (` + effectiveUsageSQL + `) >= link_quota FROM tenants WHERE id = $1`

	/*
		maxCodeAttempts 是短码冲突或跨月竞态时的最大重试次数。
		8 位 Base62 约有 2.18e14 种组合；已有 100 万条链接时，单次碰撞概率约为 4.6e-9，
		连续 5 次都碰撞的概率约为 2e-42，可以忽略。
	*/
	maxCodeAttempts = 5
)

var (
	errCreateCodeCollision = errors.New("code collision")
	errCreateQuotaRaced    = errors.New("quota check raced")
)

var (
	isUniqueConstraintViolation = pgdb.IsUniqueConstraintViolation
	nullTimeUTC                 = pgdb.NullTimeUTC
)

/*
StoreOption 配置 PostgreSQL Store 的可选行为与事务内扩展钩子。
默认 NewStore(db) 不自动挂载可选外围钩子，由各进程组合根按启用模块显式传入。
*/
type StoreOption func(*Store)

// WithTxHooks 注册事务内领域事件钩子，按传入顺序在同一数据库事务内执行；nil 钩子会被忽略。
func WithTxHooks(hooks ...pgtx.TxHook) StoreOption {
	return func(s *Store) {
		for _, h := range hooks {
			if h != nil {
				s.txHooks = append(s.txHooks, h)
			}
		}
	}
}

// WithAnalytics 控制读路径与更新返回是否关联 link_clicks_daily 统计表（默认 true）。
func WithAnalytics(enabled bool) StoreOption {
	return func(s *Store) {
		s.analyticsEnabled = enabled
	}
}

func (s *Store) dispatchTxHooks(ctx context.Context, tx *sql.Tx, ev pgtx.TxEvent) error {
	return pgtx.DispatchHooks(ctx, tx, s.txHooks, ev)
}

/*
Store 是短链核心与标签域的 PostgreSQL 仓储实现（阶段过渡中），
隐式实现 redirector.LinkStore、linkapi.LinkStore、linkapi.TagStore 与 click.Store。
*/
type Store struct {
	*redirect.Store
	db *sql.DB
	// generate 可以替换，测试里用来强制制造短码冲突。
	generate         func() (string, error)
	txHooks          []pgtx.TxHook
	analyticsEnabled bool
}

// NewStore 包装已打开的连接池并按需挂载可选扩展钩子。
func NewStore(db *sql.DB, opts ...StoreOption) *Store {
	s := &Store{
		Store:            redirect.NewStore(db),
		db:               db,
		generate:         link.GenerateCode,
		analyticsEnabled: true,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

/*
Create 生成随机短码，在同一个租户事务内完成占本月配额、插入链接、写审计日志与执行已注册的事务内钩子，
成功后回填 ID、Code 和 UTC CreatedAt。
租户不存在返回 ErrTenantNotFound；本月配额不足返回 link.ErrQuotaExceeded，不写链接也不增加用量。
删除链接不返还配额。短码冲突或跨月竞态时整事务回滚后重试，最多重试 maxCodeAttempts 次。
*/
func (s *Store) Create(ctx context.Context, l *link.Link) error {
	if l.TenantID <= 0 {
		return tenant.ErrNotFound
	}
	var domainID *int64
	if l.DomainID != nil {
		if *l.DomainID <= 0 {
			return link.ErrDomainNotFound
		}
		did := *l.DomainID
		domainID = &did
	}
	var (
		customCode bool
		slug       string
	)
	if l.Code != "" {
		validatedSlug, err := link.ValidateCustomSlug(l.Code)
		if err != nil {
			return err
		}
		customCode = true
		slug = validatedSlug
	}
	title, err := link.ValidateTitle(l.Title)
	if err != nil {
		return err
	}
	l.Title = title
	normTagIDs, err := link.NormalizeTagIDs(l.TagIDs, link.MaxTagsPerLink)
	if err != nil {
		return err
	}
	if l.CreatedBy != nil && *l.CreatedBy <= 0 {
		return fmt.Errorf("create link: invalid created_by %d", *l.CreatedBy)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	actorKind, actorID, _, err := requireAuditMeta(ctx)
	if err != nil {
		return fmt.Errorf("create link: %w", err)
	}
	createdBy := l.CreatedBy
	if createdBy == nil && actorKind == string(audit.ActorUser) && actorID.Valid && actorID.Int64 > 0 {
		uid := actorID.Int64
		createdBy = &uid
	}

	attempts := maxCodeAttempts
	if customCode {
		attempts = 1
	}

	var lastRetryErr error
	for range attempts {
		code := slug
		if !customCode {
			var err error
			code, err = s.generate()
			if err != nil {
				return fmt.Errorf("generate code: %w", err)
			}
		}

		var (
			createdID      int64
			createdVersion int
			createdAt      time.Time
			createdHost    string
			createdTags    []link.TagSummary
		)
		err = s.withTenantTx(ctx, l.TenantID, nil, func(tx *sql.Tx) error {
			if err := claimLinkQuotaTx(ctx, tx, l.TenantID); err != nil {
				return err
			}
			var domainHost string
			if domainID != nil {
				var status string
				if err := tx.QueryRowContext(ctx, lockVerifiedDomainForShareSQL, *domainID, l.TenantID).Scan(&domainHost, &status); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return link.ErrDomainNotFound
					}
					return fmt.Errorf("insert link: lock domain: %w", err)
				}
				if link.DomainStatus(status) != link.DomainStatusVerified {
					return link.ErrDomainNotVerified
				}
			}
			id, version, at, err := insertLinkRowTx(ctx, tx, domainID, code, customCode, l, createdBy)
			if err != nil {
				return err
			}
			if len(normTagIDs) > 0 {
				tags, err := syncLinkTagsTx(ctx, tx, l.TenantID, id, normTagIDs, false)
				if err != nil {
					return err
				}
				createdTags = tags
			}
			var expiresAtUTC *time.Time
			if l.ExpiresAt != nil {
				t := l.ExpiresAt.UTC()
				expiresAtUTC = &t
			}
			auditMeta := map[string]any{
				"link_id": id,
				"url":     l.URL,
			}
			if domainID != nil {
				auditMeta["domain_id"] = *domainID
				auditMeta["host"] = domainHost
			}
			if l.Title != "" {
				auditMeta["title"] = l.Title
			}
			if len(normTagIDs) > 0 {
				auditMeta["tag_ids"] = normTagIDs
			}
			if expiresAtUTC != nil {
				auditMeta["expires_at"] = expiresAtUTC.Format(time.RFC3339Nano)
			}
			if err := insertAuditLogTx(ctx, tx, l.TenantID, 0, audit.ActionLinkCreate, audit.TargetLink, code, auditMeta); err != nil {
				return fmt.Errorf("insert link: %w", err)
			}
			createdLink := link.Link{
				ID:         id,
				DomainID:   domainID,
				DomainHost: domainHost,
				Code:       code,
				URL:        l.URL,
				Title:      l.Title,
				ExpiresAt:  expiresAtUTC,
				CreatedAt:  at,
				TenantID:   l.TenantID,
				CreatedBy:  createdBy,
				Version:    version,
				TagIDs:     normTagIDs,
				Tags:       createdTags,
			}
			if err := s.dispatchTxHooks(ctx, tx, link.CreatedEvent{Link: createdLink}); err != nil {
				return fmt.Errorf("insert link: %w", err)
			}
			createdID = id
			createdVersion = version
			createdAt = at
			createdHost = domainHost
			return nil
		})
		if err == nil {
			l.ID = createdID
			l.DomainHost = createdHost
			l.Version = createdVersion
			l.CreatedBy = createdBy
			l.CreatedAt = createdAt
			l.Code = code
			l.TagIDs = normTagIDs
			l.Tags = createdTags
			return nil
		}
		if errors.Is(err, errCreateCodeCollision) || errors.Is(err, errCreateQuotaRaced) {
			lastRetryErr = err
			continue
		}
		return err
	}
	return fmt.Errorf("insert link: %w after %d attempts", lastRetryErr, maxCodeAttempts)
}

func claimLinkQuotaTx(ctx context.Context, tx *sql.Tx, tenantID int64) error {
	res, err := tx.ExecContext(ctx, claimLinkQuotaSQL, tenantID)
	if err != nil {
		return fmt.Errorf("insert link: claim quota: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("insert link: claim quota rows: %w", err)
	}
	if n > 0 {
		return nil
	}
	exceeded, exists, err := checkCreateQuotaTx(ctx, tx, tenantID)
	if err != nil {
		return err
	}
	if !exists {
		return tenant.ErrNotFound
	}
	if exceeded {
		return link.ErrQuotaExceeded
	}
	/*
		扣配额返回 0 行但补查时未满：两条语句之间配额被调高，或正好跨月。
		交由外层回滚并重试，区分于短码碰撞。
	*/
	return errCreateQuotaRaced
}

func insertLinkRowTx(ctx context.Context, tx *sql.Tx, domainID *int64, code string, customCode bool, l *link.Link, createdBy *int64) (int64, int, time.Time, error) {
	var (
		createdID      int64
		createdVersion int
		createdAt      time.Time
		domainIDCol    sql.NullInt64
		createdByCol   sql.NullInt64
	)
	if domainID != nil {
		domainIDCol = sql.NullInt64{Int64: *domainID, Valid: true}
	}
	if createdBy != nil {
		createdByCol = sql.NullInt64{Int64: *createdBy, Valid: true}
	}
	err := tx.QueryRowContext(ctx, insertLinkRowSQL, domainIDCol, code, l.URL, l.Title, l.ExpiresAt, l.TenantID, createdByCol).
		Scan(&createdID, &createdVersion, &createdAt)
	if err != nil {
		if isUniqueConstraintViolation(err, "uq_links_domain_code") {
			if customCode {
				return 0, 0, time.Time{}, link.ErrCodeConflict
			}
			return 0, 0, time.Time{}, errCreateCodeCollision
		}
		return 0, 0, time.Time{}, fmt.Errorf("insert link: %w", err)
	}
	return createdID, createdVersion, createdAt.UTC(), nil
}

/*
checkCreateQuotaTx 用和扣配额语句相同的「有效已用量」区分租户不存在与本月配额已满。
*/
func checkCreateQuotaTx(ctx context.Context, tx *sql.Tx, tenantID int64) (exceeded, exists bool, err error) {
	err = tx.QueryRowContext(ctx, quotaExceededSQL, tenantID).Scan(&exceeded)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("check link quota: %w", err)
	}
	return exceeded, true, nil
}
