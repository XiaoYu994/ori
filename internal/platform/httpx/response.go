package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"syscall"

	"ori/internal/platform/logx"
)

// IsClientGone 报告请求是否因客户端断开而被取消，这时响应已经没人接收，handler 直接返回，不要记成服务端错误。
func IsClientGone(logger *slog.Logger, r *http.Request) bool {
	if errors.Is(r.Context().Err(), context.Canceled) {
		logger.DebugContext(r.Context(), "request canceled by client", "path", r.URL.Path)
		return true
	}
	return false
}

// WriteJSON 先将 v 编码到内存再写入响应，避免写出一半状态码后才编码失败，并统一附加 X-Content-Type-Options: nosniff。
func WriteJSON(logger *slog.Logger, ctx context.Context, w http.ResponseWriter, status int, v any) {
	if logger == nil {
		logger = slog.Default()
	}
	/*
		先编码到内存，成功后再写响应。直接 Encoder.Encode 会在状态码已经发出后才可能失败，客户端只能收到半截 body。
		ctx 只负责把 request_id 带进日志，不用它取消已经开始的写出。
	*/
	data, err := json.Marshal(v)
	if err != nil {
		if logx.RequestEventFrom(ctx) != nil {
			logx.SetOp(ctx, "marshal JSON response")
			logx.SetErrorCode(ctx, CodeInternalError)
			logx.SetErrorCause(ctx, err)
		} else {
			logger.ErrorContext(ctx, "marshal JSON response", "err", err)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":"` + CodeInternalError + `","message":"internal error"}` + "\n"))
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if _, err := w.Write(data); err != nil {
		if errors.Is(err, http.ErrBodyNotAllowed) {
			return
		}
		if isClientDisconnect(ctx, err) {
			logger.DebugContext(ctx, "write JSON response canceled by client", "err", err)
			return
		}
		logger.ErrorContext(ctx, "write JSON response", "err", err)
	}
}

func isClientDisconnect(ctx context.Context, err error) bool {
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
}

// WriteError 统一输出 {"code": code, "message": msg} 格式的 JSON 错误响应，并在请求宽事件里记录 err_code。
func WriteError(logger *slog.Logger, ctx context.Context, w http.ResponseWriter, status int, code, msg string) {
	WriteAPIError(logger, ctx, w, NewAPIError(status, code, msg))
}

// AddEventAnyAttrs 将 key-value 或 slog.Attr 可变参数写入当前请求的 RequestEvent，供错误映射辅助复用。
func AddEventAnyAttrs(ctx context.Context, args ...any) {
	if len(args) == 0 || logx.RequestEventFrom(ctx) == nil {
		return
	}
	out := make([]slog.Attr, 0, len(args)/2+1)
	for i := 0; i < len(args); {
		switch v := args[i].(type) {
		case slog.Attr:
			if v.Key != "" {
				out = append(out, v)
			}
			i++
		case string:
			if i+1 < len(args) {
				if v != "" {
					out = append(out, slog.Any(v, args[i+1]))
				}
				i += 2
			} else {
				i++
			}
		default:
			i++
		}
	}
	if len(out) > 0 {
		logx.AddAttrs(ctx, out...)
	}
}

/*
temporaryError 由临时过载错误实现，比如 cache 在 Redis 故障时回源并发已满。
HTTP 层不认识具体存储实现，只看这个能力；这类失败返回 503，让客户端稍后重试。
*/
type temporaryError interface {
	error
	Temporary() bool
}

func isTemporaryError(err error) bool {
	temp, ok := errors.AsType[temporaryError](err)
	return ok && temp.Temporary()
}

/*
HandleStoreError 把存储调用的失败映射成响应：
客户端断开时什么都不写；请求超时返回 504；临时过载返回 503；其余情况返回 500。
当请求挂载了 RequestEvent（正常经过 observe 中间件）时，将 op、err 与额外属性注入宽事件由访问日志统一写出，
消除“内层 Error + 外层访问日志 Error”的双重报错；未挂载 RequestEvent（如直调 handler 的单测）时回退直接打日志。
*/
func HandleStoreError(logger *slog.Logger, w http.ResponseWriter, r *http.Request, op string, err error, attrs ...any) {
	if IsClientGone(logger, r) {
		return
	}
	ctx := r.Context()
	var (
		status        int
		code, msg     string
		fallbackLevel slog.Level
		fallbackMsg   string
	)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
		code = CodeRequestTimeout
		msg = "request timed out"
		fallbackLevel = slog.LevelWarn
		fallbackMsg = "request timed out"
	case isTemporaryError(err):
		status = http.StatusServiceUnavailable
		code = CodeServiceOverloaded
		msg = "service temporarily overloaded"
		fallbackLevel = slog.LevelWarn
		fallbackMsg = "store overloaded"
	default:
		status = http.StatusInternalServerError
		code = CodeInternalError
		msg = "internal error"
		fallbackLevel = slog.LevelError
		fallbackMsg = op
	}

	if logx.RequestEventFrom(ctx) != nil {
		logx.SetOp(ctx, op)
		AddEventAnyAttrs(ctx, attrs...)
	} else {
		var args []any
		if fallbackLevel == slog.LevelWarn {
			args = append([]any{"op", op, "err", err}, attrs...)
		} else {
			args = append([]any{"err", err}, attrs...)
		}
		logger.Log(ctx, fallbackLevel, fallbackMsg, args...)
	}
	WriteAPIError(logger, ctx, w, NewAPIError(status, code, msg).WithCause(err))
}
