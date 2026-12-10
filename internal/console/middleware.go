package console

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"ori/internal/audit"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

type sessionInfoContextKey struct{}

func withSessionInfo(ctx context.Context, info identity.SessionInfo) context.Context {
	return context.WithValue(ctx, sessionInfoContextKey{}, info)
}

func sessionInfoFrom(ctx context.Context) (identity.SessionInfo, bool) {
	info, ok := ctx.Value(sessionInfoContextKey{}).(identity.SessionInfo)
	return info, ok
}

// SessionInfoOrInternalError 取出纯会话守卫写进 context 的登录态信息；缺失说明路由装配有误，返回 500。
func SessionInfoOrInternalError(logger *slog.Logger, w http.ResponseWriter, r *http.Request) (identity.SessionInfo, bool) {
	info, ok := sessionInfoFrom(r.Context())
	if !ok {
		WriteMappedError(logger, w, r, "resolve session info", errors.New("missing session info in request context"))
		return identity.SessionInfo{}, false
	}
	return info, true
}

// NoStore 为敏感控制面响应统一附加 Cache-Control: no-store。
func NoStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// WithRequestSessionMeta 把当前请求的 User-Agent 与客户端 IP 写入 context，供会话创建/续期记录。
func WithRequestSessionMeta(r *http.Request) context.Context {
	return identity.WithSessionMeta(r.Context(), identity.SessionMeta{
		UserAgent: r.UserAgent(),
		ClientIP:  httpx.ClientIPFrom(r.Context()),
	})
}

// RequireCSRF 在未取消请求上校验 CrossOriginProtection。
func RequireCSRF(logger *slog.Logger, csrf *http.CrossOriginProtection) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if httpx.IsClientGone(logger, r) {
				return
			}
			if !checkCrossOrigin(logger, csrf, w, r) {
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func requireUser(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if httpx.IsClientGone(logger, r) {
				return
			}
			p, ok := PrincipalOrInternalError(logger, w, r)
			if !ok {
				return
			}
			if p.ActorKind != identity.ActorUser {
				httpx.WriteError(logger, r.Context(), w, http.StatusForbidden, CodeForbidden, "forbidden")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// SessionGuardOptions 控制纯用户会话守卫是否施加写操作约束（禁 Authorization、CSRF 校验与注入审计上下文）。
type SessionGuardOptions struct {
	WriteAction bool
}

/*
RequireSession 收口不依赖 X-Org-ID 的纯用户会话鉴权：
- 只认唯一 ori_session Cookie；
- WriteAction=true（建组织、接受邀请、账号修改）额外拒绝 Authorization 头、执行 CSRF 校验并注入 audit.UserMeta；
- WriteAction=false（/me、账号只读查询）仅校验唯一会话 Cookie，忽略 Authorization。
*/
func RequireSession(logger *slog.Logger, sessions SessionManager, csrf *http.CrossOriginProtection, opts SessionGuardOptions) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if httpx.IsClientGone(logger, r) {
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			if sessions == nil {
				WriteMappedError(logger, w, r, "authenticate session", errors.New("session manager is nil"))
				return
			}

			var cookies []*http.Cookie
			if opts.WriteAction {
				if r.Header.Get("Authorization") != "" {
					logx.AddAttrs(r.Context(), slog.String("auth_reason", "authorization_forbidden"))
					httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
					return
				}
				cookies = SessionCookies(r)
				if len(cookies) == 0 {
					logx.AddAttrs(r.Context(), slog.String("auth_reason", "missing_session_cookie"))
					httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
					return
				}
				if !checkCrossOrigin(logger, csrf, w, r) {
					return
				}
			} else {
				cookies = SessionCookies(r)
				if len(cookies) == 0 {
					logx.AddAttrs(r.Context(), slog.String("auth_reason", "missing_session_cookie"))
					httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
					return
				}
			}

			if len(cookies) != 1 {
				logx.AddAttrs(r.Context(), slog.String("auth_reason", "duplicate_session_cookie"))
				httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
				return
			}
			if !identity.SessionToken.Valid(cookies[0].Value) {
				logx.AddAttrs(r.Context(), slog.String("auth_reason", "invalid_session_format"))
				httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
				return
			}

			reqCtx := WithRequestSessionMeta(r)
			info, err := sessions.GetSessionInfo(reqCtx, cookies[0].Value)
			if errors.Is(err, identity.ErrUnauthenticated) {
				logx.AddAttrs(r.Context(), slog.String("auth_reason", "invalid_session"))
				httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
				return
			}
			if err != nil {
				httpx.HandleStoreError(logger, w, r, "authenticate session", err)
				return
			}

			ctx := withSessionInfo(reqCtx, info)
			logx.SetActor(ctx, 0, string(identity.ActorUser), info.User.ID)
			ctx = logx.WithActor(ctx, string(identity.ActorUser), info.User.ID)
			if opts.WriteAction {
				ctx = audit.WithMeta(ctx, audit.UserMeta(info.User.ID, httpx.RequestIDFrom(ctx)))
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
