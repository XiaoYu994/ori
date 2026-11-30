package pgtx

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"ori/internal/platform/pgdb"
)

// PartitionKeyKind 描述按月范围分区表的主分区键类型。
type PartitionKeyKind int

const (
	// PartitionKeyDate 用于 DATE 类型按月分区（如 2026-11-01 .. 2026-12-01）。
	PartitionKeyDate PartitionKeyKind = iota + 1
	// PartitionKeyTimestamptz 用于 TIMESTAMPTZ 类型按月分区（UTC 零点界限）。
	PartitionKeyTimestamptz

	partitionLockTimeoutSQL = `SET LOCAL lock_timeout = '3s'`

	listChildPartitionsSQL = `SELECT c.relname
FROM pg_inherits i
JOIN pg_class p ON p.oid = i.inhparent
JOIN pg_namespace pn ON pn.oid = p.relnamespace
JOIN pg_class c ON c.oid = i.inhrelid
WHERE pn.nspname = current_schema()
  AND p.relname = $1
ORDER BY c.relname`
)

// PartitionSpec 描述一张需要按月自动建表与过期整月淘汰的分区父表。
type PartitionSpec struct {
	name    string
	keyKind PartitionKeyKind
	pattern *regexp.Regexp
}

// NewPartitionSpec 为指定分区父表构造月分区维护描述，编译严格 YYYY_MM 子表名正则以隔离 *_default。
func NewPartitionSpec(name string, keyKind PartitionKeyKind) PartitionSpec {
	return PartitionSpec{
		name:    name,
		keyKind: keyKind,
		pattern: regexp.MustCompile(`^` + regexp.QuoteMeta(name) + `_(\d{4})_(\d{2})$`),
	}
}

// UTCMonthStart 返回 t 所在 UTC 自然月的 1 号零点。
func UTCMonthStart(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// UTCDayStart 返回 t 所在 UTC 自然日的零点。
func UTCDayStart(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

/*
EnsureMonthlyPartitions 为 specs 预创建从当月起到未来 monthsAhead 个月的月分区。
每条 DDL 在独立事务内设置 SET LOCAL lock_timeout = '3s' 并使用 CREATE TABLE IF NOT EXISTS，
避免长期等锁拖垮在线流量，且支持多副本并发幂等重跑。
*/
func EnsureMonthlyPartitions(ctx context.Context, db *sql.DB, specs []PartitionSpec, now time.Time, monthsAhead int) (int, error) {
	if monthsAhead < 0 {
		return 0, fmt.Errorf("ensure monthly partitions: negative monthsAhead %d", monthsAhead)
	}
	base := UTCMonthStart(now)
	var (
		created int
		errs    []error
	)
	for _, spec := range specs {
		for offset := 0; offset <= monthsAhead; offset++ {
			if err := ctx.Err(); err != nil {
				errs = append(errs, err)
				return created, errors.Join(errs...)
			}
			monthStart := base.AddDate(0, offset, 0)
			didCreate, err := ensureSingleMonthPartition(ctx, db, spec, monthStart)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if didCreate {
				created++
			}
		}
	}
	return created, errors.Join(errs...)
}

func ensureSingleMonthPartition(ctx context.Context, db *sql.DB, spec PartitionSpec, monthStart time.Time) (bool, error) {
	monthEnd := monthStart.AddDate(0, 1, 0)
	childName := fmt.Sprintf("%s_%04d_%02d", spec.name, monthStart.Year(), int(monthStart.Month()))

	var fromLiteral, toLiteral string
	switch spec.keyKind {
	case PartitionKeyDate:
		fromLiteral = monthStart.Format("2006-01-02")
		toLiteral = monthEnd.Format("2006-01-02")
	case PartitionKeyTimestamptz:
		fromLiteral = monthStart.Format("2006-01-02 15:04:05+00")
		toLiteral = monthEnd.Format("2006-01-02 15:04:05+00")
	default:
		return false, fmt.Errorf("ensure partition %s: unknown key kind %d", childName, spec.keyKind)
	}

	created := false
	err := WithTx(ctx, db, nil, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, partitionLockTimeoutSQL); err != nil {
			return fmt.Errorf("ensure partition %s: lock_timeout: %w", childName, err)
		}
		// 对同一月子表名加事务级 advisory lock 串行化并发建表，且先置 lock_timeout 避免长期等锁。
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, childName); err != nil {
			return fmt.Errorf("ensure partition %s: advisory lock: %w", childName, err)
		}
		var existing sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1)`, childName).Scan(&existing); err != nil {
			return fmt.Errorf("ensure partition %s: check exists: %w", childName, err)
		}
		if existing.Valid {
			return nil
		}
		ddl := fmt.Sprintf(
			`CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s')`,
			childName, spec.name, fromLiteral, toLiteral,
		)
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			if pgdb.IsUniqueViolation(err) || pgdb.IsDuplicateTable(err) {
				return nil
			}
			return fmt.Errorf("ensure partition %s: create: %w", childName, err)
		}
		created = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return created, nil
}

/*
DropExpiredMonthlyPartitions 按天数保留期整月 DROP TABLE 过期月分区。
只有整个分区上界 monthEnd <= cutoff 的历史 YYYY_MM 月分区才会被删除；*_default 兜底分区永不删除。
*/
func DropExpiredMonthlyPartitions(ctx context.Context, db *sql.DB, specs []PartitionSpec, now time.Time, retentionDays int) (int64, error) {
	if retentionDays <= 0 {
		return 0, fmt.Errorf("drop expired partitions: retentionDays must be positive, got %d", retentionDays)
	}
	cutoff := UTCDayStart(now).AddDate(0, 0, -retentionDays)

	var (
		dropped int64
		errs    []error
	)
	for _, spec := range specs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			return dropped, errors.Join(errs...)
		}
		n, err := dropExpiredForSpec(ctx, db, spec, cutoff)
		dropped += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	return dropped, errors.Join(errs...)
}

func dropExpiredForSpec(ctx context.Context, db *sql.DB, spec PartitionSpec, cutoff time.Time) (int64, error) {
	candidates, err := listExpiredPartitions(ctx, db, spec, cutoff)
	if err != nil {
		return 0, err
	}

	var (
		dropped int64
		errs    []error
	)
	for _, childName := range candidates {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			return dropped, errors.Join(errs...)
		}
		if err := dropSinglePartition(ctx, db, childName); err != nil {
			errs = append(errs, err)
			continue
		}
		dropped++
	}
	return dropped, errors.Join(errs...)
}

func listExpiredPartitions(ctx context.Context, db *sql.DB, spec PartitionSpec, cutoff time.Time) ([]string, error) {
	rows, err := db.QueryContext(ctx, listChildPartitionsSQL, spec.name)
	if err != nil {
		return nil, fmt.Errorf("list partitions for %s: %w", spec.name, err)
	}
	defer func() { _ = rows.Close() }()

	var candidates []string
	for rows.Next() {
		var childName string
		if err := rows.Scan(&childName); err != nil {
			return nil, fmt.Errorf("scan partition for %s: %w", spec.name, err)
		}
		monthEnd, ok := parseMonthlyPartitionEnd(spec.pattern, childName)
		if !ok {
			// 非 YYYY_MM 格式（例如 *_default）一律跳过，绝不误删兜底分区。
			continue
		}
		if !monthEnd.After(cutoff) {
			candidates = append(candidates, childName)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate partitions for %s: %w", spec.name, err)
	}
	return candidates, nil
}

func parseMonthlyPartitionEnd(pattern *regexp.Regexp, childName string) (time.Time, bool) {
	m := pattern.FindStringSubmatch(childName)
	if m == nil {
		return time.Time{}, false
	}
	year, err := strconv.Atoi(m[1])
	if err != nil {
		return time.Time{}, false
	}
	month, err := strconv.Atoi(m[2])
	if err != nil || month < 1 || month > 12 {
		return time.Time{}, false
	}
	return time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0), true
}

func dropSinglePartition(ctx context.Context, db *sql.DB, childName string) error {
	return WithTx(ctx, db, nil, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, partitionLockTimeoutSQL); err != nil {
			return fmt.Errorf("drop partition %s: lock_timeout: %w", childName, err)
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+childName); err != nil {
			return fmt.Errorf("drop partition %s: %w", childName, err)
		}
		return nil
	})
}
