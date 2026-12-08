package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"ori/internal/console"
	"ori/internal/identity/identityapi"
	"ori/internal/platform/mailer"
	"ori/internal/platform/sms"
)

type otpCleaner interface {
	CleanupExpiredOTPChallenges(ctx context.Context, retention time.Duration, limit int) (int64, error)
}

/*
initPhoneOTPAuthMethod 按 console.auth.phone_otp.provider 构造短信发送通道与 PhoneOTPAuthMethod。
provider 为空时返回 nil，表示关闭手机号验证码登录。
*/
func initPhoneOTPAuthMethod(
	cfg PhoneOTPConfig,
	store identityapi.OTPStore,
	loginGuard identityapi.OTPLoginGuard,
	demoSandbox *console.DemoSandboxPolicy,
	allowTestHosts []string,
	logger *slog.Logger,
) (console.AuthMethod, error) {
	if !cfg.Enabled() {
		return nil, nil
	}
	var (
		sender sms.Sender
		err    error
	)
	switch cfg.Provider {
	case sms.ProviderWebhook:
		sender, err = sms.NewWebhookSender(sms.WebhookConfig{
			URL:              cfg.WebhookURL,
			Token:            cfg.WebhookToken,
			Timeout:          cfg.Timeout,
			AllowedPorts:     cfg.AllowedPorts,
			AllowedHostPorts: allowTestHosts,
		})
		if err != nil {
			return nil, fmt.Errorf("init sms webhook sender: %w", err)
		}
	case sms.ProviderLog:
		if logger != nil {
			logger.Warn("phone otp sms provider is set to log mode; do not use in production")
		}
		sender = sms.NewLogSender(logger)
	default:
		return nil, fmt.Errorf("unsupported phone_otp provider %q", cfg.Provider)
	}

	method, err := identityapi.NewPhoneOTPAuthMethod("phone", identityapi.PhoneOTPOptions{
		Store:         store,
		Sender:        sender,
		LoginGuard:    loginGuard,
		DemoSandbox:   demoSandbox,
		TTL:           cfg.TTL,
		Cooldown:      cfg.Cooldown,
		MaxPerHour:    cfg.MaxPerHour,
		MaxAttempts:   cfg.MaxAttempts,
		SecureCookies: cfg.SecureCookies,
	})
	if err != nil {
		return nil, fmt.Errorf("init phone otp auth method: %w", err)
	}
	if logger != nil {
		logger.Info("initialized phone otp auth method", "provider", cfg.Provider)
	}
	return method, nil
}

/*
initEmailOTPAuthMethod 按 console.auth.email_otp.provider 构造邮件发送通道与 EmailOTPAuthMethod。
provider 为空时返回 nil，表示关闭邮箱验证码登录；provider="smtp" 时直接复用顶层 SMTP 配置。
*/
func initEmailOTPAuthMethod(
	cfg EmailOTPConfig,
	smtpCfg mailer.SMTPConfig,
	store identityapi.OTPStore,
	loginGuard identityapi.OTPLoginGuard,
	demoSandbox *console.DemoSandboxPolicy,
	logger *slog.Logger,
) (console.AuthMethod, error) {
	if !cfg.Enabled() {
		return nil, nil
	}
	var (
		sender mailer.Sender
		err    error
	)
	switch cfg.Provider {
	case mailer.ProviderSMTP:
		sender, err = mailer.NewSMTPSender(smtpCfg)
		if err != nil {
			return nil, fmt.Errorf("init email otp smtp sender: %w", err)
		}
	case mailer.ProviderLog:
		if logger != nil {
			logger.Warn("email otp mailer provider is set to log mode; do not use in production")
		}
		sender = mailer.NewLogSender(logger)
	default:
		return nil, fmt.Errorf("unsupported email_otp provider %q", cfg.Provider)
	}

	method, err := identityapi.NewEmailOTPAuthMethod("email", identityapi.EmailOTPOptions{
		Store:         store,
		Sender:        sender,
		LoginGuard:    loginGuard,
		DemoSandbox:   demoSandbox,
		TTL:           cfg.TTL,
		Cooldown:      cfg.Cooldown,
		MaxPerHour:    cfg.MaxPerHour,
		MaxAttempts:   cfg.MaxAttempts,
		SecureCookies: cfg.SecureCookies,
	})
	if err != nil {
		return nil, fmt.Errorf("init email otp auth method: %w", err)
	}
	if logger != nil {
		logger.Info("initialized email otp auth method", "provider", cfg.Provider)
	}
	return method, nil
}

/*
otpWorkerModule 负责定期分批清理过期的手机与邮箱验证码挑战记录。
与 sessions 清理一致，不要求 worker 重复配置通道参数，也能清理“先开后关”后的存量挑战行。
*/
type otpWorkerModule struct {
	cleaner         otpCleaner
	cleanupInterval time.Duration
	retention       time.Duration
}

func (m otpWorkerModule) Name() string { return "otp" }

func (m otpWorkerModule) RegisterWorker(r WorkerRegistrar) error {
	if m.cleaner == nil {
		return errors.New("otp cleaner is nil")
	}
	r.Periodic(cleanupBatchTask("otp.cleanup", m.cleanupInterval, m.retention, m.cleaner.CleanupExpiredOTPChallenges))
	return nil
}
