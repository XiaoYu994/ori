package link

import (
	"fmt"
	"math"
	"time"
)

const (
	// OverviewDays7、OverviewDays30 与 OverviewDays90 是组织宏观数据看板支持的固定天数窗口。
	OverviewDays7  = 7
	OverviewDays30 = 30
	OverviewDays90 = 90

	// DefaultOverviewDays 是未传 days 参数时的默认统计窗口。
	DefaultOverviewDays = OverviewDays7

	// OverviewTopLinksLimit、OverviewTopDimensionsLimit 与 OverviewTopTagsLimit 控制各榜单默认截断条数。
	OverviewTopLinksLimit      = 10
	OverviewTopDimensionsLimit = 10
	OverviewTopTagsLimit       = 12
)

// ValidateOverviewDays 校验组织概览统计窗口天数，只允许 7、30、90。
func ValidateOverviewDays(days int) error {
	switch days {
	case OverviewDays7, OverviewDays30, OverviewDays90:
		return nil
	default:
		return &ValidationError{
			Field:  "days",
			Reason: fmt.Sprintf("must be one of %d, %d, %d", OverviewDays7, OverviewDays30, OverviewDays90),
		}
	}
}

// ComputeChangePct 计算环比变化百分比（保留 1 位小数）；当对比基线 <= 0 时返回 nil。
func ComputeChangePct(current, previous int64) *float64 {
	if previous <= 0 {
		return nil
	}
	pct := math.Round(float64(current-previous)/float64(previous)*1000) / 10
	if pct == 0 {
		// 规避负零 -0.0 序列化漂移。
		pct = 0
	}
	return &pct
}

// OrgOverviewOptions 描述组织宏观数据看板查询窗口与可选基准时钟（零值默认当前 UTC 时间）。
type OrgOverviewOptions struct {
	Days int
	Now  time.Time
}

// OrgOverviewSummary 汇总组织窗口期核心点击、独立访客、环比、链接状态分布与本月创建配额。
type OrgOverviewSummary struct {
	Clicks                  int64
	BotClicks               int64
	PreviousClicks          int64
	PreviousBotClicks       int64
	ClicksChangePct         *float64
	HumanClicksChangePct    *float64
	UniqueVisitors          int64
	PreviousUniqueVisitors  int64
	UniqueVisitorsChangePct *float64
	TotalLinks              int64
	ActiveLinks             int64
	DisabledLinks           int64
	ExpiredLinks            int64
	BannedLinks             int64
	LinkUsage               int64
	LinkQuota               int64
}

// OrgOverviewDay 记录当期某 UTC 自然日的点击、访客、对齐的上期对应日指标及 7 日移动平均。
type OrgOverviewDay struct {
	Day               time.Time
	Clicks            int64
	BotClicks         int64
	Visitors          int64
	PreviousDay       time.Time
	PreviousClicks    int64
	PreviousBotClicks int64
	PreviousVisitors  int64
	MA7Clicks         float64
	MA7HumanClicks    float64
}

// OrgOverviewDimensionItem 表示某个维度取值在当期与对比上期的点击计数。
type OrgOverviewDimensionItem struct {
	Value          string
	Clicks         int64
	PreviousClicks int64
}

// OrgOverviewDimensions 保存各分析维度的真实总计（来自 GROUPING SETS 小计）与明细排行。
type OrgOverviewDimensions struct {
	ReferrersTotal int64
	CountriesTotal int64
	BrowsersTotal  int64
	DevicesTotal   int64
	OSTotal        int64
	TriggersTotal  int64
	Referrers      []OrgOverviewDimensionItem
	Countries      []OrgOverviewDimensionItem
	Devices        []OrgOverviewDimensionItem
	OS             []OrgOverviewDimensionItem
	Browsers       []OrgOverviewDimensionItem
	Triggers       []OrgOverviewDimensionItem
}

// OrgOverviewTopLink 表示窗口期内按点击降序排名的组织热门短链。
type OrgOverviewTopLink struct {
	Rank              int
	ID                int64
	Code              string
	URL               string
	Title             string
	Status            Status
	BanReason         BanReason
	Clicks            int64
	BotClicks         int64
	PreviousClicks    int64
	PreviousBotClicks int64
	ClicksChangePct   *float64
	TotalClicks       int64
	LastClickedAt     *time.Time
	Tags              []TagSummary
}

// OrgOverviewTagStats 表示单个组织标签关联短链在窗口期内的点击聚合表现。
type OrgOverviewTagStats struct {
	Rank              int
	ID                int64
	Name              string
	Color             TagColor
	LinkCount         int64
	ActiveLinkCount   int64
	Clicks            int64
	BotClicks         int64
	PreviousClicks    int64
	PreviousBotClicks int64
	ClicksChangePct   *float64
}

// OrgOverviewUntaggedStats 汇总当前组织中未绑定任何标签的活跃短链点击表现。
type OrgOverviewUntaggedStats struct {
	LinkCount         int64
	ActiveLinkCount   int64
	Clicks            int64
	BotClicks         int64
	PreviousClicks    int64
	PreviousBotClicks int64
	ClicksChangePct   *float64
}

// OrgOverview 是组织级宏观数据看板的完整领域模型（单一 REPEATABLE READ 快照）。
type OrgOverview struct {
	Days         int
	From         time.Time
	To           time.Time
	PreviousFrom time.Time
	PreviousTo   time.Time
	Summary      OrgOverviewSummary
	Daily        []OrgOverviewDay
	Dimensions   OrgOverviewDimensions
	TopLinks     []OrgOverviewTopLink
	Tags         []OrgOverviewTagStats
	Untagged     OrgOverviewUntaggedStats
}
