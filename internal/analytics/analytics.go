// Package analytics 提供单链统计、组织宏观数据看板、统计分区治理与删链统计回收垂直模块。
package analytics

import (
	"fmt"
	"math"
	"time"

	"ori/internal/link"
)

// StatsGranularity 表示统计查询的时间序列粒度。
type StatsGranularity string

const (
	StatsGranularityDay  StatsGranularity = "day"
	StatsGranularityHour StatsGranularity = "hour"
)

// StatsOptions 描述统计接口的查询窗口、可选域名作用域与时间粒度。
type StatsOptions struct {
	From        time.Time
	To          time.Time
	Granularity StatsGranularity
	DomainID    *int64
}

// DayClicks 是某一天（UTC）的点击总数与其中的机器人点击数。
type DayClicks struct {
	Day       time.Time
	Clicks    int64
	BotClicks int64
}

// HourClicks 是某一个 UTC 整点小时的点击总数与其中的机器人点击数。
type HourClicks struct {
	Hour      time.Time
	Clicks    int64
	BotClicks int64
}

// DimensionCount 是某个维度取值的点击数，维度由查询决定。
type DimensionCount struct {
	Value  string
	Clicks int64
}

// DayVisitors 是某一天（UTC）去重后的访客数。
type DayVisitors struct {
	Day      time.Time
	Visitors int64
}

/*
Stats 是统计接口的领域结果，聚合表里没有数据的桶不出现在切片里。
补零和固定类别顺序属于 API 表示，由 HTTP 层完成。
*/
type Stats struct {
	Code           string
	Granularity    StatsGranularity
	TotalClicks    int64      // links.clicks，终身累计
	LastClickedAt  *time.Time // 最近一次点击时间（UTC），nil 表示尚未有记录
	RangeClicks    int64      // 时间范围内趋势表之和
	RangeBotClicks int64      // 时间范围内机器人点击之和
	From           time.Time
	To             time.Time
	Clicks         []DayClicks
	HourlyClicks   []HourClicks
	Referrers      []DimensionCount // 最多 10 个，按点击数降序、取值升序
	Countries      []DimensionCount // 最多 10 个，按点击数降序、取值升序
	Devices        []DimensionCount
	OS             []DimensionCount
	Browsers       []DimensionCount // 最多 12 个，按点击数降序、取值升序
	Triggers       []DimensionCount
	DailyVisitors  []DayVisitors
	UniqueVisitors int64 // 每日 UV 相加，不是跨天去重
}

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
		return &link.ValidationError{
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
	DomainID          *int64
	DomainHost        string
	URL               string
	Title             string
	Status            link.Status
	BanReason         link.BanReason
	Clicks            int64
	BotClicks         int64
	PreviousClicks    int64
	PreviousBotClicks int64
	ClicksChangePct   *float64
	TotalClicks       int64
	LastClickedAt     *time.Time
	Tags              []link.TagSummary
}

// OrgOverviewTagStats 表示单个组织标签关联短链在窗口期内的点击聚合表现。
type OrgOverviewTagStats struct {
	Rank              int
	ID                int64
	Name              string
	Color             link.TagColor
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
