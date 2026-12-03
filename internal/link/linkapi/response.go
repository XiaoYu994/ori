package linkapi

import (
	"strconv"
	"time"

	"ori/internal/link"
)

type linkCreatorResponse struct {
	ID    int64  `json:"id"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

type linkTagResponse struct {
	ID    int64         `json:"id"`
	Name  string        `json:"name"`
	Color link.TagColor `json:"color"`
}

/*
linkResponse 是管理接口统一的链接表示：创建、详情、修改和列表项都用它。
title、expires_at、disabled_at、deleted_at、banned_at、ban_reason、created_by、tags 和 last_clicked_at 为空时省略；
version 总是有（默认 >= 1）；status 总是有，按 banned、disabled、expired、active 的优先级派生。
ban_source 只给平台看，不对外。
启用 analytics 模块时 clicks、clicks_today 和 unique_visitors 总是输出（包括 0），last_clicked_at 有值时输出；
关闭 analytics 模块时指针留空，JSON 省略这些字段，不伪造 0。
*/
type linkResponse struct {
	Code           string               `json:"code"`
	DomainID       *int64               `json:"domain_id,omitempty"`
	DomainHost     string               `json:"domain_host,omitempty"`
	ShortPath      string               `json:"short_path"`
	URL            string               `json:"url"`
	Title          string               `json:"title,omitempty"`
	Version        int                  `json:"version"`
	Status         link.Status          `json:"status"`
	ExpiresAt      *time.Time           `json:"expires_at,omitempty"`
	DisabledAt     *time.Time           `json:"disabled_at,omitempty"`
	DeletedAt      *time.Time           `json:"deleted_at,omitempty"`
	BannedAt       *time.Time           `json:"banned_at,omitempty"`
	BanReason      string               `json:"ban_reason,omitempty"`
	CreatedAt      time.Time            `json:"created_at"`
	CreatedBy      *linkCreatorResponse `json:"created_by,omitempty"`
	Tags           []linkTagResponse    `json:"tags,omitempty"`
	Clicks         *int64               `json:"clicks,omitempty"`
	ClicksToday    *int64               `json:"clicks_today,omitempty"`
	UniqueVisitors *int64               `json:"unique_visitors,omitempty"`
	LastClickedAt  *time.Time           `json:"last_clicked_at,omitempty"`
}

func formatLinkETag(version int) string {
	return `"v` + strconv.Itoa(max(version, 1)) + `"`
}

func newLinkResponse(l link.AdminLink, includeAnalytics bool) linkResponse {
	version := max(l.Version, 1)
	resp := linkResponse{
		Code:       l.Code,
		DomainID:   l.DomainID,
		DomainHost: l.DomainHost,
		ShortPath:  l.ShortPath(),
		URL:        l.URL,
		Title:      l.Title,
		Version:    version,
		Status:     l.Status(time.Now()),
		ExpiresAt:  l.ExpiresAt,
		DisabledAt: l.DisabledAt,
		DeletedAt:  l.DeletedAt,
		CreatedAt:  l.CreatedAt,
	}
	if l.Creator != nil {
		resp.CreatedBy = &linkCreatorResponse{
			ID:    l.Creator.ID,
			Name:  l.Creator.Name,
			Email: l.Creator.Email,
		}
	} else if l.CreatedBy != nil {
		resp.CreatedBy = &linkCreatorResponse{ID: *l.CreatedBy}
	}
	if len(l.Tags) > 0 {
		resp.Tags = make([]linkTagResponse, len(l.Tags))
		for i, t := range l.Tags {
			resp.Tags[i] = linkTagResponse{
				ID:    t.ID,
				Name:  t.Name,
				Color: t.Color,
			}
		}
	}
	if includeAnalytics {
		clicks := l.Clicks
		clicksToday := l.ClicksToday
		uv := l.UniqueVisitors
		resp.Clicks = &clicks
		resp.ClicksToday = &clicksToday
		resp.UniqueVisitors = &uv
		resp.LastClickedAt = l.LastClickedAt
	}
	if l.Ban != nil {
		resp.BannedAt = &l.Ban.At
		resp.BanReason = string(l.Ban.Reason)
	}
	return resp
}

// newCreatedLinkResponse 把刚创建的 Link 转成响应；启用统计时点击数为 0，关闭时省略统计字段。
func newCreatedLinkResponse(l *link.Link, creator *link.Creator, includeAnalytics bool) linkResponse {
	return newLinkResponse(link.AdminLink{Link: *l, Creator: creator}, includeAnalytics)
}
