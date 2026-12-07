package identityapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/mailer"
)

type stubEmailOTPMailer struct {
	calls int
	sent  []mailer.Message
	err   error
}

func (s *stubEmailOTPMailer) Send(ctx context.Context, msg mailer.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.calls++
	if s.err != nil {
		return s.err
	}
	s.sent = append(s.sent, msg)
	return nil
}

func extractOTPCodeFromBody(t *testing.T, body string) string {
	t.Helper()
	m := regexp.MustCompile(`\b\d{6}\b`).FindString(body)
	if m == "" {
		t.Fatalf("missing 6-digit code in mail body:\n%s", body)
	}
	return m
}

func TestEmailOTPAuthMethodCapabilitiesAndFullFlow(t *testing.T) {
	otpStore := &stubOTPStore{}
	sender := &stubEmailOTPMailer{}
	sessions := &stubSessionStore{}

	method, err := NewEmailOTPAuthMethod("email", EmailOTPOptions{
		Store:         otpStore,
		Sender:        sender,
		TTL:           5 * time.Minute,
		Cooldown:      60 * time.Second,
		SecureCookies: false,
	})
	if err != nil {
		t.Fatalf("NewEmailOTPAuthMethod: %v", err)
	}

	srv := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    sessions,
		AuthMethods: []console.AuthMethod{method},
	})
	h := srv.Routes()

	// 1. /api/v1/capabilities 应动态暴露 email_otp 描述与路径。
	capRec := httptest.NewRecorder()
	h.ServeHTTP(capRec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if capRec.Code != http.StatusOK {
		t.Fatalf("GET /capabilities = %d, want 200", capRec.Code)
	}
	var capBody capabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &capBody); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if len(capBody.AuthMethods) != 1 ||
		capBody.AuthMethods[0].ID != "email" ||
		capBody.AuthMethods[0].Kind != console.AuthFlowEmailOTP ||
		capBody.AuthMethods[0].SendCodeURL != "/api/v1/auth/email/send-code" ||
		capBody.AuthMethods[0].VerifyCodeURL != "/api/v1/auth/email/verify" {
		t.Fatalf("capabilities auth_methods = %+v", capBody.AuthMethods)
	}

	// 2. 发送验证码成功，返回过期时间与冷却秒数，响应绝不泄露验证码。
	sendRec := httptest.NewRecorder()
	h.ServeHTTP(sendRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"  Alice@Example.COM "}`)))
	if sendRec.Code != http.StatusOK {
		t.Fatalf("POST send-code = %d %s, want 200", sendRec.Code, sendRec.Body.String())
	}
	if sendRec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("send-code Cache-Control = %q, want no-store", sendRec.Header().Get("Cache-Control"))
	}
	if len(sender.sent) != 1 || sender.sent[0].To != "alice@example.com" {
		t.Fatalf("sent mail = %+v, want 1 message to alice@example.com", sender.sent)
	}
	code := extractOTPCodeFromBody(t, sender.sent[0].Body)
	if strings.Contains(sendRec.Body.String(), code) {
		t.Fatalf("send-code response leaked OTP code: %s", sendRec.Body.String())
	}

	// 3. 错码核验返回 401，不签发会话与 Cookie。
	wrongCode := "000000"
	if code == wrongCode {
		wrongCode = "999999"
	}
	wrongRec := httptest.NewRecorder()
	h.ServeHTTP(wrongRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/verify",
		strings.NewReader(`{"email":"alice@example.com","code":"`+wrongCode+`"}`)))
	if wrongRec.Code != http.StatusUnauthorized {
		t.Fatalf("verify wrong code = %d %s, want 401", wrongRec.Code, wrongRec.Body.String())
	}
	if sessions.calls != 0 || findCookie(wrongRec.Result().Cookies(), console.SessionCookieName) != nil {
		t.Fatalf("wrong OTP produced session side effects: calls=%d", sessions.calls)
	}

	// 4. 正确验证码核验通过，签发 ori_session Cookie 且 ExternalIdentity 开启 LinkByVerifiedEmail。
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/verify",
		strings.NewReader(`{"email":"Alice@Example.com","code":"`+code+`"}`)))
	if okRec.Code != http.StatusOK {
		t.Fatalf("verify valid code = %d %s, want 200", okRec.Code, okRec.Body.String())
	}
	if findCookie(okRec.Result().Cookies(), console.SessionCookieName) == nil {
		t.Fatal("verify valid code missing ori_session cookie")
	}
	if sessions.calls != 1 {
		t.Fatalf("sessions.calls = %d, want 1", sessions.calls)
	}
	if sessions.lastID.Issuer != identity.EmailIssuer ||
		sessions.lastID.Subject != "alice@example.com" ||
		sessions.lastID.Email != "alice@example.com" ||
		!sessions.lastID.EmailVerified ||
		sessions.lastID.Name != "" ||
		!sessions.lastID.LinkByVerifiedEmail {
		t.Fatalf("issued ExternalIdentity = %+v", sessions.lastID)
	}

	// 5. 同一验证码重放必须返回 401 且不二次建会话。
	replayRec := httptest.NewRecorder()
	h.ServeHTTP(replayRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/verify",
		strings.NewReader(`{"email":"alice@example.com","code":"`+code+`"}`)))
	if replayRec.Code != http.StatusUnauthorized || sessions.calls != 1 {
		t.Fatalf("replayed OTP = %d (sessions=%d), want 401 (sessions=1)", replayRec.Code, sessions.calls)
	}
}

func TestEmailOTPAuthMethodBoundariesAndNegativeSideEffects(t *testing.T) {
	otpStore := &stubOTPStore{}
	sender := &stubEmailOTPMailer{}
	sessions := &stubSessionStore{}

	method, err := NewEmailOTPAuthMethod("email", EmailOTPOptions{
		Store:  otpStore,
		Sender: sender,
	})
	if err != nil {
		t.Fatalf("NewEmailOTPAuthMethod: %v", err)
	}
	srv := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer:  identity.NewMapAuthorizer(),
		Sessions:    sessions,
		AuthMethods: []console.AuthMethod{method},
	})
	h := srv.Routes()

	// 1. 跨站请求被 CrossOriginProtection 拦截，不写挑战、不发邮件。
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"alice@example.com"}`))
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfRec := httptest.NewRecorder()
	h.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("cross-site send-code = %d, want 403", csrfRec.Code)
	}
	if otpStore.createCalls != 0 || sender.calls != 0 {
		t.Fatalf("cross-site request caused side effects: create=%d mail=%d", otpStore.createCalls, sender.calls)
	}

	// 2. 非法邮箱与畸形验证码在入库前直接返回 400。
	badEmailRec := httptest.NewRecorder()
	h.ServeHTTP(badEmailRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"not-an-email"}`)))
	if badEmailRec.Code != http.StatusBadRequest || otpStore.createCalls != 0 || sender.calls != 0 {
		t.Fatalf("bad email = %d (create=%d mail=%d), want 400 (0/0)", badEmailRec.Code, otpStore.createCalls, sender.calls)
	}

	badCodeRec := httptest.NewRecorder()
	h.ServeHTTP(badCodeRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/verify", strings.NewReader(`{"email":"alice@example.com","code":"12ab"}`)))
	if badCodeRec.Code != http.StatusBadRequest || otpStore.verifyCalls != 0 {
		t.Fatalf("bad code format = %d (verify=%d), want 400 (0)", badCodeRec.Code, otpStore.verifyCalls)
	}

	// 3. 冷却期返回 429 并带 Retry-After，且不调用发信通道。
	otpStore.createErr = identity.OTPRetryAfterError{Err: identity.ErrOTPCooldown, RetryAfter: 45 * time.Second}
	cdRec := httptest.NewRecorder()
	h.ServeHTTP(cdRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"alice@example.com"}`)))
	if cdRec.Code != http.StatusTooManyRequests || cdRec.Header().Get("Retry-After") != "45" || sender.calls != 0 {
		t.Fatalf("cooldown = %d Retry-After=%q mail=%d, want 429 45 0", cdRec.Code, cdRec.Header().Get("Retry-After"), sender.calls)
	}
	otpStore.createErr = nil

	// 4. 发信失败（502）与发信超时（504）均回滚删除刚写入的挑战，不遗留活跃挑战。
	sender.err = errors.New("smtp 550 failed")
	failRec := httptest.NewRecorder()
	h.ServeHTTP(failRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"alice@example.com"}`)))
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("mailer failure = %d %s, want 502", failRec.Code, failRec.Body.String())
	}
	if otpStore.deleteCalls != 1 || len(otpStore.deletedIDs) != 1 || otpStore.deletedIDs[0] != 1 {
		t.Fatalf("mailer failure did not rollback challenge: deleteCalls=%d ids=%v", otpStore.deleteCalls, otpStore.deletedIDs)
	}

	sender.err = context.DeadlineExceeded
	timeoutRec := httptest.NewRecorder()
	h.ServeHTTP(timeoutRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"alice@example.com"}`)))
	if timeoutRec.Code != http.StatusGatewayTimeout || otpStore.deleteCalls != 1 || otpStore.invalidateCalls != 1 {
		t.Fatalf("mailer timeout = %d deleteCalls=%d invalidateCalls=%d, want 504 (1, 1)", timeoutRec.Code, otpStore.deleteCalls, otpStore.invalidateCalls)
	}
	sender.err = nil

	// 5. 请求 ctx 已取消时零 DB 调用、零邮件发送调用。
	prevCreate, prevMail := otpStore.createCalls, sender.calls
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"alice@example.com"}`)).WithContext(canceledCtx)
	h.ServeHTTP(httptest.NewRecorder(), canceledReq)
	if otpStore.createCalls != prevCreate || sender.calls != prevMail {
		t.Fatalf("canceled send-code ran downstream calls: create %d->%d mail %d->%d", prevCreate, otpStore.createCalls, prevMail, sender.calls)
	}
}

type stubNetTimeoutError struct{}

func (stubNetTimeoutError) Error() string   { return "i/o timeout" }
func (stubNetTimeoutError) Timeout() bool   { return true }
func (stubNetTimeoutError) Temporary() bool { return true }

func TestEmailOTPPostDialSMTPTimeoutPreservesQuotaAndReturns504(t *testing.T) {
	t.Run("os.ErrDeadlineExceeded and net.Error timeout return 504 WARN and preserve quota", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
		}{
			{
				name: "net.OpError wrapping os.ErrDeadlineExceeded",
				err:  fmt.Errorf("smtp DATA: %w", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}),
			},
			{
				name: "custom net.Error Timeout()=true",
				err:  fmt.Errorf("smtp write body: %w", stubNetTimeoutError{}),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var logBuf bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
				otpStore := &stubOTPStore{}
				sender := &stubEmailOTPMailer{err: tc.err}
				method, err := NewEmailOTPAuthMethod("email", EmailOTPOptions{
					Store:  otpStore,
					Sender: sender,
				})
				if err != nil {
					t.Fatalf("NewEmailOTPAuthMethod: %v", err)
				}
				// 跳过 httpx observe 中间件直接验证内层回退日志级别，同时校验通过完整路由的 504 与额度保留。
				srv := console.New(logger, 2*time.Second, prometheus.NewRegistry(), console.Options{
					Authorizer:  identity.NewMapAuthorizer(),
					Sessions:    &stubSessionStore{},
					AuthMethods: []console.AuthMethod{method},
				})
				rec := httptest.NewRecorder()
				srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"alice@example.com"}`)))
				if rec.Code != http.StatusGatewayTimeout {
					t.Fatalf("status = %d %s, want 504", rec.Code, rec.Body.String())
				}
				if !strings.Contains(rec.Body.String(), `"code":"REQUEST_TIMEOUT"`) {
					t.Errorf("body = %s, want REQUEST_TIMEOUT", rec.Body.String())
				}
				if otpStore.invalidateCalls != 1 || otpStore.deleteCalls != 0 {
					t.Fatalf("rollback = (invalidate=%d delete=%d), want (1, 0) to preserve anti-bombing quota", otpStore.invalidateCalls, otpStore.deleteCalls)
				}
				if !strings.Contains(logBuf.String(), `"op":"send email otp timed out"`) {
					t.Errorf("access log missing timeout op: %s", logBuf.String())
				}

				// 无 RequestEvent 时内层回退日志应为 WARN，而非 ERROR。
				logBuf.Reset()
				recDirect := httptest.NewRecorder()
				dispatchOTPChallenge(
					recDirect,
					httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", nil),
					logger, otpStore, method.settings,
					identity.OTPChannelEmail, "alice@example.com", "a***e@example.com", "email", "email provider unavailable",
					func(context.Context, string) error { return tc.err },
				)
				if recDirect.Code != http.StatusGatewayTimeout {
					t.Fatalf("direct status = %d, want 504", recDirect.Code)
				}
				if !strings.Contains(logBuf.String(), `"level":"WARN"`) || strings.Contains(logBuf.String(), `"level":"ERROR"`) {
					t.Errorf("direct timeout log should be WARN only: %s", logBuf.String())
				}
			})
		}
	})

	t.Run("real SMTPSender post-dial timeout before HTTP deadline returns 504 and preserves quota", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen stalled smtp: %v", err)
		}
		stall := make(chan struct{})
		t.Cleanup(func() {
			close(stall)
			_ = ln.Close()
		})
		go func() {
			for {
				conn, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				go func(c net.Conn) {
					defer func() { _ = c.Close() }()
					r := bufio.NewReader(c)
					_, _ = c.Write([]byte("220 localhost ESMTP test\r\n"))
					for {
						line, readErr := r.ReadString('\n')
						if readErr != nil {
							return
						}
						upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
						switch {
						case strings.HasPrefix(upper, "EHLO "):
							_, _ = c.Write([]byte("250 localhost\r\n"))
						case upper == "DATA":
							// 建连后在 DATA 阶段挂起，触发 SMTPSender 自身较短的 Timeout。
							<-stall
							return
						default:
							_, _ = c.Write([]byte("250 OK\r\n"))
						}
					}
				}(conn)
			}
		}()

		host, portStr, _ := net.SplitHostPort(ln.Addr().String())
		port, _ := strconv.Atoi(portStr)
		smtpSender, err := mailer.NewSMTPSender(mailer.SMTPConfig{
			Host:    host,
			Port:    port,
			From:    "noreply@example.com",
			TLSMode: mailer.TLSModeNone,
			Timeout: 60 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSMTPSender: %v", err)
		}

		otpStore := &stubOTPStore{}
		method, err := NewEmailOTPAuthMethod("email", EmailOTPOptions{
			Store:  otpStore,
			Sender: smtpSender,
		})
		if err != nil {
			t.Fatalf("NewEmailOTPAuthMethod: %v", err)
		}
		// HTTP 请求超时（2s）远大于 SMTP 超时（60ms），建连后超时发生时 r.Context().Err() 仍为 nil。
		srv := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
			Authorizer:  identity.NewMapAuthorizer(),
			Sessions:    &stubSessionStore{},
			AuthMethods: []console.AuthMethod{method},
		})
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"alice@example.com"}`)))
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("real smtp post-dial timeout status = %d %s, want 504", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"code":"REQUEST_TIMEOUT"`) {
			t.Errorf("body = %s, want REQUEST_TIMEOUT", rec.Body.String())
		}
		if otpStore.invalidateCalls != 1 || otpStore.deleteCalls != 0 {
			t.Fatalf("real smtp timeout rollback = (invalidate=%d delete=%d), want (1, 0)", otpStore.invalidateCalls, otpStore.deleteCalls)
		}
	})

	t.Run("request context deadline exceeded maps non-timeout error to 504 and preserves quota", func(t *testing.T) {
		otpStore := &stubOTPStore{}
		reqCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		method, err := NewEmailOTPAuthMethod("email", EmailOTPOptions{
			Store:  otpStore,
			Sender: &stubEmailOTPMailer{},
		})
		if err != nil {
			t.Fatalf("NewEmailOTPAuthMethod: %v", err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", nil).WithContext(reqCtx)
		dispatchOTPChallenge(
			rec, req, selfServiceLogger(), otpStore, method.settings,
			identity.OTPChannelEmail, "alice@example.com", "a***e@example.com", "email", "email provider unavailable",
			func(context.Context, string) error { return errors.New("upstream closed") },
		)
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d %s, want 504", rec.Code, rec.Body.String())
		}
		if otpStore.invalidateCalls != 1 || otpStore.deleteCalls != 0 {
			t.Fatalf("rollback = (invalidate=%d delete=%d), want (1, 0)", otpStore.invalidateCalls, otpStore.deleteCalls)
		}
	})
}

func TestEmailOTPEmailLengthCapPreventsConsumedOTP500(t *testing.T) {
	otpStore := &stubOTPStore{}
	sender := &stubEmailOTPMailer{}
	validSessToken := "oris_" + strings.Repeat("ab", 32)
	sessions := &stubSessionStore{
		infoFn: func(_ context.Context, token string) (identity.SessionInfo, error) {
			if token != validSessToken {
				return identity.SessionInfo{}, identity.ErrUnauthenticated
			}
			return identity.SessionInfo{
				SessionID: 9,
				User:      identity.User{ID: 42, Email: "owner@example.com", Name: "Owner"},
				ExpiresAt: time.Now().UTC().Add(time.Hour),
			}, nil
		},
	}
	binder := &stubIdentityBinder{}
	method, err := NewEmailOTPAuthMethod("email", EmailOTPOptions{
		Store:  otpStore,
		Sender: sender,
	})
	if err != nil {
		t.Fatalf("NewEmailOTPAuthMethod: %v", err)
	}
	srv := console.New(selfServiceLogger(), 2*time.Second, prometheus.NewRegistry(), console.Options{
		Authorizer:     identity.NewMapAuthorizer(),
		Sessions:       sessions,
		IdentityBinder: binder,
		AuthMethods:    []console.AuthMethod{method},
	})
	h := srv.Routes()

	// 260 字节邮箱（超过 RFC 5321 254 字节与 user_identities.subject 255 字节上限）必须在 send-code / verify / bind 入口直接 400。
	longEmail := strings.Repeat("a", 248) + "@example.com"
	if len(longEmail) != 260 {
		t.Fatalf("len(longEmail) = %d, want 260", len(longEmail))
	}

	sendRec := httptest.NewRecorder()
	h.ServeHTTP(sendRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"`+longEmail+`"}`)))
	if sendRec.Code != http.StatusBadRequest || !strings.Contains(sendRec.Body.String(), `"code":"INVALID_EMAIL"`) {
		t.Fatalf("260-byte send-code = %d %s, want 400 INVALID_EMAIL", sendRec.Code, sendRec.Body.String())
	}

	verifyRec := httptest.NewRecorder()
	h.ServeHTTP(verifyRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/verify", strings.NewReader(`{"email":"`+longEmail+`","code":"123456"}`)))
	if verifyRec.Code != http.StatusBadRequest || !strings.Contains(verifyRec.Body.String(), `"code":"INVALID_EMAIL"`) {
		t.Fatalf("260-byte verify = %d %s, want 400 INVALID_EMAIL", verifyRec.Code, verifyRec.Body.String())
	}

	bindReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/bind", strings.NewReader(`{"email":"`+longEmail+`","code":"123456"}`))
	bindReq.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: validSessToken})
	bindRec := httptest.NewRecorder()
	h.ServeHTTP(bindRec, bindReq)
	if bindRec.Code != http.StatusBadRequest || !strings.Contains(bindRec.Body.String(), `"code":"INVALID_EMAIL"`) {
		t.Fatalf("260-byte bind = %d %s, want 400 INVALID_EMAIL", bindRec.Code, bindRec.Body.String())
	}

	if otpStore.createCalls != 0 || otpStore.verifyCalls != 0 || sender.calls != 0 || sessions.calls != 0 || binder.calls != 0 {
		t.Fatalf("260-byte email caused side effects: create=%d verify=%d mail=%d sessions=%d bind=%d",
			otpStore.createCalls, otpStore.verifyCalls, sender.calls, sessions.calls, binder.calls)
	}

	// 254 字节合法上限邮箱应能完整走通发码 -> 核验 -> ExternalIdentity.Normalize() -> 签发会话。
	maxEmail := strings.Repeat("a", 242) + "@example.com"
	if len(maxEmail) != 254 {
		t.Fatalf("len(maxEmail) = %d, want 254", len(maxEmail))
	}
	okSendRec := httptest.NewRecorder()
	h.ServeHTTP(okSendRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/send-code", strings.NewReader(`{"email":"`+maxEmail+`"}`)))
	if okSendRec.Code != http.StatusOK {
		t.Fatalf("254-byte send-code = %d %s, want 200", okSendRec.Code, okSendRec.Body.String())
	}
	code := extractOTPCodeFromBody(t, sender.sent[0].Body)
	okVerifyRec := httptest.NewRecorder()
	h.ServeHTTP(okVerifyRec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/email/verify", strings.NewReader(`{"email":"`+maxEmail+`","code":"`+code+`"}`)))
	if okVerifyRec.Code != http.StatusOK {
		t.Fatalf("254-byte verify = %d %s, want 200", okVerifyRec.Code, okVerifyRec.Body.String())
	}
	if _, err := sessions.lastID.Normalize(); err != nil {
		t.Fatalf("254-byte ExternalIdentity.Normalize() failed: %v", err)
	}
}
