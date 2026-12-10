package console_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/analytics"
	"ori/internal/analytics/click"
	"ori/internal/audit"
	"ori/internal/audit/auditapi"
	"ori/internal/bulkimport"
	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/identity/identityapi"
	"ori/internal/link"
	"ori/internal/link/linkapi"
	"ori/internal/link/linkmem"
	"ori/internal/mcpserver/mcpapi"
	"ori/internal/platform/events"
	"ori/internal/platform/mailer"
	"ori/internal/platform/safehttp"
	"ori/internal/platform/sms"
	"ori/internal/sse"
	"ori/internal/tenant"
	"ori/internal/webhook"
)

type contractIdentityStore struct{}

func (contractIdentityStore) CreateOrgForUser(context.Context, int64, string, int) (identity.CreatedOrg, error) {
	return identity.CreatedOrg{}, nil
}
func (contractIdentityStore) UpdateOrgName(context.Context, identity.UpdateOrgParams) (identity.CreatedOrg, error) {
	return identity.CreatedOrg{}, nil
}
func (contractIdentityStore) LeaveOrg(context.Context, int64, int64) error {
	return nil
}
func (contractIdentityStore) DeleteOrg(context.Context, identity.DeleteOrgParams) error {
	return nil
}
func (contractIdentityStore) ListMembers(context.Context, int64) ([]identity.Member, error) {
	return nil, nil
}
func (contractIdentityStore) UpdateMemberRole(context.Context, identity.UpdateMemberRoleParams) (identity.Member, error) {
	return identity.Member{}, nil
}
func (contractIdentityStore) RemoveMember(context.Context, identity.RemoveMemberParams) error {
	return nil
}
func (contractIdentityStore) ListInvitations(context.Context, int64) ([]identity.Invitation, error) {
	return nil, nil
}
func (contractIdentityStore) CreateOrgInvitation(context.Context, identity.CreateInvitationParams) (identity.IssuedInvitation, error) {
	return identity.IssuedInvitation{}, nil
}
func (contractIdentityStore) RevokeInvitation(context.Context, identity.RevokeInvitationParams) error {
	return nil
}
func (contractIdentityStore) PreviewInvitation(context.Context, string, int64) (identity.InvitationPreview, error) {
	return identity.InvitationPreview{}, nil
}
func (contractIdentityStore) AcceptInvitation(context.Context, identity.AcceptInvitationParams) (identity.AcceptedInvitation, error) {
	return identity.AcceptedInvitation{}, nil
}
func (contractIdentityStore) ListOrgAPIKeys(context.Context, int64) ([]identity.APIKeyInfo, error) {
	return nil, nil
}
func (contractIdentityStore) IssueOrgAPIKey(context.Context, identity.IssueOrgAPIKeyParams) (identity.IssuedOrgAPIKey, error) {
	return identity.IssuedOrgAPIKey{}, nil
}
func (contractIdentityStore) RevokeOrgAPIKey(context.Context, int64, int64, int64) error { return nil }
func (contractIdentityStore) UpdateUserProfile(context.Context, int64, string) (identity.User, error) {
	return identity.User{}, nil
}
func (contractIdentityStore) ListUserIdentities(context.Context, int64) ([]identity.UserIdentity, error) {
	return nil, nil
}
func (contractIdentityStore) UnlinkUserIdentity(context.Context, int64, int64) (identity.UserIdentity, error) {
	return identity.UserIdentity{}, nil
}
func (contractIdentityStore) ListUserSessions(context.Context, int64) ([]identity.ActiveSession, error) {
	return nil, nil
}
func (contractIdentityStore) RevokeUserSession(context.Context, int64, int64) error { return nil }
func (contractIdentityStore) RevokeOtherUserSessions(context.Context, int64, int64) (int64, error) {
	return 0, nil
}
func (contractIdentityStore) BindIdentityToUser(context.Context, int64, identity.ExternalIdentity) (identity.BindIdentityResult, error) {
	return identity.BindIdentityResult{}, nil
}
func (contractIdentityStore) CreateOTPChallenge(context.Context, identity.OTPChallengeParams) (int64, error) {
	return 0, nil
}
func (contractIdentityStore) RollbackUnsentOTPChallenge(context.Context, int64, bool) error {
	return nil
}
func (contractIdentityStore) VerifyOTPChallenge(context.Context, identity.OTPChannel, string, string) error {
	return nil
}

type contractOAuthClient struct{}

func (contractOAuthClient) AuthCodeURL(string, string, string) string {
	return "https://idp.example.com/auth"
}
func (contractOAuthClient) Exchange(context.Context, string, string, string) (identity.ExternalIdentity, error) {
	return identity.ExternalIdentity{}, nil
}
func (contractOAuthClient) RequiresNonce() bool   { return false }
func (contractOAuthClient) SecureCookies() bool   { return false }
func (contractOAuthClient) FlowCookieKey() []byte { return []byte("0123456789abcdef0123456789abcdef") }

type contractMailer struct{}

func (contractMailer) Send(context.Context, mailer.Message) error { return nil }

type contractSMSSender struct{}

func (contractSMSSender) SendOTP(context.Context, sms.Message) error { return nil }

type contractAuditStore struct {
	events []audit.Event
}

func (c contractAuditStore) ListAuditLogs(context.Context, audit.ListOptions) ([]audit.Event, error) {
	return c.events, nil
}

type contractWebhookStore struct{}

func (contractWebhookStore) ListWebhooks(context.Context, int64) ([]webhook.Subscription, error) {
	return nil, nil
}
func (contractWebhookStore) CreateWebhook(context.Context, webhook.CreateParams) (webhook.Subscription, error) {
	return webhook.Subscription{}, nil
}
func (contractWebhookStore) UpdateWebhook(context.Context, webhook.UpdateParams) (webhook.Subscription, error) {
	return webhook.Subscription{}, nil
}
func (contractWebhookStore) DeleteWebhook(context.Context, int64, int64) error { return nil }
func (contractWebhookStore) RotateWebhookSecret(context.Context, int64, int64, []byte, string) (webhook.Subscription, error) {
	return webhook.Subscription{}, nil
}
func (contractWebhookStore) EnqueueWebhookTest(context.Context, int64, int64) (webhook.TestEnqueueResult, error) {
	return webhook.TestEnqueueResult{}, nil
}
func (contractWebhookStore) ListWebhookDeliveries(context.Context, webhook.DeliveryListOptions) ([]webhook.Delivery, error) {
	return nil, nil
}

type contractAnalyticsStore struct {
	statsFn    func(context.Context, int64, string, analytics.StatsOptions) (*analytics.Stats, error)
	overviewFn func(context.Context, int64, analytics.OrgOverviewOptions) (*analytics.OrgOverview, error)
}

func (c contractAnalyticsStore) Stats(ctx context.Context, tenantID int64, code string, opts analytics.StatsOptions) (*analytics.Stats, error) {
	if c.statsFn != nil {
		return c.statsFn(ctx, tenantID, code, opts)
	}
	return &analytics.Stats{Code: code, From: opts.From, To: opts.To, Granularity: opts.Granularity}, nil
}

func (c contractAnalyticsStore) OrgOverview(ctx context.Context, tenantID int64, opts analytics.OrgOverviewOptions) (*analytics.OrgOverview, error) {
	if c.overviewFn != nil {
		return c.overviewFn(ctx, tenantID, opts)
	}
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	return &analytics.OrgOverview{Days: 7, From: now, To: now, PreviousFrom: now, PreviousTo: now}, nil
}

type contractAPIKeyAuth struct {
	token string
}

func (a contractAPIKeyAuth) Authenticate(_ context.Context, tok string) (identity.Principal, error) {
	if tok == a.token {
		return identity.Principal{
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   1,
			Scopes:    identity.AllAPIKeyScopes(),
		}, nil
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}

type contractLinkStore struct {
	mem    *linkmem.Store
	listFn func(context.Context, link.ListOptions) ([]link.AdminLink, error)
	updFn  func(context.Context, int64, string, *int64, link.Update) (*link.AdminLink, error)
}

func (c *contractLinkStore) Create(ctx context.Context, l *link.Link) error {
	if c.mem != nil {
		return c.mem.Create(ctx, l)
	}
	return nil
}
func (c *contractLinkStore) List(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error) {
	if c.listFn != nil {
		return c.listFn(ctx, opts)
	}
	return nil, nil
}
func (c *contractLinkStore) GetForTenant(context.Context, int64, string, *int64) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (c *contractLinkStore) Update(ctx context.Context, tenantID int64, code string, domainID *int64, u link.Update) (*link.AdminLink, error) {
	if c.updFn != nil {
		return c.updFn(ctx, tenantID, code, domainID, u)
	}
	return nil, link.ErrNotFound
}
func (c *contractLinkStore) Delete(context.Context, int64, string, *int64) (link.DeleteResult, error) {
	return link.DeleteResult{}, link.ErrNotFound
}
func (c *contractLinkStore) Restore(context.Context, int64, string, *int64) (*link.AdminLink, error) {
	return nil, link.ErrNotFound
}
func (c *contractLinkStore) PermanentDelete(context.Context, int64, string, *int64) (link.DeleteResult, error) {
	return link.DeleteResult{}, link.ErrNotFound
}
func (c *contractLinkStore) BulkAction(_ context.Context, _ int64, req link.BulkActionRequest) (*link.BulkActionResult, error) {
	return &link.BulkActionResult{
		Action:    req.Action,
		Requested: len(req.Codes),
		Succeeded: []link.Link{{Code: "ok1"}},
		Failed:    []link.BulkActionFailure{{Code: "bad1", Err: link.ErrNotFound}},
	}, nil
}

type contractBulkImportStore struct {
	job bulkimport.ImportJob
}

func (c contractBulkImportStore) CreateImportJob(_ context.Context, tenantID int64, filename string, _ []byte, totalRows int) (bulkimport.ImportJob, error) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	return bulkimport.ImportJob{
		ID:        1,
		TenantID:  tenantID,
		ActorKind: "api_key",
		Filename:  filename,
		Status:    bulkimport.StatusPending,
		TotalRows: totalRows,
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}
func (c contractBulkImportStore) GetImportJob(_ context.Context, _ int64, jobID int64) (bulkimport.ImportJob, error) {
	if jobID == 404 {
		return bulkimport.ImportJob{}, bulkimport.ErrNotFound
	}
	return c.job, nil
}
func (c contractBulkImportStore) ListImportJobs(context.Context, bulkimport.ListJobsOptions) ([]bulkimport.ImportJob, error) {
	return []bulkimport.ImportJob{c.job}, nil
}
func (c contractBulkImportStore) ListImportJobErrors(context.Context, int64, int64, int, int) ([]bulkimport.ImportJobError, error) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	return []bulkimport.ImportJobError{{
		ID:           1,
		TenantID:     1,
		ImportJobID:  c.job.ID,
		RowNumber:    2,
		RawURL:       "ftp://bad",
		ErrorCode:    "INVALID_URL",
		ErrorMessage: "url: only http and https are allowed",
		CreatedAt:    now,
	}}, nil
}

type contractTagStore struct {
	items []link.Tag
}

func (c *contractTagStore) ListTags(context.Context, int64) ([]link.Tag, error) {
	return c.items, nil
}
func (c *contractTagStore) CreateTag(_ context.Context, tenantID int64, name string, color link.TagColor) (*link.Tag, error) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	return &link.Tag{ID: 7, TenantID: tenantID, Name: name, Color: color, CreatedAt: now, UpdatedAt: now}, nil
}
func (c *contractTagStore) UpdateTag(_ context.Context, tenantID, tagID int64, u link.TagUpdate) (*link.Tag, error) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	name := "tag"
	if u.Name != nil {
		name = *u.Name
	}
	color := link.DefaultTagColor
	if u.Color != nil {
		color = *u.Color
	}
	return &link.Tag{ID: tagID, TenantID: tenantID, Name: name, Color: color, CreatedAt: now, UpdatedAt: now}, nil
}
func (c *contractTagStore) DeleteTag(context.Context, int64, int64) error { return nil }

type contractDomainStore struct {
	items []link.Domain
}

func (c *contractDomainStore) ListDomains(context.Context, int64) ([]link.Domain, error) {
	return c.items, nil
}

func (c *contractDomainStore) CreateDomain(_ context.Context, tenantID int64, host string, _ *int64, _ int) (*link.Domain, error) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	d := link.Domain{
		ID:                1,
		TenantID:          tenantID,
		Host:              host,
		Status:            link.DomainStatusPending,
		VerificationToken: "ori-verify-test",
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	c.items = append(c.items, d)
	return &d, nil
}

func (c *contractDomainStore) RequestDomainVerify(_ context.Context, tenantID, domainID int64) (*link.Domain, error) {
	if domainID != 1 {
		return nil, link.ErrDomainNotFound
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	return &link.Domain{
		ID:                1,
		TenantID:          tenantID,
		Host:              "go.example.com",
		Status:            link.DomainStatusPending,
		VerificationToken: "ori-verify-test",
		CreatedAt:         now,
		UpdatedAt:         now,
	}, nil
}

func (c *contractDomainStore) DeleteDomain(_ context.Context, _ int64, domainID int64, force bool) (link.DeleteDomainResult, error) {
	if domainID == 2 && !force {
		return link.DeleteDomainResult{}, link.ErrDomainInUse
	}
	if domainID == 1 || domainID == 2 {
		return link.DeleteDomainResult{Host: "go.example.com", WasVerified: true}, nil
	}
	return link.DeleteDomainResult{}, link.ErrDomainNotFound
}

type contractRedirectAuthMethod struct{ id string }

func (m contractRedirectAuthMethod) Descriptor() console.AuthMethodDescriptor {
	return console.AuthMethodDescriptor{
		ID:       m.id,
		Kind:     console.AuthFlowRedirect,
		LoginURL: console.APIV1Prefix + "/auth/" + m.id + "/login",
	}
}
func (contractRedirectAuthMethod) SecureCookies() bool                { return false }
func (contractRedirectAuthMethod) RegisterRoutes(console.AuthToolkit) {}

type contractDemoAuthMethod struct{}

func (contractDemoAuthMethod) Descriptor() console.AuthMethodDescriptor {
	return console.AuthMethodDescriptor{
		ID:       "demo",
		Kind:     console.AuthFlowDemo,
		LoginURL: console.APIV1Prefix + "/auth/demo/login",
	}
}
func (contractDemoAuthMethod) DemoPersonas() []console.DemoPersonaDescriptor {
	return []console.DemoPersonaDescriptor{{
		Role:        "owner",
		Email:       "demo-owner@ori.local",
		Name:        "Owner",
		Description: "Full access",
	}}
}
func (contractDemoAuthMethod) SecureCookies() bool                { return false }
func (contractDemoAuthMethod) RegisterRoutes(console.AuthToolkit) {}

func newContractWebhookCipher(t *testing.T) *webhook.SecretCipher {
	t.Helper()
	key, err := webhook.ParseMasterKeyHex(strings.Repeat("12", 32))
	if err != nil {
		t.Fatalf("ParseMasterKeyHex: %v", err)
	}
	c, err := webhook.NewSecretCipher(key)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	return c
}

func TestOpenAPISpecVersionAndErrorCodeSync(t *testing.T) {
	doc := console.LoadOpenAPISpecForTest(t)
	if ver, _ := doc["openapi"].(string); ver != "3.1.0" {
		t.Fatalf("openapi version = %q, want 3.1.0", ver)
	}

	components := console.AsMapForTest(t, doc["components"], "components")
	schemas := console.AsMapForTest(t, components["schemas"], "components.schemas")
	specCodes := readSchemaEnumStrings(t, schemas, "ErrorCode")
	slices.Sort(specCodes)

	sessions := contractAuditSessionStore{}
	idStore := contractIdentityStore{}
	anStore := contractAnalyticsStore{}
	oidcMethod, err := identityapi.NewOAuthAuthMethod("oidc", contractOAuthClient{})
	if err != nil {
		t.Fatalf("NewOAuthAuthMethod(oidc): %v", err)
	}
	emailMethod, err := identityapi.NewEmailOTPAuthMethod("email", identityapi.EmailOTPOptions{Store: idStore, Sender: contractMailer{}})
	if err != nil {
		t.Fatalf("NewEmailOTPAuthMethod: %v", err)
	}
	phoneMethod, err := identityapi.NewPhoneOTPAuthMethod("phone", identityapi.PhoneOTPOptions{Store: idStore, Sender: contractSMSSender{}})
	if err != nil {
		t.Fatalf("NewPhoneOTPAuthMethod: %v", err)
	}

	modules := []console.Module{
		linkapi.NewLinksModule(&contractLinkStore{mem: linkmem.New()}),
		linkapi.NewTagsModule(&contractTagStore{}),
		linkapi.NewDomainsModule(&contractDomainStore{}),
		identityapi.NewOrgsModule(sessions, idStore),
		identityapi.NewMembersModule(idStore),
		identityapi.NewInvitationsModule(sessions, idStore),
		identityapi.NewAPIKeysModule(idStore),
		identityapi.NewAccountModule(sessions, idStore),
		analytics.NewStatsModule(anStore),
		webhook.NewConsoleModule(contractWebhookStore{}, newContractWebhookCipher(t), safehttp.URLValidationOptions{}),
		bulkimport.NewConsoleModule(contractBulkImportStore{}),
	}

	var combined []string
	combined = append(combined, console.AllErrorCodes()...)
	moduleAndCoreSeen := make(map[string]struct{}, len(combined))
	for _, code := range combined {
		if _, dup := moduleAndCoreSeen[code]; dup {
			t.Fatalf("duplicate error code %q in console core", code)
		}
		moduleAndCoreSeen[code] = struct{}{}
	}
	for _, mod := range modules {
		ep, ok := mod.(console.ErrorCodeProvider)
		if !ok {
			t.Fatalf("console module %q must implement console.ErrorCodeProvider", mod.Name())
		}
		for _, code := range ep.ErrorCodes() {
			if _, dup := moduleAndCoreSeen[code]; dup {
				t.Fatalf("duplicate error code %q across console core and module %q", code, mod.Name())
			}
			moduleAndCoreSeen[code] = struct{}{}
			combined = append(combined, code)
		}
	}
	authSeen := make(map[string]struct{})
	for _, am := range []console.AuthMethod{oidcMethod, emailMethod, phoneMethod} {
		ep, ok := am.(console.ErrorCodeProvider)
		if !ok {
			t.Fatalf("auth method %q must implement console.ErrorCodeProvider", am.Descriptor().ID)
		}
		for _, code := range ep.ErrorCodes() {
			if _, dup := moduleAndCoreSeen[code]; dup {
				t.Fatalf("auth method %q error code %q collides with console/module", am.Descriptor().ID, code)
			}
			if _, seen := authSeen[code]; !seen {
				authSeen[code] = struct{}{}
				combined = append(combined, code)
			}
		}
	}
	slices.Sort(combined)

	if !slices.Equal(specCodes, combined) {
		t.Fatalf("ErrorCode enum drift between api/openapi.yaml and Go code:\nopenapi(%d)=%v\ngo(%d)=%v",
			len(specCodes), specCodes, len(combined), combined)
	}

	targetTypes := audit.AllTargetTypes()
	wantTargets := make([]string, 0, len(targetTypes))
	for _, tt := range targetTypes {
		wantTargets = append(wantTargets, string(tt))
	}
	slices.Sort(wantTargets)
	specTargets := readSchemaEnumStrings(t, schemas, "AuditTargetType")
	slices.Sort(specTargets)
	if !slices.Equal(specTargets, wantTargets) {
		t.Fatalf("AuditTargetType enum drift:\nopenapi=%v\naudit=%v", specTargets, wantTargets)
	}

	metaKeys := audit.AllMetaFilterKeys()
	wantMetaKeys := make([]string, 0, len(metaKeys))
	for _, mk := range metaKeys {
		wantMetaKeys = append(wantMetaKeys, string(mk))
	}
	slices.Sort(wantMetaKeys)
	specMetaKeys := readSchemaEnumStrings(t, schemas, "AuditMetaFilterKey")
	slices.Sort(specMetaKeys)
	if !slices.Equal(specMetaKeys, wantMetaKeys) {
		t.Fatalf("AuditMetaFilterKey enum drift:\nopenapi=%v\naudit=%v", specMetaKeys, wantMetaKeys)
	}

	sseEventTypes := events.AllEventTypes()
	wantEventTypes := make([]string, 0, len(sseEventTypes))
	for _, et := range sseEventTypes {
		wantEventTypes = append(wantEventTypes, string(et))
	}
	slices.Sort(wantEventTypes)
	specEventTypes := readSchemaEnumStrings(t, schemas, "SSEEventType")
	slices.Sort(specEventTypes)
	if !slices.Equal(specEventTypes, wantEventTypes) {
		t.Fatalf("SSEEventType enum drift:\nopenapi=%v\nevents=%v", specEventTypes, wantEventTypes)
	}

	sseResourceTypes := events.AllResourceTypes()
	wantResourceTypes := make([]string, 0, len(sseResourceTypes))
	for _, rt := range sseResourceTypes {
		wantResourceTypes = append(wantResourceTypes, string(rt))
	}
	slices.Sort(wantResourceTypes)
	specResourceTypes := readSchemaEnumStrings(t, schemas, "SSEResourceType")
	slices.Sort(specResourceTypes)
	if !slices.Equal(specResourceTypes, wantResourceTypes) {
		t.Fatalf("SSEResourceType enum drift:\nopenapi=%v\nevents=%v", specResourceTypes, wantResourceTypes)
	}
}

func readSchemaEnumStrings(t *testing.T, schemas map[string]any, name string) []string {
	t.Helper()
	s := console.AsMapForTest(t, schemas[name], "components.schemas."+name)
	enumRaw := console.AsSliceForTest(t, s["enum"], "components.schemas."+name+".enum")
	out := make([]string, 0, len(enumRaw))
	for i, item := range enumRaw {
		str, ok := item.(string)
		if !ok || str == "" {
			t.Fatalf("%s.enum[%d] = %#v, want non-empty string", name, i, item)
		}
		out = append(out, str)
	}
	return out
}

func TestOpenAPIRoutesCoverAllRegisteredConsoleRoutes(t *testing.T) {
	doc := console.LoadOpenAPISpecForTest(t)
	pathsMap := console.AsMapForTest(t, doc["paths"], "paths")

	cipher := newContractWebhookCipher(t)
	memEvents := events.NewMemoryBroker()
	t.Cleanup(func() { _ = memEvents.Close() })
	anStore := contractAnalyticsStore{}

	idStore := contractIdentityStore{}
	sessions := contractAuditSessionStore{}
	oidcMethod, err := identityapi.NewOAuthAuthMethod("oidc", contractOAuthClient{})
	if err != nil {
		t.Fatalf("NewOAuthAuthMethod(oidc): %v", err)
	}
	githubMethod, err := identityapi.NewOAuthAuthMethod("github", contractOAuthClient{})
	if err != nil {
		t.Fatalf("NewOAuthAuthMethod(github): %v", err)
	}
	emailMethod, err := identityapi.NewEmailOTPAuthMethod("email", identityapi.EmailOTPOptions{Store: idStore, Sender: contractMailer{}})
	if err != nil {
		t.Fatalf("NewEmailOTPAuthMethod: %v", err)
	}
	phoneMethod, err := identityapi.NewPhoneOTPAuthMethod("phone", identityapi.PhoneOTPOptions{Store: idStore, Sender: contractSMSSender{}})
	if err != nil {
		t.Fatalf("NewPhoneOTPAuthMethod: %v", err)
	}
	demoMethod, err := identityapi.NewDemoAuthMethod("demo", identityapi.DemoOptions{
		Personas: []identityapi.DemoPersona{
			{Role: identity.RoleOwner, Email: "demo-owner@ori.local", Name: "Owner"},
		},
	})
	if err != nil {
		t.Fatalf("NewDemoAuthMethod: %v", err)
	}

	mux := console.NewFullContractMuxForTest(t,
		sessions,
		idStore,
		[]console.AuthMethod{oidcMethod, githubMethod, emailMethod, phoneMethod, demoMethod},
		linkapi.NewLinksModule(&contractLinkStore{mem: linkmem.New()}),
		linkapi.NewTagsModule(&contractTagStore{}),
		linkapi.NewDomainsModule(&contractDomainStore{}),
		identityapi.NewOrgsModule(sessions, idStore),
		identityapi.NewMembersModule(idStore),
		identityapi.NewInvitationsModule(sessions, idStore),
		identityapi.NewAPIKeysModule(idStore),
		identityapi.NewAccountModule(sessions, idStore),
		webhook.NewConsoleModule(contractWebhookStore{}, cipher, safehttp.URLValidationOptions{}),
		sse.NewConsoleModule(memEvents, sse.Options{}),
		analytics.NewStatsModule(anStore),
		analytics.NewOverviewModule(anStore),
		auditapi.NewModule(contractAuditStore{}),
		bulkimport.NewConsoleModule(contractBulkImportStore{}),
		mcpapi.NewConsoleModule(mcpapi.Options{}),
	)

	// 1. 正向校验：api/openapi.yaml 中每个 /api/v1/* 操作都能在完全装配的 console mux 匹配到精确路由模式。
	oaRoutes := make(map[string]struct{})
	for routePath, pathItemAny := range pathsMap {
		if !strings.HasPrefix(routePath, console.APIV1Prefix) {
			continue
		}
		pathItem := console.AsMapForTest(t, pathItemAny, "paths."+routePath)
		concretePath := routePath
		concretePath = strings.ReplaceAll(concretePath, "{code}", "AbC123xy")
		concretePath = strings.ReplaceAll(concretePath, "{id}", "1")
		concretePath = strings.ReplaceAll(concretePath, "{user_id}", "2")

		for _, method := range []string{"get", "post", "patch", "delete"} {
			if _, hasOp := pathItem[method]; !hasOp {
				continue
			}
			upperMethod := strings.ToUpper(method)
			wantPattern := upperMethod + " " + routePath
			oaRoutes[wantPattern] = struct{}{}

			req := httptest.NewRequest(upperMethod, concretePath, nil)
			_, gotPattern := mux.Handler(req)
			if gotPattern != wantPattern {
				t.Errorf("openapi operation %q resolved on ServeMux to %q, want %q", wantPattern, gotPattern, wantPattern)
			}
		}
	}

	// 2. 反向守门：扫描 internal/console 与已垂直拆出的模块源码中的 Handle("METHOD ...") 声明，防止新增路由漏写 api/openapi.yaml。
	staticRoutes := collectStaticConsoleRoutes(t, ".", "../webhook", "../sse", "../analytics", "../audit/auditapi", "../identity/identityapi", "../link/linkapi", "../bulkimport", "../mcpserver/mcpapi")
	for _, pat := range staticRoutes {
		if _, ok := oaRoutes[pat]; !ok {
			t.Errorf("registered console route %q is missing from api/openapi.yaml", pat)
		}
	}
}

type contractAuditSessionStore struct{}

func (contractAuditSessionStore) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}

func (contractAuditSessionStore) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{User: identity.User{ID: 1, Email: "owner@example.com", Name: "Owner"}}, nil
}

func (contractAuditSessionStore) RevokeSession(context.Context, string) error { return nil }

func (contractAuditSessionStore) AuthenticateSessionForOrg(context.Context, string, int64) (identity.Principal, error) {
	return identity.Principal{
		Tenant:    tenant.Tenant{ID: 1},
		ActorKind: identity.ActorUser,
		ActorID:   1,
		Role:      identity.RoleOwner,
	}, nil
}

func TestOpenAPIAuditLiveResponsesConformToSchemas(t *testing.T) {
	doc := console.LoadOpenAPISpecForTest(t)
	components := console.AsMapForTest(t, doc["components"], "components")
	schemas := console.AsMapForTest(t, components["schemas"], "components.schemas")

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	auditStore := contractAuditStore{
		events: []audit.Event{
			{
				ID:         12,
				TenantID:   1,
				ActorKind:  audit.ActorUser,
				ActorEmail: "owner@example.com",
				ActorName:  "Owner",
				Action:     audit.ActionLinkUpdate,
				TargetType: audit.TargetLink,
				TargetID:   "AbCd1234",
				RequestID:  "req-oa-1",
				Metadata:   json.RawMessage(`{"previous_url":"https://legacy.example.com","url":"https://example.com/v2"}`),
				CreatedAt:  now,
			},
			{
				ID:         11,
				TenantID:   1,
				ActorKind:  audit.ActorSystem,
				Action:     audit.ActionLinkCreate,
				TargetType: audit.TargetLink,
				TargetID:   "AbCd1234",
				Metadata:   json.RawMessage(`{"url":"https://legacy.example.com"}`),
				CreatedAt:  now.Add(-time.Minute),
			},
			{
				ID:         10,
				TenantID:   1,
				ActorKind:  audit.ActorSystem,
				Action:     audit.ActionOrgCreate,
				TargetType: audit.TargetOrg,
				TargetID:   "1",
				Metadata:   json.RawMessage(`{}`),
				CreatedAt:  now.Add(-2 * time.Minute),
			},
		},
	}

	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   contractAuditSessionStore{},
		Modules:    []console.Module{auditapi.NewModule(auditStore)},
	})
	h := srv.Routes()

	sessionTok, _, _ := identity.SessionToken.Generate()
	doSessionJSON := func(target string) (*httptest.ResponseRecorder, any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var decoded any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("GET %s non-JSON (%d): %v", target, rec.Code, err)
			}
		}
		return rec, decoded
	}

	recAudit, bodyAudit := doSessionJSON("/api/v1/audit-logs?limit=2&target_type=link&target_id=AbCd1234&meta_key=previous_url&meta_value=https://legacy.example.com")
	if recAudit.Code != http.StatusOK {
		t.Fatalf("GET /audit-logs = %d, body = %s", recAudit.Code, recAudit.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ListAuditLogsResponse"}, bodyAudit, "ListAuditLogsResponse")

	recBadCursor, bodyBadCursor := doSessionJSON("/api/v1/audit-logs?cursor=123")
	if recBadCursor.Code != http.StatusBadRequest {
		t.Fatalf("GET /audit-logs?cursor=123 = %d, want 400", recBadCursor.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ErrorResponse"}, bodyBadCursor, "ErrorResponse")
	errObj := console.AsMapForTest(t, bodyBadCursor, "error_response")
	if errObj["code"] != console.CodeInvalidRequest {
		t.Errorf("bad cursor code = %v, want %s", errObj["code"], console.CodeInvalidRequest)
	}
}

func TestOpenAPIAnalyticsLiveResponsesConformToSchemas(t *testing.T) {
	doc := console.LoadOpenAPISpecForTest(t)
	components := console.AsMapForTest(t, doc["components"], "components")
	schemas := console.AsMapForTest(t, components["schemas"], "components.schemas")

	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	pct := 25.0
	anStore := contractAnalyticsStore{
		statsFn: func(_ context.Context, _ int64, code string, opts analytics.StatsOptions) (*analytics.Stats, error) {
			return &analytics.Stats{
				Code:           code,
				Granularity:    analytics.StatsGranularityDay,
				TotalClicks:    10,
				LastClickedAt:  &now,
				RangeClicks:    10,
				RangeBotClicks: 1,
				From:           opts.From,
				To:             opts.To,
				Clicks:         []analytics.DayClicks{{Day: opts.From, Clicks: 10, BotClicks: 1}},
				Referrers:      []analytics.DimensionCount{{Value: "direct", Clicks: 9}},
				Countries:      []analytics.DimensionCount{{Value: "CN", Clicks: 9}},
				Devices:        []analytics.DimensionCount{{Value: click.DeviceDesktop, Clicks: 9}, {Value: click.DeviceBot, Clicks: 1}},
				OS:             []analytics.DimensionCount{{Value: click.OSMacOS, Clicks: 9}},
				Browsers:       []analytics.DimensionCount{{Value: click.BrowserChrome, Clicks: 9}},
				Triggers:       []analytics.DimensionCount{{Value: click.TriggerClick, Clicks: 9}},
				DailyVisitors:  []analytics.DayVisitors{{Day: opts.From, Visitors: 5}},
				UniqueVisitors: 5,
			}, nil
		},
		overviewFn: func(_ context.Context, _ int64, opts analytics.OrgOverviewOptions) (*analytics.OrgOverview, error) {
			to := link.DayStart(now)
			from := to.AddDate(0, 0, -(opts.Days - 1))
			prevTo := from.AddDate(0, 0, -1)
			prevFrom := from.AddDate(0, 0, -opts.Days)
			return &analytics.OrgOverview{
				Days:         opts.Days,
				From:         from,
				To:           to,
				PreviousFrom: prevFrom,
				PreviousTo:   prevTo,
				Summary: analytics.OrgOverviewSummary{
					Clicks:                  10,
					BotClicks:               1,
					PreviousClicks:          8,
					PreviousBotClicks:       0,
					ClicksChangePct:         &pct,
					UniqueVisitors:          5,
					PreviousUniqueVisitors:  4,
					UniqueVisitorsChangePct: &pct,
					TotalLinks:              2,
					ActiveLinks:             2,
					LinkUsage:               2,
					LinkQuota:               100,
				},
				Daily: []analytics.OrgOverviewDay{{
					Day:            from,
					Clicks:         10,
					BotClicks:      1,
					Visitors:       5,
					PreviousDay:    prevFrom,
					PreviousClicks: 8,
					MA7Clicks:      1.43,
					MA7HumanClicks: 1.29,
				}},
				TopLinks: []analytics.OrgOverviewTopLink{{
					Rank:        1,
					ID:          1,
					Code:        "AbC123xy",
					URL:         "https://example.com/contract",
					Title:       "Contract Link",
					Status:      link.StatusActive,
					Clicks:      10,
					BotClicks:   1,
					TotalClicks: 10,
					Tags:        []link.TagSummary{{ID: 1, Name: "promo", Color: link.TagColorMint}},
				}},
				Tags: []analytics.OrgOverviewTagStats{{
					Rank:            1,
					ID:              1,
					Name:            "promo",
					Color:           link.TagColorMint,
					LinkCount:       1,
					ActiveLinkCount: 1,
					Clicks:          10,
					BotClicks:       1,
				}},
				Untagged: analytics.OrgOverviewUntaggedStats{
					LinkCount:       1,
					ActiveLinkCount: 1,
				},
			}, nil
		},
	}

	tok := "orik_" + strings.Repeat("55", 32)
	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:       contractAPIKeyAuth{token: tok},
		Authorizer: identity.NewMapAuthorizer(),
		Modules: []console.Module{
			analytics.NewStatsModule(anStore),
			analytics.NewOverviewModule(anStore),
		},
	})
	h := srv.Routes()

	doGet := func(target string) (*httptest.ResponseRecorder, any) {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var decoded any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("GET %s non-JSON (%d): %v", target, rec.Code, err)
			}
		}
		return rec, decoded
	}

	recStats, bodyStats := doGet("/api/v1/links/AbC123xy/stats")
	if recStats.Code != http.StatusOK {
		t.Fatalf("GET /links/AbC123xy/stats = %d, body = %s", recStats.Code, recStats.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/LinkStatsResponse"}, bodyStats, "LinkStatsResponse")

	recOv, bodyOv := doGet("/api/v1/analytics/overview?days=7")
	if recOv.Code != http.StatusOK {
		t.Fatalf("GET /analytics/overview = %d, body = %s", recOv.Code, recOv.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/OrgOverviewResponse"}, bodyOv, "OrgOverviewResponse")

	recOvBad, bodyOvBad := doGet("/api/v1/analytics/overview?days=14")
	if recOvBad.Code != http.StatusBadRequest {
		t.Fatalf("GET /analytics/overview?days=14 = %d, want 400", recOvBad.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ErrorResponse"}, bodyOvBad, "ErrorResponse")
	errObj := console.AsMapForTest(t, bodyOvBad, "error_response")
	if details, _ := errObj["details"].(map[string]any); details["field"] != "days" {
		t.Errorf("bad overview days details = %#v, want field=days", errObj["details"])
	}
}

func TestOpenAPILiveHTTPResponsesConformToSchemas(t *testing.T) {
	doc := console.LoadOpenAPISpecForTest(t)
	components := console.AsMapForTest(t, doc["components"], "components")
	schemas := console.AsMapForTest(t, components["schemas"], "components.schemas")

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var createdCode string
	store := &contractLinkStore{
		mem: linkmem.New(),
		listFn: func(context.Context, link.ListOptions) ([]link.AdminLink, error) {
			return []link.AdminLink{{
				Link: link.Link{
					ID:        1,
					Code:      createdCode,
					URL:       "https://example.com/contract",
					Version:   1,
					TenantID:  1,
					CreatedAt: now,
				},
			}}, nil
		},
		updFn: func(context.Context, int64, string, *int64, link.Update) (*link.AdminLink, error) {
			return nil, fmt.Errorf("update link: %w", link.ErrVersionConflict)
		},
	}
	idemStore := console.NewFakeIdempotencyStoreForTest()
	tok := "orik_" + strings.Repeat("66", 32)

	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:            contractAPIKeyAuth{token: tok},
		Authorizer:      identity.NewMapAuthorizer(),
		Sessions:        contractAuditSessionStore{},
		AuthMethods:     []console.AuthMethod{contractRedirectAuthMethod{id: "oidc"}, contractDemoAuthMethod{}},
		Idempotency:     idemStore,
		RiskScanEnabled: true,
		PublicBaseURL:   "https://s.example.com",
		Modules: []console.Module{
			linkapi.NewLinksModule(store),
			linkapi.NewTagsModule(&contractTagStore{
				items: []link.Tag{{ID: 1, TenantID: 1, Name: "promo", Color: link.TagColorMint, LinkCount: 1, CreatedAt: now, UpdatedAt: now}},
			}),
			linkapi.NewDomainsModule(&contractDomainStore{}, linkapi.WithDomainCNAMETarget("s.example.com")),
		},
	})
	h := srv.Routes()

	doJSON := func(method, target, body string, hdrs ...[2]string) (*httptest.ResponseRecorder, any) {
		t.Helper()
		var bodyReader io.Reader
		if body != "" {
			bodyReader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, bodyReader)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, kv := range hdrs {
			req.Header.Set(kv[0], kv[1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var decoded any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("%s %s returned non-JSON (%d): %q: %v", method, target, rec.Code, rec.Body.String(), err)
			}
		}
		return rec, decoded
	}

	assertErrorConformance := func(t *testing.T, rec *httptest.ResponseRecorder, decoded any, wantStatus int, wantCode string) map[string]any {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status = %d, want %d, body = %s", rec.Code, wantStatus, rec.Body.String())
		}
		obj, ok := decoded.(map[string]any)
		if !ok {
			t.Fatalf("error body is %T, want object", decoded)
		}
		if _, hasLegacy := obj["error"]; hasLegacy {
			t.Fatalf("error body must not contain legacy 'error' key: %v", obj)
		}
		console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ErrorResponse"}, decoded, "ErrorResponse")
		if obj["code"] != wantCode {
			t.Fatalf("code = %v, want %q", obj["code"], wantCode)
		}
		return obj
	}

	// 1. Capabilities 200
	recCap, bodyCap := doJSON(http.MethodGet, "/api/v1/capabilities", "")
	if recCap.Code != http.StatusOK {
		t.Fatalf("GET /capabilities = %d", recCap.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/CapabilitiesResponse"}, bodyCap, "CapabilitiesResponse")

	// 2. Create link 201 + Idempotency replay 201 + Idempotency mismatch 422
	linkPayload := `{"url":"https://example.com/contract"}`
	recCreate, bodyCreate := doJSON(http.MethodPost, "/api/v1/links", linkPayload, [2]string{console.IdempotencyHeader, "oa-link-1"})
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("POST /links = %d, body = %s", recCreate.Code, recCreate.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/LinkResponse"}, bodyCreate, "LinkResponse")
	createdCode = bodyCreate.(map[string]any)["code"].(string)

	recReplay, bodyReplay := doJSON(http.MethodPost, "/api/v1/links", linkPayload, [2]string{console.IdempotencyHeader, "oa-link-1"})
	if recReplay.Code != http.StatusCreated || recReplay.Header().Get(console.IdempotencyReplayedHeader) != "true" {
		t.Fatalf("replay = (%d, replayed=%q)", recReplay.Code, recReplay.Header().Get(console.IdempotencyReplayedHeader))
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/LinkResponse"}, bodyReplay, "LinkResponse")

	recReuse, bodyReuse := doJSON(http.MethodPost, "/api/v1/links", `{"url":"https://example.com/different"}`, [2]string{console.IdempotencyHeader, "oa-link-1"})
	assertErrorConformance(t, recReuse, bodyReuse, http.StatusUnprocessableEntity, console.CodeIdempotencyKeyReused)

	// 3. In-progress 409
	inProgKey := "oa-link-inprog"
	inProgHash := sha256.Sum256([]byte(inProgKey))
	_, _ = idemStore.BeginIdempotency(context.Background(), console.IdempotencyBeginParams{
		ScopeKind:   console.IdempotencyScopeTenant,
		ScopeID:     1,
		MethodRoute: "POST /api/v1/links",
		KeyHash:     inProgHash[:],
		RequestHash: console.ComputeIdempotencyRequestHashForTest(http.MethodPost, "POST /api/v1/links", "", []byte(linkPayload)),
		LeaseTTL:    30 * time.Second,
	})
	recInProg, bodyInProg := doJSON(http.MethodPost, "/api/v1/links", linkPayload, [2]string{console.IdempotencyHeader, inProgKey})
	assertErrorConformance(t, recInProg, bodyInProg, http.StatusConflict, console.CodeIdempotencyInProgress)
	if recInProg.Header().Get("Retry-After") != "1" {
		t.Errorf("in-progress Retry-After = %q, want 1", recInProg.Header().Get("Retry-After"))
	}

	// 4. Validation error 400 with details.field
	recBadURL, bodyBadURL := doJSON(http.MethodPost, "/api/v1/links", `{"url":"ftp://bad"}`)
	badURLObj := assertErrorConformance(t, recBadURL, bodyBadURL, http.StatusBadRequest, linkapi.CodeInvalidURL)
	if details, _ := badURLObj["details"].(map[string]any); details["field"] != "url" {
		t.Errorf("bad url details = %#v, want field=url", badURLObj["details"])
	}

	// 5. Optimistic version conflict 409
	recVer, bodyVer := doJSON(http.MethodPatch, "/api/v1/links/"+createdCode, `{"title":"v2","expected_version":1}`)
	assertErrorConformance(t, recVer, bodyVer, http.StatusConflict, linkapi.CodeLinkVersionConflict)

	// 6. List links 200 & Not found 404
	recList, bodyList := doJSON(http.MethodGet, "/api/v1/links", "")
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /links = %d", recList.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ListLinksResponse"}, bodyList, "ListLinksResponse")

	recNotFound, bodyNotFound := doJSON(http.MethodGet, "/api/v1/links/NotFound1", "")
	assertErrorConformance(t, recNotFound, bodyNotFound, http.StatusNotFound, linkapi.CodeLinkNotFound)

	// 7. Tags list 200 + create/replay 201
	recTags, bodyTags := doJSON(http.MethodGet, "/api/v1/tags", "")
	if recTags.Code != http.StatusOK {
		t.Fatalf("GET /tags = %d", recTags.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ListTagsResponse"}, bodyTags, "ListTagsResponse")

	recTag1, bodyTag1 := doJSON(http.MethodPost, "/api/v1/tags", `{"name":"promo","color":"mint"}`, [2]string{console.IdempotencyHeader, "oa-tag-1"})
	if recTag1.Code != http.StatusCreated {
		t.Fatalf("POST /tags = %d, body = %s", recTag1.Code, recTag1.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/TagResponse"}, bodyTag1, "TagResponse")

	recTag2, bodyTag2 := doJSON(http.MethodPost, "/api/v1/tags", `{"name":"promo","color":"mint"}`, [2]string{console.IdempotencyHeader, "oa-tag-1"})
	if recTag2.Code != http.StatusCreated || recTag2.Header().Get(console.IdempotencyReplayedHeader) != "true" {
		t.Fatalf("POST /tags replay = (%d, replayed=%q)", recTag2.Code, recTag2.Header().Get(console.IdempotencyReplayedHeader))
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/TagResponse"}, bodyTag2, "TagResponse")
}

func TestOpenAPIBulkImportAndBulkActionLiveResponsesConformToSchemas(t *testing.T) {
	doc := console.LoadOpenAPISpecForTest(t)
	components := console.AsMapForTest(t, doc["components"], "components")
	schemas := console.AsMapForTest(t, components["schemas"], "components.schemas")

	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	importJob := bulkimport.ImportJob{
		ID:               1,
		TenantID:         1,
		ActorKind:        "api_key",
		Filename:         "links.csv",
		Status:           bulkimport.StatusCompleted,
		TotalRows:        2,
		ProcessedRows:    2,
		SucceededRows:    1,
		FailedRows:       1,
		LastProcessedRow: 2,
		CreatedAt:        now,
		UpdatedAt:        now,
		StartedAt:        &now,
		FinishedAt:       &now,
	}

	tok := "orik_" + strings.Repeat("77", 32)
	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, prometheus.NewRegistry(), console.Options{
		Keys:        contractAPIKeyAuth{token: tok},
		Authorizer:  identity.NewMapAuthorizer(),
		Idempotency: console.NewFakeIdempotencyStoreForTest(),
		Modules: []console.Module{
			linkapi.NewLinksModule(&contractLinkStore{mem: linkmem.New()}),
			bulkimport.NewConsoleModule(contractBulkImportStore{job: importJob}),
		},
	})
	h := srv.Routes()

	doReq := func(method, target, ct, body string) (*httptest.ResponseRecorder, any) {
		t.Helper()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var decoded any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("%s %s returned non-JSON (%d): %q: %v", method, target, rec.Code, rec.Body.String(), err)
			}
		}
		return rec, decoded
	}

	recBulk, bodyBulk := doReq(http.MethodPost, "/api/v1/links/bulk", "application/json", `{"action":"disable","codes":["ok1","bad1"]}`)
	if recBulk.Code != http.StatusOK {
		t.Fatalf("POST /links/bulk = %d, body = %s", recBulk.Code, recBulk.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/BulkLinkActionResponse"}, bodyBulk, "BulkLinkActionResponse")

	recImp, bodyImp := doReq(http.MethodPost, "/api/v1/link-imports?filename=links.csv", "text/csv", "url,title\nhttps://example.com,Example\n")
	if recImp.Code != http.StatusAccepted {
		t.Fatalf("POST /link-imports = %d, body = %s", recImp.Code, recImp.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ImportJobResponse"}, bodyImp, "ImportJobResponse")

	recList, bodyList := doReq(http.MethodGet, "/api/v1/link-imports", "", "")
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /link-imports = %d", recList.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ListImportJobsResponse"}, bodyList, "ListImportJobsResponse")

	recGet, bodyGet := doReq(http.MethodGet, "/api/v1/link-imports/1", "", "")
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /link-imports/1 = %d", recGet.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ImportJobResponse"}, bodyGet, "ImportJobResponse")

	recErrs, bodyErrs := doReq(http.MethodGet, "/api/v1/link-imports/1/errors", "", "")
	if recErrs.Code != http.StatusOK {
		t.Fatalf("GET /link-imports/1/errors = %d", recErrs.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ListImportJobErrorsResponse"}, bodyErrs, "ListImportJobErrorsResponse")

	recNotFound, bodyNotFound := doReq(http.MethodGet, "/api/v1/link-imports/404", "", "")
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("GET /link-imports/404 = %d, want 404", recNotFound.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ErrorResponse"}, bodyNotFound, "ErrorResponse")
}

func TestOpenAPIDomainsLiveResponsesConformToSchemas(t *testing.T) {
	doc := console.LoadOpenAPISpecForTest(t)
	components := console.AsMapForTest(t, doc["components"], "components")
	schemas := console.AsMapForTest(t, components["schemas"], "components.schemas")

	domStore := &contractDomainStore{}
	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    contractAuditSessionStore{},
		Idempotency: console.NewFakeIdempotencyStoreForTest(),
		Modules: []console.Module{
			linkapi.NewDomainsModule(domStore, linkapi.WithDomainCNAMETarget("s.example.com")),
		},
	})
	h := srv.Routes()

	sessionTok, _, _ := identity.SessionToken.Generate()
	doSessionJSON := func(method, target, body string, hdrs ...[2]string) (*httptest.ResponseRecorder, any) {
		t.Helper()
		var bodyReader io.Reader
		if body != "" {
			bodyReader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, bodyReader)
		req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: sessionTok})
		req.Header.Set("X-Org-ID", "1")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, kv := range hdrs {
			req.Header.Set(kv[0], kv[1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var decoded any
		if rec.Body.Len() > 0 {
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("%s %s returned non-JSON (%d): %q: %v", method, target, rec.Code, rec.Body.String(), err)
			}
		}
		return rec, decoded
	}

	// 1. GET /api/v1/domains -> 200
	recList0, bodyList0 := doSessionJSON(http.MethodGet, "/api/v1/domains", "")
	if recList0.Code != http.StatusOK {
		t.Fatalf("GET /domains = %d, body = %s", recList0.Code, recList0.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ListDomainsResponse"}, bodyList0, "ListDomainsResponse")

	// 2. POST /api/v1/domains -> 201 + Idempotency replay 201
	domPayload := `{"host":"go.example.com"}`
	recCreate, bodyCreate := doSessionJSON(http.MethodPost, "/api/v1/domains", domPayload, [2]string{console.IdempotencyHeader, "oa-dom-1"})
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("POST /domains = %d, body = %s", recCreate.Code, recCreate.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/DomainResponse"}, bodyCreate, "DomainResponse")

	recReplay, bodyReplay := doSessionJSON(http.MethodPost, "/api/v1/domains", domPayload, [2]string{console.IdempotencyHeader, "oa-dom-1"})
	if recReplay.Code != http.StatusCreated || recReplay.Header().Get(console.IdempotencyReplayedHeader) != "true" {
		t.Fatalf("POST /domains replay = (%d, replayed=%q)", recReplay.Code, recReplay.Header().Get(console.IdempotencyReplayedHeader))
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/DomainResponse"}, bodyReplay, "DomainResponse")

	// 3. Invalid host -> 400 INVALID_DOMAIN_HOST
	recBadHost, bodyBadHost := doSessionJSON(http.MethodPost, "/api/v1/domains", `{"host":"localhost"}`)
	if recBadHost.Code != http.StatusBadRequest {
		t.Fatalf("POST /domains localhost = %d, want 400", recBadHost.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ErrorResponse"}, bodyBadHost, "ErrorResponse")
	if errObj := console.AsMapForTest(t, bodyBadHost, "bad_host"); errObj["code"] != linkapi.CodeInvalidDomainHost {
		t.Fatalf("bad host code = %v, want %s", errObj["code"], linkapi.CodeInvalidDomainHost)
	}

	// 4. POST /api/v1/domains/1/verify -> 202
	recVerify, bodyVerify := doSessionJSON(http.MethodPost, "/api/v1/domains/1/verify", "")
	if recVerify.Code != http.StatusAccepted {
		t.Fatalf("POST /domains/1/verify = %d, body = %s", recVerify.Code, recVerify.Body.String())
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/DomainResponse"}, bodyVerify, "DomainResponse")

	// 5. DELETE /api/v1/domains/2 without force -> 409 DOMAIN_IN_USE
	recInUse, bodyInUse := doSessionJSON(http.MethodDelete, "/api/v1/domains/2", "")
	if recInUse.Code != http.StatusConflict {
		t.Fatalf("DELETE /domains/2 = %d, want 409", recInUse.Code)
	}
	console.ValidateSchemaForTest(t, schemas, map[string]any{"$ref": "#/components/schemas/ErrorResponse"}, bodyInUse, "ErrorResponse")
	if errObj := console.AsMapForTest(t, bodyInUse, "domain_in_use"); errObj["code"] != linkapi.CodeDomainInUse {
		t.Fatalf("domain in use code = %v, want %s", errObj["code"], linkapi.CodeDomainInUse)
	}

	// 6. DELETE /api/v1/domains/1 -> 204
	recDel, _ := doSessionJSON(http.MethodDelete, "/api/v1/domains/1", "")
	if recDel.Code != http.StatusNoContent {
		t.Fatalf("DELETE /domains/1 = %d, want 204", recDel.Code)
	}
}

func collectStaticConsoleRoutes(t *testing.T, dirs ...string) []string {
	t.Helper()
	reHandle := regexp.MustCompile(`Handle\("((?:GET|POST|PATCH|DELETE))\s+"\s*\+\s*(?:console\.)?([A-Za-z0-9_]+)(?:\s*\+\s*"([^"]*)")?`)
	constMap := map[string]string{
		"APIV1Prefix":      console.APIV1Prefix,
		"capabilitiesPath": console.APIV1Prefix + "/capabilities",
		"authLogoutPath":   console.APIV1Prefix + "/auth/logout",
		"mePath":           console.APIV1Prefix + "/me",
	}

	var out []string
	for _, dir := range dirs {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatalf("glob go files in %s: %v", dir, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatalf("read %s: %v", f, err)
			}
			for _, m := range reHandle.FindAllStringSubmatch(string(raw), -1) {
				method, sym, suffix := m[1], m[2], m[3]
				prefix, ok := constMap[sym]
				if !ok {
					continue
				}
				out = append(out, method+" "+prefix+suffix)
			}
		}
	}
	return out
}
