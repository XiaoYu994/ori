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

	ensureMonthlyPartitionSQL = `SELECT ori_ensure_monthly_partition($1, $2, $3)`
	dropMonthlyPartitionSQL   = `SELECT ori_drop_monthly_partition($1, $2, $3)`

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
	year := monthStart.Year()
	month := int(monthStart.Month())
	childName := fmt.Sprintf("%s_%04d_%02d", spec.name, year, month)
	if spec.keyKind != PartitionKeyDate && spec.keyKind != PartitionKeyTimestamptz {
		return false, fmt.Errorf("ensure partition %s: unknown key kind %d", childName, spec.keyKind)
	}

	var created bool
	err := WithTx(ctx, db, nil, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, ensureMonthlyPartitionSQL, spec.name, year, month).Scan(&created); err != nil {
			if pgdb.IsUniqueViolation(err) || pgdb.IsDuplicateTable(err) {
				created = false
				return nil
			}
			return fmt.Errorf("ensure partition %s: %w", childName, err)
		}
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

type expiredMonthlyPartition struct {
	name  string
	year  int
	month int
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
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			return dropped, errors.Join(errs...)
		}
		didDrop, err := dropSinglePartition(ctx, db, spec.name, cand)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if didDrop {
			dropped++
		}
	}
	return dropped, errors.Join(errs...)
}

func listExpiredPartitions(ctx context.Context, db *sql.DB, spec PartitionSpec, cutoff time.Time) ([]expiredMonthlyPartition, error) {
	rows, err := db.QueryContext(ctx, listChildPartitionsSQL, spec.name)
	if err != nil {
		return nil, fmt.Errorf("list partitions for %s: %w", spec.name, err)
	}
	defer func() { _ = rows.Close() }()

	var candidates []expiredMonthlyPartition
	for rows.Next() {
		var childName string
		if err := rows.Scan(&childName); err != nil {
			return nil, fmt.Errorf("scan partition for %s: %w", spec.name, err)
		}
		year, month, monthEnd, ok := parseMonthlyPartition(spec.pattern, childName)
		if !ok {
			// 非 YYYY_MM 格式（例如 *_default）一律跳过，绝不误删兜底分区。
			continue
		}
		if !monthEnd.After(cutoff) {
			candidates = append(candidates, expiredMonthlyPartition{name: childName, year: year, month: month})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate partitions for %s: %w", spec.name, err)
	}
	return candidates, nil
}

func parseMonthlyPartition(pattern *regexp.Regexp, childName string) (year, month int, monthEnd time.Time, ok bool) {
	m := pattern.FindStringSubmatch(childName)
	if m == nil {
		return 0, 0, time.Time{}, false
	}
	year, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, 0, time.Time{}, false
	}
	month, err = strconv.Atoi(m[2])
	if err != nil || month < 1 || month > 12 {
		return 0, 0, time.Time{}, false
	}
	return year, month, time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0), true
}

func parseMonthlyPartitionEnd(pattern *regexp.Regexp, childName string) (time.Time, bool) {
	_, _, monthEnd, ok := parseMonthlyPartition(pattern, childName)
	return monthEnd, ok
}

func dropSinglePartition(ctx context.Context, db *sql.DB, parentName string, part expiredMonthlyPartition) (bool, error) {
	var dropped bool
	err := WithTx(ctx, db, nil, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, dropMonthlyPartitionSQL, parentName, part.year, part.month).Scan(&dropped); err != nil {
			return fmt.Errorf("drop partition %s: %w", part.name, err)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return dropped, nil
}
