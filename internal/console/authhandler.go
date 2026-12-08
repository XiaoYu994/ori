package console

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

const (
	// SessionCookieName 是服务端会话 Cookie 名，作用范围限定在 /api/，不发往 /r/{code}。
	SessionCookieName = "ori_session"

	authLogoutPath    = APIV1Prefix + "/auth/logout"
	mePath            = APIV1Prefix + "/me"
	sessionCookiePath = "/api/"
)

/*
SessionManager 负责服务端会话的签发、当前状态查询与吊销。
接口放在使用方，方法数保持在 3 个以内，生产由 postgres.Store 实现。
*/
type SessionManager interface {
	CreateSessionForIdentity(ctx context.Context, id identity.ExternalIdentity, ttl time.Duration) (identity.IssuedSession, error)
	GetSessionInfo(ctx context.Context, token string) (identity.SessionInfo, error)
	RevokeSession(ctx context.Context, token string) error
}

// SessionStore 汇总管理进程需要的全部会话读写能力；postgres.Store 隐式实现它。
type SessionStore interface {
	SessionAuthenticator
	SessionManager
}

/*
authHandler 承接所有已注册 AuthMethod 的路由挂载、统一会话签发（SessionIssuer）以及 /logout 与 /me。
不依赖短链存储或租户限流器，也不耦合具体登录协议（OAuth 跳转、手机号验证码等均经 AuthMethod 接入）。
*/
type authHandler struct {
	logger     *slog.Logger
	sessions   SessionManager
	binder     IdentityBinder
	methods    []AuthMethod
	csrf       *http.CrossOriginProtection
	sessionTTL time.Duration
}

func newAuthHandler(logger *slog.Logger, methods []AuthMethod, sessions SessionManager, binder IdentityBinder, csrf *http.CrossOriginProtection, sessionTTL time.Duration) *authHandler {
	if sessionTTL <= 0 {
		sessionTTL = identity.DefaultSessionTTL
	}
	filtered := make([]AuthMethod, 0, len(methods))
	seen := make(map[string]struct{}, len(methods))
	for _, m := range methods {
		if m == nil {
			continue
		}
		desc := m.Descriptor()
		if !ValidAuthMethodID(desc.ID) {
			panic(fmt.Sprintf("console: invalid auth method id %q", desc.ID))
		}
		if desc.Kind == "" {
			panic(fmt.Sprintf("console: auth method %q missing flow kind", desc.ID))
		}
		if _, dup := seen[desc.ID]; dup {
			panic(fmt.Sprintf("console: duplicate auth method id %q", desc.ID))
		}
		seen[desc.ID] = struct{}{}
		filtered = append(filtered, m)
	}
	return &authHandler{
		logger:     logger,
		sessions:   sessions,
		binder:     binder,
		methods:    filtered,
		csrf:       csrf,
		sessionTTL: sessionTTL,
	}
}

func (h *authHandler) registerRoutes(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	if wrap == nil {
		wrap = func(next http.Handler) http.Handler { return next }
	}
	methodWrap := wrap
	if h.sessions == nil {
		methodWrap = func(next http.Handler) http.Handler {
			return wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if httpx.IsClientGone(h.logger, r) {
					return
				}
				h.logger.ErrorContext(r.Context(), "auth request without session manager")
				httpx.WriteError(h.logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
			}))
		}
	}
	var binder IdentityBinder
	if h.sessions != nil {
		binder = h.binder
	}
	tk := AuthToolkit{
		Mux:         mux,
		IPRateLimit: methodWrap,
		CSRF:        h.csrf,
		Issuer:      h,
		Sessions:    h.sessions,
		Binder:      binder,
		Logger:      h.logger,
	}
	for _, m := range h.methods {
		m.RegisterRoutes(tk)
	}
	if h.sessions != nil {
		mux.Handle("POST "+authLogoutPath, wrap(NoStore(RequireCSRF(h.logger, h.csrf)(http.HandlerFunc(h.handleLogout)))))
		mux.Handle("GET "+mePath, wrap(RequireSession(h.logger, h.sessions, nil, SessionGuardOptions{WriteAction: false})(http.HandlerFunc(h.handleMe))))
	}
}

func (h *authHandler) descriptors() []AuthMethodDescriptor {
	out := make([]AuthMethodDescriptor, 0, len(h.methods))
	bindingEnabled := h.sessions != nil && h.binder != nil
	for _, m := range h.methods {
		desc := m.Descriptor()
		if !bindingEnabled {
			desc.LinkURL = ""
			desc.BindURL = ""
		}
		out = append(out, desc)
	}
	return out
}

func (h *authHandler) authCapabilities() authCapabilities {
	var caps authCapabilities
	for _, m := range h.methods {
		if m.Descriptor().Kind != AuthFlowDemo {
			continue
		}
		caps.Demo = true
		if provider, ok := m.(DemoPersonaProvider); ok {
			caps.DemoPersonas = provider.DemoPersonas()
		}
		break
	}
	return caps
}

func (h *authHandler) logoutSecureCookies() bool {
	for _, m := range h.methods {
		if m.SecureCookies() {
			return true
		}
	}
	return false
}

type loginResponse struct {
	User      LoginUserResponse `json:"user"`
	ExpiresAt time.Time         `json:"expires_at"`
}

type LoginUserResponse struct {
	ID    int64  `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

type meResponse struct {
	User          LoginUserResponse `json:"user"`
	ExpiresAt     time.Time         `json:"expires_at"`
	Organizations []meOrgResponse   `json:"organizations"`
}

type meOrgResponse struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Role      string `json:"role"`
	LinkUsage int64  `json:"link_usage"`
	LinkQuota int64  `json:"link_quota"`
}

/*
IssueSession 实现 SessionIssuer：在任意 AuthMethod 核验身份成功后，
统一完成审计元数据注入、服务端会话签发、HttpOnly Cookie 写入与 JSON/重定向响应。
*/
func (h *authHandler) IssueSession(w http.ResponseWriter, r *http.Request, id identity.ExternalIdentity, opts IssueSessionOptions) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	if h.sessions == nil {
		h.logger.ErrorContext(r.Context(), "issue session", "err", errors.New("session creator is nil"))
		httpx.WriteError(h.logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	returnTo, ok := ValidateReturnTo(opts.ReturnTo)
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, CodeInvalidReturnTo, "invalid return_to")
		return
	}

	auditCtx := audit.WithMeta(WithRequestSessionMeta(r), audit.SystemMeta(httpx.RequestIDFrom(r.Context())))
	if inviteToken := resolveRegistrationInviteToken(opts.InviteToken, returnTo); inviteToken != "" {
		auditCtx = identity.WithRegistrationInviteToken(auditCtx, inviteToken)
	}
	issued, err := h.sessions.CreateSessionForIdentity(auditCtx, id, h.sessionTTL)
	if err != nil {
		if errors.Is(err, identity.ErrRegistrationClosed) && opts.ProviderID != "" && strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, loginRegistrationClosedURL(opts.ProviderID, returnTo), http.StatusFound)
			return
		}
		WriteMappedError(h.logger, w, r, "create session", err)
		return
	}
	logx.SetActor(r.Context(), 0, string(identity.ActorUser), issued.User.ID)
	logx.SetResource(r.Context(), "user", strconv.FormatInt(issued.User.ID, 10))

	setSessionCookie(w, issued, opts.SecureCookie)
	if returnTo != "" {
		http.Redirect(w, r, returnTo, http.StatusFound)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, loginResponse{
		User: LoginUserResponse{
			ID:    issued.User.ID,
			Email: issued.User.Email,
			Name:  issued.User.Name,
		},
		ExpiresAt: issued.Session.ExpiresAt.UTC(),
	})
}

func setSessionCookie(w http.ResponseWriter, issued identity.IssuedSession, secure bool) {
	// Max-Age 用数据库时钟算出的剩余寿命。RFC 6265 在同时有 Max-Age 和 Expires 时只认 Max-Age，
	// 如果这里用应用进程的 TTL，时钟慢的副本会让浏览器把已经过期的会话继续带上。
	maxAge := max(int(issued.CookieMaxAge/time.Second), 1)
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    issued.Token,
		Path:     sessionCookiePath,
		MaxAge:   maxAge,
		Expires:  issued.Session.ExpiresAt.UTC(),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

/*
handleLogout 吊销当前服务端会话并清除 HttpOnly Cookie。
先过 CrossOriginProtection，防止第三方页面借自动携带的 Cookie 强行登出用户。
多份 ori_session 时返回 401，不吊销也不清 Cookie：无法判断哪一份是本机自己发的，
清掉 host-only 那份反而会留下父域种下的另一份。
无 Cookie 或会话早已失效时同样幂等返回 204 并清掉 Cookie；若吊销写库失败则保留 Cookie 并返回 5xx。
*/
func (h *authHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "auth.logout")
	if h.sessions == nil {
		h.logger.ErrorContext(r.Context(), "logout", "err", errors.New("session manager is nil"))
		httpx.WriteError(h.logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
		return
	}

	cookies := SessionCookies(r)
	if len(cookies) > 1 {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
		return
	}
	if len(cookies) == 1 && identity.SessionToken.Valid(cookies[0].Value) {
		if err := h.sessions.RevokeSession(r.Context(), cookies[0].Value); err != nil {
			httpx.HandleStoreError(h.logger, w, r, "revoke session", err)
			return
		}
	}

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     sessionCookiePath,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		Secure:   h.logoutSecureCookies(),
		SameSite: http.SameSiteLaxMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

/*
handleMe 返回当前登录用户的档案、会话过期时间与所属组织列表。
该端点只认唯一的 ori_session Cookie，忽略 Authorization 和 X-Org-ID（即使尚未加入任何组织也能调用）。
同名 Cookie 多于一份时返回 401，不查询。
*/
func (h *authHandler) handleMe(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "auth.me")
	info, ok := SessionInfoOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	orgs := make([]meOrgResponse, 0, len(info.Orgs))
	for _, org := range info.Orgs {
		orgs = append(orgs, meOrgResponse{
			ID:        org.ID,
			Name:      org.Name,
			Role:      string(org.Role),
			LinkUsage: org.LinkUsage,
			LinkQuota: org.LinkQuota,
		})
	}
	logx.AddAttrs(r.Context(), slog.Int("orgs_count", len(orgs)))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, meResponse{
		User: LoginUserResponse{
			ID:    info.User.ID,
			Email: info.User.Email,
			Name:  info.User.Name,
		},
		ExpiresAt:     info.ExpiresAt.UTC(),
		Organizations: orgs,
	})
}

func resolveRegistrationInviteToken(explicitToken, returnTo string) string {
	if tok := strings.TrimSpace(explicitToken); tok != "" {
		return tok
	}
	if !strings.HasPrefix(returnTo, "/invitations/accept?") {
		return ""
	}
	parsed, err := url.Parse(returnTo)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.Query().Get("token"))
}

func loginRegistrationClosedURL(providerID, returnTo string) string {
	q := url.Values{}
	q.Set("auth_error", "registration_closed")
	if providerID != "" {
		q.Set("provider", providerID)
	}
	if safe, ok := ValidateReturnTo(returnTo); ok && safe != "" {
		q.Set("return_to", safe)
	}
	return "/login?" + q.Encode()
}
