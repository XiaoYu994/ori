package console

import (
	"net/http"

	"ori/internal/identity"
	"ori/internal/platform/httpx"
)

const capabilitiesPath = APIV1Prefix + "/capabilities"

type featureCapabilities struct {
	Analytics bool `json:"analytics"`
	Webhooks  bool `json:"webhooks"`
	RiskScan  bool `json:"risk_scan"`
	Email     bool `json:"email"`
	Events    bool `json:"events"`
	Domains   bool `json:"domains"`
	MCP       bool `json:"mcp"`
}

type authCapabilities struct {
	Demo             bool                    `json:"demo"`
	DemoPersonas     []DemoPersonaDescriptor `json:"demo_personas,omitempty"`
	DemoAllowedHosts []string                `json:"demo_allowed_hosts,omitempty"`
	RegistrationMode string                  `json:"registration_mode,omitempty"`
	AllowOrgCreate   bool                    `json:"allow_org_create"`
}

/*
capabilitiesResponse 由服务端当前实际挂载的 AuthMethod 与 Module 自动推导（单一事实来源），
替代旧的 /api/v1/auth/providers，供前端动态渲染登录入口、侧边栏菜单与统计控件。
*/
type capabilitiesResponse struct {
	AuthMethods   []AuthMethodDescriptor `json:"auth_methods"`
	Features      featureCapabilities    `json:"features"`
	Auth          authCapabilities       `json:"auth"`
	PublicBaseURL string                 `json:"public_base_url,omitempty"`
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}
	methods := make([]AuthMethodDescriptor, 0)
	var authCaps authCapabilities
	if s.auth != nil {
		methods = s.auth.descriptors()
		authCaps = s.auth.authCapabilities()
	}
	regMode := s.registrationMode
	if regMode == "" {
		regMode = identity.RegistrationModeOpen
	}
	authCaps.RegistrationMode = regMode
	authCaps.AllowOrgCreate = regMode != identity.RegistrationModeInviteOnly
	if authCaps.Demo && s.demoSandbox != nil {
		authCaps.DemoAllowedHosts = s.demoSandbox.AllowedHosts()
	}
	httpx.WriteJSON(s.logger, r.Context(), w, http.StatusOK, capabilitiesResponse{
		AuthMethods: methods,
		Features: featureCapabilities{
			Analytics: s.hasModule(ModuleAnalytics) || s.hasModule(ModuleOverview),
			Webhooks:  s.hasModule(ModuleWebhooks),
			RiskScan:  s.riskScanEnabled,
			Email:     s.emailEnabled,
			Events:    s.hasModule(ModuleEvents),
			Domains:   s.hasModule(ModuleDomains),
			MCP:       s.hasModule(ModuleMCP),
		},
		Auth:          authCaps,
		PublicBaseURL: s.publicBaseURL,
	})
}
