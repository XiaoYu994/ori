package httpx

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ori/internal/platform/logx"
)

type headerCommitInspector interface {
	HeaderCommitted() bool
}

func responseHeaderCommitted(w http.ResponseWriter) bool {
	for w != nil {
		if insp, ok := w.(headerCommitInspector); ok {
			return insp.HeaderCommitted()
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = u.Unwrap()
	}
	return false
}

/*
recoverer 接住 handler 的 panic，记下栈并返回 500。
panic 留在 goroutine 里会让这条连接的服务循环退出；转成响应后，其他请求不受影响。

http.ErrAbortHandler 是 net/http 用来中止当前连接的哨兵，必须原样继续抛出。
把它当成普通 panic 吃掉的话，服务器无法按自己的方式关掉这条连接。
*/
func recoverer(logger *slog.Logger) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(rec)
				}
				panicErr := fmt.Errorf("panic: %v", rec)
				logx.MarkPanicLogged(r.Context())
				logx.SetOp(r.Context(), "panic")
				logx.SetErrorCode(r.Context(), CodeInternalError)
				logx.SetErrorCause(r.Context(), panicErr)
				span := trace.SpanFromContext(r.Context())
				span.RecordError(panicErr)
				span.SetStatus(codes.Error, panicErr.Error())
				logger.ErrorContext(r.Context(), "panic",
					"err", rec,
					"method", r.Method,
					"path", r.URL.Path,
					"stack", string(debug.Stack()),
				)
				// 若响应头已提交（如流式响应或已写部分正文），严禁向半截 200 正文追加 JSON 错误体，
				// 直接抛出 http.ErrAbortHandler 让 net/http 中止底层连接/发 RST_STREAM。
				if responseHeaderCommitted(w) {
					panic(http.ErrAbortHandler)
				}
				/*
					返回和 WriteError 一致的 JSON 错误体，docs/api.md 承诺的错误格式对 panic 也成立。
				*/
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"code":"`+CodeInternalError+`","message":"internal error"}`+"\n")
			}()
			next.ServeHTTP(w, r)
		})
	}
}
