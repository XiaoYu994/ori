package analytics

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"ori/internal/analytics/click"
	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

const (
	// CodeAnalyticsDisabled 表示点击统计特性未启用，向 OpenAPI 契约暴露。
	CodeAnalyticsDisabled = "ANALYTICS_DISABLED"
	codeLinkNotFound      = "LINK_NOT_FOUND"
	codeLinkCodeAmbiguous = "LINK_CODE_AMBIGUOUS"
	codeInvalidDomainID   = "INVALID_DOMAIN_ID"
)

var sharedErrorMapper = console.NewErrorMapper(mapAnalyticsError)

func mapAnalyticsError(err error) (*httpx.APIError, bool) {
	switch {
	case errors.Is(err, link.ErrAnalyticsDisabled):
		return httpx.NewAPIError(http.StatusBadRequest, CodeAnalyticsDisabled, link.ErrAnalyticsDisabled.Error()), true
	case errors.Is(err, link.ErrNotFound):
		return httpx.NewAPIError(http.StatusNotFound, codeLinkNotFound, "link not found"), true
	case errors.Is(err, link.ErrAmbiguousCode):
		return httpx.NewAPIError(http.StatusConflict, codeLinkCodeAmbiguous, link.ErrAmbiguousCode.Error()), true
	default:
		return nil, false
	}
}

// StatsReader 定义单链点击统计查询所需的只读存储能力。
type StatsReader interface {
	Stats(ctx context.Context, tenantID int64, code string, opts StatsOptions) (*Stats, error)
}

type statsModule struct {
	stats StatsReader
}

// NewStatsModule 构造短链点击统计查询模块（GET /api/v1/links/{code}/stats）。
func NewStatsModule(stats StatsReader) console.Module {
	if stats == nil {
		return nil
	}
	return &statsModule{stats: stats}
}

func (m *statsModule) Name() string { return console.ModuleAnalytics }

func (m *statsModule) ErrorCodes() []string { return []string{CodeAnalyticsDisabled} }

func (m *statsModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *statsModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newStatsHandler(r.Logger, m.stats)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/links/{code}/stats", r.Console(identity.PermStatsRead, h.handleStats))
}

type statsHandler struct {
	logger *slog.Logger
	stats  StatsReader
}

func newStatsHandler(logger *slog.Logger, stats StatsReader) *statsHandler {
	return &statsHandler{
		logger: logger,
		stats:  stats,
	}
}

const (
	// defaultStatsDays 是日粒度默认范围：to - 7 天，两端所在整日都计入。
	defaultStatsDays = 7
	// maxStatsRange 是日粒度 from 到 to 的最大跨度，统计接口最多扫 90 天。
	maxStatsRange = 90 * 24 * time.Hour

	// defaultStatsHours 是小时粒度默认向前偏移：23 小时，加上 to 所在整点共 24 个小时桶。
	defaultStatsHours = 23
	// maxStatsHourlyRange 是小时粒度 from 到 to 的最大跨度（7 天 / 168 小时）。
	maxStatsHourlyRange = 168 * time.Hour
)

type statsDayResponse struct {
	Day       string `json:"day"`
	Clicks    int64  `json:"clicks"`
	BotClicks int64  `json:"bot_clicks"`
}

type statsHourResponse struct {
	Hour      string `json:"hour"`
	Clicks    int64  `json:"clicks"`
	BotClicks int64  `json:"bot_clicks"`
}

type statsVisitorsResponse struct {
	Day      string `json:"day"`
	Visitors int64  `json:"visitors"`
}

type statsReferrerResponse struct {
	Referrer string `json:"referrer"`
	Clicks   int64  `json:"clicks"`
}

type statsCountryResponse struct {
	Country string `json:"country"`
	Clicks  int64  `json:"clicks"`
}

type statsDeviceResponse struct {
	Device string `json:"device"`
	Clicks int64  `json:"clicks"`
}

type statsOSResponse struct {
	OS     string `json:"os"`
	Clicks int64  `json:"clicks"`
}

type statsBrowserResponse struct {
	Browser string `json:"browser"`
	Clicks  int64  `json:"clicks"`
}

type statsTriggerResponse struct {
	Trigger string `json:"trigger"`
	Clicks  int64  `json:"clicks"`
}

/*
linkStatsResponse 是统计接口的表示。
day 模式下 clicks 按天补零；hour 模式下 hourly_clicks 按整点补零；
devices、os、triggers 固定类别顺序补零；referrers、countries、browsers 按点击降序返回 Top N。
*/
type linkStatsResponse struct {
	Code           string                  `json:"code"`
	Granularity    StatsGranularity        `json:"granularity"`
	TotalClicks    int64                   `json:"total_clicks"`
	LastClickedAt  *time.Time              `json:"last_clicked_at,omitempty"`
	RangeClicks    int64                   `json:"range_clicks"`
	RangeBotClicks int64                   `json:"range_bot_clicks"`
	From           string                  `json:"from"`
	To             string                  `json:"to"`
	Clicks         []statsDayResponse      `json:"clicks,omitempty"`
	HourlyClicks   []statsHourResponse     `json:"hourly_clicks,omitempty"`
	Referrers      []statsReferrerResponse `json:"referrers"`
	Countries      []statsCountryResponse  `json:"countries"`
	Devices        []statsDeviceResponse   `json:"devices"`
	OS             []statsOSResponse       `json:"os"`
	Browsers       []statsBrowserResponse  `json:"browsers"`
	Triggers       []statsTriggerResponse  `json:"triggers"`
	DailyVisitors  []statsVisitorsResponse `json:"daily_visitors"`
	UniqueVisitors int64                   `json:"unique_visitors"`
}

/*
handleStats 返回一条链接的日/小时趋势、Bot 计数、Top 来源/国家/浏览器、固定维度分布和每日访客。
查询参数 granularity 取 day（默认）或 hour；from、to 为 RFC3339。
过期链接可以看，已删除或其他租户的链接返回 404。
*/
func (h *statsHandler) handleStats(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "analytics.link_stats")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	code := r.PathValue("code")
	if !link.ValidLookupCode(code) {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusNotFound, codeLinkNotFound, "link not found")
		return
	}
	logx.SetResource(r.Context(), "link", code)

	opts, err := parseStatsOptions(r, time.Now().UTC())
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "parse link stats", err)
		return
	}
	logx.AddAttrs(r.Context(),
		slog.String("granularity", string(opts.Granularity)),
		slog.Int("range_days", daysBetween(link.DayStart(opts.From), link.DayStart(opts.To))),
	)

	stats, err := h.stats.Stats(r.Context(), p.Tenant.ID, code, opts)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "link stats", err, "code", code)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newLinkStatsResponse(stats))
}

func parseStatsOptions(r *http.Request, now time.Time) (StatsOptions, error) {
	query := r.URL.Query()
	var domainID *int64
	if raw := query.Get("domain_id"); raw != "" {
		id, ok := console.ParseNonNegativeInt64(raw)
		if !ok {
			return StatsOptions{}, console.InvalidFieldError(codeInvalidDomainID, "invalid domain_id", "domain_id")
		}
		domainID = &id
	}
	granularity, err := parseStatsGranularity(query.Get("granularity"))
	if err != nil {
		return StatsOptions{}, err
	}
	if granularity == StatsGranularityHour {
		from, to, err := parseHourlyStatsRange(query.Get("from"), query.Get("to"), now)
		if err != nil {
			return StatsOptions{}, err
		}
		return StatsOptions{DomainID: domainID, From: from, To: to, Granularity: granularity}, nil
	}
	from, to, err := parseDailyStatsRange(query.Get("from"), query.Get("to"), now)
	if err != nil {
		return StatsOptions{}, err
	}
	return StatsOptions{DomainID: domainID, From: from, To: to, Granularity: granularity}, nil
}

func parseStatsGranularity(raw string) (StatsGranularity, error) {
	switch raw {
	case "", string(StatsGranularityDay):
		return StatsGranularityDay, nil
	case string(StatsGranularityHour):
		return StatsGranularityHour, nil
	default:
		return "", console.InvalidRequestError("invalid granularity")
	}
}

func parseDailyStatsRange(rawFrom, rawTo string, now time.Time) (time.Time, time.Time, error) {
	to, hasTo, err := parseAlignedTimeParam(rawTo, "to", link.DayStart)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	from, hasFrom, err := parseAlignedTimeParam(rawFrom, "from", link.DayStart)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}

	if !hasTo {
		to = link.DayStart(now)
	}
	if !hasFrom {
		from = to.AddDate(0, 0, -defaultStatsDays)
	}
	if from.After(to) {
		return time.Time{}, time.Time{}, console.InvalidRequestError("from must not be after to")
	}
	if to.Sub(from) > maxStatsRange {
		return time.Time{}, time.Time{}, console.InvalidRequestError("range must not exceed 90 days")
	}
	return from, to, nil
}

func parseHourlyStatsRange(rawFrom, rawTo string, now time.Time) (time.Time, time.Time, error) {
	to, hasTo, err := parseAlignedTimeParam(rawTo, "to", link.HourStart)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	from, hasFrom, err := parseAlignedTimeParam(rawFrom, "from", link.HourStart)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}

	if !hasTo {
		to = link.HourStart(now)
	}
	if !hasFrom {
		from = to.Add(-defaultStatsHours * time.Hour)
	}
	if from.After(to) {
		return time.Time{}, time.Time{}, console.InvalidRequestError("from must not be after to")
	}
	if to.Sub(from) > maxStatsHourlyRange {
		return time.Time{}, time.Time{}, console.InvalidRequestError("range must not exceed 168 hours")
	}
	return from, to, nil
}

/*
parseAlignedTimeParam 把 RFC3339 时间按 align 归一到 UTC 天或小时起点。
第二个返回值表示参数是否出现，不用零值判断。
*/
func parseAlignedTimeParam(raw, name string, align func(time.Time) time.Time) (time.Time, bool, error) {
	if raw == "" {
		return time.Time{}, false, nil
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false, console.InvalidRequestError("invalid " + name)
	}
	return align(at), true, nil
}

// newLinkStatsResponse 把领域结果补零成 API 表示。
func newLinkStatsResponse(stats *Stats) linkStatsResponse {
	granularity := stats.Granularity
	if granularity == "" {
		granularity = StatsGranularityDay
	}

	fromDay := link.DayStart(stats.From)
	toDay := link.DayStart(stats.To)
	dayCount := daysBetween(fromDay, toDay)

	deviceCategories := click.DeviceCategories()
	osCategories := click.OSCategories()
	triggerCategories := click.TriggerCategories()

	resp := linkStatsResponse{
		Code:           stats.Code,
		Granularity:    granularity,
		TotalClicks:    stats.TotalClicks,
		LastClickedAt:  stats.LastClickedAt,
		RangeClicks:    stats.RangeClicks,
		RangeBotClicks: stats.RangeBotClicks,
		From:           stats.From.Format(time.RFC3339),
		To:             stats.To.Format(time.RFC3339),
		Referrers:      make([]statsReferrerResponse, 0, len(stats.Referrers)),
		Countries:      make([]statsCountryResponse, 0, len(stats.Countries)),
		Devices:        make([]statsDeviceResponse, 0, len(deviceCategories)),
		OS:             make([]statsOSResponse, 0, len(osCategories)),
		Browsers:       make([]statsBrowserResponse, 0, len(stats.Browsers)),
		Triggers:       make([]statsTriggerResponse, 0, len(triggerCategories)),
		DailyVisitors:  make([]statsVisitorsResponse, 0, dayCount),
		UniqueVisitors: stats.UniqueVisitors,
	}

	if granularity == StatsGranularityHour {
		fromHour := link.HourStart(stats.From)
		toHour := link.HourStart(stats.To)
		hourlyByHour := make(map[int64]HourClicks, len(stats.HourlyClicks))
		for _, h := range stats.HourlyClicks {
			hourlyByHour[link.HourStart(h.Hour).Unix()] = h
		}
		resp.HourlyClicks = make([]statsHourResponse, 0, hoursBetween(fromHour, toHour))
		for h := fromHour; !h.After(toHour); h = h.Add(time.Hour) {
			bucket := hourlyByHour[h.Unix()]
			resp.HourlyClicks = append(resp.HourlyClicks, statsHourResponse{
				Hour:      h.Format(time.RFC3339),
				Clicks:    bucket.Clicks,
				BotClicks: bucket.BotClicks,
			})
		}
	} else {
		clicksByDay := make(map[string]DayClicks, len(stats.Clicks))
		for _, day := range stats.Clicks {
			clicksByDay[day.Day.Format("2006-01-02")] = day
		}
		resp.Clicks = make([]statsDayResponse, 0, dayCount)
		for day := fromDay; !day.After(toDay); day = day.AddDate(0, 0, 1) {
			key := day.Format("2006-01-02")
			bucket := clicksByDay[key]
			resp.Clicks = append(resp.Clicks, statsDayResponse{
				Day:       key,
				Clicks:    bucket.Clicks,
				BotClicks: bucket.BotClicks,
			})
		}
	}

	visitorsByDay := make(map[string]int64, len(stats.DailyVisitors))
	for _, day := range stats.DailyVisitors {
		visitorsByDay[day.Day.Format("2006-01-02")] = day.Visitors
	}
	for day := fromDay; !day.After(toDay); day = day.AddDate(0, 0, 1) {
		key := day.Format("2006-01-02")
		resp.DailyVisitors = append(resp.DailyVisitors, statsVisitorsResponse{Day: key, Visitors: visitorsByDay[key]})
	}

	for _, ref := range stats.Referrers {
		resp.Referrers = append(resp.Referrers, statsReferrerResponse{Referrer: ref.Value, Clicks: ref.Clicks})
	}
	for _, c := range stats.Countries {
		resp.Countries = append(resp.Countries, statsCountryResponse{Country: c.Value, Clicks: c.Clicks})
	}
	for _, b := range stats.Browsers {
		resp.Browsers = append(resp.Browsers, statsBrowserResponse{Browser: b.Value, Clicks: b.Clicks})
	}

	deviceCounts := dimensionCountMap(stats.Devices)
	for _, category := range deviceCategories {
		resp.Devices = append(resp.Devices, statsDeviceResponse{Device: category, Clicks: deviceCounts[category]})
	}

	osCounts := dimensionCountMap(stats.OS)
	for _, category := range osCategories {
		resp.OS = append(resp.OS, statsOSResponse{OS: category, Clicks: osCounts[category]})
	}

	triggerCounts := dimensionCountMap(stats.Triggers)
	for _, category := range triggerCategories {
		resp.Triggers = append(resp.Triggers, statsTriggerResponse{Trigger: category, Clicks: triggerCounts[category]})
	}

	return resp
}

func dimensionCountMap(items []DimensionCount) map[string]int64 {
	m := make(map[string]int64, len(items))
	for _, item := range items {
		m[item.Value] = item.Clicks
	}
	return m
}

// daysBetween 返回闭区间 [from, to] 的天数，用来预分配切片。
func daysBetween(from, to time.Time) int {
	if to.Before(from) {
		return 0
	}
	return int(to.Sub(from)/(24*time.Hour)) + 1
}

// hoursBetween 返回闭区间 [from, to] 的小时桶数，用来预分配切片。
func hoursBetween(from, to time.Time) int {
	if to.Before(from) {
		return 0
	}
	return int(to.Sub(from)/time.Hour) + 1
}
