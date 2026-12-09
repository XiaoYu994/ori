package analytics

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"ori/internal/analytics/click"
	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// OverviewReader 定义组织级宏观数据看板接口所需的只读存储能力。
type OverviewReader interface {
	OrgOverview(ctx context.Context, tenantID int64, opts OrgOverviewOptions) (*OrgOverview, error)
}

type overviewModule struct {
	overview OverviewReader
}

// NewOverviewModule 构造组织级宏观数据看板模块（GET /api/v1/analytics/overview，受 FEATURE_ANALYTICS 控制）。
func NewOverviewModule(overview OverviewReader) console.Module {
	if overview == nil {
		return nil
	}
	return &overviewModule{overview: overview}
}

func (m *overviewModule) Name() string { return console.ModuleOverview }

func (m *overviewModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *overviewModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newOverviewHandler(r.Logger, m.overview)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/analytics/overview", r.Console(identity.PermStatsRead, h.handleOverview))
}

type overviewHandler struct {
	logger   *slog.Logger
	overview OverviewReader
}

func newOverviewHandler(logger *slog.Logger, overview OverviewReader) *overviewHandler {
	return &overviewHandler{
		logger:   logger,
		overview: overview,
	}
}

type orgOverviewSummaryResponse struct {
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

type orgOverviewDayResponse struct {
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

type orgOverviewDimensionItemResponse struct {
	Value          string `json:"value"`
	Clicks         int64  `json:"clicks"`
	PreviousClicks int64  `json:"previous_clicks"`
}

type orgOverviewDimensionsResponse struct {
	ReferrersTotal int64                              `json:"referrers_total"`
	CountriesTotal int64                              `json:"countries_total"`
	BrowsersTotal  int64                              `json:"browsers_total"`
	DevicesTotal   int64                              `json:"devices_total"`
	OSTotal        int64                              `json:"os_total"`
	TriggersTotal  int64                              `json:"triggers_total"`
	Referrers      []orgOverviewDimensionItemResponse `json:"referrers"`
	Countries      []orgOverviewDimensionItemResponse `json:"countries"`
	Devices        []orgOverviewDimensionItemResponse `json:"devices"`
	OS             []orgOverviewDimensionItemResponse `json:"os"`
	Browsers       []orgOverviewDimensionItemResponse `json:"browsers"`
	Triggers       []orgOverviewDimensionItemResponse `json:"triggers"`
}

type overviewLinkTagResponse struct {
	ID    int64         `json:"id"`
	Name  string        `json:"name"`
	Color link.TagColor `json:"color"`
}

type orgOverviewTopLinkResponse struct {
	Rank              int                       `json:"rank"`
	Code              string                    `json:"code"`
	DomainID          *int64                    `json:"domain_id,omitempty"`
	DomainHost        string                    `json:"domain_host,omitempty"`
	URL               string                    `json:"url"`
	Title             string                    `json:"title,omitempty"`
	Status            link.Status               `json:"status"`
	BanReason         string                    `json:"ban_reason,omitempty"`
	Clicks            int64                     `json:"clicks"`
	BotClicks         int64                     `json:"bot_clicks"`
	PreviousClicks    int64                     `json:"previous_clicks"`
	PreviousBotClicks int64                     `json:"previous_bot_clicks"`
	ClicksChangePct   *float64                  `json:"clicks_change_pct,omitempty"`
	TotalClicks       int64                     `json:"total_clicks"`
	LastClickedAt     *time.Time                `json:"last_clicked_at,omitempty"`
	Tags              []overviewLinkTagResponse `json:"tags"`
}

type orgOverviewTagResponse struct {
	Rank              int           `json:"rank"`
	ID                int64         `json:"id"`
	Name              string        `json:"name"`
	Color             link.TagColor `json:"color"`
	LinkCount         int64         `json:"link_count"`
	ActiveLinkCount   int64         `json:"active_link_count"`
	Clicks            int64         `json:"clicks"`
	BotClicks         int64         `json:"bot_clicks"`
	PreviousClicks    int64         `json:"previous_clicks"`
	PreviousBotClicks int64         `json:"previous_bot_clicks"`
	ClicksChangePct   *float64      `json:"clicks_change_pct,omitempty"`
}

type orgOverviewUntaggedResponse struct {
	LinkCount         int64    `json:"link_count"`
	ActiveLinkCount   int64    `json:"active_link_count"`
	Clicks            int64    `json:"clicks"`
	BotClicks         int64    `json:"bot_clicks"`
	PreviousClicks    int64    `json:"previous_clicks"`
	PreviousBotClicks int64    `json:"previous_bot_clicks"`
	ClicksChangePct   *float64 `json:"clicks_change_pct,omitempty"`
}

type orgOverviewResponse struct {
	Days         int                           `json:"days"`
	From         string                        `json:"from"`
	To           string                        `json:"to"`
	PreviousFrom string                        `json:"previous_from"`
	PreviousTo   string                        `json:"previous_to"`
	Summary      orgOverviewSummaryResponse    `json:"summary"`
	Daily        []orgOverviewDayResponse      `json:"daily"`
	Dimensions   orgOverviewDimensionsResponse `json:"dimensions"`
	TopLinks     []orgOverviewTopLinkResponse  `json:"top_links"`
	Tags         []orgOverviewTagResponse      `json:"tags"`
	Untagged     orgOverviewUntaggedResponse   `json:"untagged"`
}

func (h *overviewHandler) handleOverview(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "analytics.overview")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	days, err := parseOverviewDays(r.URL.Query().Get("days"))
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "parse org overview", err)
		return
	}
	logx.AddAttrs(r.Context(), slog.Int("range_days", days))

	overview, err := h.overview.OrgOverview(r.Context(), p.Tenant.ID, OrgOverviewOptions{
		Days: days,
		Now:  time.Now().UTC(),
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "org overview", err)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newOrgOverviewResponse(overview))
}

func parseOverviewDays(raw string) (int, error) {
	if raw == "" {
		return DefaultOverviewDays, nil
	}
	days, err := strconv.Atoi(raw)
	if err != nil {
		return 0, console.InvalidFieldError(console.CodeInvalidRequest, "days must be one of 7, 30, 90", "days")
	}
	if err := ValidateOverviewDays(days); err != nil {
		return 0, console.InvalidFieldError(console.CodeInvalidRequest, "days must be one of 7, 30, 90", "days")
	}
	return days, nil
}

func newOrgOverviewResponse(o *OrgOverview) orgOverviewResponse {
	resp := orgOverviewResponse{
		Days:         o.Days,
		From:         link.DayKey(o.From),
		To:           link.DayKey(o.To),
		PreviousFrom: link.DayKey(o.PreviousFrom),
		PreviousTo:   link.DayKey(o.PreviousTo),
		Summary: orgOverviewSummaryResponse{
			Clicks:                  o.Summary.Clicks,
			BotClicks:               o.Summary.BotClicks,
			PreviousClicks:          o.Summary.PreviousClicks,
			PreviousBotClicks:       o.Summary.PreviousBotClicks,
			ClicksChangePct:         o.Summary.ClicksChangePct,
			HumanClicksChangePct:    o.Summary.HumanClicksChangePct,
			UniqueVisitors:          o.Summary.UniqueVisitors,
			PreviousUniqueVisitors:  o.Summary.PreviousUniqueVisitors,
			UniqueVisitorsChangePct: o.Summary.UniqueVisitorsChangePct,
			TotalLinks:              o.Summary.TotalLinks,
			ActiveLinks:             o.Summary.ActiveLinks,
			DisabledLinks:           o.Summary.DisabledLinks,
			ExpiredLinks:            o.Summary.ExpiredLinks,
			BannedLinks:             o.Summary.BannedLinks,
			LinkUsage:               o.Summary.LinkUsage,
			LinkQuota:               o.Summary.LinkQuota,
		},
		Daily: make([]orgOverviewDayResponse, 0, len(o.Daily)),
		Dimensions: orgOverviewDimensionsResponse{
			ReferrersTotal: o.Dimensions.ReferrersTotal,
			CountriesTotal: o.Dimensions.CountriesTotal,
			BrowsersTotal:  o.Dimensions.BrowsersTotal,
			DevicesTotal:   o.Dimensions.DevicesTotal,
			OSTotal:        o.Dimensions.OSTotal,
			TriggersTotal:  o.Dimensions.TriggersTotal,
			Referrers:      mapOverviewDimensions(o.Dimensions.Referrers),
			Countries:      mapOverviewDimensions(o.Dimensions.Countries),
			Devices:        zeroFillOverviewDimensions(click.DeviceCategories(), o.Dimensions.Devices),
			OS:             zeroFillOverviewDimensions(click.OSCategories(), o.Dimensions.OS),
			Browsers:       mapOverviewDimensions(o.Dimensions.Browsers),
			Triggers:       zeroFillOverviewDimensions(click.TriggerCategories(), o.Dimensions.Triggers),
		},
		TopLinks: make([]orgOverviewTopLinkResponse, 0, len(o.TopLinks)),
		Tags:     make([]orgOverviewTagResponse, 0, len(o.Tags)),
		Untagged: orgOverviewUntaggedResponse{
			LinkCount:         o.Untagged.LinkCount,
			ActiveLinkCount:   o.Untagged.ActiveLinkCount,
			Clicks:            o.Untagged.Clicks,
			BotClicks:         o.Untagged.BotClicks,
			PreviousClicks:    o.Untagged.PreviousClicks,
			PreviousBotClicks: o.Untagged.PreviousBotClicks,
			ClicksChangePct:   o.Untagged.ClicksChangePct,
		},
	}

	for _, d := range o.Daily {
		resp.Daily = append(resp.Daily, orgOverviewDayResponse{
			Day:               link.DayKey(d.Day),
			Clicks:            d.Clicks,
			BotClicks:         d.BotClicks,
			Visitors:          d.Visitors,
			PreviousDay:       link.DayKey(d.PreviousDay),
			PreviousClicks:    d.PreviousClicks,
			PreviousBotClicks: d.PreviousBotClicks,
			PreviousVisitors:  d.PreviousVisitors,
			MA7Clicks:         d.MA7Clicks,
			MA7HumanClicks:    d.MA7HumanClicks,
		})
	}

	for _, tl := range o.TopLinks {
		tags := make([]overviewLinkTagResponse, 0, len(tl.Tags))
		for _, t := range tl.Tags {
			tags = append(tags, overviewLinkTagResponse{
				ID:    t.ID,
				Name:  t.Name,
				Color: t.Color,
			})
		}
		resp.TopLinks = append(resp.TopLinks, orgOverviewTopLinkResponse{
			Rank:              tl.Rank,
			Code:              tl.Code,
			DomainID:          tl.DomainID,
			DomainHost:        tl.DomainHost,
			URL:               tl.URL,
			Title:             tl.Title,
			Status:            tl.Status,
			BanReason:         string(tl.BanReason),
			Clicks:            tl.Clicks,
			BotClicks:         tl.BotClicks,
			PreviousClicks:    tl.PreviousClicks,
			PreviousBotClicks: tl.PreviousBotClicks,
			ClicksChangePct:   tl.ClicksChangePct,
			TotalClicks:       tl.TotalClicks,
			LastClickedAt:     tl.LastClickedAt,
			Tags:              tags,
		})
	}

	for _, tg := range o.Tags {
		resp.Tags = append(resp.Tags, orgOverviewTagResponse(tg))
	}

	return resp
}

func mapOverviewDimensions(items []OrgOverviewDimensionItem) []orgOverviewDimensionItemResponse {
	out := make([]orgOverviewDimensionItemResponse, 0, len(items))
	for _, item := range items {
		out = append(out, orgOverviewDimensionItemResponse(item))
	}
	return out
}

func zeroFillOverviewDimensions(categories []string, items []OrgOverviewDimensionItem) []orgOverviewDimensionItemResponse {
	byValue := make(map[string]OrgOverviewDimensionItem, len(items))
	for _, item := range items {
		byValue[item.Value] = item
	}
	out := make([]orgOverviewDimensionItemResponse, 0, len(categories))
	for _, cat := range categories {
		item := byValue[cat]
		out = append(out, orgOverviewDimensionItemResponse{
			Value:          cat,
			Clicks:         item.Clicks,
			PreviousClicks: item.PreviousClicks,
		})
	}
	return out
}
