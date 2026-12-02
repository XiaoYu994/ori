package identityapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/console"
	"ori/internal/identity"
)

func testDemoPersonas() []DemoPersona {
	return []DemoPersona{
		{Role: identity.RoleOwner, Subject: "demo-owner", Email: "demo-owner@ori.local", Name: "林折羽 (Owner)", Description: "全部组织管理权限"},
		{Role: identity.RoleAdmin, Subject: "demo-admin", Email: "demo-admin@ori.local", Name: "陈墨 (Admin)", Description: "成员、密钥与 Webhook 管理"},
		{Role: identity.RoleMember, Subject: "demo-member", Email: "demo-member@ori.local", Name: "苏青 (Member)", Description: "日常短链与标签管理"},
	}
}

func TestDemoAuthMethodDisabledVsEnabled(t *testing.T) {
	disabledSrv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, prometheus.NewRegistry(), console.Options{
		Sessions:   &stubSessionStore{},
		Authorizer: identity.NewMapAuthorizer(),
	})
	disabledHandler := disabledSrv.Routes()

	capRec := httptest.NewRecorder()
	disabledHandler.ServeHTTP(capRec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if capRec.Code != http.StatusOK {
		t.Fatalf("disabled GET /capabilities = %d, want 200", capRec.Code)
	}
	var disabledCaps struct {
		Auth struct {
			Demo bool `json:"demo"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(capRec.Body.Bytes(), &disabledCaps); err != nil {
		t.Fatalf("decode disabled capabilities: %v", err)
	}
	if disabledCaps.Auth.Demo {
		t.Fatal("expected auth.demo=false when DemoAuthMethod is not registered")
	}

	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/demo/login", strings.NewReader(`{"role":"owner"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	disabledHandler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusNotFound {
		t.Fatalf("disabled POST /auth/demo/login = %d, want 404", loginRec.Code)
	}

	demoMethod, err := NewDemoAuthMethod("demo", DemoOptions{Personas: testDemoPersonas()})
	if err != nil {
		t.Fatalf("NewDemoAuthMethod: %v", err)
	}
	sessStore := &stubSessionStore{}
	enabledSrv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second, prometheus.NewRegistry(), console.Options{
		Sessions:    sessStore,
		Authorizer:  identity.NewMapAuthorizer(),
		AuthMethods: []console.AuthMethod{demoMethod},
	})
	enabledHandler := enabledSrv.Routes()

	capRec2 := httptest.NewRecorder()
	enabledHandler.ServeHTTP(capRec2, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if capRec2.Code != http.StatusOK {
		t.Fatalf("enabled GET /capabilities = %d, want 200", capRec2.Code)
	}
	var enabledCaps struct {
		AuthMethods []console.AuthMethodDescriptor `json:"auth_methods"`
		Auth        struct {
			Demo         bool                            `json:"demo"`
			DemoPersonas []console.DemoPersonaDescriptor `json:"demo_personas"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(capRec2.Body.Bytes(), &enabledCaps); err != nil {
		t.Fatalf("decode enabled capabilities: %v", err)
	}
	if !enabledCaps.Auth.Demo || len(enabledCaps.Auth.DemoPersonas) != 3 {
		t.Fatalf("enabled capabilities auth = %+v", enabledCaps.Auth)
	}
	if len(enabledCaps.AuthMethods) != 1 || enabledCaps.AuthMethods[0].Kind != console.AuthFlowDemo || enabledCaps.AuthMethods[0].LoginURL != "/api/v1/auth/demo/login" {
		t.Fatalf("enabled auth_methods = %+v", enabledCaps.AuthMethods)
	}

	okReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/demo/login", strings.NewReader(`{"role":"owner"}`))
	okReq.Header.Set("Content-Type", "application/json")
	okRec := httptest.NewRecorder()
	enabledHandler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("POST /auth/demo/login = %d, body = %s", okRec.Code, okRec.Body.String())
	}
	if cc := okRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if sessStore.lastID.Issuer != identity.DemoIssuer || sessStore.lastID.Subject != "demo-owner" || !sessStore.lastID.EmailVerified {
		t.Errorf("CreateSessionForIdentity got %+v", sessStore.lastID)
	}
	if len(okRec.Result().Cookies()) == 0 {
		t.Fatal("expected session cookie on demo login")
	}

	// 非法角色应返回 400 INVALID_ROLE 且不得签发会话。
	sessStore.lastID = identity.ExternalIdentity{}
	badReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/demo/login", strings.NewReader(`{"role":"viewer"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	enabledHandler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid role status = %d, want 400, body = %s", badRec.Code, badRec.Body.String())
	}
	if !strings.Contains(badRec.Body.String(), console.CodeInvalidRole) {
		t.Errorf("invalid role body = %s, want %s", badRec.Body.String(), console.CodeInvalidRole)
	}
	if sessStore.lastID.Issuer != "" {
		t.Fatalf("invalid role must not issue session, got %+v", sessStore.lastID)
	}
}
