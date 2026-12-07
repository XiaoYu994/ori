package console

import (
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/identity"
)

// LoadOpenAPISpecForTest 读取 api/openapi.yaml 供 console_test 包契约测试复用。
func LoadOpenAPISpecForTest(t *testing.T) map[string]any {
	return loadOpenAPISpec(t)
}

// AsMapForTest 供 console_test 包复用 OpenAPI YAML 节点类型断言。
func AsMapForTest(t *testing.T, v any, path string) map[string]any {
	return asMap(t, v, path)
}

// AsSliceForTest 供 console_test 包复用 OpenAPI YAML 数组节点类型断言。
func AsSliceForTest(t *testing.T, v any, path string) []any {
	return asSlice(t, v, path)
}

// ValidateSchemaForTest 供 console_test 包校验响应 JSON 是否符合 OpenAPI Schema。
func ValidateSchemaForTest(t *testing.T, schemas map[string]any, rawSchema map[string]any, val any, path string) {
	t.Helper()
	validateSchema(t, schemas, rawSchema, val, path)
}

// NewFakeIdempotencyStoreForTest 供 console_test 跨包契约测试复用内存幂等存储替身。
func NewFakeIdempotencyStoreForTest() IdempotencyStore {
	return newFakeIdempotencyStore()
}

// ComputeIdempotencyRequestHashForTest 供 console_test 跨包契约测试构造并发 in-progress 幂等记录。
func ComputeIdempotencyRequestHashForTest(method, routePattern, rawQuery string, body []byte) []byte {
	return computeIdempotencyRequestHash(method, routePattern, rawQuery, body)
}

// NewFullContractMuxForTest 构造挂载全部核心路由、额外登录方式与业务模块的测试路由表，供跨包契约测试校验。
func NewFullContractMuxForTest(t *testing.T, sessions SessionStore, binder IdentityBinder, extraAuth []AuthMethod, extraModules ...Module) *http.ServeMux {
	t.Helper()
	if sessions == nil {
		sessions = &selfServiceSessionStore{userID: 1, role: identity.RoleOwner, orgID: 1}
	}

	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, prometheus.NewRegistry(), Options{
		Keys:           tenantKey{testAPIKey: {ID: 1}},
		Authorizer:     identity.NewMapAuthorizer(),
		Sessions:       sessions,
		IdentityBinder: binder,
		AuthMethods:    extraAuth,
		Idempotency:    newFakeIdempotencyStore(),
		Modules:        extraModules,
	})

	mux := http.NewServeMux()
	srv.registerRoutes(mux)
	return mux
}
