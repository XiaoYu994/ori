package identityapi

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// DemoPersona 描述演示模式一键登录可选的角色账号。
type DemoPersona struct {
	Role        identity.Role
	Subject     string
	Email       string
	Name        string
	Description string
}

// DemoOptions 控制演示模式登录插件的角色集合与 Cookie Secure 属性。
type DemoOptions struct {
	Personas      []DemoPersona
	SecureCookies bool
}

/*
DemoAuthMethod 是显式开启的演示模式一键登录插件（严格默认关闭）。
暴露 POST /api/v1/auth/{id}/login 接受 {"role":"owner"|"admin"|"member"}，
通过底座 SessionIssuer 签发标准 ori_session 会话，供体验完整 RBAC 与多组织工作台。
*/
type DemoAuthMethod struct {
	id            string
	loginPath     string
	secureCookies bool
	personas      []DemoPersona
	byRole        map[identity.Role]DemoPersona
}

// NewDemoAuthMethod 校验参数并构造演示登录插件。
func NewDemoAuthMethod(id string, opts DemoOptions) (*DemoAuthMethod, error) {
	if !console.ValidAuthMethodID(id) {
		return nil, fmt.Errorf("demo auth method: invalid id %q", id)
	}
	if len(opts.Personas) == 0 {
		return nil, fmt.Errorf("demo auth method %q: at least one persona is required", id)
	}
	personas := make([]DemoPersona, 0, len(opts.Personas))
	byRole := make(map[identity.Role]DemoPersona, len(opts.Personas))
	for _, p := range opts.Personas {
		if !p.Role.Valid() {
			return nil, fmt.Errorf("demo auth method %q: invalid role %q", id, p.Role)
		}
		if _, dup := byRole[p.Role]; dup {
			return nil, fmt.Errorf("demo auth method %q: duplicate role %q", id, p.Role)
		}
		email, err := identity.NormalizeEmail(p.Email)
		if err != nil {
			return nil, fmt.Errorf("demo auth method %q: invalid email %q: %w", id, p.Email, err)
		}
		subject := strings.TrimSpace(p.Subject)
		if subject == "" {
			subject = "demo-" + string(p.Role)
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = email
		}
		norm := DemoPersona{
			Role:        p.Role,
			Subject:     subject,
			Email:       email,
			Name:        name,
			Description: strings.TrimSpace(p.Description),
		}
		personas = append(personas, norm)
		byRole[p.Role] = norm
	}

	return &DemoAuthMethod{
		id:            id,
		loginPath:     console.APIV1Prefix + "/auth/" + id + "/login",
		secureCookies: opts.SecureCookies,
		personas:      personas,
		byRole:        byRole,
	}, nil
}

// Descriptor 返回下发给前端的能力描述。
func (m *DemoAuthMethod) Descriptor() console.AuthMethodDescriptor {
	return console.AuthMethodDescriptor{
		ID:       m.id,
		Kind:     console.AuthFlowDemo,
		LoginURL: m.loginPath,
	}
}

// DemoPersonas 返回按注册顺序排列的演示角色摘要列表，供 /api/v1/capabilities 展示。
func (m *DemoAuthMethod) DemoPersonas() []console.DemoPersonaDescriptor {
	out := make([]console.DemoPersonaDescriptor, 0, len(m.personas))
	for _, p := range m.personas {
		out = append(out, console.DemoPersonaDescriptor{
			Role:        string(p.Role),
			Email:       p.Email,
			Name:        p.Name,
			Description: p.Description,
		})
	}
	return out
}

// SecureCookies 返回签发会话 Cookie 时使用的 Secure 标记。
func (m *DemoAuthMethod) SecureCookies() bool {
	return m.secureCookies
}

// MapError 将演示认证相关错误映射为结构化 HTTP 错误。
func (m *DemoAuthMethod) MapError(err error) (*httpx.APIError, bool) { return MapError(err) }

// RegisterRoutes 挂载演示登录路由，统一接入底座 IP 限流、no-store 与 CSRF 中间件。
func (m *DemoAuthMethod) RegisterRoutes(tk console.AuthToolkit) {
	wrap := tk.IPRateLimit
	if wrap == nil {
		wrap = func(next http.Handler) http.Handler { return next }
	}
	tk.Mux.Handle("POST "+m.loginPath, wrap(console.NoStore(console.RequireCSRF(tk.Logger, tk.CSRF)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.handleLogin(w, r, tk.Logger, tk.Issuer)
	})))))
}

type demoLoginRequest struct {
	Role string `json:"role"`
}

func (m *DemoAuthMethod) handleLogin(w http.ResponseWriter, r *http.Request, logger *slog.Logger, issuer console.SessionIssuer) {
	if httpx.IsClientGone(logger, r) {
		return
	}
	logx.SetAction(r.Context(), "auth.demo_login")
	logx.AddAttrs(r.Context(), slog.String("provider", m.id))

	body, ok := console.ReadSmallRequestBody(logger, w, r)
	if !ok {
		return
	}
	var req demoLoginRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		var apiErr *httpx.APIError
		if console.IsJSONFieldError(err, "role") {
			apiErr = console.InvalidFieldError(CodeInvalidRole, identity.ErrInvalidRole.Error(), "role")
		} else {
			apiErr = console.InvalidRequestError(console.DecodeErrorMessage(err))
		}
		httpx.WriteAPIError(logger, r.Context(), w, apiErr)
		return
	}

	role := identity.Role(strings.ToLower(strings.TrimSpace(req.Role)))
	persona, exists := m.byRole[role]
	if !exists {
		httpx.WriteAPIError(logger, r.Context(), w, console.InvalidFieldError(CodeInvalidRole, identity.ErrInvalidRole.Error(), "role"))
		return
	}

	logx.AddAttrs(r.Context(), slog.String("demo_role", string(persona.Role)))
	issuer.IssueSession(w, r, identity.ExternalIdentity{
		Issuer:              identity.DemoIssuer,
		Subject:             persona.Subject,
		Email:               persona.Email,
		EmailVerified:       true,
		Name:                persona.Name,
		LinkByVerifiedEmail: true,
	}, console.IssueSessionOptions{
		SecureCookie: m.secureCookies,
	})
}
