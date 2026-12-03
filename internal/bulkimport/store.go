package bulkimport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"ori/internal/audit"
	"ori/internal/link"
	"ori/internal/pgtx"
	"ori/internal/platform/job"
	"ori/internal/platform/pgdb"
	"ori/internal/tenant"
)

const (
	importJobColumns = `id, tenant_id, created_by, actor_kind, actor_id, request_id, filename, status,
total_rows, processed_rows, succeeded_rows, failed_rows, last_processed_row, error_message,
created_at, updated_at, started_at, finished_at`

	qualifiedImportJobColumns = `j.id, j.tenant_id, j.created_by, j.actor_kind, j.actor_id, j.request_id, j.filename, j.status,
j.total_rows, j.processed_rows, j.succeeded_rows, j.failed_rows, j.last_processed_row, j.error_message,
j.created_at, j.updated_at, j.started_at, j.finished_at`

	importJobErrorColumns = `id, tenant_id, import_job_id, row_number, raw_url, raw_title, raw_expires, raw_tags, error_code, error_message, created_at`

	lockTenantForImportCreateSQL = `SELECT id FROM tenants WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`

	countActiveImportJobsSQL = `SELECT count(*)
FROM import_jobs
WHERE tenant_id = $1 AND status IN ('pending', 'running')`

	insertImportJobSQL = `INSERT INTO import_jobs (
    tenant_id, created_by, actor_kind, actor_id, request_id, filename, status, total_rows, source_csv
)
VALUES ($1, $2, $3, $4, $5, $6, 'pending', $7, $8)
RETURNING ` + importJobColumns

	getImportJobSQL = `SELECT ` + importJobColumns + `
FROM import_jobs
WHERE id = $1 AND tenant_id = $2`

	getImportJobExistsSQL = `SELECT 1 FROM import_jobs WHERE id = $1 AND tenant_id = $2`

	listImportJobsFirstSQL = `SELECT ` + importJobColumns + `
FROM import_jobs
WHERE tenant_id = $1
ORDER BY id DESC
LIMIT $2`

	listImportJobsCursorSQL = `SELECT ` + importJobColumns + `
FROM import_jobs
WHERE tenant_id = $1 AND id < $2
ORDER BY id DESC
LIMIT $3`

	listImportJobErrorsFirstSQL = `SELECT ` + importJobErrorColumns + `
FROM import_job_errors
WHERE tenant_id = $1 AND import_job_id = $2
ORDER BY row_number ASC
LIMIT $3`

	listImportJobErrorsCursorSQL = `SELECT ` + importJobErrorColumns + `
FROM import_job_errors
WHERE tenant_id = $1 AND import_job_id = $2 AND row_number > $3
ORDER BY row_number ASC
LIMIT $4`

	getImportJobForWorkerSQL = `SELECT ` + importJobColumns + `, source_csv
FROM import_jobs
WHERE id = $1`

	lockImportJobForUpdateSQL = `SELECT ` + importJobColumns + `
FROM import_jobs
WHERE id = $1 AND tenant_id = $2
FOR UPDATE`

	lockTenantQuotaForBulkImportSQL = `SELECT link_quota, (` + pgtx.EffectiveLinkUsageSQL + `) AS effective_usage
FROM tenants
WHERE id = $1 AND deleted_at IS NULL
FOR UPDATE`

	lockTagsByLowerNameForBulkImportSQL = `SELECT id, name, color
FROM tags
WHERE tenant_id = $1 AND lower(name) = ANY($2::text[])
ORDER BY id ASC
FOR SHARE`

	insertLinksBatchUnnestSQL = `INSERT INTO links (code, url, title, expires_at, tenant_id, created_by)
SELECT u.code, u.url, u.title, u.expires_at, $1, $2
FROM unnest($3::text[], $4::text[], $5::text[], $6::timestamptz[]) AS u(code, url, title, expires_at)
ON CONFLICT (COALESCE(domain_id, 0), code) DO NOTHING
RETURNING id, code, url, title, expires_at, created_at, version`

	consumeTenantLinkQuotaBatchSQL = `UPDATE tenants
SET link_usage = (` + pgtx.EffectiveLinkUsageSQL + `) + $2,
    link_usage_month = GREATEST(link_usage_month, ` + pgtx.CurrentMonthSQL + `)
WHERE id = $1`

	insertLinkTagsBatchUnnestSQL = `INSERT INTO link_tags (tenant_id, link_id, tag_id)
SELECT $1, lt.link_id, lt.tag_id
FROM unnest($2::bigint[], $3::bigint[]) AS lt(link_id, tag_id)
ON CONFLICT (link_id, tag_id) DO NOTHING`

	insertImportJobErrorsBatchSQL = `INSERT INTO import_job_errors (
    tenant_id, import_job_id, row_number, raw_url, raw_title, raw_expires, raw_tags, error_code, error_message
)
SELECT $1, $2, u.row_num, u.raw_url, u.raw_title, u.raw_expires, u.raw_tags, u.err_code, u.err_msg
FROM unnest($3::int4[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[])
    AS u(row_num, raw_url, raw_title, raw_expires, raw_tags, err_code, err_msg)
ON CONFLICT (import_job_id, row_number) DO NOTHING`

	updateImportJobChunkProgressSQL = `UPDATE import_jobs
SET status = 'running',
    processed_rows = $1,
    succeeded_rows = $2,
    failed_rows = $3,
    last_processed_row = $4,
    started_at = COALESCE(started_at, now()),
    updated_at = now()
WHERE id = $5 AND tenant_id = $6
RETURNING ` + importJobColumns

	completeImportJobSQL = `UPDATE import_jobs
SET status = 'completed',
    processed_rows = $1,
    succeeded_rows = $2,
    failed_rows = $3,
    last_processed_row = $4,
    source_csv = NULL,
    started_at = COALESCE(started_at, now()),
    finished_at = now(),
    updated_at = now()
WHERE id = $5 AND tenant_id = $6
RETURNING ` + importJobColumns

	failImportJobSQL = `UPDATE import_jobs
SET status = 'failed',
    error_message = $1,
    source_csv = NULL,
    started_at = COALESCE(started_at, now()),
    finished_at = now(),
    updated_at = now()
WHERE id = $2 AND tenant_id = $3
RETURNING ` + importJobColumns

	cleanupStaleImportJobsSQL = `WITH stale AS (
    SELECT id
    FROM import_jobs
    WHERE status IN ('pending', 'running')
      AND updated_at < $1
    ORDER BY updated_at ASC, id ASC
    LIMIT $2
    FOR UPDATE SKIP LOCKED
)
UPDATE import_jobs j
SET status = 'failed',
    source_csv = NULL,
    error_message = CASE WHEN j.error_message = '' THEN 'import job timed out' ELSE j.error_message END,
    finished_at = now(),
    updated_at = now()
FROM stale
WHERE j.id = stale.id
RETURNING ` + qualifiedImportJobColumns

	cleanupExpiredImportJobsSQL = `WITH expired AS (
    SELECT id
    FROM import_jobs
    WHERE finished_at IS NOT NULL
      AND finished_at < $1
    ORDER BY finished_at ASC, id ASC
    LIMIT $2
    FOR UPDATE SKIP LOCKED
),
deleted_jobs AS (
    DELETE FROM import_jobs j
    USING expired
    WHERE j.id = expired.id
    RETURNING j.id
),
deleted_errors AS (
    DELETE FROM import_job_errors e
    USING deleted_jobs d
    WHERE e.import_job_id = d.id
)
SELECT count(*) FROM deleted_jobs`

	maxBatchCodeAttempts = 5
)

// StoreOption 配置 bulkimport PostgreSQL 仓储可选行为与事务内钩子。
type StoreOption func(*Store)

// WithTxHooks 注册事务内领域事件钩子（例如创建后触发风控扫描入队）；nil 钩子会被忽略。
func WithTxHooks(hooks ...pgtx.TxHook) StoreOption {
	return func(s *Store) {
		for _, h := range hooks {
			if h != nil {
				s.txHooks = append(s.txHooks, h)
			}
		}
	}
}

// Store 提供 CSV 批量导入作业与失败明细的 PostgreSQL 仓储实现（租户表受 RLS 约束，清理任务以表所有者运行）。
type Store struct {
	db      *sql.DB
	txHooks []pgtx.TxHook
}

// NewStore 构造 bulkimport PostgreSQL 仓储实例。
func NewStore(db *sql.DB, opts ...StoreOption) *Store {
	s := &Store{db: db}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func scanImportJob(scanner pgdb.RowScanner, extraDest ...any) (ImportJob, error) {
	var (
		j          ImportJob
		createdBy  sql.NullInt64
		actorID    sql.NullInt64
		status     string
		startedAt  sql.NullTime
		finishedAt sql.NullTime
	)
	dest := []any{
		&j.ID,
		&j.TenantID,
		&createdBy,
		&j.ActorKind,
		&actorID,
		&j.RequestID,
		&j.Filename,
		&status,
		&j.TotalRows,
		&j.ProcessedRows,
		&j.SucceededRows,
		&j.FailedRows,
		&j.LastProcessedRow,
		&j.ErrorMessage,
		&j.CreatedAt,
		&j.UpdatedAt,
		&startedAt,
		&finishedAt,
	}
	dest = append(dest, extraDest...)
	if err := scanner.Scan(dest...); err != nil {
		return ImportJob{}, err
	}
	j.Status = Status(status)
	j.CreatedAt = j.CreatedAt.UTC()
	j.UpdatedAt = j.UpdatedAt.UTC()
	if createdBy.Valid {
		v := createdBy.Int64
		j.CreatedBy = &v
	}
	if actorID.Valid {
		v := actorID.Int64
		j.ActorID = &v
	}
	j.StartedAt = pgdb.NullTimeUTC(startedAt)
	j.FinishedAt = pgdb.NullTimeUTC(finishedAt)
	return j, nil
}

func scanImportJobError(scanner pgdb.RowScanner) (ImportJobError, error) {
	var e ImportJobError
	if err := scanner.Scan(
		&e.ID,
		&e.TenantID,
		&e.ImportJobID,
		&e.RowNumber,
		&e.RawURL,
		&e.RawTitle,
		&e.RawExpires,
		&e.RawTags,
		&e.ErrorCode,
		&e.ErrorMessage,
		&e.CreatedAt,
	); err != nil {
		return ImportJobError{}, err
	}
	e.CreatedAt = e.CreatedAt.UTC()
	return e, nil
}

// CreateImportJob 在单个租户 RLS 事务内校验并发活跃上限（<=3）、写入 import_jobs 并入队 link.bulk_import 任务。
func (s *Store) CreateImportJob(ctx context.Context, tenantID int64, filename string, sourceCSV []byte, totalRows int) (ImportJob, error) {
	if tenantID <= 0 {
		return ImportJob{}, tenant.ErrNotFound
	}
	normName, err := NormalizeFilename(filename)
	if err != nil {
		return ImportJob{}, err
	}
	if len(sourceCSV) == 0 || len(sourceCSV) > MaxCSVBytes || totalRows <= 0 || totalRows > MaxImportRows {
		return ImportJob{}, ErrInvalidCSV
	}
	actorKind, actorID, reqID, err := pgtx.RequireAuditMeta(ctx)
	if err != nil {
		return ImportJob{}, fmt.Errorf("create import job: %w", err)
	}
	reqID = sanitizeDBText(audit.SanitizeRequestID(reqID), audit.MaxRequestIDLen)

	var createdBy sql.NullInt64
	if actorKind == string(audit.ActorUser) && actorID.Valid {
		createdBy = actorID
	}

	var out ImportJob
	err = pgtx.WithTenantTx(ctx, s.db, tenantID, nil, func(tx *sql.Tx) error {
		var lockedTenantID int64
		if scanErr := tx.QueryRowContext(ctx, lockTenantForImportCreateSQL, tenantID).Scan(&lockedTenantID); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return tenant.ErrNotFound
			}
			return fmt.Errorf("create import job: lock tenant: %w", scanErr)
		}

		var activeCount int
		if cntErr := tx.QueryRowContext(ctx, countActiveImportJobsSQL, tenantID).Scan(&activeCount); cntErr != nil {
			return fmt.Errorf("create import job: count active jobs: %w", cntErr)
		}
		if activeCount >= MaxActiveJobsPerTenant {
			return ErrActiveLimitExceeded
		}

		row := tx.QueryRowContext(ctx, insertImportJobSQL,
			tenantID, createdBy, actorKind, actorID, reqID, normName, totalRows, sourceCSV,
		)
		created, scanErr := scanImportJob(row)
		if scanErr != nil {
			return fmt.Errorf("create import job: insert: %w", scanErr)
		}

		if enqErr := pgtx.EnqueueJob(ctx, tx, job.KindLinkBulkImport, tenantID, JobPayload{
			ImportJobID: created.ID,
			TenantID:    tenantID,
		}); enqErr != nil {
			return fmt.Errorf("create import job: %w", enqErr)
		}
		out = created
		return nil
	})
	if err != nil {
		return ImportJob{}, err
	}
	return out, nil
}

// GetImportJob 按租户只读事务查询单条导入任务元信息（不读取 source_csv），不存在或跨租户返回 ErrNotFound。
func (s *Store) GetImportJob(ctx context.Context, tenantID, jobID int64) (ImportJob, error) {
	if tenantID <= 0 || jobID <= 0 {
		return ImportJob{}, ErrNotFound
	}
	var out ImportJob
	err := pgtx.WithTenantReadTx(ctx, s.db, tenantID, func(tx *sql.Tx) error {
		j, scanErr := scanImportJob(tx.QueryRowContext(ctx, getImportJobSQL, jobID, tenantID))
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("get import job: %w", scanErr)
		}
		out = j
		return nil
	})
	if err != nil {
		return ImportJob{}, err
	}
	return out, nil
}

// ListImportJobs 按 id DESC Keyset 分页列出当前租户导入历史记录。
func (s *Store) ListImportJobs(ctx context.Context, opts ListJobsOptions) ([]ImportJob, error) {
	if opts.TenantID <= 0 {
		return []ImportJob{}, nil
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 21
	}

	var items []ImportJob
	err := pgtx.WithTenantReadTx(ctx, s.db, opts.TenantID, func(tx *sql.Tx) error {
		var (
			rows *sql.Rows
			qErr error
		)
		if opts.CursorID > 0 {
			rows, qErr = tx.QueryContext(ctx, listImportJobsCursorSQL, opts.TenantID, opts.CursorID, limit)
		} else {
			rows, qErr = tx.QueryContext(ctx, listImportJobsFirstSQL, opts.TenantID, limit)
		}
		if qErr != nil {
			return fmt.Errorf("list import jobs: %w", qErr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			j, scanErr := scanImportJob(rows)
			if scanErr != nil {
				return fmt.Errorf("list import jobs: scan: %w", scanErr)
			}
			items = append(items, j)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return fmt.Errorf("list import jobs: iterate: %w", rowsErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []ImportJob{}
	}
	return items, nil
}

// ListImportJobErrors 按 row_number ASC Keyset 分页列出导入失败行明细，先校验任务归属再查明细。
func (s *Store) ListImportJobErrors(ctx context.Context, tenantID, jobID int64, afterRow, limit int) ([]ImportJobError, error) {
	if tenantID <= 0 || jobID <= 0 {
		return nil, ErrNotFound
	}
	if limit <= 0 {
		limit = 21
	}

	var out []ImportJobError
	err := pgtx.WithTenantReadTx(ctx, s.db, tenantID, func(tx *sql.Tx) error {
		var exists int
		if checkErr := tx.QueryRowContext(ctx, getImportJobExistsSQL, jobID, tenantID).Scan(&exists); checkErr != nil {
			if errors.Is(checkErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("list import job errors: check job: %w", checkErr)
		}
		if afterRow > math.MaxInt32 {
			out = []ImportJobError{}
			return nil
		}

		var (
			rows *sql.Rows
			qErr error
		)
		if afterRow > 0 {
			rows, qErr = tx.QueryContext(ctx, listImportJobErrorsCursorSQL, tenantID, jobID, afterRow, limit)
		} else {
			rows, qErr = tx.QueryContext(ctx, listImportJobErrorsFirstSQL, tenantID, jobID, limit)
		}
		if qErr != nil {
			return fmt.Errorf("list import job errors: %w", qErr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			item, scanErr := scanImportJobError(rows)
			if scanErr != nil {
				return fmt.Errorf("list import job errors: scan: %w", scanErr)
			}
			out = append(out, item)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return fmt.Errorf("list import job errors: iterate: %w", rowsErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []ImportJobError{}
	}
	return out, nil
}

// GetImportJobForWorker 供后台 worker 以表所有者视角读取任务详情与源 CSV 字节。
func (s *Store) GetImportJobForWorker(ctx context.Context, jobID int64) (ImportJob, []byte, error) {
	if jobID <= 0 {
		return ImportJob{}, nil, ErrNotFound
	}
	var (
		out ImportJob
		raw []byte
	)
	err := pgtx.WithTx(ctx, s.db, &sql.TxOptions{ReadOnly: true}, func(tx *sql.Tx) error {
		j, scanErr := scanImportJob(tx.QueryRowContext(ctx, getImportJobForWorkerSQL, jobID), &raw)
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("get import job for worker: %w", scanErr)
		}
		out = j
		return nil
	})
	if err != nil {
		return ImportJob{}, nil, err
	}
	return out, raw, nil
}

/*
ProcessChunk 在单个租户 RLS 事务内处理一段 CSV 数据行：
1. FOR UPDATE 锁定 import_jobs，已终态幂等返回；按 row_number > last_processed_row 过滤防重入/续跑重做；
2. 逐行领域校验后，仅对合法行锁定 tenants 月配额与涉及 tags，按剩余配额截取放行；
3. 单次往返 unnest 批量写 links（遇短码极低概率碰撞自动仅重生成碰撞子集）、扣实际创建数配额、批量写 link_tags 并触发 link.BulkCreatedEvent；
4. 批量幂等落库 import_job_errors 并推进进度；全部行完结时清零 source_csv 并按原发起人审计上下文记 1 条 link.bulk_import 审计。
*/
func (s *Store) ProcessChunk(
	ctx context.Context,
	tenantID, jobID int64,
	chunk []ParsedRow,
	isFinalChunk bool,
	now time.Time,
) (ImportJob, ChunkOutcome, error) {
	if tenantID <= 0 || jobID <= 0 {
		return ImportJob{}, ChunkOutcome{}, ErrNotFound
	}

	var (
		updatedJob ImportJob
		outcome    ChunkOutcome
	)

	err := pgtx.WithTenantTx(ctx, s.db, tenantID, nil, func(tx *sql.Tx) error {
		cur, lockErr := scanImportJob(tx.QueryRowContext(ctx, lockImportJobForUpdateSQL, jobID, tenantID))
		if lockErr != nil {
			if errors.Is(lockErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("process import chunk: lock job: %w", lockErr)
		}
		if cur.Status.Terminal() {
			updatedJob = cur
			outcome = ChunkOutcome{Completed: true}
			return nil
		}

		pending := make([]ParsedRow, 0, len(chunk))
		newLastRow := cur.LastProcessedRow
		for _, row := range chunk {
			if row.RowNumber > newLastRow {
				newLastRow = row.RowNumber
			}
			if row.RowNumber > cur.LastProcessedRow {
				pending = append(pending, row)
			}
		}

		if len(pending) == 0 && !isFinalChunk {
			updatedJob = cur
			return nil
		}

		validRows := make([]ValidatedRow, 0, len(pending))
		failures := make([]RowFailure, 0)
		for _, row := range pending {
			vr, failure := ValidateRow(row, now)
			if failure != nil {
				failures = append(failures, *failure)
				continue
			}
			validRows = append(validRows, vr)
		}

		var createdLinks []link.Link
		if len(validRows) > 0 {
			var (
				linkQuota      int
				effectiveUsage int
			)
			if qErr := tx.QueryRowContext(ctx, lockTenantQuotaForBulkImportSQL, tenantID).Scan(&linkQuota, &effectiveUsage); qErr != nil {
				if errors.Is(qErr, sql.ErrNoRows) {
					return tenant.ErrNotFound
				}
				return fmt.Errorf("process import chunk: lock tenant quota: %w", qErr)
			}

			tagMap, tagErr := loadTagsForBulkImportTx(ctx, tx, tenantID, collectUniqueLowerTags(validRows))
			if tagErr != nil {
				return tagErr
			}

			admitted := make([]admittedImportRow, 0, len(validRows))
			remaining := max(linkQuota-effectiveUsage, 0)
			for _, vr := range validRows {
				resolvedTags, missingTag := resolveRowTags(vr.TagNames, tagMap)
				if missingTag != "" {
					failures = append(failures, newRowFailureFromValidated(vr, "TAG_NOT_FOUND", "tag not found: "+missingTag))
					continue
				}
				if len(admitted) >= remaining {
					failures = append(failures, newRowFailureFromValidated(vr, "LINK_QUOTA_EXCEEDED", link.ErrQuotaExceeded.Error()))
					continue
				}
				admitted = append(admitted, admittedImportRow{
					row:  vr,
					tags: resolvedTags,
				})
			}

			if len(admitted) > 0 {
				inserted, linkTagsToInsert, insErr := insertAdmittedLinksBatchTx(ctx, tx, tenantID, cur.CreatedBy, admitted)
				if insErr != nil {
					return insErr
				}
				createdLinks = inserted

				if len(createdLinks) > 0 {
					if _, uErr := tx.ExecContext(ctx, consumeTenantLinkQuotaBatchSQL, tenantID, len(createdLinks)); uErr != nil {
						return fmt.Errorf("process import chunk: consume quota: %w", uErr)
					}
					if len(linkTagsToInsert.linkIDs) > 0 {
						if _, tErr := tx.ExecContext(ctx, insertLinkTagsBatchUnnestSQL, tenantID, linkTagsToInsert.linkIDs, linkTagsToInsert.tagIDs); tErr != nil {
							return fmt.Errorf("process import chunk: insert link_tags: %w", tErr)
						}
					}
					if len(s.txHooks) > 0 {
						if hErr := pgtx.DispatchHooks(ctx, tx, s.txHooks, link.BulkCreatedEvent{
							TenantID: tenantID,
							Links:    createdLinks,
						}); hErr != nil {
							return fmt.Errorf("process import chunk: dispatch hooks: %w", hErr)
						}
					}
				}
			}
		}

		if len(failures) > 0 {
			if fErr := insertImportFailuresBatchTx(ctx, tx, tenantID, jobID, failures); fErr != nil {
				return fErr
			}
		}

		deltaSucceeded := len(createdLinks)
		deltaFailed := len(failures)
		newSucceeded := cur.SucceededRows + deltaSucceeded
		newFailed := cur.FailedRows + deltaFailed
		newProcessed := newSucceeded + newFailed
		if newProcessed > cur.TotalRows {
			return fmt.Errorf("process import chunk: processed_rows (%d) exceeds total_rows (%d)", newProcessed, cur.TotalRows)
		}

		completed := isFinalChunk || newProcessed >= cur.TotalRows
		var (
			nextJob ImportJob
			updErr  error
		)
		if completed {
			nextJob, updErr = scanImportJob(tx.QueryRowContext(ctx, completeImportJobSQL,
				newProcessed, newSucceeded, newFailed, newLastRow, jobID, tenantID,
			))
		} else {
			nextJob, updErr = scanImportJob(tx.QueryRowContext(ctx, updateImportJobChunkProgressSQL,
				newProcessed, newSucceeded, newFailed, newLastRow, jobID, tenantID,
			))
		}
		if updErr != nil {
			return fmt.Errorf("process import chunk: update job: %w", updErr)
		}

		if completed {
			auditCtx := restoreInitiatorAuditCtx(ctx, cur)
			if aErr := pgtx.InsertAuditLog(auditCtx, tx, tenantID, 0, audit.ActionLinkBulkImport, audit.TargetImportJob, strconv.FormatInt(cur.ID, 10), map[string]any{
				"import_job_id":  cur.ID,
				"filename":       cur.Filename,
				"status":         string(StatusCompleted),
				"total_rows":     cur.TotalRows,
				"processed_rows": newProcessed,
				"succeeded_rows": newSucceeded,
				"failed_rows":    newFailed,
			}); aErr != nil {
				return fmt.Errorf("process import chunk: %w", aErr)
			}
		}

		updatedJob = nextJob
		outcome = ChunkOutcome{
			Processed:    deltaSucceeded + deltaFailed,
			Succeeded:    deltaSucceeded,
			Failed:       deltaFailed,
			Completed:    completed,
			Transitioned: completed,
		}
		return nil
	})
	if err != nil {
		return ImportJob{}, ChunkOutcome{}, err
	}
	return updatedJob, outcome, nil
}

// FailImportJob 把活跃导入任务标记为 failed、清理 source_csv，并在同一租户事务内记录失败摘要审计。
func (s *Store) FailImportJob(ctx context.Context, tenantID, jobID int64, errMsg string) (ImportJob, bool, error) {
	if tenantID <= 0 || jobID <= 0 {
		return ImportJob{}, false, ErrNotFound
	}
	cleanMsg := sanitizeDBText(strings.TrimSpace(errMsg), maxJobErrorMsgLen)
	if cleanMsg == "" {
		cleanMsg = "import job failed"
	}

	var (
		out          ImportJob
		transitioned bool
	)
	err := pgtx.WithTenantTx(ctx, s.db, tenantID, nil, func(tx *sql.Tx) error {
		cur, lockErr := scanImportJob(tx.QueryRowContext(ctx, lockImportJobForUpdateSQL, jobID, tenantID))
		if lockErr != nil {
			if errors.Is(lockErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("fail import job: lock job: %w", lockErr)
		}
		if cur.Status.Terminal() {
			out = cur
			return nil
		}

		updated, updErr := scanImportJob(tx.QueryRowContext(ctx, failImportJobSQL, cleanMsg, jobID, tenantID))
		if updErr != nil {
			return fmt.Errorf("fail import job: update: %w", updErr)
		}
		auditCtx := restoreInitiatorAuditCtx(ctx, cur)
		if aErr := pgtx.InsertAuditLog(auditCtx, tx, tenantID, 0, audit.ActionLinkBulkImport, audit.TargetImportJob, strconv.FormatInt(cur.ID, 10), map[string]any{
			"import_job_id":  cur.ID,
			"filename":       cur.Filename,
			"status":         string(StatusFailed),
			"error_message":  cleanMsg,
			"total_rows":     cur.TotalRows,
			"processed_rows": cur.ProcessedRows,
			"succeeded_rows": cur.SucceededRows,
			"failed_rows":    cur.FailedRows,
		}); aErr != nil {
			return fmt.Errorf("fail import job: %w", aErr)
		}
		out = updated
		transitioned = true
		return nil
	})
	if err != nil {
		return ImportJob{}, false, err
	}
	return out, transitioned, nil
}

// CleanupStaleImportJobs 以表所有者分批将长时间无进展的活跃导入任务转为 failed 并释放 source_csv，
// 同时为每条流转为终态的任务补齐系统/发起人审计日志。
func (s *Store) CleanupStaleImportJobs(ctx context.Context, staleBefore time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, fmt.Errorf("cleanup stale import jobs: limit must be positive")
	}
	var affected int64
	err := pgtx.WithTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		cleaned, qErr := cleanupStaleRowsTx(ctx, tx, staleBefore, limit)
		if qErr != nil {
			return qErr
		}
		for _, item := range cleaned {
			auditCtx := audit.EnsureMeta(restoreInitiatorAuditCtx(ctx, item), audit.SystemMeta("cleanup:import_jobs"))
			if aErr := pgtx.InsertAuditLog(auditCtx, tx, item.TenantID, 0, audit.ActionLinkBulkImport, audit.TargetImportJob, strconv.FormatInt(item.ID, 10), map[string]any{
				"import_job_id":  item.ID,
				"filename":       item.Filename,
				"status":         string(StatusFailed),
				"error_message":  item.ErrorMessage,
				"reason":         "stale_timeout",
				"total_rows":     item.TotalRows,
				"processed_rows": item.ProcessedRows,
				"succeeded_rows": item.SucceededRows,
				"failed_rows":    item.FailedRows,
			}); aErr != nil {
				return fmt.Errorf("cleanup stale import jobs: %w", aErr)
			}
		}
		affected = int64(len(cleaned))
		return nil
	})
	return affected, err
}

func cleanupStaleRowsTx(ctx context.Context, tx *sql.Tx, staleBefore time.Time, limit int) ([]ImportJob, error) {
	rows, err := tx.QueryContext(ctx, cleanupStaleImportJobsSQL, staleBefore.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("cleanup stale import jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var cleaned []ImportJob
	for rows.Next() {
		item, scanErr := scanImportJob(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("cleanup stale import jobs: scan: %w", scanErr)
		}
		cleaned = append(cleaned, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cleanup stale import jobs: iterate: %w", err)
	}
	return cleaned, nil
}

// CleanupExpiredImportJobs 以表所有者分批删除已过保留期的终态导入任务及其行级失败明细。
func (s *Store) CleanupExpiredImportJobs(ctx context.Context, expiredBefore time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, fmt.Errorf("cleanup expired import jobs: limit must be positive")
	}
	var deleted int64
	err := pgtx.WithTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		if qErr := tx.QueryRowContext(ctx, cleanupExpiredImportJobsSQL, expiredBefore.UTC(), limit).Scan(&deleted); qErr != nil {
			return fmt.Errorf("cleanup expired import jobs: %w", qErr)
		}
		return nil
	})
	return deleted, err
}

// PurgeTenantBatch 按子表到父表顺序分批物理删除已解散租户的导入行错误明细与导入作业。
func (s *Store) PurgeTenantBatch(ctx context.Context, tenantID int64, limit int) (int64, error) {
	return pgtx.PurgeTenantBatchSQL(ctx, s.db, "purge bulkimport tenant batch", []string{
		`DELETE FROM import_job_errors
WHERE id IN (
    SELECT id FROM import_job_errors WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`,
		`DELETE FROM import_jobs
WHERE id IN (
    SELECT id FROM import_jobs WHERE tenant_id = $1 ORDER BY id ASC LIMIT $2
)`,
	}, tenantID, limit)
}

type admittedImportRow struct {
	row  ValidatedRow
	tags []link.TagSummary
}

type batchLinkTags struct {
	linkIDs []int64
	tagIDs  []int64
}

func loadTagsForBulkImportTx(ctx context.Context, tx *sql.Tx, tenantID int64, lowerNames []string) (map[string]link.TagSummary, error) {
	if len(lowerNames) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, lockTagsByLowerNameForBulkImportSQL, tenantID, lowerNames)
	if err != nil {
		return nil, fmt.Errorf("process import chunk: load tags: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]link.TagSummary, len(lowerNames))
	for rows.Next() {
		var (
			id    int64
			name  string
			color string
		)
		if scanErr := rows.Scan(&id, &name, &color); scanErr != nil {
			return nil, fmt.Errorf("process import chunk: scan tag: %w", scanErr)
		}
		out[strings.ToLower(name)] = link.TagSummary{
			ID:    id,
			Name:  name,
			Color: link.TagColor(color),
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("process import chunk: iterate tags: %w", err)
	}
	return out, nil
}

func resolveRowTags(names []string, tagMap map[string]link.TagSummary) ([]link.TagSummary, string) {
	if len(names) == 0 {
		return nil, ""
	}
	resolved := make([]link.TagSummary, 0, len(names))
	for _, name := range names {
		ts, ok := tagMap[strings.ToLower(name)]
		if !ok {
			return nil, name
		}
		resolved = append(resolved, ts)
	}
	return resolved, ""
}

func insertAdmittedLinksBatchTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID int64,
	createdBy *int64,
	admitted []admittedImportRow,
) ([]link.Link, batchLinkTags, error) {
	var createdByCol sql.NullInt64
	if createdBy != nil {
		createdByCol = sql.NullInt64{Int64: *createdBy, Valid: true}
	}

	pending := slices.Clone(admitted)
	createdLinks := make([]link.Link, 0, len(admitted))
	var tagPairs batchLinkTags

	for attempt := 0; attempt < maxBatchCodeAttempts && len(pending) > 0; attempt++ {
		codes := make([]string, len(pending))
		urls := make([]string, len(pending))
		titles := make([]string, len(pending))
		expires := make([]sql.NullTime, len(pending))

		byCode := make(map[string]admittedImportRow, len(pending))
		for i, item := range pending {
			code, genErr := uniqueBatchCode(byCode)
			if genErr != nil {
				return nil, batchLinkTags{}, fmt.Errorf("process import chunk: %w", genErr)
			}
			codes[i] = code
			urls[i] = item.row.URL
			titles[i] = item.row.Title
			if item.row.ExpiresAt != nil {
				expires[i] = sql.NullTime{Time: item.row.ExpiresAt.UTC(), Valid: true}
			}
			byCode[code] = item
		}

		insertedCodes, batchErr := func() (map[string]struct{}, error) {
			rows, qErr := tx.QueryContext(ctx, insertLinksBatchUnnestSQL, tenantID, createdByCol, codes, urls, titles, expires)
			if qErr != nil {
				return nil, fmt.Errorf("process import chunk: insert links batch: %w", qErr)
			}
			defer func() { _ = rows.Close() }()

			codesSet := make(map[string]struct{}, len(pending))
			for rows.Next() {
				var (
					id        int64
					code      string
					rawURL    string
					title     string
					exp       sql.NullTime
					createdAt time.Time
					version   int
				)
				if scanErr := rows.Scan(&id, &code, &rawURL, &title, &exp, &createdAt, &version); scanErr != nil {
					return nil, fmt.Errorf("process import chunk: scan inserted links: %w", scanErr)
				}
				codesSet[code] = struct{}{}
				src := byCode[code]
				var tagIDs []int64
				if len(src.tags) > 0 {
					tagIDs = make([]int64, len(src.tags))
					for idx, ts := range src.tags {
						tagIDs[idx] = ts.ID
						tagPairs.linkIDs = append(tagPairs.linkIDs, id)
						tagPairs.tagIDs = append(tagPairs.tagIDs, ts.ID)
					}
					slices.Sort(tagIDs)
				}
				createdLinks = append(createdLinks, link.Link{
					ID:        id,
					Code:      code,
					URL:       rawURL,
					Title:     title,
					ExpiresAt: pgdb.NullTimeUTC(exp),
					CreatedAt: createdAt.UTC(),
					TenantID:  tenantID,
					CreatedBy: createdBy,
					Version:   version,
					TagIDs:    tagIDs,
					Tags:      src.tags,
				})
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				return nil, fmt.Errorf("process import chunk: iterate inserted links: %w", rowsErr)
			}
			return codesSet, nil
		}()
		if batchErr != nil {
			return nil, batchLinkTags{}, batchErr
		}

		if len(insertedCodes) == len(pending) {
			return createdLinks, tagPairs, nil
		}
		nextPending := pending[:0]
		for _, code := range codes {
			if _, ok := insertedCodes[code]; !ok {
				nextPending = append(nextPending, byCode[code])
			}
		}
		pending = nextPending
	}

	return nil, batchLinkTags{}, fmt.Errorf("process import chunk: code collision persisted after %d attempts", maxBatchCodeAttempts)
}

func uniqueBatchCode(used map[string]admittedImportRow) (string, error) {
	for range maxBatchCodeAttempts {
		code, err := link.GenerateCode()
		if err != nil {
			return "", err
		}
		if _, exists := used[code]; !exists {
			return code, nil
		}
	}
	return "", errors.New("failed to generate unique batch code")
}

func insertImportFailuresBatchTx(ctx context.Context, tx *sql.Tx, tenantID, jobID int64, failures []RowFailure) error {
	rowNums := make([]int32, len(failures))
	rawURLs := make([]string, len(failures))
	rawTitles := make([]string, len(failures))
	rawExpires := make([]string, len(failures))
	rawTags := make([]string, len(failures))
	errCodes := make([]string, len(failures))
	errMsgs := make([]string, len(failures))

	for i, f := range failures {
		rowNums[i] = int32(f.RowNumber)
		rawURLs[i] = sanitizeDBText(f.RawURL, maxStoredURLLen)
		rawTitles[i] = sanitizeDBText(f.RawTitle, maxStoredFieldLen)
		rawExpires[i] = sanitizeDBText(f.RawExpires, maxStoredFieldLen)
		rawTags[i] = sanitizeDBText(f.RawTags, maxStoredFieldLen)
		code := sanitizeDBText(f.ErrorCode, maxErrorCodeLen)
		if code == "" {
			code = CodeInvalidImportCSV
		}
		msg := sanitizeDBText(f.ErrorMessage, maxErrorMsgLen)
		if msg == "" {
			msg = "invalid import row"
		}
		errCodes[i] = code
		errMsgs[i] = msg
	}

	if _, err := tx.ExecContext(ctx, insertImportJobErrorsBatchSQL,
		tenantID, jobID, rowNums, rawURLs, rawTitles, rawExpires, rawTags, errCodes, errMsgs,
	); err != nil {
		return fmt.Errorf("process import chunk: insert row failures: %w", err)
	}
	return nil
}

func newRowFailureFromValidated(vr ValidatedRow, code, message string) RowFailure {
	return *newRowFailure(ParsedRow{
		RowNumber:  vr.RowNumber,
		RawURL:     vr.RawURL,
		RawTitle:   vr.RawTitle,
		RawExpires: vr.RawExpires,
		RawTags:    vr.RawTags,
	}, code, message)
}

func restoreInitiatorAuditCtx(ctx context.Context, j ImportJob) context.Context {
	meta := audit.Meta{
		ActorKind: audit.ActorKind(j.ActorKind),
		ActorID:   j.ActorID,
		RequestID: j.RequestID,
	}
	if audit.ValidateMeta(meta) == nil {
		return audit.WithMeta(ctx, meta)
	}
	return ctx
}
