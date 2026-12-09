package linkpg

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"ori/internal/link"
	"ori/internal/pgtx"
)

type scriptedDB struct {
	mu      sync.Mutex
	queries []string
	onQuery func(query string, args []driver.NamedValue) (driver.Rows, error)
	onExec  func(query string, args []driver.NamedValue) (driver.Result, error)
}

func (s *scriptedDB) openDB(t *testing.T) *sql.DB {
	t.Helper()
	db := sql.OpenDB(&scriptedConnector{s: s})
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func (s *scriptedDB) record(q string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, q)
}

func (s *scriptedDB) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.queries)
}

type scriptedConnector struct{ s *scriptedDB }

func (c *scriptedConnector) Connect(context.Context) (driver.Conn, error) {
	return &scriptedConn{s: c.s}, nil
}

func (c *scriptedConnector) Driver() driver.Driver { return scriptedDriver{} }

type scriptedDriver struct{}

func (scriptedDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("scriptedDriver.Open not supported")
}

type scriptedConn struct{ s *scriptedDB }

func (c *scriptedConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *scriptedConn) Close() error                        { return nil }
func (c *scriptedConn) Begin() (driver.Tx, error)           { return scriptedTx{}, nil }
func (c *scriptedConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return scriptedTx{}, nil
}
func (c *scriptedConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c *scriptedConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if isTenantSessionPrelude(query) {
		return driver.RowsAffected(0), nil
	}
	c.s.record(query)
	if c.s.onExec != nil {
		return c.s.onExec(query, args)
	}
	return driver.RowsAffected(1), nil
}

func (c *scriptedConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if isTenantSessionPrelude(query) {
		return newScriptedRows([]string{"val"}, [][]driver.Value{{""}}), nil
	}
	c.s.record(query)
	if c.s.onQuery != nil {
		return c.s.onQuery(query, args)
	}
	return newScriptedRows([]string{"col"}, nil), nil
}

func isTenantSessionPrelude(query string) bool {
	trimmed := strings.TrimSpace(query)
	return strings.HasPrefix(trimmed, "SET LOCAL ") || strings.Contains(trimmed, "set_config('app.tenant_id'")
}

type scriptedTx struct{}

func (scriptedTx) Commit() error   { return nil }
func (scriptedTx) Rollback() error { return nil }

type scriptedRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func newScriptedRows(cols []string, rows [][]driver.Value) *scriptedRows {
	return &scriptedRows{cols: cols, rows: rows}
}

func (r *scriptedRows) Columns() []string { return r.cols }
func (r *scriptedRows) Close() error      { return nil }
func (r *scriptedRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

type stubQuotaAllocator struct {
	reserveFn func(attempt int) error
	calls     int
}

func (a *stubQuotaAllocator) ReserveOne(context.Context, *sql.Tx, int64) error {
	a.calls++
	if a.reserveFn != nil {
		return a.reserveFn(a.calls)
	}
	return nil
}

func (a *stubQuotaAllocator) LockSnapshot(context.Context, *sql.Tx, int64) (pgtx.LinkQuotaSnapshot, error) {
	return pgtx.LinkQuotaSnapshot{}, nil
}

func (a *stubQuotaAllocator) ConsumeBatch(context.Context, *sql.Tx, int64, int) error {
	return nil
}

func TestSQLInvariantsDeadlocksIndexesAndSoftDelete(t *testing.T) {
	// 1. AB-BA 死锁修复：按主键严格升序 FOR UPDATE 先锁后改/删。
	for name, sqlText := range map[string]string{
		"softDeleteDomainLinksSQL":   softDeleteDomainLinksSQL,
		"softDeleteTenantDomainsSQL": softDeleteTenantDomainsSQL,
		"softDeleteTenantLinksSQL":   softDeleteTenantLinksSQL,
		"purgeTenantTagsBatchSQL":    purgeTenantTagsBatchSQL,
		"purgeTenantDomainsBatchSQL": purgeTenantDomainsBatchSQL,
	} {
		if !strings.Contains(sqlText, "ORDER BY id ASC") || !strings.Contains(sqlText, "FOR UPDATE") {
			t.Errorf("%s missing ascending PK FOR UPDATE lock:\n%s", name, sqlText)
		}
	}
	if !strings.Contains(purgeTenantLinkTagsBatchSQL, "ORDER BY link_id ASC, tag_id ASC") || !strings.Contains(purgeTenantLinkTagsBatchSQL, "FOR UPDATE") {
		t.Errorf("purgeTenantLinkTagsBatchSQL missing (link_id, tag_id) ASC FOR UPDATE lock:\n%s", purgeTenantLinkTagsBatchSQL)
	}

	// 2. domainJoin 与 cleanupTrashedLinksSQL 必须过滤 dm.deleted_at IS NULL。
	if !strings.Contains(domainJoin, "dm.deleted_at IS NULL") {
		t.Errorf("domainJoin missing dm.deleted_at IS NULL: %s", domainJoin)
	}
	if !strings.Contains(cleanupTrashedLinksSQL, "dm.deleted_at IS NULL") {
		t.Errorf("cleanupTrashedLinksSQL missing dm.deleted_at IS NULL:\n%s", cleanupTrashedLinksSQL)
	}

	// 3. 非 RLS 跨租户点查对齐 uq_links_domain_code（COALESCE(l.domain_id, 0)），
	// 租户 RLS 查询则保持原始 l.domain_id IS NULL / l.domain_id = $N（命中 idx_links_tenant_code / idx_links_tenant_domain_id）。
	if !strings.Contains(lockDefaultLinkForUpdateSQL, "COALESCE(l.domain_id, 0) = 0") {
		t.Errorf("lockDefaultLinkForUpdateSQL mismatch:\n%s", lockDefaultLinkForUpdateSQL)
	}
	if !strings.Contains(lockCustomLinkForUpdateSQL, "COALESCE(l.domain_id, 0) = $1") {
		t.Errorf("lockCustomLinkForUpdateSQL mismatch:\n%s", lockCustomLinkForUpdateSQL)
	}
	zero := int64(0)
	custom := int64(42)
	for _, tc := range []struct {
		name     string
		domainID *int64
		wantExpr string
	}{
		{name: "default", domainID: &zero, wantExpr: "AND l.domain_id IS NULL"},
		{name: "custom", domainID: &custom, wantExpr: "AND l.domain_id = $3"},
	} {
		getQ, _, err := buildGetForTenantQuery("promo", 7, tc.domainID, true)
		if err != nil || !strings.Contains(getQ, tc.wantExpr) || strings.Contains(getQ, "COALESCE(l.domain_id, 0)") {
			t.Errorf("buildGetForTenantQuery(%s) = (%s, %v), want %s without COALESCE", tc.name, getQ, err, tc.wantExpr)
		}
		lockQ, _, err := buildLockLinkForTenantQuery(lockLinkForTenantUpdateBaseSQL, "promo", 7, tc.domainID, true)
		if err != nil || !strings.Contains(lockQ, tc.wantExpr) || strings.Contains(lockQ, "COALESCE(l.domain_id, 0)") {
			t.Errorf("buildLockLinkForTenantQuery(%s) = (%s, %v), want %s without COALESCE", tc.name, lockQ, err, tc.wantExpr)
		}
		bulkQ, _, err := buildLockLinksForBulkQuery(7, []string{"promo"}, tc.domainID, false)
		if err != nil || !strings.Contains(bulkQ, tc.wantExpr) || strings.Contains(bulkQ, "COALESCE(l.domain_id, 0)") {
			t.Errorf("buildLockLinksForBulkQuery(%s) = (%s, %v), want %s without COALESCE", tc.name, bulkQ, err, tc.wantExpr)
		}
	}
	listQ, _, err := buildListLinksQuery(link.SortID, nil, 7, 20, "", &custom, "", nil, false, nil, "", true)
	if err != nil || !strings.Contains(listQ, "AND l.domain_id = $2") || strings.Contains(listQ, "COALESCE(l.domain_id, 0)") {
		t.Errorf("buildListLinksQuery should keep raw l.domain_id for idx_links_tenant_domain_id:\n%s", listQ)
	}

	// 4. CreateTag 租户锁与 GetDomainForVerify 基础 SQL 常量校验。
	if !strings.Contains(lockTenantForTagCreateSQL, "AND deleted_at IS NULL") {
		t.Errorf("lockTenantForTagCreateSQL missing soft-delete guard: %s", lockTenantForTagCreateSQL)
	}
	if strings.Contains(getDomainByIDForWorkerSQL, "FOR UPDATE") || !strings.Contains(lockDomainByIDForWorkerSQL, "FOR UPDATE") {
		t.Errorf("worker domain SQL constants invalid: get=%q lock=%q", getDomainByIDForWorkerSQL, lockDomainByIDForWorkerSQL)
	}
}

func assertDomainsLockedBeforeLinks(t *testing.T, queries []string) {
	t.Helper()
	domIdx := -1
	linkIdx := -1
	for i, q := range queries {
		if domIdx == -1 && strings.Contains(q, "FROM domains") && strings.Contains(q, "FOR SHARE") {
			domIdx = i
		}
		if linkIdx == -1 && strings.Contains(q, "FROM links") && strings.Contains(q, "FOR UPDATE") {
			linkIdx = i
		}
	}
	if domIdx == -1 || linkIdx == -1 || domIdx >= linkIdx {
		t.Fatalf("invalid lock order: domains FOR SHARE at %d, links FOR UPDATE at %d\nqueries:\n%s",
			domIdx, linkIdx, strings.Join(queries, "\n---\n"))
	}
}

func TestRestoreUpdateBulkUnbanLockOrderAndRejectInactiveDomains(t *testing.T) {
	ctx := testAuditCtx(context.Background())
	domID := int64(10)
	now := time.Now().UTC()

	for _, tc := range []struct {
		name    string
		status  string
		deleted bool
		wantErr error
	}{
		{name: "deleted domain", status: "verified", deleted: true, wantErr: link.ErrDomainNotFound},
		{name: "failed domain", status: "failed", deleted: false, wantErr: link.ErrDomainNotVerified},
		{name: "pending domain", status: "pending", deleted: false, wantErr: link.ErrDomainNotVerified},
	} {
		t.Run("Restore_"+tc.name, func(t *testing.T) {
			sdb := &scriptedDB{
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch {
					case strings.HasPrefix(query, peekTrashedLinkForTenantLifecycleBaseSQL):
						return newScriptedRows([]string{"id", "domain_id"}, [][]driver.Value{{int64(99), domID}}), nil
					case query == lockDomainForTenantShareSQL:
						return newScriptedRows([]string{"host", "status", "deleted"}, [][]driver.Value{{"go.acme.com", tc.status, tc.deleted}}), nil
					case strings.HasPrefix(query, lockTrashedLinkForTenantLifecycleBaseSQL):
						return newScriptedRows([]string{"id", "domain_id", "host", "url", "banned", "deleted"}, [][]driver.Value{{int64(99), domID, "", "https://a.example", false, true}}), nil
					default:
						t.Fatalf("unexpected query after domain rejection: %s", query)
						return nil, errors.New("unexpected")
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			if _, err := store.Restore(ctx, 1, "promo", nil); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Restore err = %v, want %v", err, tc.wantErr)
			}
			assertDomainsLockedBeforeLinks(t, sdb.recorded())
		})

		t.Run("Update_"+tc.name, func(t *testing.T) {
			sdb := &scriptedDB{
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch {
					case query == lockDomainForTenantShareSQL:
						return newScriptedRows([]string{"host", "status", "deleted"}, [][]driver.Value{{"go.acme.com", tc.status, tc.deleted}}), nil
					case strings.HasPrefix(query, lockLinkForTenantUpdateBaseSQL):
						return newScriptedRows([]string{"id", "domain_id", "host", "url", "banned", "version"}, [][]driver.Value{{int64(99), domID, "", "https://a.example", false, int64(1)}}), nil
					default:
						t.Fatalf("unexpected query after domain rejection: %s", query)
						return nil, errors.New("unexpected")
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			newURL := "https://a.example/new"
			if _, err := store.Update(ctx, 1, "promo", &domID, link.Update{URL: &newURL}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Update err = %v, want %v", err, tc.wantErr)
			}
			assertDomainsLockedBeforeLinks(t, sdb.recorded())
		})

		t.Run("BulkRestoreAndEnable_"+tc.name, func(t *testing.T) {
			for _, action := range []link.BulkAction{link.BulkActionRestore, link.BulkActionEnable} {
				var deletedAt driver.Value
				if action == link.BulkActionRestore {
					deletedAt = now
				}
				sdb := &scriptedDB{
					onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
						switch {
						case query == peekActiveBulkLinkDomainIDsSQL || query == peekTrashedBulkLinkDomainIDsSQL:
							return newScriptedRows([]string{"domain_id"}, [][]driver.Value{{domID}}), nil
						case query == lockTenantDomainsForShareSQL:
							return newScriptedRows([]string{"id", "host", "status", "deleted"}, [][]driver.Value{{domID, "go.acme.com", tc.status, tc.deleted}}), nil
						case strings.HasPrefix(query, lockLinksByCodesForBulkBaseSQL):
							return newScriptedRows(
								[]string{"id", "domain_id", "host", "code", "url", "title", "expires_at", "created_at", "tenant_id", "created_by", "version", "disabled_at", "deleted_at", "banned_at", "ban_reason", "ban_source"},
								[][]driver.Value{{int64(99), domID, "", "promo", "https://a.example", "", nil, now, int64(1), nil, int64(1), nil, deletedAt, nil, nil, nil}},
							), nil
						default:
							t.Fatalf("unexpected query during BulkAction(%s): %s", action, query)
							return nil, errors.New("unexpected")
						}
					},
				}
				store := NewStore(sdb.openDB(t))
				res, err := store.BulkAction(ctx, 1, link.BulkActionRequest{Action: action, Codes: []string{"promo"}})
				if err != nil {
					t.Fatalf("BulkAction(%s) err = %v", action, err)
				}
				if len(res.Succeeded) != 0 || len(res.Failed) != 1 || !errors.Is(res.Failed[0].Err, tc.wantErr) {
					t.Fatalf("BulkAction(%s) = %+v, want single failure %v", action, res, tc.wantErr)
				}
				assertDomainsLockedBeforeLinks(t, sdb.recorded())
			}
		})

		t.Run("Unban_"+tc.name, func(t *testing.T) {
			sdb := &scriptedDB{
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch query {
					case peekVerifiedDomainByHostSQL:
						return newScriptedRows([]string{"id", "tenant_id"}, nil), nil
					case existsActiveDomainByHostSQL:
						return newScriptedRows([]string{"exists"}, [][]driver.Value{{!tc.deleted}}), nil
					default:
						t.Fatalf("unexpected query after Unban domain rejection: %s", query)
						return nil, errors.New("unexpected")
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			if _, err := store.Unban(ctx, "go.acme.com", "promo"); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Unban err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestDeleteAndPermanentDeleteCacheTargetSemantics(t *testing.T) {
	ctx := testAuditCtx(context.Background())
	now := time.Now().UTC()
	domID := int64(10)

	cases := []struct {
		name          string
		linkDomainID  driver.Value
		domainDeleted bool
		domainHost    string
		wantHost      string
		wantCacheable bool
	}{
		{name: "default domain", linkDomainID: nil, wantHost: "", wantCacheable: true},
		{name: "active custom domain", linkDomainID: domID, domainDeleted: false, domainHost: "go.acme.com", wantHost: "go.acme.com", wantCacheable: true},
		{name: "soft-deleted custom domain", linkDomainID: domID, domainDeleted: true, domainHost: "go.acme.com", wantHost: "", wantCacheable: false},
	}

	for _, tc := range cases {
		t.Run("Delete_"+tc.name, func(t *testing.T) {
			sdb := &scriptedDB{
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch {
					case strings.HasPrefix(query, peekActiveLinkForTenantLifecycleBaseSQL):
						return newScriptedRows([]string{"id", "domain_id"}, [][]driver.Value{{int64(7), tc.linkDomainID}}), nil
					case query == lockDomainForTenantShareSQL:
						return newScriptedRows([]string{"host", "status", "deleted"}, [][]driver.Value{{tc.domainHost, "verified", tc.domainDeleted}}), nil
					case strings.HasPrefix(query, lockActiveLinkForTenantLifecycleBaseSQL):
						return newScriptedRows([]string{"id", "domain_id", "host", "url", "banned", "deleted"}, [][]driver.Value{{int64(7), tc.linkDomainID, tc.wantHost, "https://a.example", false, false}}), nil
					case query == softDeleteLinkRowSQL:
						return newScriptedRows([]string{"deleted_at"}, [][]driver.Value{{now}}), nil
					default:
						return newScriptedRows([]string{"col"}, nil), nil
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			target, cacheable, err := store.DeleteWithCacheTarget(ctx, 1, "promo", nil)
			if err != nil {
				t.Fatalf("DeleteWithCacheTarget err = %v", err)
			}
			if target.Host != tc.wantHost || target.Code != "promo" || cacheable != tc.wantCacheable {
				t.Fatalf("DeleteWithCacheTarget = (%+v, cacheable=%v), want (Host:%q, cacheable=%v)", target, cacheable, tc.wantHost, tc.wantCacheable)
			}
			if tc.linkDomainID != nil {
				assertDomainsLockedBeforeLinks(t, sdb.recorded())
			}
		})

		t.Run("PermanentDelete_"+tc.name, func(t *testing.T) {
			sdb := &scriptedDB{
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch {
					case strings.HasPrefix(query, peekTrashedLinkForTenantLifecycleBaseSQL):
						return newScriptedRows([]string{"id", "domain_id"}, [][]driver.Value{{int64(7), tc.linkDomainID}}), nil
					case query == lockDomainForTenantShareSQL:
						return newScriptedRows([]string{"host", "status", "deleted"}, [][]driver.Value{{tc.domainHost, "verified", tc.domainDeleted}}), nil
					case strings.HasPrefix(query, lockTrashedLinkForTenantLifecycleBaseSQL):
						return newScriptedRows([]string{"id", "domain_id", "host", "url", "banned", "deleted"}, [][]driver.Value{{int64(7), tc.linkDomainID, tc.wantHost, "https://a.example", false, true}}), nil
					case query == permanentDeleteLinkRowSQL:
						return newScriptedRows([]string{"now"}, [][]driver.Value{{now}}), nil
					default:
						return newScriptedRows([]string{"col"}, nil), nil
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			target, cacheable, err := store.PermanentDeleteWithCacheTarget(ctx, 1, "promo", nil)
			if err != nil {
				t.Fatalf("PermanentDeleteWithCacheTarget err = %v", err)
			}
			if target.Host != tc.wantHost || target.Code != "promo" || cacheable != tc.wantCacheable {
				t.Fatalf("PermanentDeleteWithCacheTarget = (%+v, cacheable=%v), want (Host:%q, cacheable=%v)", target, cacheable, tc.wantHost, tc.wantCacheable)
			}
			if tc.linkDomainID != nil {
				assertDomainsLockedBeforeLinks(t, sdb.recorded())
			}
		})
	}
}

func TestCreateCustomCodeQuotaRaceRetryAndConflictImmediateFail(t *testing.T) {
	ctx := testAuditCtx(context.Background())
	now := time.Now().UTC()

	t.Run("custom code retries ErrQuotaCheckRaced and succeeds on 2nd attempt", func(t *testing.T) {
		quota := &stubQuotaAllocator{
			reserveFn: func(attempt int) error {
				if attempt == 1 {
					return pgtx.ErrQuotaCheckRaced
				}
				return nil
			},
		}
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				if query == insertLinkRowSQL {
					return newScriptedRows([]string{"id", "version", "created_at"}, [][]driver.Value{{int64(55), int64(1), now}}), nil
				}
				return newScriptedRows([]string{"col"}, nil), nil
			},
		}
		store := NewStore(sdb.openDB(t), WithQuotaAllocator(quota))
		l := &link.Link{Code: "spring-sale", URL: "https://example.com/spring", TenantID: 1}
		if err := store.Create(ctx, l); err != nil {
			t.Fatalf("Create custom code after quota race = %v, want nil", err)
		}
		if quota.calls != 2 || l.ID != 55 || l.Code != "spring-sale" {
			t.Fatalf("quota.calls=%d l=%+v, want calls=2 id=55", quota.calls, l)
		}
	})

	t.Run("custom code exhausts ErrQuotaCheckRaced with accurate attempt count", func(t *testing.T) {
		quota := &stubQuotaAllocator{
			reserveFn: func(int) error { return pgtx.ErrQuotaCheckRaced },
		}
		sdb := &scriptedDB{}
		store := NewStore(sdb.openDB(t), WithQuotaAllocator(quota))
		l := &link.Link{Code: "spring-sale", URL: "https://example.com/spring", TenantID: 1}
		err := store.Create(ctx, l)
		if !errors.Is(err, pgtx.ErrQuotaCheckRaced) {
			t.Fatalf("Create err = %v, want ErrQuotaCheckRaced", err)
		}
		if quota.calls != maxCodeAttempts || !strings.Contains(err.Error(), "after 5 attempts") {
			t.Fatalf("quota.calls=%d err=%q, want %d attempts", quota.calls, err.Error(), maxCodeAttempts)
		}
	})

	t.Run("custom code unique conflict fails immediately without retry", func(t *testing.T) {
		quota := &stubQuotaAllocator{}
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				if query == insertLinkRowSQL {
					return nil, &pgconn.PgError{Code: "23505", ConstraintName: "uq_links_domain_code"}
				}
				return newScriptedRows([]string{"col"}, nil), nil
			},
		}
		store := NewStore(sdb.openDB(t), WithQuotaAllocator(quota))
		l := &link.Link{Code: "spring-sale", URL: "https://example.com/spring", TenantID: 1}
		if err := store.Create(ctx, l); !errors.Is(err, link.ErrCodeConflict) {
			t.Fatalf("Create conflict err = %v, want ErrCodeConflict", err)
		}
		if quota.calls != 1 {
			t.Fatalf("custom code conflict retried: quota.calls = %d, want 1", quota.calls)
		}
	})
}

func TestUpdateDomainVerificationWithCodesOnlyQueriesOnVerifiedDegrade(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	domainRow := func(status string, verifiedAt driver.Value) *scriptedRows {
		return newScriptedRows(
			[]string{"id", "tenant_id", "host", "status", "verification_token", "last_error", "verified_at", "last_checked_at", "created_by", "created_at", "updated_at", "deleted_at"},
			[][]driver.Value{{int64(12), int64(3), "go.acme.com", status, "ori-verify=1111111111111111", "", verifiedAt, now, nil, now, now, nil}},
		)
	}

	t.Run("verified -> failed fetches active codes in same tx", func(t *testing.T) {
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				switch query {
				case lockDomainByIDForWorkerSQL:
					return domainRow("verified", now), nil
				case updateDomainVerificationSQL:
					return domainRow("failed", nil), nil
				case listDomainActiveCodesSQL:
					return newScriptedRows([]string{"code"}, [][]driver.Value{{"promo"}, {"docs"}}), nil
				default:
					return newScriptedRows([]string{"col"}, nil), nil
				}
			},
		}
		store := NewStore(sdb.openDB(t))
		dom, codes, err := store.UpdateDomainVerificationWithCodes(ctx, 12, false, "DNS TXT lookup failed")
		if err != nil || dom.Status != link.DomainStatusFailed {
			t.Fatalf("UpdateDomainVerificationWithCodes = (%+v, %v, %v)", dom, codes, err)
		}
		if !slices.Equal(codes, []string{"promo", "docs"}) {
			t.Fatalf("active codes = %v, want [promo docs]", codes)
		}
	})

	t.Run("pending -> failed skips active code scan", func(t *testing.T) {
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				switch query {
				case lockDomainByIDForWorkerSQL:
					return domainRow("pending", nil), nil
				case updateDomainVerificationSQL:
					return domainRow("failed", nil), nil
				case listDomainActiveCodesSQL:
					t.Fatal("pending -> failed should not scan links for active codes")
					return nil, nil
				default:
					return newScriptedRows([]string{"col"}, nil), nil
				}
			},
		}
		store := NewStore(sdb.openDB(t))
		dom, codes, err := store.UpdateDomainVerificationWithCodes(ctx, 12, false, "DNS TXT record not found")
		if err != nil || dom.Status != link.DomainStatusFailed || len(codes) != 0 {
			t.Fatalf("pending->failed = (%+v, %v, %v)", dom, codes, err)
		}
	})
}

func TestBanIfURLSoftDeletedDomainLocksDomainFirstAndClearsHost(t *testing.T) {
	ctx := testAuditCtx(context.Background())
	now := time.Now().UTC()
	deletedDomID := int64(10)

	sdb := &scriptedDB{
		onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			switch query {
			case peekLinkDomainIDByIDSQL:
				return newScriptedRows([]string{"domain_id"}, [][]driver.Value{{deletedDomID}}), nil
			case lockDomainByIDForShareSQL:
				return newScriptedRows([]string{"host", "status", "deleted"}, [][]driver.Value{{"go.acme.com", "verified", true}}), nil
			case lockLinkByIDForUpdateSQL:
				return newScriptedRows(
					[]string{"id", "domain_id", "host", "code", "url", "title", "expires_at", "created_at", "tenant_id", "created_by", "version", "disabled_at", "deleted_at", "banned_at", "ban_reason", "ban_source"},
					[][]driver.Value{{int64(77), deletedDomID, "", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(1), nil, now, nil, nil, nil}},
				), nil
			case banLinkRowSQL:
				return newScriptedRows(
					[]string{"id", "domain_id", "host", "code", "url", "title", "expires_at", "created_at", "tenant_id", "created_by", "version", "disabled_at", "deleted_at", "banned_at", "ban_reason", "ban_source"},
					[][]driver.Value{{int64(77), deletedDomID, "", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(2), nil, nil, now, "phishing", "risk"}},
				), nil
			default:
				return newScriptedRows([]string{"col"}, nil), nil
			}
		},
	}
	store := NewStore(sdb.openDB(t))
	banned, err := store.BanIfURL(ctx, 77, "https://phish.example", link.BanReasonPhishing, link.BanSourceRisk)
	if err != nil {
		t.Fatalf("BanIfURL err = %v", err)
	}
	if banned.DomainID == nil || *banned.DomainID != deletedDomID || banned.DomainHost != "" {
		t.Fatalf("BanIfURL on deleted domain = (DomainID=%v DomainHost=%q), want (%d, \"\")", banned.DomainID, banned.DomainHost, deletedDomID)
	}
	assertDomainsLockedBeforeLinks(t, sdb.recorded())
}
