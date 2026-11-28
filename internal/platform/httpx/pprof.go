package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"runtime"
	"strings"
	"sync"
)

const (
	maxLogLevelBodyBytes = 1024
	// 阻塞每累计 100 微秒采一个样本。设成 1 会记下每一次阻塞，开销明显。
	blockProfileRate = 100_000
	// 每 100 次锁竞争采一个样本。
	mutexProfileFraction = 100
)

type logLevelPayload struct {
	Level string `json:"level"`
}

/*
PprofHandler 返回只有剖析端点的 handler，给 main 挂到单独的回环监听上。

不放进业务路由，有两个原因：
剖析数据里有堆内容和启动参数，不能跟着业务端口暴露出去；
timeout 中间件会取消请求的 context，/debug/pprof/profile?seconds=30
这样的采样会在 REQUEST_TIMEOUT 处被悄悄截断。所以这里不套任何中间件。

显式注册而不是 import _ "net/http/pprof"：那种写法靠 init 往
http.DefaultServeMux 上注册，本项目的路由都是自己建的 mux，不会生效。
Index 按路径最后一段分发 heap、goroutine、block、mutex 等具名 profile；
另外四个不是具名 profile，要单独注册。
*/
func PprofHandler() http.Handler {
	return DebugHandler(nil)
}

/*
DebugHandler 在回环管理端口暴露 pprof 端点；当 level 非 nil 时，
同时暴露 GET/PUT /debug/log/level，允许在不重启进程的情况下动态切换 slog 日志级别。
*/
func DebugHandler(level *slog.LevelVar) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	if level != nil {
		mux.HandleFunc("GET /debug/log/level", func(w http.ResponseWriter, _ *http.Request) {
			writeLogLevelJSON(w, http.StatusOK, logLevelPayload{Level: level.Level().String()})
		})
		mux.HandleFunc("PUT /debug/log/level", func(w http.ResponseWriter, r *http.Request) {
			raw, ok := readLogLevelInput(r)
			if !ok {
				writeLogLevelJSON(w, http.StatusBadRequest, APIError{Code: CodeInvalidRequest, Message: "invalid request body"})
				return
			}
			var next slog.Level
			if raw == "" || next.UnmarshalText([]byte(raw)) != nil {
				writeLogLevelJSON(w, http.StatusBadRequest, APIError{Code: CodeInvalidRequest, Message: "invalid log level"})
				return
			}
			level.Set(next)
			writeLogLevelJSON(w, http.StatusOK, logLevelPayload{Level: level.Level().String()})
		})
	}
	return mux
}

/*
StartDebugServer 在 addr 上同步监听并启动仅服务剖析与动态日志调级的回环 HTTP 服务。
不设 WriteTimeout 也不挂请求超时中间件，避免 /debug/pprof/profile?seconds=30 等长采样被提前截断。
*/
func StartDebugServer(addr string, logger *slog.Logger, level *slog.LevelVar) (boundAddr string, stop func(), err error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return "", nil, fmt.Errorf("listen pprof: %w", err)
	}
	runtime.SetBlockProfileRate(blockProfileRate)
	runtime.SetMutexProfileFraction(mutexProfileFraction)

	srv := &http.Server{
		Handler:           DebugHandler(level),
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: defaultReadHeaderTimeout,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()
	bound := ln.Addr().String()
	logger.Info("pprof listening", "addr", bound)

	var once sync.Once
	return bound, func() {
		once.Do(func() {
			_ = srv.Close()
			if serveErr := <-errCh; serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				logger.Error("serve pprof", "err", serveErr)
			}
		})
	}, nil
}

func readLogLevelInput(r *http.Request) (string, bool) {
	if q := strings.TrimSpace(r.URL.Query().Get("level")); q != "" {
		return q, true
	}
	if r.Body == nil {
		return "", true
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxLogLevelBodyBytes+1))
	if err != nil || len(body) > maxLogLevelBodyBytes {
		return "", false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return "", true
	}
	var payload logLevelPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", false
	}
	return strings.TrimSpace(payload.Level), true
}

func writeLogLevelJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
