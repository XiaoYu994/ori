/*
Command ori-mcp 是面向 AI Agent（Claude Desktop / Cursor / Antigravity 等）的独立纯 Go MCP Server。

它通过 stdio（JSON-RPC 帧走 os.Stdout）暴露 Ori 短链管理与点击分析工具，经 HTTP REST API（/api/v1/*）
调用 Ori console，复用既有 API Key 权限白名单（links:read / links:write / stats:read），
不连接数据库也不依赖任何业务内部包。

安全与协议不变量：
  - stdio 模式下绝不向 os.Stdout 写入任何日志、警告或提示，所有诊断信息严格输出至 os.Stderr；
  - 仅通过环境变量 ORI_API_KEY 接收凭据，不提供 --api-key 命令行参数以防 ps 列表泄露。
*/
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ori/internal/mcpserver"
	"ori/internal/platform/buildinfo"
)

// errUsage 表示参数或必填配置缺失，进程应以退出码 2 结束。
var errUsage = errors.New("usage")

const usageText = `用法:
  ori-mcp [--api-url URL] [--timeout DURATION]
  ori-mcp --version

环境变量:
  ORI_API_KEY   必填，Ori 组织 API Key（orik_...）；为防 ps 泄露不提供 --api-key 参数
  ORI_API_URL   可选，Ori console 基地址（默认 http://127.0.0.1:8081，可被 --api-url 覆盖）

选项:
  --api-url URL        覆盖 ORI_API_URL（默认 http://127.0.0.1:8081）
  --timeout DURATION   单个 HTTP 请求超时时间（默认 15s）
  --version            输出构建版本信息并退出
`

type cliOptions struct {
	apiURL      string
	apiKey      string
	timeout     time.Duration
	showVersion bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, serveStdio)
	stop()
	if code != 0 {
		os.Exit(code)
	}
}

func serveStdio(ctx context.Context, server *mcp.Server) error {
	return server.Run(ctx, &mcp.StdioTransport{})
}

func writeUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, usageText)
}

func run(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout, stderr io.Writer,
	serve func(context.Context, *mcp.Server) error,
) int {
	opts, showHelp, err := parseOptions(args, getenv, stderr)
	if showHelp {
		return 0
	}
	if err != nil {
		if !errors.Is(err, errUsage) {
			_, _ = fmt.Fprintf(stderr, "ori-mcp: %v\n", err)
		}
		return 2
	}

	info := buildinfo.Current()
	if opts.showVersion {
		_, err := fmt.Fprintf(stdout, "ori-mcp %s\n", info)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "ori-mcp: write version: %v\n", err)
			return 1
		}
		return 0
	}

	client, err := mcpserver.NewClient(opts.apiURL, opts.apiKey, mcpserver.ClientOptions{
		Timeout: opts.timeout,
		Version: info.Version,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ori-mcp: %v\n", err)
		return 2
	}

	server, err := mcpserver.NewServer(client, mcpserver.ServerOptions{
		Version: info.Version,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ori-mcp: %v\n", err)
		return 1
	}

	if err := serve(ctx, server); err != nil {
		// 收到 SIGINT/SIGTERM 触发 ctx 取消属于正常优雅退出。
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "ori-mcp: %v\n", err)
		return 1
	}
	return 0
}

func parseOptions(args []string, getenv func(string) string, stderr io.Writer) (cliOptions, bool, error) {
	fs := flag.NewFlagSet("ori-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { writeUsage(stderr) }

	apiURLFlag := fs.String("api-url", "", "覆盖 ORI_API_URL（默认 http://127.0.0.1:8081）")
	timeoutFlag := fs.Duration("timeout", mcpserver.DefaultTimeout, "单个 HTTP 请求超时时间")
	versionFlag := fs.Bool("version", false, "输出构建版本信息并退出")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cliOptions{}, true, nil
		}
		return cliOptions{}, false, errUsage
	}
	if fs.NArg() != 0 {
		writeUsage(stderr)
		return cliOptions{}, false, errUsage
	}
	if *versionFlag {
		return cliOptions{showVersion: true}, false, nil
	}
	if *timeoutFlag <= 0 {
		return cliOptions{}, false, errors.New("--timeout must be positive")
	}

	apiKey := strings.TrimSpace(getenv("ORI_API_KEY"))
	if apiKey == "" {
		_, _ = fmt.Fprintln(stderr, "ori-mcp: ORI_API_KEY environment variable is required (issue one via `console key issue`; --api-key flag is intentionally omitted)")
		return cliOptions{}, false, errUsage
	}

	apiURL := strings.TrimSpace(*apiURLFlag)
	if apiURL == "" {
		apiURL = strings.TrimSpace(getenv("ORI_API_URL"))
	}
	if apiURL == "" {
		apiURL = mcpserver.DefaultAPIURL
	}

	return cliOptions{
		apiURL:  apiURL,
		apiKey:  apiKey,
		timeout: *timeoutFlag,
	}, false, nil
}
