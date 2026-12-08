package identityapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
	"ori/internal/platform/mailer"
)

// EmailOTPOptions 控制邮箱验证码登录插件的存储、发信通道、有效期与防刷参数。
type EmailOTPOptions struct {
	Store         OTPStore
	Sender        mailer.Sender
	LoginGuard    OTPLoginGuard
	DemoSandbox   *console.DemoSandboxPolicy
	TTL           time.Duration
	Cooldown      time.Duration
	MaxPerHour    int
	MaxAttempts   int
	SecureCookies bool
}

/*
EmailOTPAuthMethod 是基于邮箱一次性验证码的非跳转型登录插件。
暴露 POST /api/v1/auth/{id}/send-code 与 POST /api/v1/auth/{id}/verify，
复用底座 IP 限流、CrossOriginProtection 与 console.SessionIssuer；
核验通过后产出 EmailVerified=true 且 LinkByVerifiedEmail=true 的身份以自动挂载到既有同邮箱已验证用户。
*/
type EmailOTPAuthMethod struct {
	id             string
	sendCodePath   string
	verifyCodePath string
	bindPath       string
	store          OTPStore
	sender         mailer.Sender
	loginGuard     OTPLoginGuard
	demoSandbox    *console.DemoSandboxPolicy
	settings       resolvedOTPSettings
}

// NewEmailOTPAuthMethod 校验参数并构造邮箱验证码登录插件。
func NewEmailOTPAuthMethod(id string, opts EmailOTPOptions) (*EmailOTPAuthMethod, error) {
	if !console.ValidAuthMethodID(id) {
		return nil, fmt.Errorf("email otp auth method: invalid id %q", id)
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("email otp auth method %q: store is nil", id)
	}
	if opts.Sender == nil {
		return nil, fmt.Errorf("email otp auth method %q: mailer sender is nil", id)
	}
	base := console.APIV1Prefix + "/auth/" + id
	return &EmailOTPAuthMethod{
		id:             id,
		sendCodePath:   base + "/send-code",
		verifyCodePath: base + "/verify",
		bindPath:       base + "/bind",
		store:          opts.Store,
		sender:         opts.Sender,
		loginGuard:     opts.LoginGuard,
		demoSandbox:    opts.DemoSandbox,
		settings:       resolveOTPSettings(opts.TTL, opts.Cooldown, opts.MaxPerHour, opts.MaxAttempts, opts.SecureCookies),
	}, nil
}

// Descriptor 返回下发给前端的能力描述，附带发码、核验与已登录绑定接口路径。
func (m *EmailOTPAuthMethod) Descriptor() console.AuthMethodDescriptor {
	return console.AuthMethodDescriptor{
		ID:            m.id,
		Kind:          console.AuthFlowEmailOTP,
		SendCodeURL:   m.sendCodePath,
		VerifyCodeURL: m.verifyCodePath,
		BindURL:       m.bindPath,
	}
}

// SecureCookies 返回该登录方式签发会话 Cookie 时使用的 Secure 标记。
func (m *EmailOTPAuthMethod) SecureCookies() bool {
	return m.settings.secureCookies
}

// ErrorCodes 返回邮箱验证码登录插件向 OpenAPI 契约暴露的稳定错误码。
func (m *EmailOTPAuthMethod) ErrorCodes() []string { return EmailOTPErrorCodes() }

// ErrorMapper 返回身份域共享错误映射器。
func (m *EmailOTPAuthMethod) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

// RegisterRoutes 挂载发码、核验（及绑定启用时的 /bind）路由，统一接入底座 IP 限流、no-store 与 CSRF 中间件。
func (m *EmailOTPAuthMethod) RegisterRoutes(tk console.AuthToolkit) {
	wrap := tk.IPRateLimit
	if wrap == nil {
		wrap = func(next http.Handler) http.Handler { return next }
	}
	guard := func(h http.HandlerFunc) http.Handler {
		return wrap(console.NoStore(console.RequireCSRF(tk.Logger, tk.CSRF)(h)))
	}
	tk.Mux.Handle("POST "+m.sendCodePath, guard(func(w http.ResponseWriter, r *http.Request) {
		m.handleSendCode(w, r, tk.Logger, tk.Sessions)
	}))
	tk.Mux.Handle("POST "+m.verifyCodePath, guard(func(w http.ResponseWriter, r *http.Request) {
		m.handleVerify(w, r, tk.Logger, tk.Issuer)
	}))
	if tk.Binder != nil && tk.Sessions != nil {
		tk.Mux.Handle("POST "+m.bindPath, wrap(console.RequireSession(tk.Logger, tk.Sessions, tk.CSRF, console.SessionGuardOptions{WriteAction: true})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m.handleBind(w, r, tk.Logger, tk.Binder)
		}))))
	}
}

type sendEmailOTPRequest struct {
	Email       string `json:"email"`
	InviteToken string `json:"invite_token,omitempty"`
}

type verifyEmailOTPRequest struct {
	Email       string `json:"email"`
	Code        string `json:"code"`
	InviteToken string `json:"invite_token,omitempty"`
}

func (m *EmailOTPAuthMethod) handleSendCode(w http.ResponseWriter, r *http.Request, logger *slog.Logger, sessions console.SessionManager) {
	if httpx.IsClientGone(logger, r) {
		return
	}
	logx.SetAction(r.Context(), "auth.otp_send")
	logx.AddAttrs(r.Context(), slog.String("provider", m.id))

	body, ok := console.ReadSmallRequestBody(logger, w, r)
	if !ok {
		return
	}
	var req sendEmailOTPRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		httpx.WriteAPIError(logger, r.Context(), w, otpDecodeError(err, "email", CodeInvalidEmail, identity.ErrInvalidEmail.Error()))
		return
	}

	email, err := identity.NormalizeEmail(req.Email)
	if err != nil {
		console.WriteMappedError(logger, w, r, "normalize email otp target", err)
		return
	}
	if !enforceOTPSendPolicy(w, r, logger, sessions, m.demoSandbox, m.loginGuard, identity.OTPChannelEmail, email, req.InviteToken) {
		return
	}

	dispatchOTPChallenge(
		w, r, logger, m.store, m.settings,
		identity.OTPChannelEmail, email, identity.MaskEmail(email), "email", "email provider unavailable",
		func(ctx context.Context, code string) error {
			return m.sender.Send(ctx, mailer.BuildOTPMessage(email, code, m.settings.ttl))
		},
	)
}

func (m *EmailOTPAuthMethod) parseVerifyRequest(w http.ResponseWriter, r *http.Request, logger *slog.Logger) (string, string, string, identity.ExternalIdentity, bool) {
	if httpx.IsClientGone(logger, r) {
		return "", "", "", identity.ExternalIdentity{}, false
	}

	body, ok := console.ReadSmallRequestBody(logger, w, r)
	if !ok {
		return "", "", "", identity.ExternalIdentity{}, false
	}
	var req verifyEmailOTPRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		httpx.WriteAPIError(logger, r.Context(), w, otpDecodeError(err, "email", CodeInvalidEmail, identity.ErrInvalidEmail.Error()))
		return "", "", "", identity.ExternalIdentity{}, false
	}

	email, err := identity.NormalizeEmail(req.Email)
	if err != nil {
		console.WriteMappedError(logger, w, r, "normalize email otp target", err)
		return "", "", "", identity.ExternalIdentity{}, false
	}
	if !identity.ValidOTPCode(req.Code) {
		httpx.WriteAPIError(logger, r.Context(), w, console.InvalidFieldError(CodeOTPInvalid, identity.ErrOTPInvalid.Error(), "code"))
		return "", "", "", identity.ExternalIdentity{}, false
	}

	id := identity.ExternalIdentity{
		Issuer:              identity.EmailIssuer,
		Subject:             email,
		Email:               email,
		EmailVerified:       true,
		Name:                "",
		LinkByVerifiedEmail: true,
	}
	return email, req.Code, req.InviteToken, id, true
}

func (m *EmailOTPAuthMethod) handleVerify(w http.ResponseWriter, r *http.Request, logger *slog.Logger, issuer console.SessionIssuer) {
	logx.SetAction(r.Context(), "auth.otp_verify")
	logx.AddAttrs(r.Context(), slog.String("provider", m.id))
	email, code, inviteToken, id, ok := m.parseVerifyRequest(w, r, logger)
	if !ok {
		return
	}
	verifyOTPChallengeAndIssue(
		w, r, logger, m.store, issuer,
		identity.OTPChannelEmail, email, code, inviteToken, id,
		m.settings.secureCookies,
	)
}

func (m *EmailOTPAuthMethod) handleBind(w http.ResponseWriter, r *http.Request, logger *slog.Logger, binder console.IdentityBinder) {
	logx.SetAction(r.Context(), "auth.otp_bind")
	logx.AddAttrs(r.Context(), slog.String("provider", m.id))
	email, code, _, id, ok := m.parseVerifyRequest(w, r, logger)
	if !ok {
		return
	}
	verifyOTPChallengeAndBind(
		w, r, logger, m.store, binder, m.demoSandbox, m.id,
		identity.OTPChannelEmail, email, code, id,
	)
}
