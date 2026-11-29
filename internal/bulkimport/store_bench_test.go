package bulkimport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const benchBase62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

func encodeBenchCode(seq int64) string {
	var buf [8]byte
	v := uint64(seq)
	for i := 7; i >= 0; i-- {
		buf[i] = benchBase62[v%62]
		v /= 62
	}
	return string(buf[:])
}

func TestDirectCopyFromBlockedByRLS(t *testing.T) {
	db, tenantID, _ := openTestDB(t)
	_ = db

	dsn := os.Getenv("TEST_DATABASE_URL")
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SET LOCAL ROLE ori_tenant`); err != nil {
		t.Fatalf("SET LOCAL ROLE ori_tenant: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, strconv.FormatInt(tenantID, 10)); err != nil {
		t.Fatalf("set_config tenant_id: %v", err)
	}

	_, copyErr := tx.CopyFrom(
		ctx,
		pgx.Identifier{"links"},
		[]string{"code", "url", "title", "tenant_id"},
		pgx.CopyFromRows([][]any{
			{encodeBenchCode(999999), "https://example.com/copy-rls", "CopyRLS", tenantID},
		}),
	)
	if copyErr == nil {
		t.Fatal("expected PostgreSQL to reject direct COPY FROM on RLS table as ori_tenant, got nil error")
	}
	var pgErr *pgconn.PgError
	if !errors.As(copyErr, &pgErr) {
		t.Fatalf("expected *pgconn.PgError, got %T: %v", copyErr, copyErr)
	}
	if pgErr.Code != "0A000" {
		t.Fatalf("PgError.Code = %q (%s), want 0A000 (feature_not_supported)", pgErr.Code, pgErr.Message)
	}
}

func BenchmarkBulkInsert(b *testing.B) {
	_, tenantID, _ := openTestDB(b)
	dsn := os.Getenv("TEST_DATABASE_URL")
	ctx := context.Background()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		b.Fatalf("pgx.Connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	if _, err := conn.Exec(ctx, `UPDATE tenants SET link_quota = 1000000000 WHERE id = $1`, tenantID); err != nil {
		b.Fatalf("raise tenant quota: %v", err)
	}

	for _, rowsCount := range []int{100, 1000} {
		b.Run(fmt.Sprintf("rows=%d", rowsCount), func(b *testing.B) {
			seq := int64(rowsCount) * 100000

			resetLinks := func() {
				b.StopTimer()
				if _, err := conn.Exec(ctx, `TRUNCATE links RESTART IDENTITY`); err != nil {
					b.Fatalf("truncate links: %v", err)
				}
				b.StartTimer()
			}

			b.Run("RowByRowRLS", func(b *testing.B) {
				resetLinks()
				b.ReportAllocs()
				for range b.N {
					tx, err := conn.Begin(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Exec(ctx, `SET LOCAL ROLE ori_tenant`); err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, strconv.FormatInt(tenantID, 10)); err != nil {
						b.Fatal(err)
					}
					for r := range rowsCount {
						seq++
						if _, err := tx.Exec(ctx,
							`INSERT INTO links (code, url, title, tenant_id) VALUES ($1, $2, $3, $4)`,
							encodeBenchCode(seq),
							fmt.Sprintf("https://example.com/bench/%d", r),
							"Bench",
							tenantID,
						); err != nil {
							_ = tx.Rollback(ctx)
							b.Fatal(err)
						}
					}
					if err := tx.Commit(ctx); err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("UnnestBatchRLS", func(b *testing.B) {
				resetLinks()
				codes := make([]string, rowsCount)
				urls := make([]string, rowsCount)
				titles := make([]string, rowsCount)
				for r := range rowsCount {
					urls[r] = fmt.Sprintf("https://example.com/bench/%d", r)
					titles[r] = "Bench"
				}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					for r := range rowsCount {
						seq++
						codes[r] = encodeBenchCode(seq)
					}
					tx, err := conn.Begin(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Exec(ctx, `SET LOCAL ROLE ori_tenant`); err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, strconv.FormatInt(tenantID, 10)); err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Exec(ctx,
						`INSERT INTO links (code, url, title, tenant_id)
SELECT u.code, u.url, u.title, $1
FROM unnest($2::text[], $3::text[], $4::text[]) AS u(code, url, title)`,
						tenantID, codes, urls, titles,
					); err != nil {
						_ = tx.Rollback(ctx)
						b.Fatal(err)
					}
					if err := tx.Commit(ctx); err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("CopyFromTempTableRLS", func(b *testing.B) {
				resetLinks()
				copyRows := make([][]any, rowsCount)
				for r := range rowsCount {
					copyRows[r] = []any{"", fmt.Sprintf("https://example.com/bench/%d", r), "Bench"}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					for r := range rowsCount {
						seq++
						copyRows[r][0] = encodeBenchCode(seq)
					}
					tx, err := conn.Begin(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Exec(ctx, `SET LOCAL ROLE ori_tenant`); err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, strconv.FormatInt(tenantID, 10)); err != nil {
						b.Fatal(err)
					}
					if _, err := tx.Exec(ctx, `CREATE TEMP TABLE tmp_bulk_links (code TEXT NOT NULL, url TEXT NOT NULL, title TEXT NOT NULL) ON COMMIT DROP`); err != nil {
						_ = tx.Rollback(ctx)
						b.Fatal(err)
					}
					if _, err := tx.CopyFrom(ctx, pgx.Identifier{"tmp_bulk_links"}, []string{"code", "url", "title"}, pgx.CopyFromRows(copyRows)); err != nil {
						_ = tx.Rollback(ctx)
						b.Fatal(err)
					}
					if _, err := tx.Exec(ctx, `INSERT INTO links (code, url, title, tenant_id) SELECT code, url, title, $1 FROM tmp_bulk_links`, tenantID); err != nil {
						_ = tx.Rollback(ctx)
						b.Fatal(err)
					}
					if err := tx.Commit(ctx); err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("CopyFromDirectOwner", func(b *testing.B) {
				resetLinks()
				copyRows := make([][]any, rowsCount)
				for r := range rowsCount {
					copyRows[r] = []any{"", fmt.Sprintf("https://example.com/bench/%d", r), "Bench", tenantID}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					for r := range rowsCount {
						seq++
						copyRows[r][0] = encodeBenchCode(seq)
					}
					tx, err := conn.Begin(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := tx.CopyFrom(ctx, pgx.Identifier{"links"}, []string{"code", "url", "title", "tenant_id"}, pgx.CopyFromRows(copyRows)); err != nil {
						_ = tx.Rollback(ctx)
						b.Fatal(err)
					}
					if err := tx.Commit(ctx); err != nil {
						b.Fatal(err)
					}
				}
			})

			_ = strings.Builder{}
		})
	}
}
