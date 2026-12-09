package httpx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	defaultReadHeaderTimeout = 5 * time.Second
	defaultIdleTimeout       = 60 * time.Second
	defaultMaxHeaderBytes    = 64 << 10
	// readWriteMargin 加在 RequestTimeout 之外：留出读请求体与把 504 写回客户端的时间。
	readWriteMargin = 5 * time.Second
)

/*
ServeConfig 控制 HTTP 服务的监听地址、超时和优雅关停行为。
OnShutdown 在收到退出信号后、等待 DrainDelay 之前调用（通常传 srv.SetDraining）。
*/
type ServeConfig struct {
	Addr            string
	RequestTimeout  time.Duration
	DrainDelay      time.Duration
	ShutdownTimeout time.Duration
	OnShutdown      func()
}

/*
ListenAndServe 监听 cfg.Addr 并运行 HTTP 服务，直到监听出错或收到 SIGINT/SIGTERM。

先 Listen 再启动服务：端口冲突在启动阶段立刻返回，不打印误导性的 listening 日志。
收到第一次信号后立即恢复默认信号处理，第二次信号会直接打断摘流等待和 Shutdown。
*/
func ListenAndServe(handler http.Handler, logger *slog.Logger, cfg ServeConfig) error {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", cfg.Addr)
	if err != nil {
		return err
	}
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(signalCtx, stop, ln, handler, logger, cfg)
}

/*
Serve 在已打开的监听器 ln 上运行 HTTP 服务，由 ctx 取消触发摘流与优雅关停。
供测试直接注入本地回环监听器和可取消的 context，不依赖进程信号。
*/
func Serve(ctx context.Context, ln net.Listener, handler http.Handler, logger *slog.Logger, cfg ServeConfig) error {
	return serve(ctx, nil, ln, handler, logger, cfg)
}

func serve(
	ctx context.Context,
	stopSignal func(),
	ln net.Listener,
	handler http.Handler,
	logger *slog.Logger,
	cfg ServeConfig,
) error {
	readWriteTimeout := cfg.RequestTimeout + readWriteMargin
	httpSrv := &http.Server{
		Handler:           handler,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ReadTimeout:       readWriteTimeout,
		WriteTimeout:      readWriteTimeout,
		IdleTimeout:       defaultIdleTimeout,
		MaxHeaderBytes:    defaultMaxHeaderBytes,
	}

	addr := cfg.Addr
	if addr == "" {
		addr = ln.Addr().String()
	}
	logger.Info("listening", "addr", addr)

	// Serve 在 Shutdown 关掉监听后返回 ErrServerClosed，这条 goroutine 随之退出。
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		logger.Info("shutting down", "cause", context.Cause(ctx))
	}

	if stopSignal != nil {
		stopSignal()
	}

	/*
		先触发 OnShutdown（把 /readyz 打成 503），等 DrainDelay，再关监听。
		监听还开着，这段时间进来的请求照常处理；/healthz 保持 200，避免编排器重启正在退出的进程。
	*/
	if cfg.OnShutdown != nil {
		cfg.OnShutdown()
	}
	logger.Info("draining", "delay", cfg.DrainDelay)
	if cfg.DrainDelay > 0 {
		time.Sleep(cfg.DrainDelay)
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer shutdownCancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		// Shutdown 超时后主动 Close 强制断开滞留连接并回收 Serve 协程，避免上层关库时仍有活跃请求运行。
		_ = httpSrv.Close()
		if serveErr := <-errCh; serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return fmt.Errorf("shutdown: %w (serve: %w)", err, serveErr)
		}
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

/*
StartOpsServer 在独立地址上同步监听并启动仅服务运维端点的 HTTP 服务器。
先 Listen 再启动 goroutine，端口冲突时立即报错；调用返回的 shutdown 函数才会停止服务，
保证调用方先执行业务侧 DrainDelay 与 Shutdown 后再关闭运维端口，使编排器在摘流窗口持续观测到 503。
*/
func StartOpsServer(addr string, handler http.Handler, logger *slog.Logger) (boundAddr string, shutdown func(context.Context) error, err error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return "", nil, fmt.Errorf("listen ops %s: %w", addr, err)
	}
	httpSrv := &http.Server{
		Handler:           handler,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       defaultIdleTimeout,
		MaxHeaderBytes:    defaultMaxHeaderBytes,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(ln)
	}()
	bound := ln.Addr().String()
	logger.Info("ops listening", "addr", bound)
	return bound, func(ctx context.Context) error {
		shutdownErr := httpSrv.Shutdown(ctx)
		if shutdownErr != nil {
			_ = httpSrv.Close()
		}
		serveErr := <-errCh
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return errors.Join(shutdownErr, serveErr)
		}
		return shutdownErr
	}, nil
}
