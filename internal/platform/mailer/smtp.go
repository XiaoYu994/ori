package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultSMTPPort    = 587
	DefaultSMTPTimeout = 10 * time.Second
)

// SMTPConfig 控制 SMTP 出站连接、TLS 模式、可选认证与单次超时。
type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
	TLSMode  string
	Timeout  time.Duration
}

// Enabled 报告是否启用了 SMTP 发信。
func (c SMTPConfig) Enabled() bool {
	return strings.TrimSpace(c.Host) != ""
}

func redactSecret(s string) string {
	if s == "" {
		return ""
	}
	return "[REDACTED]"
}

// LogValue 掩码 SMTP_PASSWORD，避免日志泄露发信凭据。
func (c SMTPConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("host", c.Host),
		slog.Int("port", c.Port),
		slog.String("username", c.Username),
		slog.String("password", redactSecret(c.Password)),
		slog.String("from", c.From),
		slog.String("tls_mode", c.TLSMode),
		slog.Duration("timeout", c.Timeout),
	)
}

// String 实现 fmt.Stringer，防止 %+v/%v 意外打印出密码。
func (c SMTPConfig) String() string {
	return c.LogValue().String()
}

// ValidTLSMode 报告 mode 是否为受支持的 TLS 模式。
func ValidTLSMode(mode string) bool {
	switch mode {
	case TLSModeStartTLS, TLSModeSMTPS, TLSModeNone:
		return true
	default:
		return false
	}
}

// SMTPSender 基于 Go 标准库 net/smtp 实现支持 context 取消与截止时间的邮件发送器。
type SMTPSender struct {
	cfg        SMTPConfig
	fromHeader string
	fromAddr   string
	tlsConfig  *tls.Config
}

// Validate 校验 SMTP 配置的端口、TLS 模式、超时、认证配对及启用后的发件人地址。
func (c SMTPConfig) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("%w: smtp.port must be in 1..65535", ErrInvalidConfig)
	}
	if !ValidTLSMode(c.TLSMode) {
		return fmt.Errorf("%w: smtp.tls_mode: invalid tls mode %q (must be starttls, smtps, or none)", ErrInvalidConfig, c.TLSMode)
	}
	if c.Timeout <= 0 {
		return fmt.Errorf("%w: smtp.timeout must be positive", ErrInvalidConfig)
	}
	if (c.Username == "") != (c.Password == "") {
		return fmt.Errorf("%w: smtp.username and SMTP_PASSWORD must both be set or both be empty", ErrInvalidConfig)
	}
	if c.Enabled() {
		if strings.TrimSpace(c.From) == "" {
			return fmt.Errorf("%w: smtp.from is required when smtp.host is set", ErrInvalidConfig)
		}
		if _, _, err := parseEnvelopeAddr(c.From, "from"); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
	}
	return nil
}

// NewSMTPSender 校验 SMTPConfig 并构造 SMTPSender；可选传入自定义 *tls.Config 方便测试或内网 CA。
func NewSMTPSender(cfg SMTPConfig, tlsConfig ...*tls.Config) (*SMTPSender, error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	if cfg.Host == "" {
		return nil, fmt.Errorf("%w: host is required", ErrInvalidConfig)
	}
	if cfg.Port <= 0 {
		cfg.Port = DefaultSMTPPort
	}
	if cfg.TLSMode == "" {
		cfg.TLSMode = TLSModeStartTLS
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultSMTPTimeout
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	fromHeader, fromAddr, err := parseEnvelopeAddr(cfg.From, "from")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	var customTLS *tls.Config
	if len(tlsConfig) > 0 && tlsConfig[0] != nil {
		customTLS = tlsConfig[0].Clone()
	} else {
		customTLS = &tls.Config{
			ServerName: cfg.Host,
			MinVersion: tls.VersionTLS12,
		}
	}
	if customTLS.ServerName == "" {
		customTLS.ServerName = cfg.Host
	}

	return &SMTPSender{
		cfg:        cfg,
		fromHeader: fromHeader,
		fromAddr:   fromAddr,
		tlsConfig:  customTLS,
	}, nil
}

/*
Send 通过 SMTP 发送一封纯文本 UTF-8 邮件，并把 ctx 截止时间/取消同步映射到底层 net.Conn Deadline，
补齐标准库 smtp.SendMail 不接受 context.Context 的缺口。SMTP 5xx 响应标记为永久错误。
*/
func (s *SMTPSender) Send(ctx context.Context, msg Message) error {
	if s == nil {
		return MarkPermanent(fmt.Errorf("%w: nil smtp sender", ErrInvalidConfig))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	toHeader, toAddr, err := parseEnvelopeAddr(msg.To, "to")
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
	if strings.ContainsRune(msg.Body, '\x00') {
		return MarkPermanent(fmt.Errorf("%w: body contains null byte", ErrInvalidMessage))
	}

	deadline := time.Now().Add(s.cfg.Timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	dialCtx, cancelDial := context.WithDeadline(ctx, deadline)
	defer cancelDial()

	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	conn, err := s.dial(dialCtx, addr)
	if err != nil {
		return fmt.Errorf("smtp dial %s: %w", addr, err)
	}

	// 将 ctx 取消映射到 conn deadline；Send 返回时 close(done) 确保 watcher goroutine 立即退出。
	_ = conn.SetDeadline(deadline)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()

	client, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		_ = conn.Close()
		return classifySMTPError(ctx, "smtp greeting", err)
	}
	defer func() { _ = client.Close() }()

	if s.cfg.TLSMode == TLSModeStartTLS {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return fmt.Errorf("smtp starttls: server does not advertise STARTTLS")
		}
		if err := client.StartTLS(s.tlsConfig.Clone()); err != nil {
			return classifySMTPError(ctx, "smtp starttls", err)
		}
	}

	if s.cfg.Username != "" {
		auth := smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, s.cfg.Host)
		if err := client.Auth(auth); err != nil {
			return classifySMTPError(ctx, "smtp auth", err)
		}
	}

	if err := client.Mail(s.fromAddr); err != nil {
		return classifySMTPError(ctx, "smtp MAIL FROM", err)
	}
	if err := client.Rcpt(toAddr); err != nil {
		return classifySMTPError(ctx, "smtp RCPT TO", err)
	}
	w, err := client.Data()
	if err != nil {
		return classifySMTPError(ctx, "smtp DATA", err)
	}

	payload := buildRFC5322PlainText(s.fromHeader, toHeader, subject, msg.Body, time.Now().UTC())
	if _, err := w.Write(payload); err != nil {
		_ = w.Close()
		return classifySMTPError(ctx, "smtp write body", err)
	}
	if err := w.Close(); err != nil {
		return classifySMTPError(ctx, "smtp commit body", err)
	}
	// DATA 已经拿到 250 确认，邮件已入对端投递队列；QUIT 只是收尾礼貌挥手，
	// 对端先断开或 deadline 刚好到点不应报错导致任务重试重复发信。
	_ = client.Quit()
	return nil
}

func (s *SMTPSender) dial(ctx context.Context, addr string) (net.Conn, error) {
	netDialer := &net.Dialer{Timeout: s.cfg.Timeout}
	if s.cfg.TLSMode == TLSModeSMTPS {
		dialer := &tls.Dialer{
			NetDialer: netDialer,
			Config:    s.tlsConfig.Clone(),
		}
		return dialer.DialContext(ctx, "tcp", addr)
	}
	return netDialer.DialContext(ctx, "tcp", addr)
}

func buildRFC5322PlainText(fromHeader, toHeader, subject, body string, now time.Time) []byte {
	encodedSubject := mime.QEncoding.Encode("utf-8", subject)
	// 先折叠 CRLF，再将孤立 CR 归一为 LF，最后统一输出 CRLF，杜绝 RFC 5322 禁止的裸 CR 残留。
	normalizedBody := strings.ReplaceAll(body, "\r\n", "\n")
	normalizedBody = strings.ReplaceAll(normalizedBody, "\r", "\n")
	normalizedBody = strings.ReplaceAll(normalizedBody, "\n", "\r\n")
	if !strings.HasSuffix(normalizedBody, "\r\n") {
		normalizedBody += "\r\n"
	}

	var b strings.Builder
	b.WriteString("From: ")
	b.WriteString(fromHeader)
	b.WriteString("\r\n")
	b.WriteString("To: ")
	b.WriteString(toHeader)
	b.WriteString("\r\n")
	b.WriteString("Subject: ")
	b.WriteString(encodedSubject)
	b.WriteString("\r\n")
	b.WriteString("Date: ")
	b.WriteString(now.Format(time.RFC1123Z))
	b.WriteString("\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	b.WriteString("\r\n")
	b.WriteString(normalizedBody)
	return []byte(b.String())
}

func classifySMTPError(ctx context.Context, op string, err error) error {
	if tpErr, ok := errors.AsType[*textproto.Error](err); ok {
		wrapped := fmt.Errorf("%s: %w", op, err)
		if tpErr.Code >= 500 && tpErr.Code < 600 {
			return MarkPermanent(wrapped)
		}
		return wrapped
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("%s: %w (%w)", op, ctxErr, err)
	}
	/*
		conn.SetDeadline 与 context.WithDeadline 共享同一截止时间时，netpoller 定时器会直接唤醒读协程，
		而 context 的 AfterFunc 需调度协程置位 ctx.Err()，可能晚数微秒；截止时间已到且返回 i/o timeout 时直接归类为 context.DeadlineExceeded。
	*/
	if errors.Is(err, os.ErrDeadlineExceeded) {
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return fmt.Errorf("%s: %w (%w)", op, context.DeadlineExceeded, err)
		}
	}
	return fmt.Errorf("%s: %w", op, err)
}
