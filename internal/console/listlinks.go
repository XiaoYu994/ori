package console

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"shortlink/internal/httpx"
	"shortlink/internal/link"
)

const (
	defaultListLimit = 20
	maxListLimit     = 100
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
func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}
	p, ok := principalOrInternalError(s.logger, w, r)
	if !ok {
		return
	}

	analyticsEnabled := s.hasModule(ModuleAnalytics)
	opts, err := parseListOptions(r, p.Tenant.ID, analyticsEnabled)
	if err != nil {
		httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, err.Error())
		return
	}
	pageLimit := opts.Limit - 1

	// 多要一条用来判断有没有下一页，不额外查询总数。
	items, err := s.admin.List(r.Context(), opts)
	if err != nil {
		if errors.Is(err, link.ErrAnalyticsDisabled) {
			httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, link.ErrAnalyticsDisabled.Error())
			return
		}
		httpx.HandleStoreError(s.logger, w, r, "list links", err)
		return
	}

	resp := listLinksResponse{Items: make([]linkResponse, 0, min(len(items), pageLimit))}
	hasNext := len(items) > pageLimit
	if hasNext {
		items = items[:pageLimit]
	}
	for _, item := range items {
		resp.Items = append(resp.Items, newLinkResponse(item, analyticsEnabled))
	}
	if hasNext {
		resp.NextCursor = encodeListCursor(opts.Trashed, opts.Sort, items[len(items)-1])
	}
	httpx.WriteJSON(s.logger, r.Context(), w, http.StatusOK, resp)
}

// parseListOptions 解析 limit、trashed、sort、status、q 和 cursor；Limit 已经加一，用来判断有没有下一页。
func parseListOptions(r *http.Request, tenantID int64, analyticsEnabled bool) (link.ListOptions, error) {
	query := r.URL.Query()

	pageLimit := defaultListLimit
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > maxListLimit {
			return link.ListOptions{}, badRequestError("invalid limit")
		}
		pageLimit = n
	}

	var trashed bool
	if raw := query.Get("trashed"); raw != "" {
		switch raw {
		case "true", "1":
			trashed = true
		case "false", "0":
			trashed = false
		default:
			return link.ListOptions{}, badRequestError("invalid trashed")
		}
	}

	sort := link.SortID
	if raw := query.Get("sort"); raw != "" {
		switch link.Sort(raw) {
		case link.SortID:
			sort = link.SortID
		case link.SortClicks, link.SortClicksToday:
			if trashed {
				return link.ListOptions{}, badRequestError("sort is not supported for trashed links")
			}
			if !analyticsEnabled {
				return link.ListOptions{}, badRequestError(link.ErrAnalyticsDisabled.Error())
			}
			sort = link.Sort(raw)
		default:
			return link.ListOptions{}, badRequestError("invalid sort")
		}
	}

	var status link.Status
	if raw := query.Get("status"); raw != "" {
		if trashed {
			return link.ListOptions{}, badRequestError("status is not supported for trashed links")
		}
		s := link.Status(raw)
		if !s.Valid() {
			return link.ListOptions{}, badRequestError("invalid status")
		}
		status = s
	}

	q, err := link.NormalizeSearchQuery(query.Get("q"))
	if err != nil {
		return link.ListOptions{}, badRequestError("invalid q")
	}

	tagIDs, err := parseListTagIDs(query["tag_id"])
	if err != nil {
		return link.ListOptions{}, err
	}

	var tagMode link.TagMatchMode
	if raw := query.Get("tag_mode"); raw != "" {
		m := link.TagMatchMode(raw)
		if !m.Valid() {
			return link.ListOptions{}, badRequestError("invalid tag_mode")
		}
		tagMode = m
	}

	cursor, err := decodeListCursor(query.Get("cursor"), trashed, sort)
	if err != nil {
		return link.ListOptions{}, err
	}

	return link.ListOptions{
		TenantID: tenantID,
		Limit:    pageLimit + 1,
		Sort:     sort,
		Cursor:   cursor,
		Status:   status,
		Query:    q,
		Trashed:  trashed,
		TagIDs:   tagIDs,
		TagMode:  tagMode,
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
			id, ok := parsePositiveInt64(part)
			if !ok {
				return nil, badRequestError("invalid tag_id")
			}
			ids = append(ids, id)
		}
	}
	norm, err := link.NormalizeTagIDs(ids, link.MaxTagFilterIDs)
	if err != nil {
		return nil, badRequestError("invalid tag_id")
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
			return nil, badRequestError("invalid cursor")
		}
		tsNano, ok := parseNonNegative(tsPart)
		if !ok || tsNano <= 0 {
			return nil, badRequestError("invalid cursor")
		}
		id, ok := parseNonNegative(idPart)
		if !ok || id <= 0 {
			return nil, badRequestError("invalid cursor")
		}
		deletedAt := time.Unix(0, tsNano).UTC()
		return &link.ListCursor{ID: id, DeletedAt: &deletedAt}, nil
	}

	switch sort {
	case link.SortID:
		id, ok := parseNonNegative(raw)
		if !ok || id <= 0 {
			return nil, badRequestError("invalid cursor")
		}
		return &link.ListCursor{ID: id}, nil

	case link.SortClicks, link.SortClicksToday:
		keyPart, idPart, ok := strings.Cut(raw, ":")
		if !ok {
			return nil, badRequestError("invalid cursor")
		}
		key, ok := parseNonNegative(keyPart)
		if !ok {
			return nil, badRequestError("invalid cursor")
		}
		id, ok := parseNonNegative(idPart)
		if !ok || id <= 0 {
			return nil, badRequestError("invalid cursor")
		}
		if sort == link.SortClicks {
			return &link.ListCursor{ID: id, Clicks: key}, nil
		}
		return &link.ListCursor{ID: id, ClicksToday: key}, nil
	}
	return nil, badRequestError("invalid sort")
}

// parseNonNegative 只接受纯数字的十进制非负整数，拒绝符号、空白和溢出。
func parseNonNegative(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
