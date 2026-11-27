package console

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"shortlink/internal/httpx"
	"shortlink/internal/identity"
	"shortlink/internal/mailer"
)

// EmailOTPOptions 控制邮箱验证码登录插件的存储、发信通道、有效期与防刷参数（ADR 0037）。
type EmailOTPOptions struct {
	Store         OTPStore
	Sender        mailer.Sender
	TTL           time.Duration
	Cooldown      time.Duration
	MaxPerHour    int
	MaxAttempts   int
	SecureCookies bool
}

/*
EmailOTPAuthMethod 是基于邮箱一次性验证码的非跳转型登录插件（ADR 0029、ADR 0037）。
暴露 POST /api/v1/auth/{id}/send-code 与 POST /api/v1/auth/{id}/verify，
复用底座 IP 限流、CrossOriginProtection 与 SessionIssuer；
核验通过后产出 EmailVerified=true 且 LinkByVerifiedEmail=true 的身份以自动挂载到既有同邮箱已验证用户。
*/
type EmailOTPAuthMethod struct {
	id             string
	sendCodePath   string
	verifyCodePath string
	store          OTPStore
	sender         mailer.Sender
	settings       resolvedOTPSettings
}

// NewEmailOTPAuthMethod 校验参数并构造邮箱验证码登录插件。
func NewEmailOTPAuthMethod(id string, opts EmailOTPOptions) (*EmailOTPAuthMethod, error) {
	if !validAuthMethodID(id) {
		return nil, fmt.Errorf("email otp auth method: invalid id %q", id)
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("email otp auth method %q: store is nil", id)
	}
	if opts.Sender == nil {
		return nil, fmt.Errorf("email otp auth method %q: mailer sender is nil", id)
	}
	base := apiV1Prefix + "/auth/" + id
	return &EmailOTPAuthMethod{
		id:             id,
		sendCodePath:   base + "/send-code",
		verifyCodePath: base + "/verify",
		store:          opts.Store,
		sender:         opts.Sender,
		settings:       resolveOTPSettings(opts.TTL, opts.Cooldown, opts.MaxPerHour, opts.MaxAttempts, opts.SecureCookies),
	}, nil
}

// Descriptor 返回下发给前端的能力描述，附带发码与核验接口路径。
func (m *EmailOTPAuthMethod) Descriptor() AuthMethodDescriptor {
	return AuthMethodDescriptor{
		ID:            m.id,
		Kind:          AuthFlowEmailOTP,
		SendCodeURL:   m.sendCodePath,
		VerifyCodeURL: m.verifyCodePath,
	}
}

// SecureCookies 返回该登录方式签发会话 Cookie 时使用的 Secure 标记。
func (m *EmailOTPAuthMethod) SecureCookies() bool {
	return m.settings.secureCookies
}

// RegisterRoutes 挂载发码与核验两个 POST 路由，并统一接入底座 IP 限流中间件。
func (m *EmailOTPAuthMethod) RegisterRoutes(tk AuthToolkit) {
	tk.Mux.Handle("POST "+m.sendCodePath, tk.IPRateLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.handleSendCode(w, r, tk.Logger, tk.CSRF)
	})))
	tk.Mux.Handle("POST "+m.verifyCodePath, tk.IPRateLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.handleVerify(w, r, tk.Logger, tk.CSRF, tk.Issuer)
	})))
}

type sendEmailOTPRequest struct {
	Email string `json:"email"`
}

type verifyEmailOTPRequest struct {
	Email string `json:"email"`
	Code  string `json:"code"`
}

func (m *EmailOTPAuthMethod) handleSendCode(w http.ResponseWriter, r *http.Request, logger *slog.Logger, csrf *http.CrossOriginProtection) {
	if httpx.IsClientGone(logger, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !checkCrossOrigin(logger, csrf, w, r) {
		return
	}

	body, ok := readSmallRequestBody(logger, w, r)
	if !ok {
		return
	}
	var req sendEmailOTPRequest
	if err := decodeStrict(body, &req); err != nil {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, otpDecodeMessage(err, "email", identity.ErrInvalidEmail.Error()))
		return
	}

	email, err := identity.NormalizeEmail(req.Email)
	if err != nil {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvalidEmail.Error())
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

func (m *EmailOTPAuthMethod) handleVerify(w http.ResponseWriter, r *http.Request, logger *slog.Logger, csrf *http.CrossOriginProtection, issuer SessionIssuer) {
	if httpx.IsClientGone(logger, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !checkCrossOrigin(logger, csrf, w, r) {
		return
	}

	body, ok := readSmallRequestBody(logger, w, r)
	if !ok {
		return
	}
	var req verifyEmailOTPRequest
	if err := decodeStrict(body, &req); err != nil {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, otpDecodeMessage(err, "email", identity.ErrInvalidEmail.Error()))
		return
	}

	email, err := identity.NormalizeEmail(req.Email)
	if err != nil {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvalidEmail.Error())
		return
	}
	if !identity.ValidOTPCode(req.Code) {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, identity.ErrOTPInvalid.Error())
		return
	}

	verifyOTPChallengeAndIssue(
		w, r, logger, m.store, issuer,
		identity.OTPChannelEmail, email, req.Code,
		identity.ExternalIdentity{
			Issuer:              identity.EmailIssuer,
			Subject:             email,
			Email:               email,
			EmailVerified:       true,
			Name:                "",
			LinkByVerifiedEmail: true,
		},
		m.settings.secureCookies,
	)
}
