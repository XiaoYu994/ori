package webhook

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

	"ori/internal/audit"
	"ori/internal/identity"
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
	if isTenantPrelude(query) {
		return driver.RowsAffected(0), nil
	}
	c.s.record(query)
	if c.s.onExec != nil {
		return c.s.onExec(query, args)
	}
	return driver.RowsAffected(1), nil
}

func (c *scriptedConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if isTenantPrelude(query) {
		return newScriptedRows([]string{"val"}, [][]driver.Value{{""}}), nil
	}
	c.s.record(query)
	if c.s.onQuery != nil {
		return c.s.onQuery(query, args)
	}
	return newScriptedRows([]string{"col"}, nil), nil
}

func isTenantPrelude(query string) bool {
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

func TestWebhookStoreSQLInvariantsAndLockOrder(t *testing.T) {
	// 1. 静态 SQL 不变量：创建锁租户与投递目标查询均须过滤已软删租户。
	if !strings.Contains(lockTenantForWebhookCreateSQL, "AND deleted_at IS NULL") {
		t.Errorf("lockTenantForWebhookCreateSQL missing soft-delete filter: %s", lockTenantForWebhookCreateSQL)
	}
	if !strings.Contains(getWebhookForDeliverySQL, "JOIN tenants") || !strings.Contains(getWebhookForDeliverySQL, "deleted_at IS NULL") {
		t.Errorf("getWebhookForDeliverySQL missing active tenant join: %s", getWebhookForDeliverySQL)
	}

	// 2. CreateWebhook 必须先锁 tenants FOR UPDATE 再锁 memberships FOR SHARE（与 org.go 同向偏序，防 AB-BA 死锁）。
	now := time.Now().UTC()
	sdb := &scriptedDB{
		onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "FROM tenants"):
				return newScriptedRows([]string{"id"}, [][]driver.Value{{int64(7)}}), nil
			case strings.Contains(query, "FROM memberships"):
				return newScriptedRows([]string{"role"}, [][]driver.Value{{"admin"}}), nil
			case strings.Contains(query, "SELECT count(*)"):
				return newScriptedRows([]string{"count"}, [][]driver.Value{{int64(0)}}), nil
			case strings.Contains(query, "INSERT INTO webhooks"):
				return newScriptedRows(
					[]string{"id", "tenant_id", "url", "description", "events", "secret_prefix", "enabled", "consecutive_failures", "disabled_reason", "disabled_at", "created_by", "created_at", "updated_at"},
					[][]driver.Value{{int64(99), int64(7), "https://hooks.example.com/a", "desc", []string{"link.created"}, "whsec_abcdef", true, int64(0), "", nil, int64(10), now, now}},
				), nil
			default:
				return nil, errors.New("unexpected query: " + query)
			}
		},
	}
	store := NewStore(sdb.openDB(t))
	userID := int64(10)
	userCtx := audit.WithMeta(context.Background(), audit.UserMeta(userID, "req-lock-order"))
	if _, err := store.CreateWebhook(userCtx, CreateParams{
		TenantID:         7,
		URL:              "https://hooks.example.com/a",
		Description:      "desc",
		Events:           []EventType{EventLinkCreated},
		SecretCiphertext: bytesRepeat(0xaa, 40),
		SecretPrefix:     "whsec_abcdef",
		CreatedBy:        &userID,
	}); err != nil {
		t.Fatalf("CreateWebhook err = %v", err)
	}

	queries := sdb.recorded()
	tenantIdx, memberIdx := -1, -1
	for i, q := range queries {
		if tenantIdx == -1 && strings.Contains(q, "FROM tenants") && strings.Contains(q, "FOR UPDATE") {
			tenantIdx = i
		}
		if memberIdx == -1 && strings.Contains(q, "FROM memberships") && strings.Contains(q, "FOR SHARE") {
			memberIdx = i
		}
	}
	if tenantIdx == -1 || memberIdx == -1 || tenantIdx >= memberIdx {
		t.Fatalf("CreateWebhook lock order invalid: tenants=%d memberships=%d\nqueries:\n%s",
			tenantIdx, memberIdx, strings.Join(queries, "\n---\n"))
	}

	// 3. 租户已软删（lockTenantForWebhookCreateSQL 返回 0 行）时立即返回 ErrTenantNotFound，不查 memberships 也不插入。
	deletedSDB := &scriptedDB{
		onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "FROM tenants") {
				return newScriptedRows([]string{"id"}, nil), nil
			}
			return nil, errors.New("unexpected query after soft-deleted tenant: " + query)
		},
	}
	deletedStore := NewStore(deletedSDB.openDB(t))
	if _, err := deletedStore.CreateWebhook(userCtx, CreateParams{
		TenantID:         7,
		URL:              "https://hooks.example.com/a",
		Events:           []EventType{EventLinkCreated},
		SecretCiphertext: bytesRepeat(0xaa, 40),
		SecretPrefix:     "whsec_abcdef",
		CreatedBy:        &userID,
	}); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("CreateWebhook on soft-deleted tenant err = %v, want ErrTenantNotFound", err)
	}
	if len(deletedSDB.recorded()) != 1 {
		t.Fatalf("soft-deleted tenant queries = %v, want only tenant lock query", deletedSDB.recorded())
	}

	// 4. GetWebhookForDelivery 遇到已软删租户（JOIN tenants 过滤后返回 0 行）时返回 ErrNotFound。
	deliverySDB := &scriptedDB{
		onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "FROM webhooks") && strings.Contains(query, "JOIN tenants") {
				return newScriptedRows([]string{"id", "tenant_id", "url", "enabled", "secret_ciphertext"}, nil), nil
			}
			return nil, errors.New("unexpected delivery query: " + query)
		},
	}
	if _, err := NewStore(deliverySDB.openDB(t)).GetWebhookForDelivery(context.Background(), 42); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetWebhookForDelivery on soft-deleted tenant = %v, want ErrNotFound", err)
	}
}

func TestWebhookStoreRequireManagerWhitelist(t *testing.T) {
	sdb := &scriptedDB{
		onQuery: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "FROM tenants") {
				return newScriptedRows([]string{"id"}, [][]driver.Value{{int64(7)}}), nil
			}
			return nil, errors.New("unexpected query: " + query)
		},
	}
	db := sdb.openDB(t)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 1. 空、未知或 ActorAPIKey 均不得绕过 requireWebhookManagerTx。
	rejected := []struct {
		name string
		meta audit.Meta
	}{
		{name: "empty actor kind", meta: audit.Meta{ActorKind: ""}},
		{name: "unknown actor kind", meta: audit.Meta{ActorKind: audit.ActorKind("service")}},
		{name: "api key actor kind", meta: audit.APIKeyMeta(12, "req-apikey")},
	}
	for _, tc := range rejected {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			ctx := audit.WithMeta(context.Background(), tc.meta)
			if err := requireWebhookManagerTx(ctx, tx, 7, nil); !errors.Is(err, identity.ErrForbidden) {
				t.Fatalf("requireWebhookManagerTx(%s) err = %v, want identity.ErrForbidden", tc.name, err)
			}
		})
	}

	// 2. 仅显式白名单 ActorOperator 与 ActorSystem 允许跳过成员表复核。
	allowed := []struct {
		name string
		meta audit.Meta
	}{
		{name: "operator", meta: audit.OperatorMeta("req-op")},
		{name: "system", meta: audit.SystemMeta("req-sys")},
	}
	for _, tc := range allowed {
		t.Run("allows "+tc.name, func(t *testing.T) {
			ctx := audit.WithMeta(context.Background(), tc.meta)
			if err := requireWebhookManagerTx(ctx, tx, 7, nil); err != nil {
				t.Fatalf("requireWebhookManagerTx(%s) err = %v, want nil", tc.name, err)
			}
		})
	}

	// 3. 端到端通过 Store 入口传入合法的 ActorAPIKey 审计元数据，也必须在存储层被纵深拦截。
	store := NewStore(db)
	apiKeyCtx := audit.WithMeta(context.Background(), audit.APIKeyMeta(12, "req-apikey"))
	if _, err := store.CreateWebhook(apiKeyCtx, CreateParams{
		TenantID:         7,
		URL:              "https://hooks.example.com/apikey",
		Events:           []EventType{EventLinkCreated},
		SecretCiphertext: bytesRepeat(0xaa, 40),
		SecretPrefix:     "whsec_apikey",
	}); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("CreateWebhook(ActorAPIKey) err = %v, want identity.ErrForbidden", err)
	}
	if err := store.DeleteWebhook(apiKeyCtx, 7, 1); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("DeleteWebhook(ActorAPIKey) err = %v, want identity.ErrForbidden", err)
	}
}
