package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ori/internal/platform/buildinfo"
)

const (
	// ServerName 是 MCP Implementation.Name 标识。
	ServerName = "ori-mcp"
	// Overview30dResourceURI 是近 30 天组织宏观统计的只读 MCP Resource URI。
	Overview30dResourceURI = "ori://overview/30d"

	overviewResourceDays = 30
)

// ServerOptions 配置 Ori MCP Server 的元信息。
type ServerOptions struct {
	Version string
}

/*
NewServer 基于已配置的 Ori REST 客户端构造 MCP Server，
注册 6 个短链与分析工具以及 1 个近 30 天组织概览只读资源。
*/
func NewServer(client *Client, opts ServerOptions) (*mcp.Server, error) {
	if client == nil {
		return nil, errors.New("ori client is required")
	}

	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = buildinfo.Current().Version
	}
	if version == "" {
		version = "dev"
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name:    ServerName,
		Version: version,
	}, nil)

	notDestructive := false

	mcp.AddTool(server, &mcp.Tool{
		Name:        "create_link",
		Title:       "Create Short Link",
		Description: "创建一条新短链（POST /api/v1/links）。支持自定义 slug、自定义域名、标题、过期时间、标签与幂等键；需要 API Key 具备 links:write 权限。（Create a new short link via POST /api/v1/links.）",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Create Short Link",
			ReadOnlyHint:    false,
			DestructiveHint: &notDestructive,
			IdempotentHint:  false,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CreateLinkInput) (*mcp.CallToolResult, any, error) {
		created, err := client.CreateLink(ctx, in)
		if err != nil {
			return toolErrorResult(err)
		}
		return jsonToolResult(created)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_links",
		Title:       "List Short Links",
		Description: "分页查询或搜索当前组织的短链列表（GET /api/v1/links）。支持按状态、关键字、标签、域名、回收站与点击指标筛选排序；需要 API Key 具备 links:read 权限。（List or search organization short links via GET /api/v1/links.）",
		Annotations: &mcp.ToolAnnotations{
			Title:          "List Short Links",
			ReadOnlyHint:   true,
			IdempotentHint: true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListLinksInput) (*mcp.CallToolResult, any, error) {
		list, err := client.ListLinks(ctx, in)
		if err != nil {
			return toolErrorResult(err)
		}
		return jsonToolResult(list)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_link",
		Title:       "Get Short Link Details",
		Description: "按短码查询单条短链的完整元数据、版本号与点击摘要（GET /api/v1/links/{code}）；需要 API Key 具备 links:read 权限。（Get full details for a short link via GET /api/v1/links/{code}.）",
		Annotations: &mcp.ToolAnnotations{
			Title:          "Get Short Link Details",
			ReadOnlyHint:   true,
			IdempotentHint: true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetLinkInput) (*mcp.CallToolResult, any, error) {
		got, err := client.GetLink(ctx, in)
		if err != nil {
			return toolErrorResult(err)
		}
		return jsonToolResult(got)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "update_link",
		Title:       "Update Short Link",
		Description: "局部更新短链的目标 URL、标题、过期时间（支持 clear_expires_at 清除）、启停状态或标签，支持乐观锁 expected_version（PATCH /api/v1/links/{code}）；需要 API Key 具备 links:write 权限。（Partially update a short link via PATCH /api/v1/links/{code}.）",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Update Short Link",
			ReadOnlyHint:    false,
			DestructiveHint: &notDestructive,
			IdempotentHint:  true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in UpdateLinkInput) (*mcp.CallToolResult, any, error) {
		updated, err := client.UpdateLink(ctx, in)
		if err != nil {
			return toolErrorResult(err)
		}
		// 仅含 links:write 的 API Key 更新成功时服务端返回 204 No Content，构造清晰回执供 Agent 确认。
		if updated == nil {
			return jsonToolResult(map[string]any{
				"updated": true,
				"code":    strings.TrimSpace(in.Code),
				"note":    "link updated (204 No Content; API key lacks links:read scope to return link details)",
			})
		}
		return jsonToolResult(updated)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_link_stats",
		Title:       "Get Link Click Analytics",
		Description: "查询单条短链的点击趋势（按天或按小时）、Bot 计数、独立访客及来源/国家/设备/系统/浏览器/触发方式分布（GET /api/v1/links/{code}/stats）；需要 API Key 具备 stats:read 权限。（Get click analytics and dimension breakdowns for a short link via GET /api/v1/links/{code}/stats.）",
		Annotations: &mcp.ToolAnnotations{
			Title:          "Get Link Click Analytics",
			ReadOnlyHint:   true,
			IdempotentHint: true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetLinkStatsInput) (*mcp.CallToolResult, any, error) {
		stats, err := client.GetLinkStats(ctx, in)
		if err != nil {
			return toolErrorResult(err)
		}
		return jsonToolResult(stats)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_org_overview",
		Title:       "Get Organization Analytics Overview",
		Description: "查询组织级宏观数据分析概览（近 7/30/90 天点击环比、7 日移动平均、多维分布、Top 短链与标签表现，GET /api/v1/analytics/overview）；需要 API Key 具备 stats:read 权限。（Get organization-level macro analytics overview via GET /api/v1/analytics/overview.）",
		Annotations: &mcp.ToolAnnotations{
			Title:          "Get Organization Analytics Overview",
			ReadOnlyHint:   true,
			IdempotentHint: true,
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetOrgOverviewInput) (*mcp.CallToolResult, any, error) {
		overview, err := client.GetOrgOverview(ctx, in)
		if err != nil {
			return toolErrorResult(err)
		}
		return jsonToolResult(overview)
	})

	server.AddResource(&mcp.Resource{
		URI:         Overview30dResourceURI,
		Name:        "ori_overview_30d",
		Title:       "Organization 30-Day Analytics Overview",
		Description: "近 30 天组织宏观点击趋势、环比变化、多维分布、热门短链与标签汇总 JSON（Last 30 days organization macro analytics overview JSON）",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		days := overviewResourceDays
		overview, err := client.GetOrgOverview(ctx, GetOrgOverviewInput{Days: &days})
		if err != nil {
			return nil, err
		}
		data, err := json.MarshalIndent(overview, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("encode overview resource: %w", err)
		}
		uri := Overview30dResourceURI
		if req != nil && req.Params != nil && req.Params.URI != "" {
			uri = req.Params.URI
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{
					URI:      uri,
					MIMEType: "application/json",
					Text:     string(data),
				},
			},
		}, nil
	})

	return server, nil
}

func jsonToolResult(v any) (*mcp.CallToolResult, any, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolErrorResult(fmt.Errorf("encode tool output: %w", err))
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(data)},
		},
	}, nil, nil
}

/*
toolErrorResult 将业务与网络错误包装为 IsError=true 的工具结果返还给 LLM，
避免以 JSON-RPC 协议级错误中断会话，同时保留 Ori 稳定错误码便于 Agent 自主纠错。
*/
func toolErrorResult(err error) (*mcp.CallToolResult, any, error) {
	var text string
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if data, marshalErr := json.MarshalIndent(apiErr, "", "  "); marshalErr == nil {
			text = string(data)
		} else {
			text = apiErr.Error()
		}
	} else {
		text = err.Error()
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			&mcp.TextContent{Text: text},
		},
	}, nil, nil
}
