package console

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"shortlink/internal/httpx"
	"shortlink/internal/identity"
	"shortlink/internal/sms"
)

// PhoneOTPOptions 控制手机号验证码登录插件的存储、短信通道、有效期与防刷参数。
type PhoneOTPOptions struct {
	Store         OTPStore
	Sender        sms.Sender
	TTL           time.Duration
	Cooldown      time.Duration
	MaxPerHour    int
	MaxAttempts   int
	SecureCookies bool
}

/*
PhoneOTPAuthMethod 是基于短信一次性验证码的非跳转型登录插件（ADR 0029、ADR 0030）。
它直接实现 AuthMethod 接口，暴露 POST /api/v1/auth/{id}/send-code 与 POST /api/v1/auth/{id}/verify，
复用认证底座的 IP 限流、CrossOriginProtection 与 SessionIssuer，核心会话层零改动。
*/
type PhoneOTPAuthMethod struct {
	id             string
	sendCodePath   string
	verifyCodePath string
	bindPath       string
	store          OTPStore
	sender         sms.Sender
	settings       resolvedOTPSettings
}

// NewPhoneOTPAuthMethod 校验参数并构造手机号验证码登录插件。
func NewPhoneOTPAuthMethod(id string, opts PhoneOTPOptions) (*PhoneOTPAuthMethod, error) {
	if !validAuthMethodID(id) {
		return nil, fmt.Errorf("phone otp auth method: invalid id %q", id)
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("phone otp auth method %q: store is nil", id)
	}
	if opts.Sender == nil {
		return nil, fmt.Errorf("phone otp auth method %q: sms sender is nil", id)
	}
	base := apiV1Prefix + "/auth/" + id
	return &PhoneOTPAuthMethod{
		id:             id,
		sendCodePath:   base + "/send-code",
		verifyCodePath: base + "/verify",
		bindPath:       base + "/bind",
		store:          opts.Store,
		sender:         opts.Sender,
		settings:       resolveOTPSettings(opts.TTL, opts.Cooldown, opts.MaxPerHour, opts.MaxAttempts, opts.SecureCookies),
	}, nil
}

// Descriptor 返回下发给前端的能力描述，附带发码、核验与已登录绑定接口路径。
func (m *PhoneOTPAuthMethod) Descriptor() AuthMethodDescriptor {
	return AuthMethodDescriptor{
		ID:            m.id,
		Kind:          AuthFlowPhoneOTP,
		SendCodeURL:   m.sendCodePath,
		VerifyCodeURL: m.verifyCodePath,
		BindURL:       m.bindPath,
	}
}

// SecureCookies 返回该登录方式签发会话 Cookie 时使用的 Secure 标记。
func (m *PhoneOTPAuthMethod) SecureCookies() bool {
	return m.settings.secureCookies
}

// RegisterRoutes 挂载发码、核验（及绑定启用时的 /bind）路由，统一接入底座 IP 限流、no-store 与 CSRF 中间件。
func (m *PhoneOTPAuthMethod) RegisterRoutes(tk AuthToolkit) {
	wrap := tk.IPRateLimit
	if wrap == nil {
		wrap = func(next http.Handler) http.Handler { return next }
	}
	guard := func(h http.HandlerFunc) http.Handler {
		return wrap(noStore(requireCSRF(tk.Logger, tk.CSRF)(h)))
	}
	tk.Mux.Handle("POST "+m.sendCodePath, guard(func(w http.ResponseWriter, r *http.Request) {
		m.handleSendCode(w, r, tk.Logger)
	}))
	tk.Mux.Handle("POST "+m.verifyCodePath, guard(func(w http.ResponseWriter, r *http.Request) {
		m.handleVerify(w, r, tk.Logger, tk.Issuer)
	}))
	if tk.Binder != nil && tk.Sessions != nil {
		tk.Mux.Handle("POST "+m.bindPath, wrap(requireSession(tk.Logger, tk.Sessions, tk.CSRF, sessionGuardOptions{writeAction: true})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m.handleBind(w, r, tk.Logger, tk.Binder)
		}))))
	}
}

type sendPhoneOTPRequest struct {
	Phone string `json:"phone"`
}

type verifyPhoneOTPRequest struct {
	Phone string `json:"phone"`
	Code  string `json:"code"`
}

func (m *PhoneOTPAuthMethod) handleSendCode(w http.ResponseWriter, r *http.Request, logger *slog.Logger) {
	if httpx.IsClientGone(logger, r) {
		return
	}

	body, ok := readSmallRequestBody(logger, w, r)
	if !ok {
		return
	}
	var req sendPhoneOTPRequest
	if err := decodeStrict(body, &req); err != nil {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, otpDecodeMessage(err, "phone", identity.ErrInvalidPhone.Error()))
		return
	}

	phone, err := identity.NormalizePhone(req.Phone)
	if err != nil {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvalidPhone.Error())
		return
	}

	dispatchOTPChallenge(
		w, r, logger, m.store, m.settings,
		identity.OTPChannelPhone, phone, identity.MaskPhone(phone), "phone", "sms provider unavailable",
		func(ctx context.Context, code string) error {
			return m.sender.SendOTP(ctx, sms.Message{
				To:   phone,
				Code: code,
				TTL:  m.settings.ttl,
			})
		},
	)
}

func (m *PhoneOTPAuthMethod) parseVerifyRequest(w http.ResponseWriter, r *http.Request, logger *slog.Logger) (string, string, identity.ExternalIdentity, bool) {
	if httpx.IsClientGone(logger, r) {
		return "", "", identity.ExternalIdentity{}, false
	}

	body, ok := readSmallRequestBody(logger, w, r)
	if !ok {
		return "", "", identity.ExternalIdentity{}, false
	}
	var req verifyPhoneOTPRequest
	if err := decodeStrict(body, &req); err != nil {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, otpDecodeMessage(err, "phone", identity.ErrInvalidPhone.Error()))
		return "", "", identity.ExternalIdentity{}, false
	}

	phone, err := identity.NormalizePhone(req.Phone)
	if err != nil {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, identity.ErrInvalidPhone.Error())
		return "", "", identity.ExternalIdentity{}, false
	}
	if !identity.ValidOTPCode(req.Code) {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, identity.ErrOTPInvalid.Error())
		return "", "", identity.ExternalIdentity{}, false
	}

	id := identity.ExternalIdentity{
		Issuer:        identity.PhoneIssuer,
		Subject:       phone,
		Email:         "",
		EmailVerified: false,
		Name:          identity.MaskPhone(phone),
	}
	return phone, req.Code, id, true
}

func (m *PhoneOTPAuthMethod) handleVerify(w http.ResponseWriter, r *http.Request, logger *slog.Logger, issuer SessionIssuer) {
	phone, code, id, ok := m.parseVerifyRequest(w, r, logger)
	if !ok {
		return
	}
	verifyOTPChallengeAndIssue(
		w, r, logger, m.store, issuer,
		identity.OTPChannelPhone, phone, code, id,
		m.settings.secureCookies,
	)
}

func (m *PhoneOTPAuthMethod) handleBind(w http.ResponseWriter, r *http.Request, logger *slog.Logger, binder IdentityBinder) {
	phone, code, id, ok := m.parseVerifyRequest(w, r, logger)
	if !ok {
		return
	}
	verifyOTPChallengeAndBind(
		w, r, logger, m.store, binder, m.id,
		identity.OTPChannelPhone, phone, code, id,
	)
}
