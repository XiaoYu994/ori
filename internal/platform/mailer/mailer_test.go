package mailer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeSMTPServer struct {
	ln          net.Listener
	rcptCode    string
	tlsCfg      *tls.Config
	stall       <-chan struct{}
	closeAfter2 bool

	conns   atomic.Int32
	gotFrom string
	gotTo   string
	gotData string
}

func startFakeSMTPServer(t *testing.T, rcptCode string, startTLS bool, stall <-chan struct{}) (*fakeSMTPServer, string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake smtp: %v", err)
	}
	srv := &fakeSMTPServer{
		ln:       ln,
		rcptCode: rcptCode,
		stall:    stall,
	}
	if startTLS {
		// 使用 httptest TLS 证书配置快速获得合法本地证书。
		ts := httptest.NewTLSServer(nil)
		srv.tlsCfg = ts.TLS.Clone()
		ts.Close()
	}

	go srv.serve()
	t.Cleanup(func() { _ = ln.Close() })

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}
	return srv, host, port
}

func (s *fakeSMTPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.conns.Add(1)
		go s.handleConn(conn)
	}
}

func (s *fakeSMTPServer) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	writeLine := func(line string) {
		_, _ = conn.Write([]byte(line + "\r\n"))
	}
	writeLine("220 localhost ESMTP test")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(upper, "EHLO "):
			if s.tlsCfg != nil {
				writeLine("250-localhost")
				writeLine("250 STARTTLS")
			} else {
				writeLine("250 localhost")
			}
		case upper == "STARTTLS" && s.tlsCfg != nil:
			writeLine("220 Ready to start TLS")
			tlsConn := tls.Server(conn, s.tlsCfg)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(conn)
		case strings.HasPrefix(upper, "MAIL FROM:"):
			s.gotFrom = strings.TrimPrefix(cmd, "MAIL FROM:")
			writeLine("250 OK")
		case strings.HasPrefix(upper, "RCPT TO:"):
			s.gotTo = strings.TrimPrefix(cmd, "RCPT TO:")
			if s.rcptCode != "" && s.rcptCode != "250" {
				writeLine(s.rcptCode + " simulated error")
			} else {
				writeLine("250 OK")
			}
		case upper == "DATA":
			if s.stall != nil {
				<-s.stall
				return
			}
			writeLine("354 End data with <CR><LF>.<CR><LF>")
			var body strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if strings.TrimRight(l, "\r\n") == "." {
					break
				}
				body.WriteString(l)
			}
			s.gotData = body.String()
			writeLine("250 Queued")
			if s.closeAfter2 {
				return
			}
		case upper == "QUIT":
			writeLine("221 Bye")
			return
		default:
			writeLine("250 OK")
		}
	}
}

func selfSignedPoolForFakeTLS(t *testing.T, cfg *tls.Config) *tls.Config {
	t.Helper()
	// 为 fake STARTTLS 使用证书指纹免除系统 CA；生产默认走严格校验。
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	cfg.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}
	return &tls.Config{ServerName: "127.0.0.1", RootCAs: pool, MinVersion: tls.VersionTLS12}
}

func TestSMTPSenderSendModesAndErrors(t *testing.T) {
	t.Run("plain none mode sends utf8 invitation message", func(t *testing.T) {
		srv, host, port := startFakeSMTPServer(t, "250", false, nil)
		sender, err := NewSMTPSender(SMTPConfig{
			Host:    host,
			Port:    port,
			From:    "Ori <noreply@example.com>",
			TLSMode: TLSModeNone,
			Timeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewSMTPSender: %v", err)
		}
		msg := Message{
			To:      "alice@example.com",
			Subject: "Ori 邀请：加入组织「Acme」",
			Body:    "Bob 邀请你加入 Acme，链接：https://console.example.com/invitations/accept?token=orii_testtoken123",
		}
		if err := sender.Send(context.Background(), msg); err != nil {
			t.Fatalf("Send: %v", err)
		}
		if srv.gotTo != "<alice@example.com>" {
			t.Errorf("RCPT TO = %q, want <alice@example.com>", srv.gotTo)
		}
		if !strings.Contains(srv.gotData, "https://console.example.com/invitations/accept?token=orii_testtoken123") || !strings.Contains(srv.gotData, "Acme") {
			t.Errorf("unexpected DATA payload:\n%s", srv.gotData)
		}
	})

	t.Run("starttls upgrades connection cleanly", func(t *testing.T) {
		srv, host, port := startFakeSMTPServer(t, "250", true, nil)
		clientTLS := selfSignedPoolForFakeTLS(t, srv.tlsCfg)
		sender, err := NewSMTPSender(SMTPConfig{
			Host:    host,
			Port:    port,
			From:    "noreply@example.com",
			TLSMode: TLSModeStartTLS,
			Timeout: 2 * time.Second,
		}, clientTLS)
		if err != nil {
			t.Fatalf("NewSMTPSender: %v", err)
		}
		if err := sender.Send(context.Background(), Message{
			To:      "bob@example.com",
			Subject: "Hello",
			Body:    "Welcome",
		}); err != nil {
			t.Fatalf("Send STARTTLS: %v", err)
		}
	})

	t.Run("5xx rejected is permanent while 4xx is retryable", func(t *testing.T) {
		_, host5, port5 := startFakeSMTPServer(t, "550", false, nil)
		s5, _ := NewSMTPSender(SMTPConfig{Host: host5, Port: port5, From: "a@example.com", TLSMode: TLSModeNone})
		err5 := s5.Send(context.Background(), Message{To: "b@example.com", Subject: "Hi", Body: "Body"})
		if err5 == nil || !IsPermanent(err5) {
			t.Fatalf("5xx error = %v, want IsPermanent=true", err5)
		}

		_, host4, port4 := startFakeSMTPServer(t, "451", false, nil)
		s4, _ := NewSMTPSender(SMTPConfig{Host: host4, Port: port4, From: "a@example.com", TLSMode: TLSModeNone})
		err4 := s4.Send(context.Background(), Message{To: "b@example.com", Subject: "Hi", Body: "Body"})
		if err4 == nil || IsPermanent(err4) {
			t.Fatalf("4xx error = %v, want retryable (IsPermanent=false)", err4)
		}
	})

	t.Run("rejects crlf header injection without connecting", func(t *testing.T) {
		srv, host, port := startFakeSMTPServer(t, "250", false, nil)
		s, _ := NewSMTPSender(SMTPConfig{Host: host, Port: port, From: "a@example.com", TLSMode: TLSModeNone})
		err := s.Send(context.Background(), Message{
			To:      "b@example.com",
			Subject: "Ok\r\nBcc: evil@example.com",
			Body:    "Body",
		})
		if !errors.Is(err, ErrHeaderInjection) || !IsPermanent(err) {
			t.Fatalf("header injection err = %v, want ErrHeaderInjection + IsPermanent", err)
		}
		if srv.conns.Load() != 0 {
			t.Fatalf("conns = %d, want 0 when header validation fails", srv.conns.Load())
		}
	})

	t.Run("pre-canceled ctx returns early without connecting", func(t *testing.T) {
		srv, host, port := startFakeSMTPServer(t, "250", false, nil)
		s, _ := NewSMTPSender(SMTPConfig{Host: host, Port: port, From: "a@example.com", TLSMode: TLSModeNone})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := s.Send(ctx, Message{To: "b@example.com", Subject: "Hi", Body: "Body"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if srv.conns.Load() != 0 {
			t.Fatalf("conns = %d, want 0 when ctx is already canceled", srv.conns.Load())
		}
	})

	t.Run("ignores QUIT failure after MTA accepts DATA", func(t *testing.T) {
		srv, host, port := startFakeSMTPServer(t, "250", false, nil)
		srv.closeAfter2 = true
		s, _ := NewSMTPSender(SMTPConfig{Host: host, Port: port, From: "a@example.com", TLSMode: TLSModeNone})
		if err := s.Send(context.Background(), Message{To: "b@example.com", Subject: "Hi", Body: "Body"}); err != nil {
			t.Fatalf("Send failed when server closed before QUIT: %v", err)
		}
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		stall := make(chan struct{})
		defer close(stall)
		_, host, port := startFakeSMTPServer(t, "250", false, stall)
		s, _ := NewSMTPSender(SMTPConfig{Host: host, Port: port, From: "a@example.com", TLSMode: TLSModeNone, Timeout: 5 * time.Second})
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		err := s.Send(ctx, Message{To: "b@example.com", Subject: "Wait", Body: "Body"})
		if err == nil {
			t.Fatal("expected deadline error on stalled SMTP server")
		}
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("stalled ctx timeout err = %v, want context.DeadlineExceeded + os.ErrDeadlineExceeded", err)
		}
	})

	t.Run("post-dial smtp timeout exposes os.ErrDeadlineExceeded and net.Error Timeout", func(t *testing.T) {
		stall := make(chan struct{})
		defer close(stall)
		_, host, port := startFakeSMTPServer(t, "250", false, stall)
		s, _ := NewSMTPSender(SMTPConfig{Host: host, Port: port, From: "a@example.com", TLSMode: TLSModeNone, Timeout: 60 * time.Millisecond})
		err := s.Send(context.Background(), Message{To: "b@example.com", Subject: "Wait", Body: "Body"})
		if err == nil {
			t.Fatal("expected smtp timeout error")
		}
		ne, ok := errors.AsType[net.Error](err)
		if !errors.Is(err, os.ErrDeadlineExceeded) || !ok || !ne.Timeout() {
			t.Fatalf("smtp timeout err = %v, want os.ErrDeadlineExceeded + net.Error.Timeout()", err)
		}
	})

	t.Run("buildRFC5322PlainText normalizes bare CR to CRLF", func(t *testing.T) {
		raw := string(buildRFC5322PlainText(
			"noreply@example.com",
			"alice@example.com",
			"Test",
			"line1\rline2\r\nline3\n.\rline4",
			time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		))
		_, body, ok := strings.Cut(raw, "\r\n\r\n")
		if !ok {
			t.Fatalf("missing header/body separator in %q", raw)
		}
		wantBody := "line1\r\nline2\r\nline3\r\n.\r\nline4\r\n"
		if body != wantBody {
			t.Fatalf("body = %q, want %q", body, wantBody)
		}
		stripped := strings.ReplaceAll(raw, "\r\n", "")
		if strings.ContainsAny(stripped, "\r\n") {
			t.Fatalf("output still contains bare CR or LF: %q", raw)
		}
	})

	t.Run("log value masks password", func(t *testing.T) {
		cfg := SMTPConfig{Host: "smtp.example.com", Username: "u", Password: "super-secret-password"}
		if strings.Contains(cfg.String(), "super-secret-password") {
			t.Fatalf("SMTPConfig.String() leaked password: %s", cfg.String())
		}
	})
}

func TestBuildOTPMessageAndLogSender(t *testing.T) {
	if !ValidOTPProvider(ProviderSMTP) || !ValidOTPProvider(ProviderLog) || ValidOTPProvider("ses") {
		t.Fatal("ValidOTPProvider returned unexpected result")
	}

	msg := BuildOTPMessage(" alice@example.com ", "482910", 5*time.Minute)
	if msg.To != "alice@example.com" || msg.Subject == "" ||
		!strings.Contains(msg.Body, "482910") || !strings.Contains(msg.Body, "5 分钟") {
		t.Fatalf("BuildOTPMessage = %+v", msg)
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	sender := NewLogSender(logger)
	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("LogSender.Send: %v", err)
	}
	logged := buf.String()
	if strings.Contains(logged, "alice@example.com") {
		t.Fatalf("LogSender leaked plaintext email: %s", logged)
	}
	if !strings.Contains(logged, "a***e@example.com") || !strings.Contains(logged, "482910") {
		t.Fatalf("LogSender output missing masked recipient or code: %s", logged)
	}

	// 已取消的 ctx 必须提前返回且零日志副作用。
	buf.Reset()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sender.Send(canceledCtx, msg); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Send err = %v, want context.Canceled", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("canceled Send produced log side effect: %s", buf.String())
	}

	// 非法收件人与空正文被拒绝为永久错误。
	for _, bad := range []Message{
		{To: "bad", Subject: "hi", Body: "123456"},
		{To: "a@example.com", Subject: "", Body: "123456"},
		{To: "a@example.com", Subject: "hi", Body: "   "},
	} {
		if err := sender.Send(context.Background(), bad); err == nil || !IsPermanent(err) {
			t.Fatalf("Send(%+v) = %v, want permanent error", bad, err)
		}
	}
}

func TestSMTPConfigValidate(t *testing.T) {
	validDisabled := SMTPConfig{
		Port:    DefaultSMTPPort,
		TLSMode: TLSModeStartTLS,
		Timeout: DefaultSMTPTimeout,
	}
	if err := validDisabled.Validate(); err != nil {
		t.Fatalf("valid disabled config error = %v", err)
	}

	validEnabled := SMTPConfig{
		Host:     "smtp.example.com",
		Port:     587,
		Username: "mailer",
		Password: "secret",
		From:     "Ori <noreply@example.com>",
		TLSMode:  TLSModeStartTLS,
		Timeout:  5 * time.Second,
	}
	if err := validEnabled.Validate(); err != nil {
		t.Fatalf("valid enabled config error = %v", err)
	}

	cases := []struct {
		name string
		cfg  SMTPConfig
	}{
		{
			name: "invalid port zero",
			cfg:  SMTPConfig{Port: 0, TLSMode: TLSModeStartTLS, Timeout: DefaultSMTPTimeout},
		},
		{
			name: "invalid port too large",
			cfg:  SMTPConfig{Port: 70000, TLSMode: TLSModeStartTLS, Timeout: DefaultSMTPTimeout},
		},
		{
			name: "invalid tls mode",
			cfg:  SMTPConfig{Port: DefaultSMTPPort, TLSMode: "plain", Timeout: DefaultSMTPTimeout},
		},
		{
			name: "non-positive timeout",
			cfg:  SMTPConfig{Port: DefaultSMTPPort, TLSMode: TLSModeStartTLS, Timeout: 0},
		},
		{
			name: "username without password",
			cfg:  SMTPConfig{Port: DefaultSMTPPort, TLSMode: TLSModeStartTLS, Timeout: DefaultSMTPTimeout, Username: "mailer"},
		},
		{
			name: "password without username",
			cfg:  SMTPConfig{Port: DefaultSMTPPort, TLSMode: TLSModeStartTLS, Timeout: DefaultSMTPTimeout, Password: "secret"},
		},
		{
			name: "enabled without from",
			cfg:  SMTPConfig{Host: "smtp.example.com", Port: DefaultSMTPPort, TLSMode: TLSModeStartTLS, Timeout: DefaultSMTPTimeout},
		},
		{
			name: "enabled with invalid from",
			cfg:  SMTPConfig{Host: "smtp.example.com", Port: DefaultSMTPPort, TLSMode: TLSModeStartTLS, Timeout: DefaultSMTPTimeout, From: "not-an-email"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("Validate() = %v, want ErrInvalidConfig", err)
			}
		})
	}
}
