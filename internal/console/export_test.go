package console

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/events"
	"ori/internal/identity"
	"ori/internal/memorystore"
)

type contractMemberStore struct{}

func (contractMemberStore) ListMembers(context.Context, int64) ([]identity.Member, error) {
	return nil, nil
}
func (contractMemberStore) UpdateMemberRole(context.Context, identity.UpdateMemberRoleParams) (identity.Member, error) {
	return identity.Member{}, nil
}
func (contractMemberStore) RemoveMember(context.Context, identity.RemoveMemberParams) error {
	return nil
}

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

// NewFullContractMuxForTest 构造挂载全部内建路由、登录方式与额外业务模块的测试路由表，供跨包契约测试校验。
func NewFullContractMuxForTest(t *testing.T, extraModules ...Module) *http.ServeMux {
	t.Helper()
	sessions := &selfServiceSessionStore{userID: 1, role: identity.RoleOwner, orgID: 1}
	oidcMethod := mustOAuthMethod(t, "oidc", selfServiceOIDC{})
	githubMethod := mustOAuthMethod(t, "github", selfServiceOIDC{})
	otpStore := &stubOTPStore{}
	emailMethod, err := NewEmailOTPAuthMethod("email", EmailOTPOptions{Store: otpStore, Sender: &stubEmailOTPMailer{}})
	if err != nil {
		t.Fatalf("NewEmailOTPAuthMethod: %v", err)
	}
	phoneMethod, err := NewPhoneOTPAuthMethod("phone", PhoneOTPOptions{Store: otpStore, Sender: &stubSMSSender{}})
	if err != nil {
		t.Fatalf("NewPhoneOTPAuthMethod: %v", err)
	}

	admin := &stubAdmin{}
	memEvents := events.NewMemoryBroker()
	t.Cleanup(func() { _ = memEvents.Close() })

	modules := []Module{
		NewOrgsModule(sessions, &fakeOrgStore{}),
		NewMembersModule(contractMemberStore{}),
		NewInvitationsModule(sessions, &fakeInvitationStore{}),
		NewAPIKeysModule(&fakeAPIKeyStore{}),
		NewAuditModule(contractAuditStore{}),
		NewStatsModule(admin),
		NewOverviewModule(&stubOverviewStore{}),
		NewAccountModule(sessions, &stubAccountStore{}),
		NewTagsModule(&stubTagStore{}),
		NewEventsModule(memEvents, EventsOptions{}),
	}
	modules = append(modules, extraModules...)

	srv := New(slog.New(slog.NewTextHandler(io.Discard, nil)), &contractLinkStore{mem: memorystore.New(), admin: admin}, 5*time.Second, prometheus.NewRegistry(), Options{
		Keys:           tenantKey{testAPIKey: {ID: 1}},
		Authorizer:     identity.NewMapAuthorizer(),
		Sessions:       sessions,
		IdentityBinder: &stubIdentityBinder{},
		AuthMethods:    []AuthMethod{oidcMethod, githubMethod, emailMethod, phoneMethod},
		Idempotency:    newFakeIdempotencyStore(),
		Modules:        modules,
	})

	mux := http.NewServeMux()
	srv.registerRoutes(mux)
	return mux
}
