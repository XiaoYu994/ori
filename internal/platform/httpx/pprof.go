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
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	maxLogLevelBodyBytes = 1024
	maxLogLevelTTL       = 24 * time.Hour
	logLevelMetricName   = "ori_log_level"
	// 阻塞每累计 100 微秒采一个样本。设成 1 会记下每一次阻塞，开销明显。
	blockProfileRate = 100_000
	// 每 100 次锁竞争采一个样本。
	mutexProfileFraction = 100
)

type logLevelRequest struct {
	Level string `json:"level"`
	TTL   string `json:"ttl,omitempty"`
}

type logLevelPayload struct {
	Level     string `json:"level"`
	TTL       string `json:"ttl,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// DebugOptions 配置回环调试端口的动态日志调级、审计日志与可选变更回调。
type DebugOptions struct {
	Level         *slog.LevelVar
	Logger        *slog.Logger
	OnLevelChange func(from, to slog.Level)
}

/*
NewLogLevelCollector 返回暴露当前 slog 动态日志级别数值（DEBUG=-4, INFO=0, WARN=4, ERROR=8）的只读 GaugeFunc，
使 /metrics 在任意变更或 TTL 自动回滚后始终实时反映最新级别，不依赖额外回调同步。
*/
func NewLogLevelCollector(level *slog.LevelVar) prometheus.Collector {
	return prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: logLevelMetricName,
		Help: "Current dynamic slog level numeric value (-4=DEBUG, 0=INFO, 4=WARN, 8=ERROR).",
	}, func() float64 {
		if level == nil {
			return 0
		}
		return float64(level.Level())
	})
}

type logLevelController struct {
	level    *slog.LevelVar
	logger   *slog.Logger
	onChange func(from, to slog.Level)

	mu        sync.Mutex
	baseLevel slog.Level
	timer     *time.Timer
	expiresAt time.Time
	gen       uint64
	stopped   bool
}

func newLogLevelController(opts DebugOptions) *logLevelController {
	return &logLevelController{
		level:     opts.Level,
		logger:    opts.Logger,
		onChange:  opts.OnLevelChange,
		baseLevel: opts.Level.Level(),
	}
}

func (c *logLevelController) snapshot() logLevelPayload {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := logLevelPayload{Level: c.level.Level().String()}
	if !c.expiresAt.IsZero() {
		p.ExpiresAt = c.expiresAt.UTC().Format(time.RFC3339)
	}
	return p
}

func (c *logLevelController) set(next slog.Level, ttl time.Duration) logLevelPayload {
	c.mu.Lock()
	if c.stopped {
		cur := c.level.Level()
		c.mu.Unlock()
		return logLevelPayload{Level: cur.String()}
	}
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.expiresAt = time.Time{}
	c.gen++
	myGen := c.gen

	from := c.level.Level()
	applyLevelTransition(c.logger, c.level, from, next, ttl, "api")

	payload := logLevelPayload{Level: next.String()}
	if ttl > 0 {
		// 临时调级保留原 baseLevel，连续续期多次后仍能自动回滚到基准级别。
		revertTo := c.baseLevel
		exp := time.Now().UTC().Add(ttl)
		c.expiresAt = exp
		payload.TTL = ttl.String()
		payload.ExpiresAt = exp.Format(time.RFC3339)
		c.timer = time.AfterFunc(ttl, func() {
			c.revertOnExpiry(myGen, revertTo)
		})
	} else {
		c.baseLevel = next
	}
	onChange := c.onChange
	c.mu.Unlock()

	if onChange != nil {
		onChange(from, next)
	}
	return payload
}

func (c *logLevelController) revertOnExpiry(gen uint64, revertTo slog.Level) {
	c.mu.Lock()
	if c.stopped || c.gen != gen {
		c.mu.Unlock()
		return
	}
	c.timer = nil
	c.expiresAt = time.Time{}
	from := c.level.Level()
	applyLevelTransition(c.logger, c.level, from, revertTo, 0, "ttl_expired")
	onChange := c.onChange
	c.mu.Unlock()

	if onChange != nil {
		onChange(from, revertTo)
	}
}

func (c *logLevelController) close() {
	c.mu.Lock()
	c.stopped = true
	c.gen++
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.expiresAt = time.Time{}
	c.mu.Unlock()
}

/*
applyLevelTransition 在执行 level.Set(to) 前后择机以 Warn（双方均高于 Warn 时取 to）强制写出审计日志，
确保无论从 WARN/ERROR 升回 DEBUG 还是从 INFO 收到 ERROR，每一次动态调级与自动回滚均有明确审计记录。
*/
func applyLevelTransition(logger *slog.Logger, levelVar *slog.LevelVar, from, to slog.Level, ttl time.Duration, reason string) {
	if logger == nil {
		levelVar.Set(to)
		return
	}
	attrs := make([]any, 0, 8)
	attrs = append(attrs, "from", from.String(), "to", to.String(), "reason", reason)
	if ttl > 0 {
		attrs = append(attrs, "ttl", ttl.String())
	}

	switch {
	case from <= slog.LevelWarn:
		logger.Warn("log level changed", attrs...)
		levelVar.Set(to)
	case to <= slog.LevelWarn:
		levelVar.Set(to)
		logger.Warn("log level changed", attrs...)
	default:
		levelVar.Set(to)
		logger.Log(context.Background(), to, "log level changed", attrs...)
	}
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
	h, _ := NewDebugHandler(DebugOptions{})
	return h
}

/*
NewDebugHandler 在回环管理端口暴露 pprof 端点；当 opts.Level 非 nil 时，
同时暴露 GET/PUT /debug/log/level，支持可选 ttl 自动回滚，并返回用于关停时取消未到期定时器的 stop 函数。
*/
func NewDebugHandler(opts DebugOptions) (http.Handler, func()) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)

	if opts.Level == nil {
		return mux, func() {}
	}
	ctrl := newLogLevelController(opts)
	mux.HandleFunc("GET /debug/log/level", func(w http.ResponseWriter, _ *http.Request) {
		writeLogLevelJSON(w, http.StatusOK, ctrl.snapshot())
	})
	mux.HandleFunc("PUT /debug/log/level", func(w http.ResponseWriter, r *http.Request) {
		rawLevel, rawTTL, ok := readLogLevelInput(r)
		if !ok {
			writeLogLevelJSON(w, http.StatusBadRequest, APIError{Code: CodeInvalidRequest, Message: "invalid request body"})
			return
		}
		var next slog.Level
		if rawLevel == "" || next.UnmarshalText([]byte(rawLevel)) != nil {
			writeLogLevelJSON(w, http.StatusBadRequest, APIError{Code: CodeInvalidRequest, Message: "invalid log level"})
			return
		}
		var ttl time.Duration
		if rawTTL != "" {
			d, err := time.ParseDuration(rawTTL)
			if err != nil || d <= 0 || d > maxLogLevelTTL {
				writeLogLevelJSON(w, http.StatusBadRequest, APIError{Code: CodeInvalidRequest, Message: "invalid ttl"})
				return
			}
			ttl = d
		}
		writeLogLevelJSON(w, http.StatusOK, ctrl.set(next, ttl))
	})
	return mux, ctrl.close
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

	handler, stopDebug := NewDebugHandler(DebugOptions{
		Level:  level,
		Logger: logger,
	})
	srv := &http.Server{
		Handler:           handler,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		MaxHeaderBytes:    defaultMaxHeaderBytes,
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
			stopDebug()
			_ = srv.Close()
			if serveErr := <-errCh; serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				logger.Error("serve pprof", "err", serveErr)
			}
		})
	}, nil
}

func readLogLevelInput(r *http.Request) (level, ttl string, ok bool) {
	qLevel := strings.TrimSpace(r.URL.Query().Get("level"))
	qTTL := strings.TrimSpace(r.URL.Query().Get("ttl"))
	if qLevel != "" {
		return qLevel, qTTL, true
	}
	if r.Body == nil {
		return "", qTTL, true
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxLogLevelBodyBytes+1))
	if err != nil || len(body) > maxLogLevelBodyBytes {
		return "", "", false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return "", qTTL, true
	}
	var payload logLevelRequest
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", "", false
	}
	ttl = strings.TrimSpace(payload.TTL)
	if qTTL != "" {
		ttl = qTTL
	}
	return strings.TrimSpace(payload.Level), ttl, true
}

func writeLogLevelJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
