package console

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"ori/internal/httpx"
	"ori/internal/identity"
)

const (
	// OIDCFlowCookieName 是 id="oidc" 时的短期流程 Cookie 名，只发往 OIDC 回调路径。
	OIDCFlowCookieName = "ori_oidc_flow"
	// GitHubFlowCookieName 是 id="github" 时的短期流程 Cookie 名，只发往 GitHub 回调路径。
	GitHubFlowCookieName = "ori_github_flow"

	flowCookieTTL      = 10 * time.Minute
	maxFlowCookieBytes = 1536
	maxReturnToBytes   = 256
)

/*
OAuthClient 统一封装跳转型 OAuth 2.0 / OIDC 身份提供方的授权地址构造与授权码兑换（ADR 0029）。
接口放在使用方，生产由 oauth.OIDCProvider（RequiresNonce=true）与 oauth.GitHubProvider（RequiresNonce=false）实现。
*/
type OAuthClient interface {
	AuthCodeURL(state, codeVerifier, nonce string) string
	Exchange(ctx context.Context, code, codeVerifier, expectedNonce string) (identity.ExternalIdentity, error)
	RequiresNonce() bool
	SecureCookies() bool
	// FlowCookieKey 是流程 Cookie 的 HMAC 密钥。同一套提供方配置的副本必须返回同一把密钥。
	FlowCookieKey() []byte
}

/*
OAuthAuthMethod 是所有跳转型 OAuth/OIDC 登录方式的公共模板适配器（模板方法模式）：
统一编排 state/PKCE/nonce 生成、HMAC 签名流程 Cookie、防开放重定向 return_to 校验、
防 HEAD 消费、回调常量时间比对与错误映射，并统一挂载到 /api/v1/auth/{id}/login 与 /callback。
*/
type OAuthAuthMethod struct {
	id           string
	loginPath    string
	linkPath     string
	callbackPath string
	cookieName   string
	client       OAuthClient
	flowKey      []byte
	now          func() time.Time
}

// NewOAuthAuthMethod 为给定 OAuthClient 构造跳转型登录插件，路由统一落在 /api/v1/auth/{id}/login·link·callback。
func NewOAuthAuthMethod(id string, client OAuthClient) (*OAuthAuthMethod, error) {
	if !validAuthMethodID(id) {
		return nil, fmt.Errorf("oauth auth method: invalid id %q", id)
	}
	if client == nil {
		return nil, fmt.Errorf("oauth auth method %q: client is nil", id)
	}
	rawKey := client.FlowCookieKey()
	if len(rawKey) == 0 {
		return nil, fmt.Errorf("oauth auth method %q: flow cookie key is empty", id)
	}
	// 将插件 ID 绑定进流程 Cookie HMAC 密钥派生，防止多 OAuth 实例误用相同密钥时跨回调重放。
	h := sha256.New()
	h.Write([]byte("ori-oauth-method:"))
	h.Write([]byte(id))
	h.Write([]byte{0})
	h.Write(rawKey)
	key := h.Sum(nil)
	base := apiV1Prefix + "/auth/" + id
	return &OAuthAuthMethod{
		id:           id,
		loginPath:    base + "/login",
		linkPath:     base + "/link",
		callbackPath: base + "/callback",
		cookieName:   "ori_" + id + "_flow",
		client:       client,
		flowKey:      key,
		now:          time.Now,
	}, nil
}

// Descriptor 返回下发给前端的能力描述，包含跳转登录入口与已登录绑定入口路径。
func (m *OAuthAuthMethod) Descriptor() AuthMethodDescriptor {
	return AuthMethodDescriptor{
		ID:       m.id,
		Kind:     AuthFlowRedirect,
		LoginURL: m.loginPath,
		LinkURL:  m.linkPath,
	}
}

// SecureCookies 返回该提供方回调 URL 决定的 Cookie Secure 属性。
func (m *OAuthAuthMethod) SecureCookies() bool {
	return m.client.SecureCookies()
}

// RegisterRoutes 在 /api/v1/auth/{id}/login·callback（及绑定启用时的 /link）挂载处理器。
func (m *OAuthAuthMethod) RegisterRoutes(tk AuthToolkit) {
	wrap := tk.IPRateLimit
	if wrap == nil {
		wrap = func(next http.Handler) http.Handler { return next }
	}
	tk.Mux.Handle("GET "+m.loginPath, wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.handleLogin(w, r, tk.Logger)
	})))
	tk.Mux.Handle("GET "+m.callbackPath, wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.handleCallback(w, r, tk.Logger, tk.Issuer, tk.Sessions, tk.Binder)
	})))
	if tk.Binder != nil && tk.Sessions != nil {
		tk.Mux.Handle("POST "+m.linkPath, wrap(requireSession(tk.Logger, tk.Sessions, tk.CSRF, sessionGuardOptions{writeAction: true})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m.handleLink(w, r, tk.Logger)
		}))))
	}
}

type flowCookieSpec struct {
	name         string
	path         string
	key          []byte
	secure       bool
	requireNonce bool
}

func (m *OAuthAuthMethod) flowSpec() flowCookieSpec {
	return flowCookieSpec{
		name:         m.cookieName,
		path:         m.callbackPath,
		key:          m.flowKey,
		secure:       m.client.SecureCookies(),
		requireNonce: m.client.RequiresNonce(),
	}
}

type authFlowCookie struct {
	State        string `json:"s"`
	CodeVerifier string `json:"v"`
	Nonce        string `json:"n,omitempty"`
	ReturnTo     string `json:"r,omitempty"`
	BindUserID   int64  `json:"u,omitempty"`
	ExpiresAt    int64  `json:"e"`
}

type startOAuthLinkResponse struct {
	AuthorizeURL string `json:"authorize_url"`
}

func (m *OAuthAuthMethod) handleLogin(w http.ResponseWriter, r *http.Request, logger *slog.Logger) {
	if httpx.IsClientGone(logger, r) || !requireGetOnly(logger, w, r) {
		return
	}

	returnTo, ok := ValidateReturnTo(r.URL.Query().Get("return_to"))
	if !ok {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, CodeInvalidReturnTo, "invalid return_to")
		return
	}

	authURL, ok := m.issueFlowCookieAndAuthURL(w, r, logger, returnTo, 0)
	if !ok {
		return
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (m *OAuthAuthMethod) handleLink(w http.ResponseWriter, r *http.Request, logger *slog.Logger) {
	if httpx.IsClientGone(logger, r) {
		return
	}
	info, ok := sessionInfoOrInternalError(logger, w, r)
	if !ok {
		return
	}

	authURL, ok := m.issueFlowCookieAndAuthURL(w, r, logger, accountSettingsPath, info.User.ID)
	if !ok {
		return
	}
	httpx.WriteJSON(logger, r.Context(), w, http.StatusOK, startOAuthLinkResponse{
		AuthorizeURL: authURL,
	})
}

func (m *OAuthAuthMethod) issueFlowCookieAndAuthURL(w http.ResponseWriter, r *http.Request, logger *slog.Logger, returnTo string, bindUserID int64) (string, bool) {
	var (
		flow    authFlowCookie
		authURL string
	)
	if m.client.RequiresNonce() {
		oidcFlow, err := identity.NewOIDCFlow()
		if err != nil {
			logger.ErrorContext(r.Context(), "start external login", "provider", m.id, "err", err)
			httpx.WriteError(logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
			return "", false
		}
		flow = authFlowCookie{
			State:        oidcFlow.State,
			CodeVerifier: oidcFlow.CodeVerifier,
			Nonce:        oidcFlow.Nonce,
		}
		authURL = m.client.AuthCodeURL(oidcFlow.State, oidcFlow.CodeVerifier, oidcFlow.Nonce)
	} else {
		oauthFlow, err := identity.NewOAuthFlow()
		if err != nil {
			logger.ErrorContext(r.Context(), "start external login", "provider", m.id, "err", err)
			httpx.WriteError(logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
			return "", false
		}
		flow = authFlowCookie{
			State:        oauthFlow.State,
			CodeVerifier: oauthFlow.CodeVerifier,
		}
		authURL = m.client.AuthCodeURL(oauthFlow.State, oauthFlow.CodeVerifier, "")
	}

	spec := m.flowSpec()
	expiresAt := m.now().UTC().Add(flowCookieTTL)
	flow.ReturnTo = returnTo
	flow.BindUserID = bindUserID
	flow.ExpiresAt = expiresAt.Unix()
	cookieVal, err := encodeFlowCookie(flow, spec.key)
	if err != nil {
		logger.ErrorContext(r.Context(), "encode flow cookie", "provider", m.id, "err", err)
		httpx.WriteError(logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
		return "", false
	}

	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, &http.Cookie{
		Name:     spec.name,
		Value:    cookieVal,
		Path:     spec.path,
		MaxAge:   int(flowCookieTTL / time.Second),
		Expires:  expiresAt,
		HttpOnly: true,
		Secure:   spec.secure,
		SameSite: http.SameSiteLaxMode,
	})
	return authURL, true
}

func (m *OAuthAuthMethod) handleCallback(w http.ResponseWriter, r *http.Request, logger *slog.Logger, issuer SessionIssuer, sessions SessionManager, binder IdentityBinder) {
	if httpx.IsClientGone(logger, r) || !requireGetOnly(logger, w, r) {
		return
	}

	spec := m.flowSpec()
	w.Header().Set("Cache-Control", "no-store")
	flow, ok := m.readFlowCookie(r, spec)
	if !ok {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, CodeInvalidLoginState, "invalid login state")
		return
	}

	q := r.URL.Query()
	state := q.Get("state")
	if subtle.ConstantTimeCompare([]byte(state), []byte(flow.State)) != 1 {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, CodeInvalidLoginState, "invalid login state")
		return
	}
	// state 已经对上，这次回调消费掉流程 Cookie。对不上的请求不能删，否则跨站访问会清掉正在进行的登录。
	clearFlowCookie(w, spec)

	if flow.BindUserID > 0 {
		m.handleLinkCallback(w, r, logger, sessions, binder, flow, q)
		return
	}

	if authErr := q.Get("error"); authErr != "" {
		logger.WarnContext(r.Context(), "identity provider returned error", "provider", m.id, "provider_error", authErr)
		httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeAuthenticationFailed, "authentication failed")
		return
	}

	code := q.Get("code")
	if code == "" {
		httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, CodeMissingAuthorizationCode, "missing authorization code")
		return
	}

	id, err := m.client.Exchange(r.Context(), code, flow.CodeVerifier, flow.Nonce)
	if err != nil {
		handleProviderError(logger, w, r, err)
		return
	}

	issuer.IssueSession(w, r, id, IssueSessionOptions{
		SecureCookie: spec.secure,
		ReturnTo:     flow.ReturnTo,
	})
}

func (m *OAuthAuthMethod) handleLinkCallback(w http.ResponseWriter, r *http.Request, logger *slog.Logger, sessions SessionManager, binder IdentityBinder, flow authFlowCookie, q url.Values) {
	if sessions == nil || binder == nil {
		logger.ErrorContext(r.Context(), "oauth link callback missing session or binder", "provider", m.id)
		http.Redirect(w, r, accountBindRedirectURL(m.id, "error", "internal", false), http.StatusFound)
		return
	}

	// 必须在兑换外部授权码前重新核验当前登录态与 flow.BindUserID 一致，彻底阻断 Link CSRF（ADR 0039）。
	cookies := sessionCookies(r)
	if len(cookies) != 1 || !identity.SessionToken.Valid(cookies[0].Value) {
		logAccountSecurityEvent(logger, r, slog.LevelWarn, "account.identity_link_session_mismatch", flow.BindUserID, 0, "provider", m.id)
		http.Redirect(w, r, accountBindRedirectURL(m.id, "error", "session_mismatch", false), http.StatusFound)
		return
	}
	info, err := sessions.GetSessionInfo(withRequestSessionMeta(r), cookies[0].Value)
	if err != nil {
		if errors.Is(err, identity.ErrUnauthenticated) {
			logAccountSecurityEvent(logger, r, slog.LevelWarn, "account.identity_link_session_mismatch", flow.BindUserID, 0, "provider", m.id)
			http.Redirect(w, r, accountBindRedirectURL(m.id, "error", "session_mismatch", false), http.StatusFound)
			return
		}
		logger.ErrorContext(r.Context(), "verify session on oauth link callback", "provider", m.id, "err", err)
		http.Redirect(w, r, accountBindRedirectURL(m.id, "error", "internal", false), http.StatusFound)
		return
	}
	if info.User.ID != flow.BindUserID {
		logAccountSecurityEvent(logger, r, slog.LevelWarn, "account.identity_link_session_mismatch", flow.BindUserID, info.SessionID, "provider", m.id)
		http.Redirect(w, r, accountBindRedirectURL(m.id, "error", "session_mismatch", false), http.StatusFound)
		return
	}

	if authErr := q.Get("error"); authErr != "" {
		logger.WarnContext(r.Context(), "identity provider returned error during bind", "provider", m.id, "provider_error", authErr)
		code := "auth_failed"
		if authErr == "access_denied" {
			code = "cancelled"
		}
		http.Redirect(w, r, accountBindRedirectURL(m.id, "error", code, false), http.StatusFound)
		return
	}

	authCode := q.Get("code")
	if authCode == "" {
		http.Redirect(w, r, accountBindRedirectURL(m.id, "error", "auth_failed", false), http.StatusFound)
		return
	}

	id, err := m.client.Exchange(r.Context(), authCode, flow.CodeVerifier, flow.Nonce)
	if err != nil {
		if httpx.IsClientGone(logger, r) {
			return
		}
		http.Redirect(w, r, accountBindRedirectURL(m.id, "error", bindErrorCodeFromExchange(logger, r, err), false), http.StatusFound)
		return
	}

	res, err := binder.BindIdentityToUser(r.Context(), info.User.ID, id)
	if err != nil {
		if errors.Is(err, identity.ErrIdentityAlreadyBound) {
			logAccountSecurityEvent(
				logger, r, slog.LevelWarn, "account.identity_bind_conflict",
				info.User.ID, info.SessionID,
				"provider", m.id,
				"target", maskIdentityTarget(id.Issuer, id.Subject, id.Email),
			)
			http.Redirect(w, r, accountBindRedirectURL(m.id, "error", "conflict", false), http.StatusFound)
			return
		}
		logger.ErrorContext(r.Context(), "bind oauth identity to user", "provider", m.id, "user_id", info.User.ID, "err", err)
		http.Redirect(w, r, accountBindRedirectURL(m.id, "error", "internal", false), http.StatusFound)
		return
	}

	logAccountSecurityEvent(
		logger, r, slog.LevelInfo, "account.identity_bound",
		info.User.ID, info.SessionID,
		"provider", m.id,
		"identity_id", res.Identity.ID,
		"already_bound", res.AlreadyBound,
		"target", maskIdentityTarget(res.Identity.Issuer, res.Identity.Subject, res.Identity.Email),
	)
	http.Redirect(w, r, accountBindRedirectURL(m.id, "success", "", res.AlreadyBound), http.StatusFound)
}

func bindErrorCodeFromExchange(logger *slog.Logger, r *http.Request, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		logger.WarnContext(r.Context(), "auth link callback timed out", "err", err)
		return "timeout"
	case errors.Is(err, identity.ErrProviderUnavailable):
		logger.ErrorContext(r.Context(), "identity provider unavailable during bind", "err", err)
		return "provider_unavailable"
	case errors.Is(err, identity.ErrAuthFailed):
		logger.WarnContext(r.Context(), "external authentication failed during bind", "err", err)
		return "auth_failed"
	default:
		logger.ErrorContext(r.Context(), "auth link callback error", "err", err)
		return "internal"
	}
}

func accountBindRedirectURL(providerID, status, errCode string, alreadyBound bool) string {
	v := url.Values{}
	v.Set("bind_status", status)
	v.Set("provider", providerID)
	if errCode != "" {
		v.Set("bind_error", errCode)
	}
	if alreadyBound {
		v.Set("already_bound", "1")
	}
	return (&url.URL{
		Path:     accountSettingsPath,
		RawQuery: v.Encode(),
	}).String()
}

func (m *OAuthAuthMethod) readFlowCookie(r *http.Request, spec flowCookieSpec) (authFlowCookie, bool) {
	cookie, err := r.Cookie(spec.name)
	if err != nil {
		return authFlowCookie{}, false
	}
	flow, ok := decodeFlowCookie(cookie.Value, spec)
	if !ok {
		return authFlowCookie{}, false
	}
	if m.now().UTC().Unix() >= flow.ExpiresAt {
		return authFlowCookie{}, false
	}
	return flow, true
}

func clearFlowCookie(w http.ResponseWriter, spec flowCookieSpec) {
	http.SetCookie(w, &http.Cookie{
		Name:     spec.name,
		Value:    "",
		Path:     spec.path,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   spec.secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func handleProviderError(logger *slog.Logger, w http.ResponseWriter, r *http.Request, err error) {
	if httpx.IsClientGone(logger, r) {
		return
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		logger.WarnContext(r.Context(), "auth callback timed out", "err", err)
		httpx.WriteError(logger, r.Context(), w, http.StatusGatewayTimeout, CodeRequestTimeout, "request timed out")
	case errors.Is(err, identity.ErrAuthFailed):
		logger.WarnContext(r.Context(), "external authentication failed", "err", err)
		httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeAuthenticationFailed, "authentication failed")
	case errors.Is(err, identity.ErrProviderUnavailable):
		logger.ErrorContext(r.Context(), "identity provider unavailable", "err", err)
		httpx.WriteError(logger, r.Context(), w, http.StatusBadGateway, CodeProviderUnavailable, "identity provider unavailable")
	default:
		logger.ErrorContext(r.Context(), "auth callback error", "err", err)
		httpx.WriteError(logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
	}
}

/*
requireGetOnly 拦截打到有状态 GET 端点（login、callback）上的 HEAD 请求。
ServeMux 的 "GET /..." 模式会同时匹配 HEAD；只读查询端点允许 HEAD，
但登录跳转与回调会种下或消费一次性流程 Cookie，必须拒绝 HEAD 探测。
*/
func requireGetOnly(logger *slog.Logger, w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		httpx.WriteError(logger, r.Context(), w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "method not allowed")
		return false
	}
	return true
}

func encodeFlowCookie(flow authFlowCookie, key []byte) (string, error) {
	raw, err := json.Marshal(flow)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(raw)
	// payload 和 MAC 都用 base64url，中间用 '.' 分开。没有 MAC 的旧格式一律拒绝。
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func decodeFlowCookie(sealed string, spec flowCookieSpec) (authFlowCookie, bool) {
	if sealed == "" || len(sealed) > maxFlowCookieBytes {
		return authFlowCookie{}, false
	}
	payloadB64, macB64, ok := strings.Cut(sealed, ".")
	if !ok || payloadB64 == "" || macB64 == "" || strings.Contains(macB64, ".") {
		return authFlowCookie{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return authFlowCookie{}, false
	}
	gotMAC, err := base64.RawURLEncoding.DecodeString(macB64)
	if err != nil {
		return authFlowCookie{}, false
	}
	mac := hmac.New(sha256.New, spec.key)
	mac.Write(payload)
	if !hmac.Equal(gotMAC, mac.Sum(nil)) {
		return authFlowCookie{}, false
	}
	var flow authFlowCookie
	if err := json.Unmarshal(payload, &flow); err != nil {
		return authFlowCookie{}, false
	}
	if flow.State == "" || flow.CodeVerifier == "" || flow.ExpiresAt <= 0 || flow.BindUserID < 0 {
		return authFlowCookie{}, false
	}
	if spec.requireNonce && flow.Nonce == "" {
		return authFlowCookie{}, false
	}
	if !spec.requireNonce && flow.Nonce != "" {
		return authFlowCookie{}, false
	}
	if _, ok := ValidateReturnTo(flow.ReturnTo); !ok {
		return authFlowCookie{}, false
	}
	return flow, true
}

/*
ValidateReturnTo 只允许空串或站内前端相对路径，防止开放重定向攻击（ADR 0021）。
拒绝协议相对路径（//evil.com）、反斜杠、控制字符，以及指向 /api/ 或 /r/ 的路径。
*/
func ValidateReturnTo(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	if len(raw) > maxReturnToBytes || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "", false
	}
	for i := range len(raw) {
		c := raw[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "", false
		}
	}
	pathOnly := raw
	if idx := strings.IndexAny(pathOnly, "?#"); idx >= 0 {
		pathOnly = pathOnly[:idx]
	}
	cleanPath := path.Clean(pathOnly)
	if cleanPath == "/api" || strings.HasPrefix(cleanPath, "/api/") || cleanPath == "/r" || strings.HasPrefix(cleanPath, "/r/") {
		return "", false
	}
	return raw, true
}
