package linkpg

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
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
	"ori/internal/tenant"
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

	// 2. domainJoin 与 cleanupTrashedLinksSQL 必须过滤 dm.deleted_at IS NULL；banLinkRowSQL 必须用 verifiedDomainJoin；
	// softDeleteTenantDomainsSQL 必须返回 d.status 供提交后缓存失效门控。
	if !strings.Contains(domainJoin, "dm.deleted_at IS NULL") {
		t.Errorf("domainJoin missing dm.deleted_at IS NULL: %s", domainJoin)
	}
	if !strings.Contains(banLinkRowSQL, "dm.status = 'verified'") || !strings.Contains(banLinkRowSQL, "dm.deleted_at IS NULL") {
		t.Errorf("banLinkRowSQL must require verified non-deleted domain: %s", banLinkRowSQL)
	}
	if !strings.Contains(softDeleteTenantDomainsSQL, "RETURNING d.id, d.host, d.status") {
		t.Errorf("softDeleteTenantDomainsSQL must return d.status:\n%s", softDeleteTenantDomainsSQL)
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
		domainStatus  string
		domainDeleted bool
		domainHost    string
		joinedHost    string // 模拟 domainJoin（仅过滤 deleted_at IS NULL，未过滤 status='verified'）返回的主机名
		wantHost      string
		wantCacheable bool
	}{
		{name: "default domain", linkDomainID: nil, wantHost: "", wantCacheable: true},
		{name: "verified custom domain", linkDomainID: domID, domainStatus: "verified", domainDeleted: false, domainHost: "go.acme.com", joinedHost: "go.acme.com", wantHost: "go.acme.com", wantCacheable: true},
		{name: "failed custom domain", linkDomainID: domID, domainStatus: "failed", domainDeleted: false, domainHost: "go.victim.com", joinedHost: "go.victim.com", wantHost: "", wantCacheable: false},
		{name: "pending custom domain", linkDomainID: domID, domainStatus: "pending", domainDeleted: false, domainHost: "go.victim.com", joinedHost: "go.victim.com", wantHost: "", wantCacheable: false},
		{name: "soft-deleted custom domain", linkDomainID: domID, domainStatus: "verified", domainDeleted: true, domainHost: "go.acme.com", joinedHost: "", wantHost: "", wantCacheable: false},
	}

	for _, tc := range cases {
		t.Run("Delete_"+tc.name, func(t *testing.T) {
			sdb := &scriptedDB{
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch {
					case strings.HasPrefix(query, peekActiveLinkForTenantLifecycleBaseSQL):
						return newScriptedRows([]string{"id", "domain_id"}, [][]driver.Value{{int64(7), tc.linkDomainID}}), nil
					case query == lockDomainForTenantShareSQL:
						return newScriptedRows([]string{"host", "status", "deleted"}, [][]driver.Value{{tc.domainHost, tc.domainStatus, tc.domainDeleted}}), nil
					case strings.HasPrefix(query, lockActiveLinkForTenantLifecycleBaseSQL):
						return newScriptedRows([]string{"id", "domain_id", "host", "url", "banned", "deleted"}, [][]driver.Value{{int64(7), tc.linkDomainID, tc.joinedHost, "https://a.example", false, false}}), nil
					case query == softDeleteLinkRowSQL:
						return newScriptedRows([]string{"deleted_at"}, [][]driver.Value{{now}}), nil
					default:
						return newScriptedRows([]string{"col"}, nil), nil
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			res, err := store.Delete(ctx, 1, "promo", nil)
			if err != nil {
				t.Fatalf("Delete err = %v", err)
			}
			if res.Target.Host != tc.wantHost || res.Target.Code != "promo" || res.Cacheable != tc.wantCacheable {
				t.Fatalf("Delete = %+v, want (Target.Host:%q, Cacheable:%v)", res, tc.wantHost, tc.wantCacheable)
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
						return newScriptedRows([]string{"host", "status", "deleted"}, [][]driver.Value{{tc.domainHost, tc.domainStatus, tc.domainDeleted}}), nil
					case strings.HasPrefix(query, lockTrashedLinkForTenantLifecycleBaseSQL):
						return newScriptedRows([]string{"id", "domain_id", "host", "url", "banned", "deleted"}, [][]driver.Value{{int64(7), tc.linkDomainID, tc.joinedHost, "https://a.example", false, true}}), nil
					case query == permanentDeleteLinkRowSQL:
						return newScriptedRows([]string{"now"}, [][]driver.Value{{now}}), nil
					default:
						return newScriptedRows([]string{"col"}, nil), nil
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			res, err := store.PermanentDelete(ctx, 1, "promo", nil)
			if err != nil {
				t.Fatalf("PermanentDelete err = %v", err)
			}
			if res.Target.Host != tc.wantHost || res.Target.Code != "promo" || res.Cacheable != tc.wantCacheable {
				t.Fatalf("PermanentDelete = %+v, want (Target.Host:%q, Cacheable:%v)", res, tc.wantHost, tc.wantCacheable)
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

func TestUpdateDomainVerificationWasVerifiedAndActiveCodes(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	domainRow := func(status string, verifiedAt driver.Value) *scriptedRows {
		return newScriptedRows(
			[]string{"id", "tenant_id", "host", "status", "verification_token", "last_error", "verified_at", "last_checked_at", "created_by", "created_at", "updated_at", "deleted_at"},
			[][]driver.Value{{int64(12), int64(3), "go.acme.com", status, "ori-verify=1111111111111111", "", verifiedAt, now, nil, now, now, nil}},
		)
	}

	t.Run("verified -> failed sets WasVerified=true and fetches active codes in same tx", func(t *testing.T) {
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
		res, err := store.UpdateDomainVerification(ctx, link.DomainVerificationParams{
			DomainID:  12,
			Verified:  false,
			LastError: "DNS TXT lookup failed",
		})
		if err != nil || res.Domain.Status != link.DomainStatusFailed || !res.WasVerified || !res.Applied {
			t.Fatalf("UpdateDomainVerification = (%+v, %v)", res, err)
		}
		if !slices.Equal(res.ActiveCodes, []string{"promo", "docs"}) {
			t.Fatalf("active codes = %v, want [promo docs]", res.ActiveCodes)
		}
	})

	for _, prevStatus := range []string{"pending", "failed"} {
		t.Run(prevStatus+" -> failed sets WasVerified=false and skips active code scan", func(t *testing.T) {
			sdb := &scriptedDB{
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch query {
					case lockDomainByIDForWorkerSQL:
						return domainRow(prevStatus, nil), nil
					case updateDomainVerificationSQL:
						return domainRow("failed", nil), nil
					case listDomainActiveCodesSQL:
						t.Fatalf("%s -> failed should not scan links for active codes", prevStatus)
						return nil, nil
					default:
						return newScriptedRows([]string{"col"}, nil), nil
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			res, err := store.UpdateDomainVerification(ctx, link.DomainVerificationParams{
				DomainID:  12,
				Verified:  false,
				LastError: "DNS TXT record not found",
			})
			if err != nil || res.Domain.Status != link.DomainStatusFailed || res.WasVerified || !res.Applied || len(res.ActiveCodes) != 0 {
				t.Fatalf("%s->failed = (%+v, %v), want WasVerified=false Applied=true ActiveCodes=nil", prevStatus, res, err)
			}
		})
	}

	t.Run("stale expected_updated_at skips update and active code scan", func(t *testing.T) {
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				switch query {
				case lockDomainByIDForWorkerSQL:
					return domainRow("verified", now), nil
				case updateDomainVerificationSQL, listDomainActiveCodesSQL:
					t.Fatalf("stale update should not run %s", query)
					return nil, nil
				default:
					return newScriptedRows([]string{"col"}, nil), nil
				}
			},
		}
		store := NewStore(sdb.openDB(t))
		res, err := store.UpdateDomainVerification(ctx, link.DomainVerificationParams{
			DomainID:          12,
			ExpectedUpdatedAt: now.Add(-time.Minute),
			Verified:          false,
			LastError:         "stale dns error",
		})
		if err != nil || res.Applied || res.WasVerified || len(res.ActiveCodes) != 0 {
			t.Fatalf("stale UpdateDomainVerification = (%+v, %v), want Applied=false WasVerified=false", res, err)
		}
	})
}

func TestDeleteDomainWasVerifiedAndAffectedCodes(t *testing.T) {
	ctx := testAuditCtx(context.Background())
	now := time.Now().UTC()

	domainRow := func(host, status string, verifiedAt driver.Value) *scriptedRows {
		return newScriptedRows(
			[]string{"id", "tenant_id", "host", "status", "verification_token", "last_error", "verified_at", "last_checked_at", "created_by", "created_at", "updated_at", "deleted_at"},
			[][]driver.Value{{int64(12), int64(3), host, status, "ori-verify=1111111111111111", "", verifiedAt, now, nil, now, now, nil}},
		)
	}

	cases := []struct {
		name          string
		host          string
		status        string
		verifiedAt    driver.Value
		activeCount   int64
		force         bool
		deletedCodes  []string
		wantVerified  bool
		wantAffected  []string
		wantSoftDelFn bool
	}{
		{
			name:          "pending domain sets WasVerified=false",
			host:          "go.victim.com",
			status:        "pending",
			activeCount:   0,
			force:         false,
			wantVerified:  false,
			wantAffected:  nil,
			wantSoftDelFn: false,
		},
		{
			name:          "failed domain with force=true soft-deletes DB links but suppresses cache AffectedCodes",
			host:          "go.victim.com",
			status:        "failed",
			activeCount:   2,
			force:         true,
			deletedCodes:  []string{"promo", "docs"},
			wantVerified:  false,
			wantAffected:  nil,
			wantSoftDelFn: true,
		},
		{
			name:          "verified domain with force=true returns WasVerified=true and AffectedCodes",
			host:          "go.acme.com",
			status:        "verified",
			verifiedAt:    now,
			activeCount:   2,
			force:         true,
			deletedCodes:  []string{"promo", "docs"},
			wantVerified:  true,
			wantAffected:  []string{"promo", "docs"},
			wantSoftDelFn: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			softDeletedLinks := false
			sdb := &scriptedDB{
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch query {
					case lockActiveTenantForDomainSQL:
						return newScriptedRows([]string{"id"}, [][]driver.Value{{int64(3)}}), nil
					case lockDomainForVerifySQL:
						return domainRow(tc.host, tc.status, tc.verifiedAt), nil
					case countDomainActiveLinksSQL:
						return newScriptedRows([]string{"count"}, [][]driver.Value{{tc.activeCount}}), nil
					case softDeleteDomainLinksSQL:
						softDeletedLinks = true
						rows := make([][]driver.Value, 0, len(tc.deletedCodes))
						for _, c := range tc.deletedCodes {
							rows = append(rows, []driver.Value{c})
						}
						return newScriptedRows([]string{"code"}, rows), nil
					default:
						return newScriptedRows([]string{"col"}, nil), nil
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			res, err := store.DeleteDomain(ctx, 3, 12, tc.force)
			if err != nil {
				t.Fatalf("DeleteDomain err = %v", err)
			}
			if res.Host != tc.host || res.WasVerified != tc.wantVerified || !slices.Equal(res.AffectedCodes, tc.wantAffected) {
				t.Fatalf("DeleteDomain = %+v, want Host=%q WasVerified=%v AffectedCodes=%v", res, tc.host, tc.wantVerified, tc.wantAffected)
			}
			if softDeletedLinks != tc.wantSoftDelFn {
				t.Fatalf("softDeleteDomainLinksSQL called = %v, want %v", softDeletedLinks, tc.wantSoftDelFn)
			}
		})
	}
}

type spyLinkCacheInvalidator struct {
	domains []string
	targets []link.CacheTarget
}

func (s *spyLinkCacheInvalidator) InvalidateTargets(_ context.Context, targets []link.CacheTarget) {
	s.targets = append(s.targets, targets...)
}

func (s *spyLinkCacheInvalidator) InvalidateDomain(_ context.Context, host string, _ []string) {
	s.domains = append(s.domains, host)
}

func TestTenantDeleteHookOnlyInvalidatesVerifiedDomains(t *testing.T) {
	t.Run("mixed verified pending failed domains only invalidates verified host and its links", func(t *testing.T) {
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				switch query {
				case softDeleteTenantDomainsSQL:
					return newScriptedRows([]string{"id", "host", "status"}, [][]driver.Value{
						{int64(10), "go.owned.com", "verified"},
						{int64(11), "go.victim-pending.com", "pending"},
						{int64(12), "go.victim-failed.com", "failed"},
					}), nil
				case softDeleteTenantLinksSQL:
					return newScriptedRows([]string{"domain_id", "code"}, [][]driver.Value{
						{nil, "def1"},
						{int64(10), "ok1"},
						{int64(11), "p1"},
						{int64(12), "f1"},
						{int64(99), "old-deleted-domain"},
					}), nil
				default:
					t.Fatalf("unexpected query in TenantDeleteHook: %s", query)
					return nil, errors.New("unexpected")
				}
			},
		}
		db := sdb.openDB(t)
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		spy := &spyLinkCacheInvalidator{}
		ev, callbacks := tenant.NewDeletedEvent(7)
		if err := TenantDeleteHook(spy)(context.Background(), tx, ev); err != nil {
			t.Fatalf("TenantDeleteHook: %v", err)
		}
		if len(*callbacks) != 1 {
			t.Fatalf("afterCommit callbacks = %d, want 1", len(*callbacks))
		}
		for _, fn := range *callbacks {
			fn(context.Background())
		}
		if !slices.Equal(spy.domains, []string{"go.owned.com"}) {
			t.Fatalf("invalidated domains = %v, want [go.owned.com]", spy.domains)
		}
		wantTargets := []link.CacheTarget{
			{Host: "", Code: "def1"},
			{Host: "go.owned.com", Code: "ok1"},
		}
		if !slices.Equal(spy.targets, wantTargets) {
			t.Fatalf("invalidated targets = %+v, want %+v", spy.targets, wantTargets)
		}
	})

	t.Run("tenant with only pending and failed domains triggers zero cache invalidations", func(t *testing.T) {
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				switch query {
				case softDeleteTenantDomainsSQL:
					return newScriptedRows([]string{"id", "host", "status"}, [][]driver.Value{
						{int64(11), "go.victim-pending.com", "pending"},
						{int64(12), "go.victim-failed.com", "failed"},
					}), nil
				case softDeleteTenantLinksSQL:
					return newScriptedRows([]string{"domain_id", "code"}, [][]driver.Value{
						{int64(11), "p1"},
						{int64(12), "f1"},
					}), nil
				default:
					t.Fatalf("unexpected query in TenantDeleteHook: %s", query)
					return nil, errors.New("unexpected")
				}
			},
		}
		db := sdb.openDB(t)
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		spy := &spyLinkCacheInvalidator{}
		ev, callbacks := tenant.NewDeletedEvent(8)
		if err := TenantDeleteHook(spy)(context.Background(), tx, ev); err != nil {
			t.Fatalf("TenantDeleteHook: %v", err)
		}
		if len(*callbacks) != 0 {
			t.Fatalf("afterCommit callbacks = %d, want 0", len(*callbacks))
		}
		if len(spy.domains) != 0 || len(spy.targets) != 0 {
			t.Fatalf("unexpected cache calls: domains=%v targets=%+v", spy.domains, spy.targets)
		}
	})
}

func TestBulkActionFailedCustomDomainClearsDomainHost(t *testing.T) {
	ctx := testAuditCtx(context.Background())
	now := time.Now().UTC()
	domID := int64(10)

	cases := []struct {
		name          string
		action        link.BulkAction
		domainStatus  string
		domainDeleted bool
		domainHost    string
		trashed       bool
		wantHost      string
		wantAuditHost string
	}{
		{name: "delete on failed domain", action: link.BulkActionDelete, domainStatus: "failed", domainHost: "go.victim.com", wantHost: "", wantAuditHost: "go.victim.com"},
		{name: "permanent_delete on failed domain", action: link.BulkActionPermanentDelete, domainStatus: "failed", domainHost: "go.victim.com", trashed: true, wantHost: "", wantAuditHost: "go.victim.com"},
		{name: "disable on failed domain", action: link.BulkActionDisable, domainStatus: "failed", domainHost: "go.victim.com", wantHost: "", wantAuditHost: "go.victim.com"},
		{name: "delete on soft-deleted domain", action: link.BulkActionDelete, domainStatus: "verified", domainDeleted: true, domainHost: "go.acme.com", wantHost: "", wantAuditHost: ""},
		{name: "delete on verified domain", action: link.BulkActionDelete, domainStatus: "verified", domainHost: "go.acme.com", wantHost: "go.acme.com", wantAuditHost: "go.acme.com"},
		{name: "disable on verified domain", action: link.BulkActionDisable, domainStatus: "verified", domainHost: "go.acme.com", wantHost: "go.acme.com", wantAuditHost: "go.acme.com"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var deletedAt driver.Value
			if tc.trashed {
				deletedAt = now
			}
			joinedHost := tc.domainHost
			if tc.domainDeleted {
				joinedHost = ""
			}
			var capturedAuditMeta map[string]any
			sdb := &scriptedDB{
				onExec: func(query string, args []driver.NamedValue) (driver.Result, error) {
					if strings.Contains(query, "INSERT INTO audit_logs") && len(args) >= 8 {
						rawMeta, ok := args[7].Value.(string)
						if !ok {
							t.Fatalf("audit metadata arg type = %T, want string", args[7].Value)
						}
						if err := json.Unmarshal([]byte(rawMeta), &capturedAuditMeta); err != nil {
							t.Fatalf("unmarshal audit metadata %q: %v", rawMeta, err)
						}
					}
					return driver.RowsAffected(1), nil
				},
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch {
					case query == peekActiveBulkLinkDomainIDsSQL || query == peekTrashedBulkLinkDomainIDsSQL:
						return newScriptedRows([]string{"domain_id"}, [][]driver.Value{{domID}}), nil
					case query == lockTenantDomainsForShareSQL:
						return newScriptedRows([]string{"id", "host", "status", "deleted"}, [][]driver.Value{{domID, tc.domainHost, tc.domainStatus, tc.domainDeleted}}), nil
					case strings.HasPrefix(query, lockLinksByCodesForBulkBaseSQL):
						// 模拟 domainJoin 返回未删但 status=failed 的域名主机，验证业务层显式清零缓存目标同时保留审计 host。
						return newScriptedRows(
							[]string{"id", "domain_id", "host", "code", "url", "title", "expires_at", "created_at", "tenant_id", "created_by", "version", "disabled_at", "deleted_at", "banned_at", "ban_reason", "ban_source"},
							[][]driver.Value{{int64(99), domID, joinedHost, "promo", "https://a.example", "", nil, now, int64(1), nil, int64(1), nil, deletedAt, nil, nil, nil}},
						), nil
					case query == bulkToggleDisabledSQL:
						// 同样模拟 domainJoin 在 UPDATE RETURNING 上返回 joinedHost，验证 applyBulkItemTx 保留清零后的 DomainHost。
						return newScriptedRows(
							[]string{"id", "domain_id", "host", "code", "url", "title", "expires_at", "created_at", "tenant_id", "created_by", "version", "disabled_at", "deleted_at", "banned_at", "ban_reason", "ban_source", "updated_at"},
							[][]driver.Value{{int64(99), domID, joinedHost, "promo", "https://a.example", "", nil, now, int64(1), nil, int64(2), now, nil, nil, nil, nil, now}},
						), nil
					case query == softDeleteLinkRowSQL:
						return newScriptedRows([]string{"deleted_at"}, [][]driver.Value{{now}}), nil
					case query == permanentDeleteLinkRowSQL:
						return newScriptedRows([]string{"now"}, [][]driver.Value{{now}}), nil
					default:
						return newScriptedRows([]string{"col"}, nil), nil
					}
				},
			}
			store := NewStore(sdb.openDB(t))
			res, err := store.BulkAction(ctx, 1, link.BulkActionRequest{Action: tc.action, Codes: []string{"promo"}})
			if err != nil {
				t.Fatalf("BulkAction(%s) err = %v", tc.action, err)
			}
			if len(res.Succeeded) != 1 || len(res.Failed) != 0 {
				t.Fatalf("BulkAction(%s) = %+v, want 1 succeeded and 0 failed", tc.action, res)
			}
			got := res.Succeeded[0]
			if got.DomainID == nil || *got.DomainID != domID || got.DomainHost != tc.wantHost {
				t.Fatalf("BulkAction(%s) Succeeded[0] = (DomainID=%v DomainHost=%q), want (%d, %q)", tc.action, got.DomainID, got.DomainHost, domID, tc.wantHost)
			}
			if capturedAuditMeta == nil {
				t.Fatalf("BulkAction(%s) did not write audit metadata", tc.action)
			}
			gotAuditHost, hasAuditHost := capturedAuditMeta["host"].(string)
			if tc.wantAuditHost == "" {
				if hasAuditHost {
					t.Fatalf("BulkAction(%s) audit metadata host = %q, want omitted", tc.action, gotAuditHost)
				}
			} else if !hasAuditHost || gotAuditHost != tc.wantAuditHost {
				t.Fatalf("BulkAction(%s) audit metadata host = (%q, %v), want %q", tc.action, gotAuditHost, hasAuditHost, tc.wantAuditHost)
			}
			assertDomainsLockedBeforeLinks(t, sdb.recorded())
		})
	}
}

func TestBanAndBanIfURLNonVerifiedOrDeletedDomainClearsHost(t *testing.T) {
	ctx := testAuditCtx(context.Background())
	now := time.Now().UTC()
	domID := int64(10)

	linkCols := []string{"id", "domain_id", "host", "code", "url", "title", "expires_at", "created_at", "tenant_id", "created_by", "version", "disabled_at", "deleted_at", "banned_at", "ban_reason", "ban_source"}

	t.Run("BanIfURL on soft-deleted domain locks domain first and clears host", func(t *testing.T) {
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				switch query {
				case peekLinkDomainIDByIDSQL:
					return newScriptedRows([]string{"domain_id"}, [][]driver.Value{{domID}}), nil
				case lockDomainByIDForShareSQL:
					return newScriptedRows([]string{"host", "status", "deleted"}, [][]driver.Value{{"go.acme.com", "verified", true}}), nil
				case lockLinkByIDForUpdateSQL:
					return newScriptedRows(linkCols, [][]driver.Value{{int64(77), domID, "", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(1), nil, now, nil, nil, nil}}), nil
				case banLinkRowSQL:
					return newScriptedRows(linkCols, [][]driver.Value{{int64(77), domID, "", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(2), nil, nil, now, "phishing", "risk"}}), nil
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
		if banned.DomainID == nil || *banned.DomainID != domID || banned.DomainHost != "" {
			t.Fatalf("BanIfURL on deleted domain = (DomainID=%v DomainHost=%q), want (%d, \"\")", banned.DomainID, banned.DomainHost, domID)
		}
		assertDomainsLockedBeforeLinks(t, sdb.recorded())
	})

	for _, alreadyBanned := range []bool{false, true} {
		name := "BanIfURL on failed domain newly banned clears host"
		if alreadyBanned {
			name = "BanIfURL on failed domain idempotent re-ban clears host"
		}
		t.Run(name, func(t *testing.T) {
			var bannedAt, banReason, banSource driver.Value
			if alreadyBanned {
				bannedAt, banReason, banSource = now, "phishing", "risk"
			}
			banSQLCalled := false
			sdb := &scriptedDB{
				onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch query {
					case peekLinkDomainIDByIDSQL:
						return newScriptedRows([]string{"domain_id"}, [][]driver.Value{{domID}}), nil
					case lockDomainByIDForShareSQL:
						return newScriptedRows([]string{"host", "status", "deleted"}, [][]driver.Value{{"go.victim.com", "failed", false}}), nil
					case lockLinkByIDForUpdateSQL:
						// 模拟 domainJoin 返回未删但 failed 域名的 host，确保 banWithLock 兜底清零（包括幂等重封分支）。
						return newScriptedRows(linkCols, [][]driver.Value{{int64(77), domID, "go.victim.com", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(1), nil, nil, bannedAt, banReason, banSource}}), nil
					case banLinkRowSQL:
						banSQLCalled = true
						return newScriptedRows(linkCols, [][]driver.Value{{int64(77), domID, "", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(2), nil, nil, now, "phishing", "risk"}}), nil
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
			if banSQLCalled == alreadyBanned {
				t.Fatalf("banLinkRowSQL called = %v, want %v", banSQLCalled, !alreadyBanned)
			}
			if banned.DomainID == nil || *banned.DomainID != domID || banned.DomainHost != "" {
				t.Fatalf("BanIfURL on failed domain = (DomainID=%v DomainHost=%q), want (%d, \"\")", banned.DomainID, banned.DomainHost, domID)
			}
			assertDomainsLockedBeforeLinks(t, sdb.recorded())
		})
	}

	t.Run("Ban by host+code on failed domain fallback clears host", func(t *testing.T) {
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				switch query {
				case lockVerifiedDomainByHostForShareSQL:
					return newScriptedRows([]string{"id", "tenant_id"}, nil), nil
				case lockActiveDomainsByHostForShareSQL:
					return newScriptedRows([]string{"id", "tenant_id", "status"}, [][]driver.Value{{domID, int64(1), "failed"}}), nil
				case lockCustomLinkForUpdateSQL:
					return newScriptedRows(linkCols, [][]driver.Value{{int64(77), domID, "go.victim.com", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(1), nil, nil, nil, nil, nil}}), nil
				case banLinkRowSQL:
					return newScriptedRows(linkCols, [][]driver.Value{{int64(77), domID, "", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(2), nil, nil, now, "phishing", "operator"}}), nil
				default:
					return newScriptedRows([]string{"col"}, nil), nil
				}
			},
		}
		store := NewStore(sdb.openDB(t))
		banned, err := store.Ban(ctx, "go.victim.com", "promo", link.BanReasonPhishing, link.BanSourceOperator)
		if err != nil {
			t.Fatalf("Ban err = %v", err)
		}
		if banned.DomainID == nil || *banned.DomainID != domID || banned.DomainHost != "" {
			t.Fatalf("Ban on failed domain = (DomainID=%v DomainHost=%q), want (%d, \"\")", banned.DomainID, banned.DomainHost, domID)
		}
	})

	t.Run("Ban by host+code on verified domain preserves host for negative cache", func(t *testing.T) {
		sdb := &scriptedDB{
			onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
				switch query {
				case lockVerifiedDomainByHostForShareSQL:
					return newScriptedRows([]string{"id", "tenant_id"}, [][]driver.Value{{domID, int64(1)}}), nil
				case lockCustomLinkForUpdateSQL:
					return newScriptedRows(linkCols, [][]driver.Value{{int64(77), domID, "go.acme.com", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(1), nil, nil, nil, nil, nil}}), nil
				case banLinkRowSQL:
					return newScriptedRows(linkCols, [][]driver.Value{{int64(77), domID, "go.acme.com", "promo", "https://phish.example", "", nil, now, int64(1), nil, int64(2), nil, nil, now, "phishing", "operator"}}), nil
				default:
					return newScriptedRows([]string{"col"}, nil), nil
				}
			},
		}
		store := NewStore(sdb.openDB(t))
		banned, err := store.Ban(ctx, "go.acme.com", "promo", link.BanReasonPhishing, link.BanSourceOperator)
		if err != nil {
			t.Fatalf("Ban err = %v", err)
		}
		if banned.DomainID == nil || *banned.DomainID != domID || banned.DomainHost != "go.acme.com" {
			t.Fatalf("Ban on verified domain = (DomainID=%v DomainHost=%q), want (%d, go.acme.com)", banned.DomainID, banned.DomainHost, domID)
		}
	})
}
