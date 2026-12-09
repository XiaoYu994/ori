/*
Package mcpserver 提供独立的 Ori MCP（Model Context Protocol）服务实现与强类型 HTTP 客户端。

本包严格通过 Ori 控制面公开的 REST API（/api/v1/*）与后端通信，仅依赖标准库、
ori/internal/platform/buildinfo 与官方 Go MCP SDK，绝不引入数据库、缓存或业务领域内部包，
确保 MCP Server 复用现有 API Key 权限白名单（links:read / links:write / stats:read）且零越权风险。
*/
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ori/internal/platform/buildinfo"
)

const (
	// DefaultAPIURL 是本地 Ori console HTTP 服务的默认基地址。
	DefaultAPIURL = "http://127.0.0.1:8081"
	// DefaultTimeout 是单个 REST API 请求的默认超时时间。
	DefaultTimeout = 15 * time.Second

	// maxResponseBodyBytes 限制单次 HTTP 响应读取上限，防止异常上游响应耗尽内存。
	maxResponseBodyBytes = 4 << 20
	// maxErrorSnippetBytes 限制非 JSON 错误响应体摘录长度，避免向 LLM 暴露大段 HTML。
	maxErrorSnippetBytes = 512
	// maxCodeParamBytes 与短链 slug 长度上限对齐，防止超长路径段拼入控制面 URL。
	maxCodeParamBytes = 64

	redactedSecret = "[REDACTED]"
)

// ClientOptions 配置 Ori REST 客户端的可选参数。
type ClientOptions struct {
	// HTTPClient 允许注入自定义客户端（如测试用 Transport）；留空时按 Timeout 创建默认客户端。
	HTTPClient *http.Client
	// Timeout 控制默认 HTTPClient 的单请求超时；<= 0 时使用 DefaultTimeout。
	Timeout time.Duration
	// Version 用于拼接 User-Agent（ori-mcp/<version>）；留空时取构建版本。
	Version string
}

// Client 是面向 Ori /api/v1/* 控制面接口的轻薄强类型 HTTP 客户端。
type Client struct {
	baseURL    string
	apiKey     string
	userAgent  string
	httpClient *http.Client
}

/*
NewClient 校验基地址与 API Key 并构造 Ori REST 客户端。
API Key 仅保存于未导出字段，所有错误消息与日志均做脱敏处理。
*/
func NewClient(baseURL, apiKey string, opts ClientOptions) (*Client, error) {
	trimmedURL := strings.TrimSpace(baseURL)
	if trimmedURL == "" {
		trimmedURL = DefaultAPIURL
	}
	parsed, err := url.Parse(trimmedURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("api url must be a valid http or https URL with host")
	}
	if parsed.User != nil {
		return nil, errors.New("api url must not contain embedded userinfo credentials")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("api url must not contain query parameters or fragment")
	}
	normalizedBase := strings.TrimRight(parsed.String(), "/")

	trimmedKey := strings.TrimSpace(apiKey)
	if trimmedKey == "" {
		return nil, errors.New("ORI_API_KEY is required")
	}
	if strings.ContainsAny(trimmedKey, "\r\n") {
		return nil, errors.New("ORI_API_KEY must not contain newline characters")
	}

	var httpClient *http.Client
	if opts.HTTPClient != nil {
		cp := *opts.HTTPClient
		if cp.CheckRedirect == nil {
			cp.CheckRedirect = noFollowRedirects
		}
		httpClient = &cp
	} else {
		if opts.Timeout < 0 {
			return nil, errors.New("timeout must be positive")
		}
		timeout := opts.Timeout
		if timeout == 0 {
			timeout = DefaultTimeout
		}
		httpClient = &http.Client{
			Timeout:       timeout,
			CheckRedirect: noFollowRedirects,
		}
	}

	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = buildinfo.Current().Version
	}
	if version == "" {
		version = "dev"
	}

	return &Client{
		baseURL:    normalizedBase,
		apiKey:     trimmedKey,
		userAgent:  "ori-mcp/" + version,
		httpClient: httpClient,
	}, nil
}

/*
NewTransportClient 构造复用自定义 http.RoundTripper 的进程内 Ori REST 客户端（不携带静态 API Key）。
适用于 console 进程内挂载远程 MCP 端点，由外层中间件统一完成 API Key 鉴权并通过进程内 RoundTripper 转发至内部路由。
*/
func NewTransportClient(transport http.RoundTripper, opts ClientOptions) (*Client, error) {
	if transport == nil {
		return nil, errors.New("http transport is required")
	}
	if opts.Timeout < 0 {
		return nil, errors.New("timeout must be positive")
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = buildinfo.Current().Version
	}
	if version == "" {
		version = "dev"
	}
	return &Client{
		baseURL:   "http://ori.internal",
		userAgent: "ori-mcp/" + version,
		httpClient: &http.Client{
			Transport:     transport,
			Timeout:       timeout,
			CheckRedirect: noFollowRedirects,
		},
	}, nil
}

// APIError 表示 Ori REST API 返回的非 2xx 结构化业务错误（对齐 api/openapi.yaml 的 ErrorResponse）。
type APIError struct {
	StatusCode int            `json:"status_code"`
	Code       string         `json:"code"`
	Message    string         `json:"message"`
	Details    map[string]any `json:"details,omitempty"`
}

// Error 返回包含 HTTP 状态码、稳定语义码与可读提示的错误摘要（不包含任何凭据）。
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ori api error (status %d, code %s): %s", e.StatusCode, e.Code, e.Message)
	if len(e.Details) > 0 {
		if raw, err := json.Marshal(e.Details); err == nil {
			b.WriteString(" details=")
			b.Write(raw)
		}
	}
	return b.String()
}

type apiErrorBody struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// LinkCreator 表示短链创建者摘要（对齐 LinkCreatorResponse）。
type LinkCreator struct {
	ID    int64  `json:"id"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

// LinkTag 表示短链关联的标签摘要（对齐 LinkTagResponse）。
type LinkTag struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

/*
Link 表示控制面返回的短链资源（对齐 LinkResponse）。
统计字段使用指针以忠实保留后端关闭 analytics 特性时的省略语义，避免伪造 0。
*/
type Link struct {
	Code           string       `json:"code"`
	DomainID       *int64       `json:"domain_id,omitempty"`
	DomainHost     string       `json:"domain_host,omitempty"`
	ShortPath      string       `json:"short_path"`
	URL            string       `json:"url"`
	Title          string       `json:"title,omitempty"`
	Version        int          `json:"version"`
	Status         string       `json:"status"`
	ExpiresAt      *string      `json:"expires_at,omitempty"`
	DisabledAt     *string      `json:"disabled_at,omitempty"`
	DeletedAt      *string      `json:"deleted_at,omitempty"`
	BannedAt       *string      `json:"banned_at,omitempty"`
	BanReason      string       `json:"ban_reason,omitempty"`
	CreatedAt      string       `json:"created_at"`
	CreatedBy      *LinkCreator `json:"created_by,omitempty"`
	Tags           []LinkTag    `json:"tags,omitempty"`
	Clicks         *int64       `json:"clicks,omitempty"`
	ClicksToday    *int64       `json:"clicks_today,omitempty"`
	UniqueVisitors *int64       `json:"unique_visitors,omitempty"`
	LastClickedAt  *string      `json:"last_clicked_at,omitempty"`
}

// ListLinksResponse 表示游标分页短链列表响应（对齐 ListLinksResponse）。
type ListLinksResponse struct {
	Items      []Link `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// StatsDay 表示按天聚合的点击统计桶（对齐 StatsDayResponse）。
type StatsDay struct {
	Day       string `json:"day"`
	Clicks    int64  `json:"clicks"`
	BotClicks int64  `json:"bot_clicks"`
}

// StatsHour 表示按小时聚合的点击统计桶（对齐 StatsHourResponse）。
type StatsHour struct {
	Hour      string `json:"hour"`
	Clicks    int64  `json:"clicks"`
	BotClicks int64  `json:"bot_clicks"`
}

// StatsVisitors 表示按天聚合的独立访客数（对齐 StatsVisitorsResponse）。
type StatsVisitors struct {
	Day      string `json:"day"`
	Visitors int64  `json:"visitors"`
}

// StatsReferrer 表示来源维度计数（对齐 StatsReferrerResponse）。
type StatsReferrer struct {
	Referrer string `json:"referrer"`
	Clicks   int64  `json:"clicks"`
}

// StatsCountry 表示国家/地区维度计数（对齐 StatsCountryResponse）。
type StatsCountry struct {
	Country string `json:"country"`
	Clicks  int64  `json:"clicks"`
}

// StatsDevice 表示设备类型维度计数（对齐 StatsDeviceResponse）。
type StatsDevice struct {
	Device string `json:"device"`
	Clicks int64  `json:"clicks"`
}

// StatsOS 表示操作系统维度计数（对齐 StatsOSResponse）。
type StatsOS struct {
	OS     string `json:"os"`
	Clicks int64  `json:"clicks"`
}

// StatsBrowser 表示浏览器维度计数（对齐 StatsBrowserResponse）。
type StatsBrowser struct {
	Browser string `json:"browser"`
	Clicks  int64  `json:"clicks"`
}

// StatsTrigger 表示触发方式维度计数（对齐 StatsTriggerResponse）。
type StatsTrigger struct {
	Trigger string `json:"trigger"`
	Clicks  int64  `json:"clicks"`
}

// LinkStatsResponse 表示单条短链点击分析响应（对齐 LinkStatsResponse）。
type LinkStatsResponse struct {
	Code           string          `json:"code"`
	Granularity    string          `json:"granularity"`
	TotalClicks    int64           `json:"total_clicks"`
	LastClickedAt  *string         `json:"last_clicked_at,omitempty"`
	RangeClicks    int64           `json:"range_clicks"`
	RangeBotClicks int64           `json:"range_bot_clicks"`
	From           string          `json:"from"`
	To             string          `json:"to"`
	Clicks         []StatsDay      `json:"clicks,omitempty"`
	HourlyClicks   []StatsHour     `json:"hourly_clicks,omitempty"`
	Referrers      []StatsReferrer `json:"referrers"`
	Countries      []StatsCountry  `json:"countries"`
	Devices        []StatsDevice   `json:"devices"`
	OS             []StatsOS       `json:"os"`
	Browsers       []StatsBrowser  `json:"browsers"`
	Triggers       []StatsTrigger  `json:"triggers"`
	DailyVisitors  []StatsVisitors `json:"daily_visitors"`
	UniqueVisitors int64           `json:"unique_visitors"`
}

// OrgOverviewSummary 表示组织宏观概览汇总指标（对齐 OrgOverviewSummary）。
type OrgOverviewSummary struct {
	Clicks                  int64    `json:"clicks"`
	BotClicks               int64    `json:"bot_clicks"`
	PreviousClicks          int64    `json:"previous_clicks"`
	PreviousBotClicks       int64    `json:"previous_bot_clicks"`
	ClicksChangePct         *float64 `json:"clicks_change_pct,omitempty"`
	HumanClicksChangePct    *float64 `json:"human_clicks_change_pct,omitempty"`
	UniqueVisitors          int64    `json:"unique_visitors"`
	PreviousUniqueVisitors  int64    `json:"previous_unique_visitors"`
	UniqueVisitorsChangePct *float64 `json:"unique_visitors_change_pct,omitempty"`
	TotalLinks              int64    `json:"total_links"`
	ActiveLinks             int64    `json:"active_links"`
	DisabledLinks           int64    `json:"disabled_links"`
	ExpiredLinks            int64    `json:"expired_links"`
	BannedLinks             int64    `json:"banned_links"`
	LinkUsage               int64    `json:"link_usage"`
	LinkQuota               int64    `json:"link_quota"`
}

// OrgOverviewDay 表示组织概览每日趋势点（对齐 OrgOverviewDay）。
type OrgOverviewDay struct {
	Day               string  `json:"day"`
	Clicks            int64   `json:"clicks"`
	BotClicks         int64   `json:"bot_clicks"`
	Visitors          int64   `json:"visitors"`
	PreviousDay       string  `json:"previous_day"`
	PreviousClicks    int64   `json:"previous_clicks"`
	PreviousBotClicks int64   `json:"previous_bot_clicks"`
	PreviousVisitors  int64   `json:"previous_visitors"`
	MA7Clicks         float64 `json:"ma7_clicks"`
	MA7HumanClicks    float64 `json:"ma7_human_clicks"`
}

// OrgOverviewDimensionItem 表示组织概览单维度项（对齐 OrgOverviewDimensionItem）。
type OrgOverviewDimensionItem struct {
	Value          string `json:"value"`
	Clicks         int64  `json:"clicks"`
	PreviousClicks int64  `json:"previous_clicks"`
}

// OrgOverviewDimensions 表示组织概览多维分布（对齐 OrgOverviewDimensions）。
type OrgOverviewDimensions struct {
	ReferrersTotal int64                      `json:"referrers_total"`
	CountriesTotal int64                      `json:"countries_total"`
	BrowsersTotal  int64                      `json:"browsers_total"`
	DevicesTotal   int64                      `json:"devices_total"`
	OSTotal        int64                      `json:"os_total"`
	TriggersTotal  int64                      `json:"triggers_total"`
	Referrers      []OrgOverviewDimensionItem `json:"referrers"`
	Countries      []OrgOverviewDimensionItem `json:"countries"`
	Devices        []OrgOverviewDimensionItem `json:"devices"`
	OS             []OrgOverviewDimensionItem `json:"os"`
	Browsers       []OrgOverviewDimensionItem `json:"browsers"`
	Triggers       []OrgOverviewDimensionItem `json:"triggers"`
}

// OrgOverviewTopLink 表示组织概览热门短链项（对齐 OrgOverviewTopLink）。
type OrgOverviewTopLink struct {
	Rank              int       `json:"rank"`
	Code              string    `json:"code"`
	DomainID          *int64    `json:"domain_id,omitempty"`
	DomainHost        string    `json:"domain_host,omitempty"`
	URL               string    `json:"url"`
	Title             string    `json:"title,omitempty"`
	Status            string    `json:"status"`
	BanReason         string    `json:"ban_reason,omitempty"`
	Clicks            int64     `json:"clicks"`
	BotClicks         int64     `json:"bot_clicks"`
	PreviousClicks    int64     `json:"previous_clicks"`
	PreviousBotClicks int64     `json:"previous_bot_clicks"`
	ClicksChangePct   *float64  `json:"clicks_change_pct,omitempty"`
	TotalClicks       int64     `json:"total_clicks"`
	LastClickedAt     *string   `json:"last_clicked_at,omitempty"`
	Tags              []LinkTag `json:"tags"`
}

// OrgOverviewTagItem 表示组织概览按标签汇总项（对齐 OrgOverviewTagItem）。
type OrgOverviewTagItem struct {
	Rank              int      `json:"rank"`
	ID                int64    `json:"id"`
	Name              string   `json:"name"`
	Color             string   `json:"color"`
	LinkCount         int64    `json:"link_count"`
	ActiveLinkCount   int64    `json:"active_link_count"`
	Clicks            int64    `json:"clicks"`
	BotClicks         int64    `json:"bot_clicks"`
	PreviousClicks    int64    `json:"previous_clicks"`
	PreviousBotClicks int64    `json:"previous_bot_clicks"`
	ClicksChangePct   *float64 `json:"clicks_change_pct,omitempty"`
}

// OrgOverviewUntaggedSummary 表示无标签短链汇总（对齐 OrgOverviewUntaggedSummary）。
type OrgOverviewUntaggedSummary struct {
	LinkCount         int64    `json:"link_count"`
	ActiveLinkCount   int64    `json:"active_link_count"`
	Clicks            int64    `json:"clicks"`
	BotClicks         int64    `json:"bot_clicks"`
	PreviousClicks    int64    `json:"previous_clicks"`
	PreviousBotClicks int64    `json:"previous_bot_clicks"`
	ClicksChangePct   *float64 `json:"clicks_change_pct,omitempty"`
}

// OrgOverviewResponse 表示组织宏观分析概览响应（对齐 OrgOverviewResponse）。
type OrgOverviewResponse struct {
	Days         int                        `json:"days"`
	From         string                     `json:"from"`
	To           string                     `json:"to"`
	PreviousFrom string                     `json:"previous_from"`
	PreviousTo   string                     `json:"previous_to"`
	Summary      OrgOverviewSummary         `json:"summary"`
	Daily        []OrgOverviewDay           `json:"daily"`
	Dimensions   OrgOverviewDimensions      `json:"dimensions"`
	TopLinks     []OrgOverviewTopLink       `json:"top_links"`
	Tags         []OrgOverviewTagItem       `json:"tags"`
	Untagged     OrgOverviewUntaggedSummary `json:"untagged"`
}

// CreateLinkInput 定义创建短链工具与客户端入参（对齐 POST /api/v1/links）。
type CreateLinkInput struct {
	URL            string  `json:"url" jsonschema:"目标长链接，必须为合法的 http/https URL，最长 2048 字符（Target destination http/https URL, max 2048 chars）"`
	Code           string  `json:"code,omitempty" jsonschema:"可选自定义短码 slug（3..64 位）；省略时由服务端自动生成 8 位 Base62 短码（Optional custom slug, 3..64 chars; auto-generated if omitted）"`
	DomainID       *int64  `json:"domain_id,omitempty" jsonschema:"可选自定义品牌域名 ID（正整数）；省略时使用平台默认域名（Optional verified custom domain ID >= 1; omit for default domain）"`
	Title          string  `json:"title,omitempty" jsonschema:"可选短链标题或备注（Optional human-readable link title）"`
	ExpiresAt      *string `json:"expires_at,omitempty" jsonschema:"可选过期时间，RFC3339 格式的未来时间，如 2026-12-31T23:59:59Z；省略表示永不过期（Optional future expiration timestamp in RFC3339）"`
	TagIDs         []int64 `json:"tag_ids,omitempty" jsonschema:"可选关联的标签 ID 列表，最多 10 个（Optional tag IDs to attach, max 10）"`
	IdempotencyKey string  `json:"idempotency_key,omitempty" jsonschema:"可选幂等键（1..128 字节可见 ASCII），通过 Idempotency-Key 请求头发送，24 小时内相同键与载荷安全重放不重复扣配额（Optional Idempotency-Key HTTP header, 1..128 visible ASCII bytes）"`
}

type createLinkBody struct {
	URL       string  `json:"url"`
	Code      string  `json:"code,omitempty"`
	DomainID  *int64  `json:"domain_id,omitempty"`
	Title     string  `json:"title,omitempty"`
	ExpiresAt *string `json:"expires_at,omitempty"`
	TagIDs    []int64 `json:"tag_ids,omitempty"`
}

// ListLinksInput 定义短链列表查询入参（对齐 GET /api/v1/links）。
type ListLinksInput struct {
	Limit    *int   `json:"limit,omitempty" jsonschema:"单页返回条数，范围 1..100，默认由服务端决定（Page size, 1..100）"`
	Trashed  *bool  `json:"trashed,omitempty" jsonschema:"是否仅列出 30 天回收站中的已删除短链；为 true 时不支持 status 与按点击排序（List trashed links when true; incompatible with status and click sorts）"`
	Sort     string `json:"sort,omitempty" jsonschema:"排序方式，可选 id、clicks、clicks_today、unique_visitors，默认 id（Sort order: id, clicks, clicks_today, or unique_visitors）"`
	Status   string `json:"status,omitempty" jsonschema:"按短链状态筛选，可选 active、expired、disabled、banned（Filter by link status: active, expired, disabled, or banned）"`
	Q        string `json:"q,omitempty" jsonschema:"按短码、目标 URL 或标题模糊搜索（Search keyword across code, URL, and title）"`
	TagID    string `json:"tag_id,omitempty" jsonschema:"按标签 ID 筛选，支持单个或英文逗号分隔的多个正整数，如 1 或 1,2（Filter by tag IDs, single or comma-separated positive integers such as 1,2）"`
	TagMode  string `json:"tag_mode,omitempty" jsonschema:"多标签组合模式，可选 all（全部匹配）或 any（任一匹配）（Multi-tag match mode: all or any）"`
	DomainID *int64 `json:"domain_id,omitempty" jsonschema:"按域名作用域筛选：0 表示平台默认域名，正整数表示指定自定义域名 ID，省略表示全部域名（Filter by domain scope: 0 for default domain, >0 for custom domain ID）"`
	Cursor   string `json:"cursor,omitempty" jsonschema:"分页游标，原样透传上一页返回的 next_cursor（Opaque pagination cursor from previous next_cursor）"`
}

// GetLinkInput 定义单条短链详情查询入参（对齐 GET /api/v1/links/{code}）。
type GetLinkInput struct {
	Code     string `json:"code" jsonschema:"短链短码，例如 AbC123xy 或自定义 slug（Short link code）"`
	DomainID *int64 `json:"domain_id,omitempty" jsonschema:"可选域名作用域：0 表示平台默认域名，正整数表示自定义域名 ID；当短码在多域名下重名返回 LINK_CODE_AMBIGUOUS 时需指定（Optional domain scope: 0 for default domain, >0 for custom domain ID）"`
}

// UpdateLinkInput 定义局部更新短链入参（对齐 PATCH /api/v1/links/{code}）。
type UpdateLinkInput struct {
	Code            string   `json:"code" jsonschema:"要更新的短链短码（Short link code to update）"`
	DomainID        *int64   `json:"domain_id,omitempty" jsonschema:"可选域名作用域查询参数：0 表示平台默认域名，正整数表示自定义域名 ID（Optional domain_id query parameter: 0 for default domain, >0 for custom domain ID）"`
	URL             *string  `json:"url,omitempty" jsonschema:"可选新的目标长链接，必须为 http/https URL（Optional new target http/https URL）"`
	Title           *string  `json:"title,omitempty" jsonschema:"可选新的标题；传空字符串可清空标题（Optional new title; pass empty string to clear）"`
	ExpiresAt       *string  `json:"expires_at,omitempty" jsonschema:"可选新的过期时间，RFC3339 格式的未来时间；与 clear_expires_at 互斥（Optional new expiration timestamp in RFC3339; mutually exclusive with clear_expires_at）"`
	ClearExpiresAt  bool     `json:"clear_expires_at,omitempty" jsonschema:"设为 true 时向服务端发送 expires_at: null 以清除过期时间（永不过期）；与 expires_at 互斥（Set true to clear expires_at via JSON null; mutually exclusive with expires_at）"`
	Disabled        *bool    `json:"disabled,omitempty" jsonschema:"可选启停状态：true 停用短链，false 重新启用（Optional disabled flag: true disables, false re-enables）"`
	TagIDs          *[]int64 `json:"tag_ids,omitempty" jsonschema:"可选覆盖短链的全部标签 ID（最多 10 个）；传空数组 [] 清空全部标签（Optional replacement tag IDs, max 10; pass [] to clear tags）"`
	ExpectedVersion *int     `json:"expected_version,omitempty" jsonschema:"可选乐观锁期望版本号（正整数），不匹配时返回 409 LINK_VERSION_CONFLICT（Optional optimistic-lock expected_version >= 1）"`
}

// GetLinkStatsInput 定义单链点击统计查询入参（对齐 GET /api/v1/links/{code}/stats）。
type GetLinkStatsInput struct {
	Code        string `json:"code" jsonschema:"短链短码（Short link code）"`
	DomainID    *int64 `json:"domain_id,omitempty" jsonschema:"可选域名作用域：0 表示平台默认域名，正整数表示自定义域名 ID（Optional domain scope: 0 for default domain, >0 for custom domain ID）"`
	Granularity string `json:"granularity,omitempty" jsonschema:"聚合粒度，可选 day（默认，最多 90 天）或 hour（最多 168 小时）（Aggregation granularity: day or hour）"`
	From        string `json:"from,omitempty" jsonschema:"可选统计起始时间，RFC3339 格式（按 UTC 天或整点对齐，须 <= to）（Optional inclusive start timestamp in RFC3339）"`
	To          string `json:"to,omitempty" jsonschema:"可选统计结束时间，RFC3339 格式（按 UTC 天或整点对齐）（Optional inclusive end timestamp in RFC3339）"`
}

// GetOrgOverviewInput 定义组织宏观分析概览查询入参（对齐 GET /api/v1/analytics/overview）。
type GetOrgOverviewInput struct {
	Days *int `json:"days,omitempty" jsonschema:"统计窗口天数，仅支持 7、30 或 90，默认 7（Overview window in days: 7, 30, or 90; defaults to 7）"`
}

// CreateLink 调用 POST /api/v1/links 创建短链；传入 IdempotencyKey 时附带 Idempotency-Key 请求头。
func (c *Client) CreateLink(ctx context.Context, in CreateLinkInput) (*Link, error) {
	if strings.TrimSpace(in.URL) == "" {
		return nil, errors.New("url is required")
	}

	// CreateLinkRequest 启用严格解码（DisallowUnknownFields），仅序列化 OpenAPI 定义的请求体字段。
	payload := createLinkBody{
		URL:       in.URL,
		Code:      in.Code,
		DomainID:  in.DomainID,
		Title:     in.Title,
		ExpiresAt: in.ExpiresAt,
		TagIDs:    in.TagIDs,
	}

	var headers http.Header
	if key := strings.TrimSpace(in.IdempotencyKey); key != "" {
		if strings.ContainsAny(key, "\r\n") {
			return nil, errors.New("idempotency_key must not contain newline characters")
		}
		headers = http.Header{"Idempotency-Key": []string{key}}
	}

	var out Link
	if _, err := c.doJSON(ctx, http.MethodPost, "/api/v1/links", nil, headers, payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListLinks 调用 GET /api/v1/links 查询组织短链列表。
func (c *Client) ListLinks(ctx context.Context, in ListLinksInput) (*ListLinksResponse, error) {
	q := url.Values{}
	if in.Limit != nil {
		q.Set("limit", strconv.Itoa(*in.Limit))
	}
	if in.Trashed != nil {
		q.Set("trashed", strconv.FormatBool(*in.Trashed))
	}
	if in.Sort != "" {
		q.Set("sort", in.Sort)
	}
	if in.Status != "" {
		q.Set("status", in.Status)
	}
	if in.Q != "" {
		q.Set("q", in.Q)
	}
	if in.TagID != "" {
		q.Set("tag_id", in.TagID)
	}
	if in.TagMode != "" {
		q.Set("tag_mode", in.TagMode)
	}
	if in.DomainID != nil {
		q.Set("domain_id", strconv.FormatInt(*in.DomainID, 10))
	}
	if in.Cursor != "" {
		q.Set("cursor", in.Cursor)
	}

	var out ListLinksResponse
	if _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/links", q, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetLink 调用 GET /api/v1/links/{code} 获取单条短链详情。
func (c *Client) GetLink(ctx context.Context, in GetLinkInput) (*Link, error) {
	code, err := sanitizeCodeParam(in.Code)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if in.DomainID != nil {
		q.Set("domain_id", strconv.FormatInt(*in.DomainID, 10))
	}

	var out Link
	path := "/api/v1/links/" + url.PathEscape(code)
	if _, err := c.doJSON(ctx, http.MethodGet, path, q, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

/*
UpdateLink 调用 PATCH /api/v1/links/{code} 局部更新短链。
仅序列化显式传入的字段；ClearExpiresAt=true 时显式写入 "expires_at": null。
当 API Key 仅具备 links:write 而无 links:read 时，服务端返回 204 No Content，本方法返回 (nil, nil)。
*/
func (c *Client) UpdateLink(ctx context.Context, in UpdateLinkInput) (*Link, error) {
	code, err := sanitizeCodeParam(in.Code)
	if err != nil {
		return nil, err
	}
	if in.ClearExpiresAt && in.ExpiresAt != nil {
		return nil, errors.New("expires_at and clear_expires_at cannot both be set")
	}

	body := make(map[string]any)
	if in.URL != nil {
		body["url"] = *in.URL
	}
	if in.Title != nil {
		body["title"] = *in.Title
	}
	if in.ClearExpiresAt {
		body["expires_at"] = nil
	} else if in.ExpiresAt != nil {
		body["expires_at"] = *in.ExpiresAt
	}
	if in.Disabled != nil {
		body["disabled"] = *in.Disabled
	}
	if in.TagIDs != nil {
		// 服务端拒绝 tag_ids: null；传入指向 nil slice 的指针时归一为空数组 [] 表示清空标签。
		tags := *in.TagIDs
		if tags == nil {
			tags = []int64{}
		}
		body["tag_ids"] = tags
	}
	if in.ExpectedVersion != nil {
		body["expected_version"] = *in.ExpectedVersion
	}

	q := url.Values{}
	if in.DomainID != nil {
		q.Set("domain_id", strconv.FormatInt(*in.DomainID, 10))
	}

	var out Link
	path := "/api/v1/links/" + url.PathEscape(code)
	status, err := c.doJSON(ctx, http.MethodPatch, path, q, nil, body, &out)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent {
		return nil, nil
	}
	return &out, nil
}

// GetLinkStats 调用 GET /api/v1/links/{code}/stats 查询单条短链点击统计与维度分布。
func (c *Client) GetLinkStats(ctx context.Context, in GetLinkStatsInput) (*LinkStatsResponse, error) {
	code, err := sanitizeCodeParam(in.Code)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if in.DomainID != nil {
		q.Set("domain_id", strconv.FormatInt(*in.DomainID, 10))
	}
	if in.Granularity != "" {
		q.Set("granularity", in.Granularity)
	}
	if in.From != "" {
		q.Set("from", in.From)
	}
	if in.To != "" {
		q.Set("to", in.To)
	}

	var out LinkStatsResponse
	path := "/api/v1/links/" + url.PathEscape(code) + "/stats"
	if _, err := c.doJSON(ctx, http.MethodGet, path, q, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetOrgOverview 调用 GET /api/v1/analytics/overview 查询组织宏观统计概览。
func (c *Client) GetOrgOverview(ctx context.Context, in GetOrgOverviewInput) (*OrgOverviewResponse, error) {
	q := url.Values{}
	if in.Days != nil {
		q.Set("days", strconv.Itoa(*in.Days))
	}

	var out OrgOverviewResponse
	if _, err := c.doJSON(ctx, http.MethodGet, "/api/v1/analytics/overview", q, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) doJSON(
	ctx context.Context,
	method, path string,
	query url.Values,
	extraHeaders http.Header,
	reqBody any,
	out any,
) (int, error) {
	endpoint := c.baseURL + path
	if encoded := query.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}

	var bodyReader io.Reader
	if reqBody != nil {
		encodedBody, err := json.Marshal(reqBody)
		if err != nil {
			return 0, fmt.Errorf("encode request body: %w", err)
		}
		bodyReader = bytes.NewReader(encodedBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, fmt.Errorf("build request %s %s: %w", method, path, c.sanitizeErr(err))
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vals := range extraHeaders {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("request %s %s: %w", method, path, c.sanitizeErr(err))
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read response %s %s: %w", method, path, c.sanitizeErr(err))
	}
	if len(raw) > maxResponseBodyBytes {
		return resp.StatusCode, fmt.Errorf("response %s %s exceeds %d bytes limit", method, path, maxResponseBodyBytes)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return resp.StatusCode, c.parseAPIError(resp.StatusCode, raw)
	}
	if resp.StatusCode == http.StatusNoContent || out == nil {
		return resp.StatusCode, nil
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return resp.StatusCode, fmt.Errorf("empty response body from %s %s (status %d)", method, path, resp.StatusCode)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, fmt.Errorf("decode response %s %s: %w", method, path, c.sanitizeErr(err))
	}
	return resp.StatusCode, nil
}

func (c *Client) parseAPIError(statusCode int, raw []byte) *APIError {
	var body apiErrorBody
	if err := json.Unmarshal(raw, &body); err == nil && (body.Code != "" || body.Message != "") {
		code := body.Code
		if code == "" {
			code = fmt.Sprintf("HTTP_%d", statusCode)
		}
		msg := c.redact(body.Message)
		if msg == "" {
			msg = http.StatusText(statusCode)
		}
		return &APIError{
			StatusCode: statusCode,
			Code:       c.redact(code),
			Message:    msg,
			Details:    c.redactMap(body.Details),
		}
	}

	// 先全量脱敏再按 UTF-8 字符边界截断，避免 API Key 跨过 maxErrorSnippetBytes 边界时前缀漏脱敏或截断半个字符。
	snippet := c.redact(strings.TrimSpace(string(raw)))
	if len(snippet) > maxErrorSnippetBytes {
		snippet = truncateUTF8(snippet, maxErrorSnippetBytes) + "..."
	}
	if snippet == "" {
		snippet = http.StatusText(statusCode)
	}
	return &APIError{
		StatusCode: statusCode,
		Code:       fmt.Sprintf("HTTP_%d", statusCode),
		Message:    snippet,
	}
}

// noFollowRedirects 禁用 HTTP 自动跟随 3xx 重定向，防止 Authorization: Bearer <ORI_API_KEY> 被重放到非预期目标。
func noFollowRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

/*
sanitizeCodeParam 规范化并校验作为 URL 路径段的短码参数，在 url.PathEscape 之前拦截空值、
路径穿越（. / .. / / / \）、空白、控制字符及非短码字符，防止拼出越界控制面路径。
*/
func sanitizeCodeParam(raw string) (string, error) {
	code := strings.TrimSpace(raw)
	if code == "" {
		return "", errors.New("code is required")
	}
	if len(code) > maxCodeParamBytes {
		return "", fmt.Errorf("code must not exceed %d characters", maxCodeParamBytes)
	}
	for i := range len(code) {
		if !isCodeParamByte(code[i]) {
			return "", errors.New("code contains invalid characters; only ASCII letters, digits, '-' and '_' are allowed")
		}
	}
	return code, nil
}

func isCodeParamByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '-' || b == '_'
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for cut < len(s) {
		_, size := utf8.DecodeRuneInString(s[cut:])
		if cut+size > maxBytes {
			break
		}
		cut += size
	}
	return s[:cut]
}

func (c *Client) sanitizeErr(err error) error {
	if err == nil || c.apiKey == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, c.apiKey) {
		return err
	}
	return errors.New(strings.ReplaceAll(msg, c.apiKey, redactedSecret))
}

func (c *Client) redact(s string) string {
	if c.apiKey == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, c.apiKey, redactedSecret)
}

func (c *Client) redactMap(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = c.redactValue(v)
	}
	return out
}

func (c *Client) redactValue(v any) any {
	switch tv := v.(type) {
	case string:
		return c.redact(tv)
	case map[string]any:
		return c.redactMap(tv)
	case []any:
		res := make([]any, len(tv))
		for i, item := range tv {
			res[i] = c.redactValue(item)
		}
		return res
	default:
		return v
	}
}
