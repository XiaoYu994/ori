package mcpserver

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// defaultMaxRemoteRequestBodyBytes 限制单个远程 MCP HTTP POST JSON-RPC 请求体上限（1 MiB），防止恶意大包耗尽内存。
const defaultMaxRemoteRequestBodyBytes int64 = 1 << 20

// RemoteHandlerOptions 配置远程 Streamable HTTP MCP 处理器的行为与观测回调。
type RemoteHandlerOptions struct {
	Version string
	Logger  *slog.Logger
	// DisableLocalhostProtection 允许进程监听在回环地址且由反代透传公网 Host 头时正常处理请求；
	// 仅在调用方外层已实施严格 Bearer API Key 鉴权（拒绝浏览器 Cookie）的场景开启。
	DisableLocalhostProtection bool
	MaxRequestBodyBytes        int64
	OnRequestSummary           func(context.Context, mcp.StreamableHTTPRequestSummary)
}

/*
NewRemoteHandler 构造支持最新无状态 Streamable HTTP（兼容 2026-07-28 及 2025-11-25/06-18/03-26）的远程 MCP http.Handler。
底层 *mcp.Server 在初始化期仅构建一次（避免每请求反射生成 JSON Schema），并固定开启：
  - Stateless: true（零内存会话态，原生支持 2026-07-28 与多副本水平扩展）；
  - JSONResponse: true（单次请求直接返回 application/json，规避反代 SSE 缓冲问题）；
  - PropagateRequestCancellation: true（客户端断开即联动取消在途工具调用）。
*/
func NewRemoteHandler(client *Client, opts RemoteHandlerOptions) (http.Handler, error) {
	if client == nil {
		return nil, errors.New("ori client is required")
	}
	server, err := NewServer(client, ServerOptions{Version: opts.Version})
	if err != nil {
		return nil, err
	}
	maxBody := opts.MaxRequestBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxRemoteRequestBodyBytes
	}
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		Logger:                       opts.Logger,
		DisableLocalhostProtection:   opts.DisableLocalhostProtection,
		MaxRequestBodyBytes:          maxBody,
		PropagateRequestCancellation: true,
		OnRequestSummary:             opts.OnRequestSummary,
	}), nil
}
