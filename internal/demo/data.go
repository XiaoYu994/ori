// Package demo 提供可幂等重跑、安全隔离的演示环境数据初始化（console demo seed）与演示账号定义。
package demo

import (
	"time"

	"ori/internal/identity"
	"ori/internal/link"
)

const (
	// TeamOrgExternalID 与 PersonalOrgExternalID 唯一标记演示组织，供 --reset 精准清理而不影响其他数据。
	TeamOrgExternalID     = "demo:team"
	PersonalOrgExternalID = "demo:personal"

	TeamOrgName     = "折羽演示团队"
	PersonalOrgName = "个人书签空间"
)

// Persona 描述一个演示用户档案及其登录角色。
type Persona struct {
	Key         string
	Role        identity.Role
	Subject     string
	Email       string
	Name        string
	Description string
	Loginable   bool
}

var demoPersonas = []Persona{
	{
		Key:         "owner",
		Role:        identity.RoleOwner,
		Subject:     "demo-owner",
		Email:       "demo-owner@ori.local",
		Name:        "林折羽 (Owner)",
		Description: "组织所有者：拥有全部管理权限，含成员、密钥、Webhook 与组织解散",
		Loginable:   true,
	},
	{
		Key:         "admin",
		Role:        identity.RoleAdmin,
		Subject:     "demo-admin",
		Email:       "demo-admin@ori.local",
		Name:        "陈墨 (Admin)",
		Description: "组织管理员：可管理短链、标签、成员、API Key、Webhook 与审计日志",
		Loginable:   true,
	},
	{
		Key:         "member",
		Role:        identity.RoleMember,
		Subject:     "demo-member",
		Email:       "demo-member@ori.local",
		Name:        "苏青 (Member)",
		Description: "普通成员：可创建和编辑短链与标签、查看统计，不可管理成员或密钥",
		Loginable:   true,
	},
	{
		Key:         "coowner",
		Role:        identity.RoleOwner,
		Subject:     "demo-coowner",
		Email:       "demo-coowner@ori.local",
		Name:        "陆离 (Co-Owner)",
		Description: "团队协作第二位所有者：确保演示团队支持所有者退出与角色变更体验",
		Loginable:   false,
	},
}

// LoginPersonas 返回支持一键登录的演示账号摘要（Owner / Admin / Member）。
func LoginPersonas() []Persona {
	out := make([]Persona, 0, 3)
	for _, p := range demoPersonas {
		if p.Loginable {
			out = append(out, p)
		}
	}
	return out
}

func allDemoEmails() []string {
	out := make([]string, 0, len(demoPersonas))
	for _, p := range demoPersonas {
		out = append(out, p.Email)
	}
	return out
}

// AllDemoEmails 返回全部内置演示账号的规范化邮箱列表，供演示沙盒策略阻止账号逃逸或凭据篡改。
func AllDemoEmails() []string {
	return allDemoEmails()
}

// DefaultSandboxTargetHosts 返回公开演示沙盒默认允许创建跳转的良性展示目标域名白名单（覆盖全部内置演示链接与常见技术站）。
func DefaultSandboxTargetHosts() []string {
	return []string{
		"baidu.com",
		"bilibili.com",
		"caddyserver.com",
		"developer.mozilla.org",
		"example.com",
		"example.org",
		"excalidraw.com",
		"github.com",
		"go.dev",
		"grafana.com",
		"juejin.cn",
		"jwt.io",
		"kubernetes.io",
		"martinfowler.com",
		"news.ycombinator.com",
		"opentelemetry.io",
		"postgresql.org",
		"prometheus.io",
		"react.dev",
		"redis.io",
		"tailwindcss.com",
		"tanstack.com",
		"vite.dev",
		"vitejs.dev",
		"vitest.dev",
		"vuejs.org",
		"webhooks.fyi",
		"wikipedia.org",
		"zhihu.com",
	}
}

type tagSpec struct {
	Name  string
	Color link.TagColor
}

var teamTagSpecs = []tagSpec{
	{Name: "活动推广", Color: link.TagColorYellow},
	{Name: "文档入口", Color: link.TagColorSky},
	{Name: "社交媒体", Color: link.TagColorRose},
	{Name: "内部工具", Color: link.TagColorMint},
	{Name: "API", Color: link.TagColorViolet},
}

var personalTagSpecs = []tagSpec{
	{Name: "技术阅读", Color: link.TagColorSky},
	{Name: "常用工具", Color: link.TagColorPeach},
}

type linkSpec struct {
	OrgExternalID string
	Code          string
	URL           string
	Title         string
	CreatorKey    string
	Tags          []string
	CreatedOffset time.Duration
	ExpiresOffset *time.Duration
	DisabledOff   *time.Duration
	DeletedOff    *time.Duration
	BannedOff     *time.Duration
	BanReason     link.BanReason
	BanSource     link.BanSource
	BaseDaily     int64
	QRPercent     int
	HasHourly     bool
}

func durPtr(d time.Duration) *time.Duration { return &d }

const day = 24 * time.Hour

var demoLinkSpecs = []linkSpec{
	// 折羽演示团队（20 条）：覆盖 active / disabled / expired / trashed / banned 全状态与标签组合
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriDocs1",
		URL:           "https://go.dev/doc/",
		Title:         "Go 官方文档总入口",
		CreatorKey:    "owner",
		Tags:          []string{"文档入口", "API"},
		CreatedOffset: -58 * day,
		BaseDaily:     48,
		QRPercent:     15,
		HasHourly:     true,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriRel22",
		URL:           "https://react.dev/blog/2024/12/05/react-19",
		Title:         "React 19 正式版发布说明",
		CreatorKey:    "admin",
		Tags:          []string{"活动推广", "社交媒体"},
		CreatedOffset: -55 * day,
		BaseDaily:     42,
		QRPercent:     22,
		HasHourly:     true,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriPg17a",
		URL:           "https://www.postgresql.org/docs/17/",
		Title:         "PostgreSQL 17 分区与 RLS 参考手册",
		CreatorKey:    "owner",
		Tags:          []string{"文档入口", "内部工具"},
		CreatedOffset: -50 * day,
		BaseDaily:     34,
		QRPercent:     12,
		HasHourly:     true,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriRds01",
		URL:           "https://redis.io/docs/latest/",
		Title:         "Redis 7 缓存与限流实践指南",
		CreatorKey:    "admin",
		Tags:          []string{"文档入口"},
		CreatedOffset: -46 * day,
		BaseDaily:     28,
		QRPercent:     10,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriOtel5",
		URL:           "https://opentelemetry.io/docs/",
		Title:         "OpenTelemetry 分布式链路追踪规范",
		CreatorKey:    "owner",
		Tags:          []string{"文档入口", "API"},
		CreatedOffset: -40 * day,
		BaseDaily:     24,
		QRPercent:     18,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriTw44a",
		URL:           "https://tailwindcss.com/docs",
		Title:         "Tailwind CSS 设计系统组件参考",
		CreatorKey:    "member",
		Tags:          []string{"内部工具"},
		CreatedOffset: -35 * day,
		BaseDaily:     20,
		QRPercent:     14,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriLoki7",
		URL:           "https://grafana.com/docs/loki/latest/",
		Title:         "Grafana Loki 集中日志看板手册",
		CreatorKey:    "admin",
		Tags:          []string{"内部工具"},
		CreatedOffset: -28 * day,
		BaseDaily:     18,
		QRPercent:     12,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriWebh8",
		URL:           "https://webhooks.fyi/",
		Title:         "Webhook 签名校验与指数退避指南",
		CreatorKey:    "owner",
		Tags:          []string{"API", "文档入口"},
		CreatedOffset: -20 * day,
		BaseDaily:     30,
		QRPercent:     20,
		HasHourly:     true,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriLnch9",
		URL:           "https://ori.example.com/launch-2026",
		Title:         "2026 折羽冬季产品发布会主会场",
		CreatorKey:    "owner",
		Tags:          []string{"活动推广", "社交媒体"},
		CreatedOffset: -14 * day,
		BaseDaily:     56,
		QRPercent:     38,
		HasHourly:     true,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriQr10a",
		URL:           "https://ori.example.com/poster-checkin",
		Title:         "线下技术沙龙易拉宝扫码签到",
		CreatorKey:    "member",
		Tags:          []string{"活动推广"},
		CreatedOffset: -10 * day,
		ExpiresOffset: durPtr(14 * day),
		BaseDaily:     36,
		QRPercent:     68,
		HasHourly:     true,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriSdk11",
		URL:           "https://pkg.go.dev/net/http",
		Title:         "Go 标准库 net/http 路由模式参考",
		CreatorKey:    "member",
		Tags:          []string{"API"},
		CreatedOffset: -8 * day,
		BaseDaily:     16,
		QRPercent:     10,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriUntg1",
		URL:           "https://martinfowler.com/architecture/",
		Title:         "软件架构演进专栏（未打标签示例）",
		CreatorKey:    "admin",
		CreatedOffset: -6 * day,
		BaseDaily:     15,
		QRPercent:     12,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriUntg2",
		URL:           "https://news.ycombinator.com/",
		Title:         "Hacker News 每日技术热榜",
		CreatorKey:    "member",
		CreatedOffset: -12 * time.Hour,
		BaseDaily:     22,
		QRPercent:     16,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriNew14",
		URL:           "https://github.com/golang/go",
		Title:         "Go 语言官方源码仓库入口",
		CreatorKey:    "owner",
		Tags:          []string{"文档入口", "社交媒体"},
		CreatedOffset: -2 * time.Hour,
		ExpiresOffset: durPtr(30 * day),
		BaseDaily:     26,
		QRPercent:     24,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriDis15",
		URL:           "https://ori.example.com/autumn-promo",
		Title:         "秋招内推活动落地页（已停用）",
		CreatorKey:    "admin",
		Tags:          []string{"活动推广"},
		CreatedOffset: -45 * day,
		DisabledOff:   durPtr(-3 * day),
		BaseDaily:     14,
		QRPercent:     25,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriDis16",
		URL:           "https://ori.example.com/legacy-v1-api",
		Title:         "旧版 v1 API 迁移指南（已停用）",
		CreatorKey:    "owner",
		Tags:          []string{"API"},
		CreatedOffset: -52 * day,
		DisabledOff:   durPtr(-7 * day),
		BaseDaily:     10,
		QRPercent:     10,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriExp17",
		URL:           "https://ori.example.com/flash-sale-nov",
		Title:         "双十一限时闪促活动页（已过期）",
		CreatorKey:    "member",
		Tags:          []string{"活动推广", "社交媒体"},
		CreatedOffset: -30 * day,
		ExpiresOffset: durPtr(-5 * day),
		BaseDaily:     20,
		QRPercent:     35,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriExp18",
		URL:           "https://ori.example.com/beta-survey",
		Title:         "内测体验反馈问卷（已过期）",
		CreatorKey:    "admin",
		Tags:          []string{"内部工具"},
		CreatedOffset: -42 * day,
		ExpiresOffset: durPtr(-12 * day),
		BaseDaily:     12,
		QRPercent:     20,
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriTrsh1",
		URL:           "https://ori.example.com/draft-campaign",
		Title:         "活动草稿测试链接（回收站待恢复）",
		CreatorKey:    "member",
		Tags:          []string{"活动推广"},
		CreatedOffset: -15 * day,
		DeletedOff:    durPtr(-2 * day),
	},
	{
		OrgExternalID: TeamOrgExternalID,
		Code:          "OriBan20",
		URL:           "https://phish-demo.invalid/login-verify",
		Title:         "疑似仿冒登录页面（风控拦截示例）",
		CreatorKey:    "member",
		CreatedOffset: -10 * day,
		BannedOff:     durPtr(-4 * day),
		BanReason:     link.BanReasonPhishing,
		BanSource:     link.BanSourceRisk,
		BaseDaily:     6,
		QRPercent:     10,
	},

	// 个人书签空间（5 条）：供体验组织切换与独立空间统计
	{
		OrgExternalID: PersonalOrgExternalID,
		Code:          "MyDev001",
		URL:           "https://pkg.go.dev/std",
		Title:         "Go 标准库包索引速查",
		CreatorKey:    "owner",
		Tags:          []string{"技术阅读"},
		CreatedOffset: -30 * day,
		BaseDaily:     18,
		QRPercent:     10,
		HasHourly:     true,
	},
	{
		OrgExternalID: PersonalOrgExternalID,
		Code:          "MyDev002",
		URL:           "https://vitest.dev/guide/",
		Title:         "Vitest 单元测试实践指南",
		CreatorKey:    "owner",
		Tags:          []string{"技术阅读"},
		CreatedOffset: -20 * day,
		BaseDaily:     14,
		QRPercent:     15,
	},
	{
		OrgExternalID: PersonalOrgExternalID,
		Code:          "MyDev003",
		URL:           "https://tanstack.com/query/latest",
		Title:         "TanStack Query 缓存失效模式",
		CreatorKey:    "member",
		Tags:          []string{"技术阅读"},
		CreatedOffset: -12 * day,
		BaseDaily:     12,
		QRPercent:     12,
	},
	{
		OrgExternalID: PersonalOrgExternalID,
		Code:          "MyTool04",
		URL:           "https://excalidraw.com/",
		Title:         "手绘风格系统架构白板",
		CreatorKey:    "owner",
		Tags:          []string{"常用工具"},
		CreatedOffset: -5 * day,
		BaseDaily:     16,
		QRPercent:     20,
	},
	{
		OrgExternalID: PersonalOrgExternalID,
		Code:          "MyTool05",
		URL:           "https://jwt.io/",
		Title:         "JWT 载荷在线调试工具",
		CreatorKey:    "member",
		CreatedOffset: -3 * time.Hour,
		BaseDaily:     10,
		QRPercent:     10,
	},
}
