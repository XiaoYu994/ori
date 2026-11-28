package console

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"shortlink/internal/audit"
	"shortlink/internal/identity"
	"shortlink/internal/link"
	"shortlink/internal/safehttp"
	"shortlink/internal/tenant"
	"shortlink/internal/webhook"
)

type middlewareCountingSessionMgr struct {
	getInfoCalls int
	info         identity.SessionInfo
}

func (m *middlewareCountingSessionMgr) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}

func (m *middlewareCountingSessionMgr) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	m.getInfoCalls++
	return m.info, nil
}

func (m *middlewareCountingSessionMgr) RevokeSession(context.Context, string) error {
	return nil
}

func (m *middlewareCountingSessionMgr) AuthenticateSessionForOrg(context.Context, string, int64) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorUser,
		ActorID:   7,
		Role:      identity.RoleOwner,
	}, nil
}

type middlewareAllowAllAuthorizer struct{}

func (middlewareAllowAllAuthorizer) Can(identity.Principal, identity.Perm) bool { return true }

type middlewareAPIKeyAuth struct{}

func (middlewareAPIKeyAuth) Authenticate(context.Context, string) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorAPIKey,
		ActorID:   99,
		Scopes:    identity.AllAPIKeyScopes(),
	}, nil
}

type middlewareSpyStore struct {
	calls int
}

func (s *middlewareSpyStore) Create(context.Context, *link.Link) error { s.calls++; return nil }
func (s *middlewareSpyStore) List(context.Context, link.ListOptions) ([]link.AdminLink, error) {
	s.calls++
	return nil, nil
}
func (s *middlewareSpyStore) GetForTenant(context.Context, int64, string) (*link.AdminLink, error) {
	s.calls++
	return nil, link.ErrNotFound
}
func (s *middlewareSpyStore) Update(context.Context, int64, string, link.Update) (*link.AdminLink, error) {
	s.calls++
	return nil, link.ErrNotFound
}
func (s *middlewareSpyStore) Delete(context.Context, int64, string) error { s.calls++; return nil }
func (s *middlewareSpyStore) Restore(context.Context, int64, string) (*link.AdminLink, error) {
	s.calls++
	return nil, link.ErrNotFound
}
func (s *middlewareSpyStore) PermanentDelete(context.Context, int64, string) error {
	s.calls++
	return link.ErrNotFound
}

func (s *middlewareSpyStore) ListMembers(context.Context, int64) ([]identity.Member, error) {
	s.calls++
	return nil, nil
}
func (s *middlewareSpyStore) UpdateMemberRole(context.Context, identity.UpdateMemberRoleParams) (identity.Member, error) {
	s.calls++
	return identity.Member{}, nil
}
func (s *middlewareSpyStore) RemoveMember(context.Context, identity.RemoveMemberParams) error {
	s.calls++
	return nil
}

func (s *middlewareSpyStore) ListInvitations(context.Context, int64) ([]identity.Invitation, error) {
	s.calls++
	return nil, nil
}
func (s *middlewareSpyStore) CreateOrgInvitation(context.Context, identity.CreateInvitationParams) (identity.IssuedInvitation, error) {
	s.calls++
	return identity.IssuedInvitation{}, nil
}
func (s *middlewareSpyStore) RevokeInvitation(context.Context, identity.RevokeInvitationParams) error {
	s.calls++
	return nil
}
func (s *middlewareSpyStore) PreviewInvitation(context.Context, string, int64) (identity.InvitationPreview, error) {
	s.calls++
	return identity.InvitationPreview{}, nil
}
func (s *middlewareSpyStore) AcceptInvitation(context.Context, identity.AcceptInvitationParams) (identity.AcceptedInvitation, error) {
	s.calls++
	return identity.AcceptedInvitation{}, nil
}

func (s *middlewareSpyStore) ListOrgAPIKeys(context.Context, int64) ([]identity.APIKeyInfo, error) {
	s.calls++
	return nil, nil
}
func (s *middlewareSpyStore) IssueOrgAPIKey(context.Context, identity.IssueOrgAPIKeyParams) (identity.IssuedOrgAPIKey, error) {
	s.calls++
	return identity.IssuedOrgAPIKey{}, nil
}
func (s *middlewareSpyStore) RevokeOrgAPIKey(context.Context, int64, int64) error {
	s.calls++
	return nil
}

func (s *middlewareSpyStore) ListAuditLogs(context.Context, audit.ListOptions) ([]audit.Event, error) {
	s.calls++
	return nil, nil
}

func (s *middlewareSpyStore) ListWebhooks(context.Context, int64) ([]webhook.Subscription, error) {
	s.calls++
	return nil, nil
}
func (s *middlewareSpyStore) CreateWebhook(context.Context, webhook.CreateParams) (webhook.Subscription, error) {
	s.calls++
	return webhook.Subscription{}, nil
}
func (s *middlewareSpyStore) UpdateWebhook(context.Context, webhook.UpdateParams) (webhook.Subscription, error) {
	s.calls++
	return webhook.Subscription{}, nil
}
func (s *middlewareSpyStore) DeleteWebhook(context.Context, int64, int64) error {
	s.calls++
	return nil
}
func (s *middlewareSpyStore) RotateWebhookSecret(context.Context, int64, int64, []byte, string) (webhook.Subscription, error) {
	s.calls++
	return webhook.Subscription{}, nil
}
func (s *middlewareSpyStore) EnqueueWebhookTest(context.Context, int64, int64) (webhook.TestEnqueueResult, error) {
	s.calls++
	return webhook.TestEnqueueResult{}, nil
}
func (s *middlewareSpyStore) ListWebhookDeliveries(context.Context, webhook.DeliveryListOptions) ([]webhook.Delivery, error) {
	s.calls++
	return nil, nil
}

func TestUserConsoleRouteDefenseInDepth(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	spy := &middlewareSpyStore{}
	sess := &middlewareCountingSessionMgr{}
	key, err := webhook.ParseMasterKeyHex(strings.Repeat("12", 32))
	if err != nil {
		t.Fatalf("ParseMasterKeyHex: %v", err)
	}
	cipher, err := webhook.NewSecretCipher(key)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	apiKeyTok, _, _ := identity.APIKeyToken.Generate()

	h := New(logger, spy, 2*time.Second, prometheus.NewRegistry(), Options{
		Keys:       middlewareAPIKeyAuth{},
		Authorizer: middlewareAllowAllAuthorizer{},
		Sessions:   sess,
		Modules: []Module{
			NewMembersModule(spy),
			NewInvitationsModule(sess, spy),
			NewAPIKeysModule(spy),
			NewAuditModule(spy),
			NewWebhooksModule(spy, cipher, safehttp.URLValidationOptions{}),
		},
	}).Routes()

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/members", ""},
		{http.MethodPatch, "/api/v1/members/2", `{"role":"member"}`},
		{http.MethodDelete, "/api/v1/members/2", ""},
		{http.MethodGet, "/api/v1/invitations", ""},
		{http.MethodPost, "/api/v1/invitations", `{"role":"member"}`},
		{http.MethodDelete, "/api/v1/invitations/2", ""},
		{http.MethodGet, "/api/v1/api-keys", ""},
		{http.MethodPost, "/api/v1/api-keys", `{"scopes":["links:read"]}`},
		{http.MethodDelete, "/api/v1/api-keys/2", ""},
		{http.MethodGet, "/api/v1/audit-logs", ""},
		{http.MethodGet, "/api/v1/webhooks", ""},
		{http.MethodPost, "/api/v1/webhooks", `{"url":"https://hooks.example.com","events":["link.created"]}`},
		{http.MethodPatch, "/api/v1/webhooks/2", `{"enabled":false}`},
		{http.MethodDelete, "/api/v1/webhooks/2", ""},
		{http.MethodPost, "/api/v1/webhooks/2/rotate-secret", ""},
		{http.MethodPost, "/api/v1/webhooks/2/test", ""},
		{http.MethodGet, "/api/v1/webhooks/2/deliveries", ""},
	}

	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
			req.Header.Set("Authorization", "Bearer "+apiKeyTok)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
			if spy.calls != 0 {
				t.Fatalf("store calls = %d, want 0", spy.calls)
			}
		})
	}
}

func TestRequireSessionCanceledContextZeroSideEffects(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sess := &middlewareCountingSessionMgr{}
	nextCalls := 0
	mw := requireSession(logger, sess, http.NewCrossOriginProtection(), sessionGuardOptions{writeAction: true})(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			nextCalls++
		}),
	)

	sessionTok, _, _ := identity.SessionToken.Generate()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orgs", nil).WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionTok})
	rec := httptest.NewRecorder()

	mw.ServeHTTP(rec, req)
	if sess.getInfoCalls != 0 || nextCalls != 0 {
		t.Fatalf("side effects on canceled ctx: getInfoCalls=%d nextCalls=%d, want 0/0", sess.getInfoCalls, nextCalls)
	}
}
