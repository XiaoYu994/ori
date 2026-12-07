/*
Package mcpapi 将 internal/mcpserver 以 console.Module 形式挂载到控制面 POST /api/v1/mcp，
提供无状态远程 Streamable HTTP MCP 接入点（兼容 2026-07-28 与 2025-11-25/06-18/03-26）。

安全与隔离边界：
  - 入口强制走 console.RouteRegistrar.APIKeyOnly（仅接受 Authorization: Bearer orik_...，拒绝浏览器 Cookie）；
  - 工具调用经 console.RouteRegistrar.InternalAPITransport 在进程内直发至现有 /api/v1/* 路由，
    零业务校验分叉，完整复用既有 API Key 权限白名单（links:read / links:write / stats:read）、幂等与审计链路。
*/
package mcpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ori/internal/console"
	"ori/internal/mcpserver"
	"ori/internal/platform/buildinfo"
	"ori/internal/platform/logx"
)

// Options 配置远程 MCP 控制面模块。
type Options struct {
	Version string
}

type module struct {
	version string
}

// NewConsoleModule 构造远程 Streamable HTTP MCP 控制面模块（POST /api/v1/mcp）。
func NewConsoleModule(opts Options) console.Module {
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = buildinfo.Current().Version
	}
	return &module{version: version}
}

func (m *module) Name() string { return console.ModuleMCP }

func (m *module) RegisterRoutes(r console.RouteRegistrar) {
	if r.APIKeyOnly == nil || r.InternalAPITransport == nil {
		return
	}
	client, err := mcpserver.NewTransportClient(r.InternalAPITransport, mcpserver.ClientOptions{
		Version: m.version,
	})
	if err != nil {
		panic("mcpapi: init internal client: " + err.Error())
	}
	handler, err := mcpserver.NewRemoteHandler(client, mcpserver.RemoteHandlerOptions{
		Version: m.version,
		Logger:  r.Logger,
		// 远程 MCP 入口已由外层 APIKeyOnly 严格拒绝浏览器 Cookie，且 console 常部署于回环端口由反代透传公网 Host，
		// 关闭 SDK 默认回环 Host 限制以避免合法反代流量被误拒 403。
		DisableLocalhostProtection: true,
		OnRequestSummary: func(ctx context.Context, summary mcp.StreamableHTTPRequestSummary) {
			logx.AddAttrs(ctx, slog.String("mcp_method", normalizeMCPMethodForLog(summary.Method)))
		},
	})
	if err != nil {
		panic("mcpapi: init remote handler: " + err.Error())
	}

	r.Mux.Handle("POST "+console.APIV1Prefix+"/mcp", r.APIKeyOnly(func(w http.ResponseWriter, req *http.Request) {
		logx.SetAction(req.Context(), "mcp.rpc")
		handler.ServeHTTP(w, req)
	}))
}

// normalizeMCPMethodForLog 将外部 JSON-RPC method 收敛为低基数白名单值，避免恶意方法名污染结构化日志。
func normalizeMCPMethodForLog(method string) string {
	switch method {
	case "initialize",
		"notifications/initialized",
		"server/discover",
		"ping",
		"tools/list",
		"tools/call",
		"resources/list",
		"resources/read",
		"resources/templates/list",
		"prompts/list",
		"prompts/get":
		return method
	case "":
		return "empty"
	default:
		return "other"
	}
}
