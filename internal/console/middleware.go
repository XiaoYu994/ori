package console

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"ori/internal/audit"
	"ori/internal/httpx"
	"ori/internal/identity"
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
		logger.ErrorContext(r.Context(), "missing session info in request context")
		httpx.WriteError(logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
		return identity.SessionInfo{}, false
	}
	return info, true
}

func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func withRequestSessionMeta(r *http.Request) context.Context {
	return identity.WithSessionMeta(r.Context(), identity.SessionMeta{
		UserAgent: r.UserAgent(),
		ClientIP:  httpx.ClientIPFrom(r.Context()),
	})
}

func requireCSRF(logger *slog.Logger, csrf *http.CrossOriginProtection) func(http.Handler) http.Handler {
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

type sessionGuardOptions struct {
	writeAction bool
}

/*
requireSession 收口不依赖 X-Org-ID 的纯用户会话鉴权：
- 只认唯一 ori_session Cookie；
- writeAction=true（建组织、接受邀请）额外拒绝 Authorization 头、执行 CSRF 校验并注入 audit.UserMeta；
- writeAction=false（/me）仅校验唯一会话 Cookie，忽略 Authorization。
*/
func requireSession(logger *slog.Logger, sessions SessionManager, csrf *http.CrossOriginProtection, opts sessionGuardOptions) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if httpx.IsClientGone(logger, r) {
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			if sessions == nil {
				logger.ErrorContext(r.Context(), "authenticate session", "err", errors.New("session manager is nil"))
				httpx.WriteError(logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
				return
			}

			var cookies []*http.Cookie
			if opts.writeAction {
				if r.Header.Get("Authorization") != "" {
					httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
					return
				}
				cookies = sessionCookies(r)
				if len(cookies) == 0 {
					httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
					return
				}
				if !checkCrossOrigin(logger, csrf, w, r) {
					return
				}
			} else {
				cookies = sessionCookies(r)
			}

			if len(cookies) != 1 || !identity.SessionToken.Valid(cookies[0].Value) {
				httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
				return
			}

			reqCtx := withRequestSessionMeta(r)
			info, err := sessions.GetSessionInfo(reqCtx, cookies[0].Value)
			if errors.Is(err, identity.ErrUnauthenticated) {
				httpx.WriteError(logger, r.Context(), w, http.StatusUnauthorized, CodeUnauthorized, "unauthorized")
				return
			}
			if err != nil {
				httpx.HandleStoreError(logger, w, r, "authenticate session", err)
				return
			}

			ctx := withSessionInfo(reqCtx, info)
			if opts.writeAction {
				ctx = audit.WithMeta(ctx, audit.UserMeta(info.User.ID, httpx.RequestIDFrom(ctx)))
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
