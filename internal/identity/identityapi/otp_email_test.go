package identityapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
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
