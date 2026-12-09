package oauth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

const (
	defaultProviderHTTPTimeout = 10 * time.Second
	// defaultProviderDialTimeout 收紧单次 TCP 建连超时，避免单条五元组 SYN 丢包黑洞耗尽整次请求预算。
	defaultProviderDialTimeout = 2500 * time.Millisecond
	// defaultProviderDialAttempts 控制 TCP 建连超时后的最大尝试次数（仅在尚未完成握手、未发送任何 HTTP 字节前重试）。
	defaultProviderDialAttempts = 3
)

type dialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

/*
defaultProviderHTTPClient 为 OIDC 与 GitHub 提供方构造共享约定的默认 HTTP 客户端：
继承 http.DefaultTransport 的代理（HTTP_PROXY/HTTPS_PROXY/NO_PROXY）、HTTP/2 与连接池配置，
并将 DialContext 替换为带单次短超时与建连阶段重试的拨号器，缓解跨境网络下偶发单连接 TCP SYN 丢包卡死。
*/
func defaultProviderHTTPClient() *http.Client {
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}
	baseDialer := &net.Dialer{
		Timeout:   defaultProviderDialTimeout,
		KeepAlive: 30 * time.Second,
	}
	tr.DialContext = newRetryDialContext(baseDialer.DialContext, defaultProviderDialAttempts, defaultProviderDialTimeout)
	return &http.Client{
		Timeout:   defaultProviderHTTPTimeout,
		Transport: tr,
	}
}

/*
newRetryDialContext 包装底层 DialContext，在单次 TCP 建连超时时换新套接字（新临时端口）重试：
  - 重试严格限定在 TCP 建连完成之前（尚未开始 TLS 握手，更未发送任何 HTTP 请求体），
    因此对携带一次性授权码的 POST /login/oauth/access_token 同样 100% 幂等安全；
  - 若父 ctx 已取消或已超时，或失败并非超时（如连接被拒、域名不存在），立即停止，不做无意义等待。
*/
func newRetryDialContext(dial dialContextFunc, maxAttempts int, attemptTimeout time.Duration) dialContextFunc {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		var lastErr error
		for attempt := range maxAttempts {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			attemptCtx := ctx
			cancel := func() {}
			if attemptTimeout > 0 {
				attemptCtx, cancel = context.WithTimeout(ctx, attemptTimeout)
			}
			conn, err := dial(attemptCtx, network, addr)
			attemptTimedOut := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
			cancel()
			if err == nil {
				return conn, nil
			}
			lastErr = err
			if ctx.Err() != nil || (!attemptTimedOut && !isTimeoutError(err)) || attempt+1 >= maxAttempts {
				return nil, err
			}
		}
		return nil, lastErr
	}
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}

/*
wrapProviderContextError 统一收口上下文取消/超时以及底层网络/客户端超时错误：
同时保留 context 哨兵（供上层一致映射为 499 / 504 / auth_error=timeout）与底层网络错误
（保留目标端点与 dial/TLS 阶段明细），避免日志只剩下裸 context.DeadlineExceeded 而丢失排障现场。
*/
func wrapProviderContextError(op string, ctx context.Context, err error) (error, bool) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(err, ctxErr) {
			return fmt.Errorf("%s: %w", op, err), true
		}
		return fmt.Errorf("%s: %w: %w", op, ctxErr, err), true
	}
	if isTimeoutError(err) {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("%s: %w", op, err), true
		}
		return fmt.Errorf("%s: %w: %w", op, context.DeadlineExceeded, err), true
	}
	return nil, false
}
