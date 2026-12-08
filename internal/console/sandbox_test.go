package console

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/identity"
)

func TestDemoSandboxPolicy(t *testing.T) {
	var nilPolicy *DemoSandboxPolicy
	if nilPolicy.IsDemoOrg("demo:team") || nilPolicy.IsDemoUser("demo-owner@ori.local") || nilPolicy.AllowsTargetURL("https://go.dev") {
		t.Fatal("nil DemoSandboxPolicy must return false for all predicates")
	}

	policy := NewDemoSandboxPolicy(DemoSandboxOptions{
		OrgExternalIDs:     []string{"demo:team", "demo:personal"},
		UserEmails:         []string{"Demo-Owner@ori.local"},
		AllowedTargetHosts: []string{"Go.Dev.", "github.com", "example.com", "com", "bad host"},
	})

	if !policy.IsDemoOrg("demo:team") || !policy.IsDemoOrg("demo:personal") || policy.IsDemoOrg("") || policy.IsDemoOrg("prod:org") {
		t.Fatal("IsDemoOrg mismatch")
	}
	if !policy.IsDemoUser("demo-owner@ori.local") || !policy.IsDemoUser("  DEMO-OWNER@ORI.LOCAL ") || policy.IsDemoUser("real@example.com") {
		t.Fatal("IsDemoUser mismatch")
	}

	wantHosts := []string{"example.com", "github.com", "go.dev"}
	if got := policy.AllowedHosts(); !slices.Equal(got, wantHosts) {
		t.Fatalf("AllowedHosts() = %v, want %v", got, wantHosts)
	}

	cases := []struct {
		url  string
		want bool
	}{
		{url: "https://go.dev/doc/", want: true},
		{url: "https://pkg.go.dev/net/http", want: true},
		{url: "https://GITHUB.COM./XiaoYu994/ori", want: true},
		{url: "http://ori.example.com/demo", want: true},
		{url: "https://evil-go.dev/", want: false},
		{url: "https://go.dev.evil.com/", want: false},
		{url: "https://evil.com/path?next=https://go.dev", want: false},
		{url: "http://127.0.0.1/", want: false},
		{url: "javascript:alert(1)", want: false},
		{url: "", want: false},
	}
	for _, tc := range cases {
		if got := policy.AllowsTargetURL(tc.url); got != tc.want {
			t.Errorf("AllowsTargetURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}

type stubClosedSessionMgr struct {
	gotToken string
}

func (s *stubClosedSessionMgr) CreateSessionForIdentity(ctx context.Context, _ identity.ExternalIdentity, _ time.Duration) (identity.IssuedSession, error) {
	s.gotToken = identity.RegistrationInviteTokenFrom(ctx)
	return identity.IssuedSession{}, identity.ErrRegistrationClosed
}
func (s *stubClosedSessionMgr) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{}, identity.ErrUnauthenticated
}
func (s *stubClosedSessionMgr) RevokeSession(context.Context, string) error { return nil }

type stubDemoCapMethod struct{}

func (stubDemoCapMethod) Descriptor() AuthMethodDescriptor {
	return AuthMethodDescriptor{ID: "demo", Kind: AuthFlowDemo, LoginURL: APIV1Prefix + "/auth/demo/login"}
}
func (stubDemoCapMethod) SecureCookies() bool        { return false }
func (stubDemoCapMethod) RegisterRoutes(AuthToolkit) {}

func TestCapabilitiesAndRegistrationClosedRedirect(t *testing.T) {
	sandbox := NewDemoSandboxPolicy(DemoSandboxOptions{
		OrgExternalIDs:     []string{"demo:team"},
		AllowedTargetHosts: []string{"github.com", "go.dev"},
	})
	srv := New(nil, 2*time.Second, prometheus.NewRegistry(), Options{
		AuthMethods:      []AuthMethod{stubDemoCapMethod{}},
		RegistrationMode: identity.RegistrationModeInviteOnly,
		DemoSandbox:      sandbox,
	})

	req := httptest.NewRequest(http.MethodGet, capabilitiesPath, nil)
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET capabilities = %d, want 200", rec.Code)
	}
	var caps capabilitiesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if !caps.Auth.Demo || caps.Auth.RegistrationMode != identity.RegistrationModeInviteOnly || caps.Auth.AllowOrgCreate {
		t.Fatalf("caps.Auth = %+v, want demo=true invite_only allow_org_create=false", caps.Auth)
	}
	if !slices.Equal(caps.Auth.DemoAllowedHosts, []string{"github.com", "go.dev"}) {
		t.Fatalf("DemoAllowedHosts = %v, want [github.com go.dev]", caps.Auth.DemoAllowedHosts)
	}

	// 验证 IssueSession：从 return_to 提取邀请令牌、HTML OAuth 回调遇注册关闭跳回 /login。
	mgr := &stubClosedSessionMgr{}
	ah := newAuthHandler(nil, nil, mgr, nil, http.NewCrossOriginProtection(), time.Hour)
	token := "orii_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	htmlReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/github/callback", nil)
	htmlReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	htmlRec := httptest.NewRecorder()
	ah.IssueSession(htmlRec, htmlReq, identity.ExternalIdentity{Issuer: "https://github.com", Subject: "u1"}, IssueSessionOptions{
		ProviderID: "github",
		ReturnTo:   "/invitations/accept?token=" + token,
	})
	if mgr.gotToken != token {
		t.Fatalf("extracted invite token = %q, want %q", mgr.gotToken, token)
	}
	if htmlRec.Code != http.StatusFound {
		t.Fatalf("HTML registration closed status = %d, want 302", htmlRec.Code)
	}
	if loc := htmlRec.Header().Get("Location"); loc == "" || loc[:len("/login?")] != "/login?" {
		t.Fatalf("HTML redirect location = %q, want /login?auth_error=registration_closed...", loc)
	}

	jsonReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/verify", nil)
	jsonReq.Header.Set("Accept", "application/json")
	jsonRec := httptest.NewRecorder()
	ah.IssueSession(jsonRec, jsonReq, identity.ExternalIdentity{Issuer: identity.EmailIssuer, Subject: "a@b.com"}, IssueSessionOptions{})
	if jsonRec.Code != http.StatusForbidden {
		t.Fatalf("JSON registration closed status = %d, want 403", jsonRec.Code)
	}
}
