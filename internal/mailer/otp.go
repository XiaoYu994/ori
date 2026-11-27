package mailer

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
)

const (
	// ProviderSMTP 表示复用顶层 SMTP 配置同步发送邮箱验证码。
	ProviderSMTP = "smtp"
	// ProviderLog 表示仅通过日志输出验证码的本地开发模式。
	ProviderLog = "log"
)

// ValidOTPProvider 报告 provider 是否为受支持的邮箱验证码发送实现名。
func ValidOTPProvider(provider string) bool {
	return provider == ProviderSMTP || provider == ProviderLog
}

// BuildOTPMessage 构造登录一次性验证码纯文本邮件。
func BuildOTPMessage(to, code string, ttl time.Duration) Message {
	var b strings.Builder
	fmt.Fprintf(&b, "你好，\n\n")
	fmt.Fprintf(&b, "你的 Shortlink 登录验证码为：%s\n\n", strings.TrimSpace(code))
	fmt.Fprintf(&b, "验证码有效期为 %s，仅限本人本次登录使用，切勿转发他人。\n", formatOTPTTL(ttl))
	fmt.Fprintf(&b, "如非本人操作，请直接忽略此邮件。\n")
	return Message{
		To:      strings.TrimSpace(to),
		Subject: "Shortlink 登录验证码",
		Body:    b.String(),
	}
}

func formatOTPTTL(ttl time.Duration) string {
	secs := max(int(ttl.Round(time.Second)/time.Second), 1)
	if secs%60 == 0 {
		return fmt.Sprintf("%d 分钟", secs/60)
	}
	if secs > 60 {
		return fmt.Sprintf("%d 分 %d 秒", secs/60, secs%60)
	}
	return fmt.Sprintf("%d 秒", secs)
}

// LogSender 仅用于本地开发与调试：把邮件验证码输出到 slog，不连接真实 SMTP 服务器。
type LogSender struct {
	logger *slog.Logger
}

// NewLogSender 构造本地日志模式邮件发送器。
func NewLogSender(logger *slog.Logger) *LogSender {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &LogSender{logger: logger}
}

// Send 在 ctx 未取消且邮件头部、正文合法时将开发验证码写入日志。
func (s *LogSender) Send(ctx context.Context, msg Message) error {
	if s == nil {
		return MarkPermanent(fmt.Errorf("%w: nil log sender", ErrInvalidConfig))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, toAddr, err := parseEnvelopeAddr(msg.To, "to")
	if err != nil {
		return err
	}
	subject := strings.TrimSpace(msg.Subject)
	if subject == "" {
		return MarkPermanent(fmt.Errorf("%w: subject is required", ErrInvalidMessage))
	}
	if containsHeaderControl(subject) {
		return MarkPermanent(fmt.Errorf("%w: subject", ErrHeaderInjection))
	}
	if strings.ContainsRune(msg.Body, '\x00') || strings.TrimSpace(msg.Body) == "" {
		return MarkPermanent(fmt.Errorf("%w: body is required", ErrInvalidMessage))
	}

	s.logger.InfoContext(ctx, "dev email otp dispatched",
		"to", maskEmailForLog(toAddr),
		"subject", subject,
		"body", msg.Body,
	)
	return nil
}

func maskEmailForLog(addr string) string {
	local, domain, ok := strings.Cut(addr, "@")
	if !ok || local == "" || domain == "" {
		return "***"
	}
	runes := []rune(local)
	if len(runes) <= 2 {
		return string(runes[0]) + "***@" + domain
	}
	return string(runes[0]) + "***" + string(runes[len(runes)-1]) + "@" + domain
}
