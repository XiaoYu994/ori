package console

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"shortlink/internal/httpx"
	"shortlink/internal/identity"
)

const otpRollbackTimeout = 2 * time.Second

/*
OTPStore 封装手机或邮箱验证码登录插件所需的挑战持久化和原子核验能力（ADR 0030、ADR 0037）。
接口定义在使用方并控制在 3 个方法以内，生产由 postgres.Store 实现。
*/
type OTPStore interface {
	CreateOTPChallenge(ctx context.Context, p identity.OTPChallengeParams) (int64, error)
	DeleteUnsentOTPChallenge(ctx context.Context, id int64) error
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
				w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(retryAfter)))
			}
			httpx.WriteError(logger, r.Context(), w, http.StatusTooManyRequests, err.Error())
			return
		}
		httpx.HandleStoreError(logger, w, r, "create "+string(channel)+" otp challenge", err)
		return
	}

	if err := sendFn(r.Context(), code); err != nil {
		// 发送失败时立即回滚刚写入的挑战，避免白白占用用户冷却期与小时额度。
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), otpRollbackTimeout)
		if delErr := store.DeleteUnsentOTPChallenge(rollbackCtx, challengeID); delErr != nil {
			logger.ErrorContext(r.Context(), "rollback unsent "+string(channel)+" otp challenge", targetLogKey, maskedTarget, "err", delErr)
		}
		cancel()

		if httpx.IsClientGone(logger, r) {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			logger.WarnContext(r.Context(), "send "+string(channel)+" otp timed out", targetLogKey, maskedTarget, "err", err)
			httpx.WriteError(logger, r.Context(), w, http.StatusGatewayTimeout, "request timed out")
			return
		}
		logger.ErrorContext(r.Context(), "send "+string(channel)+" otp", targetLogKey, maskedTarget, "err", err)
		httpx.WriteError(logger, r.Context(), w, http.StatusBadGateway, providerUnavailableMsg)
		return
	}

	httpx.WriteJSON(logger, r.Context(), w, http.StatusOK, sendOTPResponse{
		ExpiresIn:       max(int(cfg.ttl/time.Second), 1),
		CooldownSeconds: max(int(cfg.cooldown/time.Second), 1),
	})
}

func verifyOTPChallengeAndIssue(
	w http.ResponseWriter,
	r *http.Request,
	logger *slog.Logger,
	store OTPStore,
	issuer SessionIssuer,
	channel identity.OTPChannel,
	target, code string,
	id identity.ExternalIdentity,
	secureCookies bool,
) {
	if err := store.VerifyOTPChallenge(r.Context(), channel, target, code); err != nil {
		if errors.Is(err, identity.ErrOTPInvalid) {
			httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, identity.ErrOTPInvalid.Error())
			return
		}
		httpx.HandleStoreError(logger, w, r, "verify "+string(channel)+" otp challenge", err)
		return
	}

	issuer.IssueSession(w, r, id, IssueSessionOptions{
		SecureCookie: secureCookies,
	})
}

func otpDecodeMessage(err error, targetField, invalidTargetMsg string) string {
	switch {
	case isJSONFieldError(err, targetField):
		return invalidTargetMsg
	case isJSONFieldError(err, "code"):
		return identity.ErrOTPInvalid.Error()
	default:
		return decodeErrorMessage(err)
	}
}

func retryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	return max(int((d+time.Second-1)/time.Second), 1)
}
