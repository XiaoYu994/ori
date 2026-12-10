package identityapi

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

const otpRollbackTimeout = 2 * time.Second

/*
OTPStore 封装手机或邮箱验证码登录插件所需的挑战持久化和原子核验能力。
接口定义在使用方并控制在 3 个方法以内，生产由 postgres.Store 实现。
*/
type OTPStore interface {
	CreateOTPChallenge(ctx context.Context, p identity.OTPChallengeParams) (int64, error)
	RollbackUnsentOTPChallenge(ctx context.Context, id int64, preserveQuota bool) error
	VerifyOTPChallenge(ctx context.Context, channel identity.OTPChannel, target, code string) error
}

type sendOTPResponse struct {
	ExpiresIn       int `json:"expires_in"`
	CooldownSeconds int `json:"cooldown_seconds"`
}

type resolvedOTPSettings struct {
	ttl           time.Duration
	cooldown      time.Duration
	maxPerHour    int
	maxAttempts   int
	secureCookies bool
}

func resolveOTPSettings(ttl, cooldown time.Duration, maxPerHour, maxAttempts int, secureCookies bool) resolvedOTPSettings {
	if ttl <= 0 {
		ttl = identity.DefaultOTPTTL
	}
	if cooldown <= 0 {
		cooldown = identity.DefaultOTPCooldown
	}
	if maxPerHour <= 0 {
		maxPerHour = identity.DefaultOTPMaxPerHour
	}
	if maxAttempts <= 0 {
		maxAttempts = identity.DefaultOTPMaxAttempts
	}
	return resolvedOTPSettings{
		ttl:           ttl,
		cooldown:      cooldown,
		maxPerHour:    maxPerHour,
		maxAttempts:   maxAttempts,
		secureCookies: secureCookies,
	}
}

func dispatchOTPChallenge(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	store OTPStore,
	cfg resolvedOTPSettings,
	channel identity.OTPChannel,
	target, maskedTarget, targetLogKey, providerUnavailableMsg string,
	sendFn func(ctx context.Context, code string) error,
) {
	code := identity.NewOTPCode()
	salt := identity.NewOTPSalt()

	challengeID, err := store.CreateOTPChallenge(r.Context(), identity.OTPChallengeParams{
		Channel:     channel,
		Target:      target,
		CodeSalt:    salt,
		CodeHash:    identity.HashOTPCode(salt, channel, target, code),
		TTL:         cfg.ttl,
		Cooldown:    cfg.cooldown,
		MaxPerHour:  cfg.maxPerHour,
		MaxAttempts: cfg.maxAttempts,
	})
	if err != nil {
		if errors.Is(err, identity.ErrOTPCooldown) || errors.Is(err, identity.ErrOTPRateLimited) {
			if retryAfter, ok := identity.OTPRetryAfter(err); ok {
				w.Header().Set("Retry-After", strconv.Itoa(console.RetryAfterSeconds(retryAfter)))
			}
			console.WriteMappedError(logger, w, r, "create "+string(channel)+" otp challenge", err)
			return
		}
		httpx.HandleStoreError(logger, w, r, "create "+string(channel)+" otp challenge", err)
		return
	}

	if err := sendFn(r.Context(), code); err != nil {
		// 仅明确由上游渠道失败返错且连接未断开时物理删除释放额度；
		// 客户端主动断连或请求/发信超时期间无法确定短信/邮件是否已发出，保留记录作废验证码以防刷。
		timedOut := isOTPSendTimeout(r.Context(), err)
		preserveQuota := errors.Is(err, context.Canceled) || r.Context().Err() != nil || timedOut
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), otpRollbackTimeout)
		if delErr := store.RollbackUnsentOTPChallenge(rollbackCtx, challengeID, preserveQuota); delErr != nil {
			logger.ErrorContext(r.Context(), "rollback unsent "+string(channel)+" otp challenge", targetLogKey, maskedTarget, "err", delErr)
		}
		cancel()

		if httpx.IsClientGone(logger, r) {
			return
		}
		ctx := r.Context()
		hasEvent := logx.RequestEventFrom(ctx) != nil
		if timedOut {
			if hasEvent {
				logx.SetOp(ctx, "send "+string(channel)+" otp timed out")
				logx.AddAttrs(ctx, slog.String(targetLogKey, maskedTarget))
			} else {
				logger.WarnContext(ctx, "send "+string(channel)+" otp timed out", targetLogKey, maskedTarget, "err", err)
			}
			httpx.WriteAPIError(logger, ctx, w, httpx.NewAPIError(http.StatusGatewayTimeout, console.CodeRequestTimeout, "request timed out").WithCause(err))
			return
		}
		if hasEvent {
			logx.SetOp(ctx, "send "+string(channel)+" otp")
			logx.AddAttrs(ctx, slog.String(targetLogKey, maskedTarget))
		} else {
			logger.ErrorContext(ctx, "send "+string(channel)+" otp", targetLogKey, maskedTarget, "err", err)
		}
		httpx.WriteAPIError(logger, ctx, w, httpx.NewAPIError(http.StatusBadGateway, CodeProviderUnavailable, providerUnavailableMsg).WithCause(err))
		return
	}

	httpx.WriteJSON(logger, r.Context(), w, http.StatusOK, sendOTPResponse{
		ExpiresIn:       max(int(cfg.ttl/time.Second), 1),
		CooldownSeconds: max(int(cfg.cooldown/time.Second), 1),
	})
}

// OTPLoginGuard 在 invite_only 注册模式下于发码前核验目标是否具备登录或受邀注册资格。
type OTPLoginGuard interface {
	CanSendLoginOTP(ctx context.Context, channel identity.OTPChannel, target, inviteToken string) (bool, error)
}

func enforceOTPSendPolicy(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	sessions console.SessionManager,
	demoSandbox *console.DemoSandboxPolicy,
	loginGuard OTPLoginGuard,
	channel identity.OTPChannel,
	target, inviteToken string,
) bool {
	if demoSandbox != nil && channel == identity.OTPChannelEmail && demoSandbox.IsDemoUser(target) {
		console.WriteDemoSandboxRestricted(logger, w, r, "demo accounts cannot request OTP codes")
		return false
	}
	if sessions != nil {
		if cookies := console.SessionCookies(r); len(cookies) == 1 && identity.SessionToken.Valid(cookies[0].Value) {
			info, err := sessions.GetSessionInfo(console.WithRequestSessionMeta(r), cookies[0].Value)
			if err == nil {
				if demoSandbox.IsDemoUser(info.User.Email) {
					console.WriteDemoSandboxRestricted(logger, w, r, "demo accounts cannot bind external identities")
					return false
				}
				// 已登录真实用户向自己账号绑定新邮箱或手机号，放行发码。
				return true
			}
			if !errors.Is(err, identity.ErrUnauthenticated) {
				httpx.HandleStoreError(logger, w, r, "check otp sender session", err)
				return false
			}
		}
	}
	if loginGuard == nil {
		return true
	}
	allowed, err := loginGuard.CanSendLoginOTP(r.Context(), channel, target, inviteToken)
	if err != nil {
		httpx.HandleStoreError(logger, w, r, "check otp login policy", err)
		return false
	}
	if !allowed {
		console.WriteMappedError(logger, w, r, "check otp login policy", identity.ErrRegistrationClosed)
		return false
	}
	return true
}

func verifyOTPChallengeAndIssue(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	store OTPStore,
	issuer console.SessionIssuer,
	channel identity.OTPChannel,
	target, code, inviteToken string,
	id identity.ExternalIdentity,
	secureCookies bool,
) {
	if err := store.VerifyOTPChallenge(r.Context(), channel, target, code); err != nil {
		console.WriteMappedError(logger, w, r, "verify "+string(channel)+" otp challenge", err)
		return
	}

	issuer.IssueSession(w, r, id, console.IssueSessionOptions{
		SecureCookie: secureCookies,
		InviteToken:  inviteToken,
	})
}

type bindIdentityResponse struct {
	Identity     accountIdentityResponse `json:"identity"`
	AlreadyBound bool                    `json:"already_bound"`
}

func verifyOTPChallengeAndBind(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	store OTPStore,
	binder console.IdentityBinder,
	demoSandbox *console.DemoSandboxPolicy,
	providerID string,
	channel identity.OTPChannel,
	target, code string,
	id identity.ExternalIdentity,
) {
	info, ok := console.SessionInfoOrInternalError(logger, w, r)
	if !ok {
		return
	}
	if demoSandbox.IsDemoUser(info.User.Email) {
		console.WriteDemoSandboxRestricted(logger, w, r, "demo accounts cannot bind external identities")
		return
	}
	if binder == nil {
		console.WriteMappedError(logger, w, r, "bind "+string(channel)+" identity", errors.New("identity binder is nil"))
		return
	}
	if err := store.VerifyOTPChallenge(r.Context(), channel, target, code); err != nil {
		console.WriteMappedError(logger, w, r, "verify "+string(channel)+" otp challenge", err)
		return
	}

	res, err := binder.BindIdentityToUser(r.Context(), info.User.ID, id)
	if err != nil {
		if errors.Is(err, identity.ErrIdentityAlreadyBound) {
			logAccountSecurityEvent(
				logger, r, slog.LevelWarn, "account.identity_bind_conflict",
				info.User.ID, info.SessionID,
				"provider", providerID,
				"target", maskIdentityTarget(id.Issuer, id.Subject, id.Email),
			)
		}
		console.WriteMappedError(logger, w, r, "bind "+string(channel)+" identity", err)
		return
	}

	logAccountSecurityEvent(
		logger, r, slog.LevelInfo, "account.identity_bound",
		info.User.ID, info.SessionID,
		"provider", providerID,
		"identity_id", res.Identity.ID,
		"already_bound", res.AlreadyBound,
		"target", maskIdentityTarget(res.Identity.Issuer, res.Identity.Subject, res.Identity.Email),
	)
	httpx.WriteJSON(logger, r.Context(), w, http.StatusOK, bindIdentityResponse{
		Identity:     formatAccountIdentity(res.Identity),
		AlreadyBound: res.AlreadyBound,
	})
}

func otpDecodeError(err error, targetField, targetCode, invalidTargetMsg string) *httpx.APIError {
	switch {
	case console.IsJSONFieldError(err, targetField):
		return console.InvalidFieldError(targetCode, invalidTargetMsg, targetField)
	case console.IsJSONFieldError(err, "code"):
		return console.InvalidFieldError(CodeOTPInvalid, identity.ErrOTPInvalid.Error(), "code")
	default:
		return console.InvalidRequestError(console.DecodeErrorMessage(err))
	}
}

// isOTPSendTimeout 识别建连后底层 net.Conn deadline（*net.OpError / os.ErrDeadlineExceeded）与 context 超时，
// 防止 SMTP/SMS 发信超时被误判为 502 并物理删除 OTP 行绕过防刷额度。
func isOTPSendTimeout(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return true
	}
	return false
}
