package linkapi

import (
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ori/internal/console"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

/*
listLinksResponse 是列表响应。没有下一页时省略 next_cursor。
游标对客户端不透明，服务端按 sort 解码成对应的字段组合。
*/
type listLinksResponse struct {
	Items      []linkResponse `json:"items"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

/*
handleList 返回当前租户的链接，未传 status 时包含已过期、已停用和已封禁的链接，固定降序；
当 trashed=true 时独立列出回收站（按 deleted_at DESC, id DESC 排序，不支持 status 与按点击排序）。
*/
func (h *linkHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.list")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	opts, err := parseListOptions(r, p.Tenant.ID, h.analyticsEnabled)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "parse list links", err)
		return
	}
	pageLimit := opts.Limit - 1

	// 多要一条用来判断有没有下一页，不额外查询总数。
	items, err := h.admin.List(r.Context(), opts)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "list links", err)
		return
	}

	resp := listLinksResponse{Items: make([]linkResponse, 0, min(len(items), pageLimit))}
	hasNext := len(items) > pageLimit
	if hasNext {
		items = items[:pageLimit]
	}
	for _, item := range items {
		resp.Items = append(resp.Items, newLinkResponse(item, h.analyticsEnabled))
	}
	if hasNext {
		resp.NextCursor = encodeListCursor(opts.Trashed, opts.Sort, items[len(items)-1])
	}
	logx.AddAttrs(r.Context(),
		slog.Int("rows", len(resp.Items)),
		slog.String("sort", string(opts.Sort)),
		slog.Bool("trashed", opts.Trashed),
	)
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

type linkFilterOptions struct {
	DomainID *int64
	Trashed  bool
	Status   link.Status
	Query    string
	TagIDs   []int64
	TagMode  link.TagMatchMode
}

func parseOptionalDomainID(raw string) (*int64, error) {
	if raw == "" {
		return nil, nil
	}
	id, ok := console.ParseNonNegativeInt64(raw)
	if !ok {
		return nil, console.InvalidFieldError(console.CodeInvalidDomainID, "invalid domain_id", "domain_id")
	}
	return &id, nil
}

func parseLinkFilterOptions(query url.Values) (linkFilterOptions, error) {
	domainID, err := parseOptionalDomainID(query.Get("domain_id"))
	if err != nil {
		return linkFilterOptions{}, err
	}

	var trashed bool
	if raw := query.Get("trashed"); raw != "" {
		switch raw {
		case "true", "1":
			trashed = true
		case "false", "0":
			trashed = false
		default:
			return linkFilterOptions{}, console.InvalidRequestError("invalid trashed")
		}
	}

	var status link.Status
	if raw := query.Get("status"); raw != "" {
		if trashed {
			return linkFilterOptions{}, console.InvalidRequestError("status is not supported for trashed links")
		}
		s := link.Status(raw)
		if !s.Valid() {
			return linkFilterOptions{}, console.InvalidRequestError("invalid status")
		}
		status = s
	}

	q, err := link.NormalizeSearchQuery(query.Get("q"))
	if err != nil {
		return linkFilterOptions{}, console.InvalidRequestError("invalid q")
	}

	tagIDs, err := parseListTagIDs(query["tag_id"])
	if err != nil {
		return linkFilterOptions{}, err
	}

	var tagMode link.TagMatchMode
	if raw := query.Get("tag_mode"); raw != "" {
		m := link.TagMatchMode(raw)
		if !m.Valid() {
			return linkFilterOptions{}, console.InvalidRequestError("invalid tag_mode")
		}
		tagMode = m
	}

	return linkFilterOptions{
		DomainID: domainID,
		Trashed:  trashed,
		Status:   status,
		Query:    q,
		TagIDs:   tagIDs,
		TagMode:  tagMode,
	}, nil
}

// parseListOptions 解析 limit、trashed、sort、status、q 和 cursor；Limit 已经加一，用来判断有没有下一页。
func parseListOptions(r *http.Request, tenantID int64, analyticsEnabled bool) (link.ListOptions, error) {
	query := r.URL.Query()

	pageLimit := console.DefaultListLimit
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > console.MaxListLimit {
			return link.ListOptions{}, console.InvalidRequestError("invalid limit")
		}
		pageLimit = n
	}

	filters, err := parseLinkFilterOptions(query)
	if err != nil {
		return link.ListOptions{}, err
	}

	sort := link.SortID
	if raw := query.Get("sort"); raw != "" {
		switch link.Sort(raw) {
		case link.SortID:
			sort = link.SortID
		case link.SortClicks, link.SortClicksToday, link.SortUniqueVisitors:
			if filters.Trashed {
				return link.ListOptions{}, console.InvalidRequestError("sort is not supported for trashed links")
			}
			if !analyticsEnabled {
				return link.ListOptions{}, link.ErrAnalyticsDisabled
			}
			sort = link.Sort(raw)
		default:
			return link.ListOptions{}, console.InvalidRequestError("invalid sort")
		}
	}

	cursor, err := decodeListCursor(query.Get("cursor"), filters.Trashed, sort)
	if err != nil {
		return link.ListOptions{}, err
	}

	return link.ListOptions{
		TenantID: tenantID,
		DomainID: filters.DomainID,
		Limit:    pageLimit + 1,
		Sort:     sort,
		Cursor:   cursor,
		Status:   filters.Status,
		Query:    filters.Query,
		Trashed:  filters.Trashed,
		TagIDs:   filters.TagIDs,
		TagMode:  filters.TagMode,
	}, nil
}

func parseListTagIDs(rawValues []string) ([]int64, error) {
	if len(rawValues) == 0 {
		return nil, nil
	}
	if len(rawValues) == 1 && rawValues[0] == "" {
		return nil, nil
	}
	var ids []int64
	for _, raw := range rawValues {
		parts := strings.Split(raw, ",")
		for _, part := range parts {
			id, ok := console.ParsePositiveInt64(part)
			if !ok {
				return nil, console.InvalidRequestError("invalid tag_id")
			}
			ids = append(ids, id)
		}
	}
	norm, err := link.NormalizeTagIDs(ids, link.MaxTagFilterIDs)
	if err != nil {
		return nil, console.InvalidRequestError("invalid tag_id")
	}
	return norm, nil
}

/*
encodeListCursor 把上一页最后一条的排序键编成字符串。
trashed=true 时是 "<deleted_at_unix_nano>:<id>"；sort=id 时是 id；其他排序是 "<排序值>:<id>"。
*/
func encodeListCursor(trashed bool, sort link.Sort, last link.AdminLink) string {
	if trashed && last.DeletedAt != nil {
		return strconv.FormatInt(last.DeletedAt.UTC().UnixNano(), 10) + ":" + strconv.FormatInt(last.ID, 10)
	}
	switch sort {
	case link.SortClicks:
		return strconv.FormatInt(last.Clicks, 10) + ":" + strconv.FormatInt(last.ID, 10)
	case link.SortClicksToday:
		return strconv.FormatInt(last.ClicksToday, 10) + ":" + strconv.FormatInt(last.ID, 10)
	case link.SortUniqueVisitors:
		return strconv.FormatInt(last.UniqueVisitors, 10) + ":" + strconv.FormatInt(last.ID, 10)
	default:
		return strconv.FormatInt(last.ID, 10)
	}
}

/*
decodeListCursor 按 sort 或 trashed 解析游标，空字符串表示第一页。
非法游标返回 400；游标格式必须与当前列表模式对应。
*/
func decodeListCursor(raw string, trashed bool, sort link.Sort) (*link.ListCursor, error) {
	if raw == "" {
		return nil, nil
	}
	if trashed {
		tsPart, idPart, ok := strings.Cut(raw, ":")
		if !ok {
			return nil, console.InvalidRequestError("invalid cursor")
		}
		tsNano, ok := console.ParseNonNegativeInt64(tsPart)
		if !ok || tsNano <= 0 {
			return nil, console.InvalidRequestError("invalid cursor")
		}
		id, ok := console.ParseNonNegativeInt64(idPart)
		if !ok || id <= 0 {
			return nil, console.InvalidRequestError("invalid cursor")
		}
		deletedAt := time.Unix(0, tsNano).UTC()
		return &link.ListCursor{ID: id, DeletedAt: &deletedAt}, nil
	}

	switch sort {
	case link.SortID:
		id, ok := console.ParseNonNegativeInt64(raw)
		if !ok || id <= 0 {
			return nil, console.InvalidRequestError("invalid cursor")
		}
		return &link.ListCursor{ID: id}, nil

	case link.SortClicks, link.SortClicksToday, link.SortUniqueVisitors:
		keyPart, idPart, ok := strings.Cut(raw, ":")
		if !ok {
			return nil, console.InvalidRequestError("invalid cursor")
		}
		key, ok := console.ParseNonNegativeInt64(keyPart)
		if !ok {
			return nil, console.InvalidRequestError("invalid cursor")
		}
		id, ok := console.ParseNonNegativeInt64(idPart)
		if !ok || id <= 0 {
			return nil, console.InvalidRequestError("invalid cursor")
		}
		switch sort {
		case link.SortClicks:
			return &link.ListCursor{ID: id, Clicks: key}, nil
		case link.SortClicksToday:
			return &link.ListCursor{ID: id, ClicksToday: key}, nil
		case link.SortUniqueVisitors:
			return &link.ListCursor{ID: id, UniqueVisitors: key}, nil
		}
	}
	return nil, console.InvalidRequestError("invalid sort")
}
