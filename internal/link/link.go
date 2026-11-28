/*
Package link 是短链的核心业务：Link 结构体、业务错误、校验、状态派生和管理侧类型（第 3、4、6、11 课）。

Link 只表达业务数据，不关心短码怎么生成、存在哪里。创建流程是：
NewLink 校验并构造 Link，Store 负责分配 ID 和短码并持久化。

过期、停用和封禁是三个独立的事实，可以同时成立；Status 按固定优先级派生
对外展示的状态，Servable 是「能不能跳转」的唯一判断。

只允许 http 和 https 的绝对 URL；其他 scheme（javascript:、file: 等）
既不是短链的使用场景，也会带来安全风险。
*/
package link

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

/*
MaxURLLength 限制原始 URL 的字节数，避免把超大输入存进数据库。
导出是因为 HTTP 层要按它计算请求体上限：JSON 转义最坏情况下，URL 的每个字节会占 6 字节。
*/
const (
	MaxURLLength        = 2048
	MaxTitleBytes       = 200
	MaxSearchQueryBytes = 200
)

/*
ErrNotFound 表示按短码查不到链接；HTTP 层用 errors.Is 映射成 404。
管理接口把它同时用于「不存在」和「属于其他租户」，不透露链接是否存在。
*/
var ErrNotFound = errors.New("link not found")

/*
ErrQuotaExceeded 表示租户本月（UTC 自然月）的创建配额已经用完，不能再创建。
配额由 tenants.link_usage、link_usage_month 和 link_quota 在写库时原子判断；
HTTP 层用 errors.Is 映射成 403。删除链接不返还配额，
下个月 1 日 00:00 UTC 起用量重新从 0 计。
*/
var ErrQuotaExceeded = errors.New("link quota exceeded")

/*
ErrBanned 表示链接被平台封禁。租户不能修改或删除被封禁的链接，
HTTP 层用 errors.Is 映射成 403；跳转视角把它和过期、停用一样看成找不到。
*/
var ErrBanned = errors.New("link is banned")

/*
ErrURLChanged 表示按期望 URL 条件封禁时，链接仍在但目标 URL 已被租户改成别的值。
异步风控据此跳过过期的旧扫描任务，不误封已经改成合规地址的链接（ADR 0020）。
*/
var ErrURLChanged = errors.New("link url changed")

/*
ErrAnalyticsDisabled 表示当前关闭了点击统计（FEATURE_ANALYTICS=false），
拒绝依赖统计表的查询或排序（ADR 0029）。
*/
var ErrAnalyticsDisabled = errors.New("analytics is disabled")

/*
ErrVersionConflict 表示带 expected_version 乐观锁更新短链时版本已过期（CAS 失败）。
HTTP 层用 errors.Is 映射成 409 Conflict（ADR 0040）。
*/
var ErrVersionConflict = errors.New("link version conflict")

/*
BanReason 是封禁原因的封闭类别集合，不是自由文本。
它会原样出现在租户的 API 响应里，前端按类别给文案；加类别要同时改这里、
数据库 CHECK 和迁移。
*/
type BanReason string

const (
	BanReasonPhishing BanReason = "phishing"
	BanReasonMalware  BanReason = "malware"
	BanReasonAdult    BanReason = "adult"
	BanReasonGambling BanReason = "gambling"
	BanReasonDrugs    BanReason = "drugs"
	BanReasonSpam     BanReason = "spam"
	BanReasonOther    BanReason = "other"
)

// Valid 报告 r 是不是允许的封禁原因。
func (r BanReason) Valid() bool {
	switch r {
	case BanReasonPhishing, BanReasonMalware, BanReasonAdult, BanReasonGambling,
		BanReasonDrugs, BanReasonSpam, BanReasonOther:
		return true
	default:
		return false
	}
}

// BanSource 记录封禁是谁做出的：平台人工还是风控。只在平台侧使用，不对外。
type BanSource string

const (
	BanSourceOperator BanSource = "operator"
	BanSourceRisk     BanSource = "risk"
)

// Valid 报告 s 是不是允许的封禁来源。
func (s BanSource) Valid() bool {
	switch s {
	case BanSourceOperator, BanSourceRisk:
		return true
	default:
		return false
	}
}

/*
Ban 是一条链接的封禁信息。数据库里 banned_at、ban_reason、ban_source
三个字段同有同无，所以 Link 里用一个指针表达「有没有封禁」。
*/
type Ban struct {
	At     time.Time
	Reason BanReason
	Source BanSource
}

/*
Status 是对外可见的链接状态。三种事实可以同时成立，状态按优先级派生：
banned、disabled、expired、active。顺序按租户能不能自己解决来排：
封禁要找平台，停用和过期自己可以改。
*/
type Status string

const (
	StatusActive   Status = "active"
	StatusExpired  Status = "expired"
	StatusDisabled Status = "disabled"
	StatusBanned   Status = "banned"
)

// Valid 报告 s 是不是允许的链接派生状态。
func (s Status) Valid() bool {
	switch s {
	case StatusActive, StatusExpired, StatusDisabled, StatusBanned:
		return true
	default:
		return false
	}
}

/*
ValidationError 表示调用方传入的链接数据不合法。
HTTP 层用 errors.As 取出它，映射成 400。
*/
type ValidationError struct {
	Field  string // 出错的字段，例如 "url"
	Reason string // 面向调用方的原因
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("link: invalid %s: %s", e.Field, e.Reason)
}

// Creator 描述通过控制台会话创建的成员身份摘要（不暴露敏感字段）。
type Creator struct {
	ID    int64
	Name  string
	Email string
}

/*
Link 是一条短链。

ID 和 Code 由 Store 在创建时分配，NewLink 负责校验 URL 和到期时间；
CreatedAt 和 Version 也由存储层设置，因为数据库和内存实现的时钟来源可能不同。
TenantID 和 CreatedBy 由鉴权中间件写入，不从创建请求的 JSON 读取。
*/
type Link struct {
	ID    int64
	Code  string
	URL   string
	Title string
	// ExpiresAt 为 nil 表示永不过期。time.Time 的零值是公元 1 年，不能拿来表示「没有」。
	ExpiresAt *time.Time
	CreatedAt time.Time
	// TenantID 是这条链接所属的租户。
	TenantID int64
	// CreatedBy 是由会话用户创建时的 users.id；API Key 创建或历史行时为 nil。
	CreatedBy *int64
	// Version 是乐观锁版本号，每次变更单调递增。
	Version int
	// DisabledAt 是租户停用的时间，nil 表示没有停用。
	DisabledAt *time.Time
	// DeletedAt 是移入回收站时间；非空表示等待 30 天保留期物理清理，且与 Ban 互斥。
	DeletedAt *time.Time
	// Ban 为 nil 表示没有封禁。数据库里三个封禁字段同有同无。
	Ban *Ban
	// TagIDs 与 Tags 不进入公开跳转 Redis 缓存载荷（ADR 0041）。
	TagIDs []int64      `json:"-"`
	Tags   []TagSummary `json:"-"`
}

/*
AdminLink 是管理接口看到的链接：Link 加上创建者摘要、标签列表、累计与今日点击。

计数和标签不会放进公开跳转缓存里，缓存里仍然只存精简 Link（ADR 0011、ADR 0041）。
*/
type AdminLink struct {
	Link
	Creator       *Creator
	Clicks        int64
	ClicksToday   int64
	LastClickedAt *time.Time
}

// Sort 是管理列表的排序字段；列表固定降序。
type Sort string

const (
	SortID          Sort = "id"           // 默认，按 ID 稳定排序
	SortClicks      Sort = "clicks"       // 按历史累计点击
	SortClicksToday Sort = "clicks_today" // 按今日点击
)

/*
ListCursor 是上一页最后一条记录的排序键，字段按 Sort 选用：
SortID 只用 ID；SortClicks 用 Clicks 加 ID；SortClicksToday 用 ClicksToday 加 ID；
Trashed 回收站列表固定使用 DeletedAt 加 ID。
*/
type ListCursor struct {
	ID          int64
	Clicks      int64
	ClicksToday int64
	DeletedAt   *time.Time
}

/*
ListOptions 是管理列表查询。
Limit 是硬上限，调用方想判断有没有下一页时可以多要一条。
Cursor 为 nil 表示第一页；Trashed 为 true 时仅查询回收站列表。
*/
type ListOptions struct {
	TenantID int64
	Limit    int
	Sort     Sort
	Cursor   *ListCursor
	Status   Status
	Query    string
	Trashed  bool
	TagIDs   []int64
	TagMode  TagMatchMode
}

// NormalizeSearchQuery 去除首尾空白并校验搜索关键词长度与控制字符；允许空串。
func NormalizeSearchQuery(raw string) (string, error) {
	q := strings.TrimSpace(raw)
	if len(q) > MaxSearchQueryBytes {
		return "", &ValidationError{Field: "q", Reason: fmt.Sprintf("longer than %d bytes", MaxSearchQueryBytes)}
	}
	if strings.ContainsFunc(q, unicode.IsControl) {
		return "", &ValidationError{Field: "q", Reason: "must not contain control characters"}
	}
	return q, nil
}

/*
Update 描述 PATCH 要修改的字段。

URL、Title 为 nil 表示不修改。
ExpiresAt 为 nil 且 ClearExpiresAt 为 false 表示不修改；
ClearExpiresAt 为 true 表示把 expires_at 清成 NULL（永不过期），
它和 ExpiresAt 不能同时设置。
Disabled 为 nil 表示不改；true 停用，false 启用。重复停用保留第一次的时间。
TagIDs 为 nil 表示不修改标签关联；非 nil 时整体替换为规范化后的标签集合（空切片表示清空标签）。
ExpectedVersion 非空时启用乐观锁 CAS 校验；仅传 ExpectedVersion 不视作有效修改。
*/
type Update struct {
	URL             *string
	Title           *string
	ExpiresAt       *time.Time
	ClearExpiresAt  bool
	Disabled        *bool
	TagIDs          *[]int64
	ExpectedVersion *int
}

// Empty 报告 Update 有没有任何要修改的字段。
func (u Update) Empty() bool {
	return u.URL == nil && u.Title == nil && u.ExpiresAt == nil && !u.ClearExpiresAt && u.Disabled == nil && u.TagIDs == nil
}

// StatsGranularity 表示统计查询的时间序列粒度。
type StatsGranularity string

const (
	StatsGranularityDay  StatsGranularity = "day"
	StatsGranularityHour StatsGranularity = "hour"
)

// StatsOptions 描述统计接口的查询窗口与时间粒度。
type StatsOptions struct {
	From        time.Time
	To          time.Time
	Granularity StatsGranularity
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

/*
Expired 报告链接在 now 是否已经过期。
到期时刻本身算过期，和 SQL 的 expires_at > now() 是同一条界限。
*/
func (l *Link) Expired(now time.Time) bool {
	return l.ExpiresAt != nil && !l.ExpiresAt.After(now)
}

/*
Status 返回链接在 now 的派生状态，按 banned、disabled、expired、active
的顺序取第一个成立的。三种事实可以同时成立，优先级只是选择对外的展示。
*/
func (l *Link) Status(now time.Time) Status {
	switch {
	case l.Ban != nil:
		return StatusBanned
	case l.DisabledAt != nil:
		return StatusDisabled
	case l.Expired(now):
		return StatusExpired
	default:
		return StatusActive
	}
}

/*
Servable 报告链接在 now 是否可以跳转。只有未被移入回收站且状态为 active 才可以。
SQL 跳转查询的过滤条件是它的等价写法，两者要对同一组用例保持一致。
*/
func (l *Link) Servable(now time.Time) bool {
	return l.DeletedAt == nil && l.Status(now) == StatusActive
}

// ValidateTitle 规范化并校验可选的团队协作标题（允许空串，非空禁止控制字符且 UTF-8 <= 200 字节）。
func ValidateTitle(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", &ValidationError{Field: "title", Reason: "must be valid UTF-8"}
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > MaxTitleBytes {
		return "", &ValidationError{Field: "title", Reason: fmt.Sprintf("longer than %d bytes", MaxTitleBytes)}
	}
	if strings.ContainsFunc(trimmed, unicode.IsControl) {
		return "", &ValidationError{Field: "title", Reason: "must not contain control characters"}
	}
	return trimmed, nil
}

/*
DayStart 取时间所在 UTC 日期的零点。
点击日聚合、统计范围和今日排序都用这个口径，避免各处按本地时区取整。
*/
func DayStart(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// DayKey 返回 UTC 日期字符串，格式 2006-01-02，用作日聚合的键。
func DayKey(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

// HourStart 取时间所在 UTC 整点小时起点，用于小时趋势聚合与范围查询。
func HourStart(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), u.Hour(), 0, 0, 0, time.UTC)
}

/*
ValidateURL 校验原始 URL，返回去掉首尾空白后的值。
创建和修改共用这一份规则，避免两处漂移；失败返回 *ValidationError。
*/
func ValidateURL(rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", &ValidationError{Field: "url", Reason: "must not be empty"}
	}
	if len(rawURL) > MaxURLLength {
		return "", &ValidationError{Field: "url", Reason: fmt.Sprintf("longer than %d bytes", MaxURLLength)}
	}
	/*
		TrimSpace 只去掉首尾空白；url.Parse 对 path 和 query 里的空格很宽容，
		会悄悄接受，这里显式拒绝，保证存进库的都是写明白的 URL。
	*/
	if strings.ContainsFunc(rawURL, unicode.IsSpace) {
		return "", &ValidationError{Field: "url", Reason: "must not contain whitespace"}
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return "", &ValidationError{Field: "url", Reason: "invalid URL"}
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", &ValidationError{Field: "url", Reason: "only http and https are allowed"}
	}
	if u.Hostname() == "" {
		return "", &ValidationError{Field: "url", Reason: "missing host"}
	}
	return rawURL, nil
}

/*
ValidateExpiresAt 校验到期时间并返回 UTC 副本。
nil 表示永不过期；非 nil 时必须是将来的时间。
*/
func ValidateExpiresAt(expiresAt *time.Time) (*time.Time, error) {
	if expiresAt == nil {
		return nil, nil
	}
	// 存 UTC 副本。调用方之后改自己的 time.Time，不影响这条链接。
	t := expiresAt.UTC()
	if !t.After(time.Now()) {
		return nil, &ValidationError{Field: "expires_at", Reason: "must be in the future"}
	}
	return &t, nil
}

/*
NewLink 校验 rawURL 并构造一条尚未持久化的链接。
expiresAt 为 nil 表示永不过期；非 nil 时必须是将来的时间。
校验失败返回 *ValidationError，调用方可以用 errors.As 取出。
*/
func NewLink(rawURL string, expiresAt *time.Time) (*Link, error) {
	u, err := ValidateURL(rawURL)
	if err != nil {
		return nil, err
	}
	expires, err := ValidateExpiresAt(expiresAt)
	if err != nil {
		return nil, err
	}
	return &Link{URL: u, ExpiresAt: expires}, nil
}
