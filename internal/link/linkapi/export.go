package linkapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ori/internal/console"
	"ori/internal/link"
	"ori/internal/platform/csvx"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

const linkExportBatchSize = 500

/*
handleExport 按当前筛选条件通过 Keyset 游标流式导出短链 CSV 报表：
1. 在发送 200 text/csv 响应头前预先拉取首批数据，确保筛选参数错误或首包查询失败仍返回标准 JSON ErrorResponse；
2. 进入 csvx.StreamHTTP 后按每批 500 条持续翻页与写出，遇到客户端断开或服务关闭立即取消 ctx 停止查库。
*/
func (h *linkHandler) handleExport(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.export")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	filters, err := parseLinkFilterOptions(r.URL.Query())
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "parse export links", err)
		return
	}

	opts := link.ListOptions{
		TenantID: p.Tenant.ID,
		DomainID: filters.DomainID,
		Limit:    linkExportBatchSize + 1,
		Sort:     link.SortID,
		Status:   filters.Status,
		Query:    filters.Query,
		Trashed:  filters.Trashed,
		TagIDs:   filters.TagIDs,
		TagMode:  filters.TagMode,
	}

	firstCtx, cancelFirst, isShutdown := csvx.WithFirstBatchContext(r.Context(), h.shutdownCh, csvx.FirstBatchTimeout)
	firstBatch, err := h.admin.List(firstCtx, opts)
	cancelFirst()
	if err != nil {
		if isShutdown() && r.Context().Err() == nil {
			httpx.WriteError(h.logger, r.Context(), w, http.StatusServiceUnavailable, httpx.CodeServiceOverloaded, "server is shutting down")
			return
		}
		console.WriteMappedError(h.logger, w, r, "export links", err)
		return
	}

	exportNow := time.Now().UTC()
	header := []string{"code", "domain_host", "url", "title", "status", "expires_at", "disabled_at", "created_at", "deleted_at", "tags"}
	if h.analyticsEnabled {
		header = append(header, "clicks", "clicks_today", "unique_visitors")
	}

	streamOpts := csvx.StreamOptions{
		Filename:   "links.csv",
		Header:     header,
		ShutdownCh: h.shutdownCh,
		OnError: func(streamErr error) {
			if h.logger != nil {
				h.logger.WarnContext(r.Context(), "stream links csv export", "err", streamErr)
			}
		},
	}

	exportedRows := 0
	trashed := opts.Trashed
	defer func() {
		logx.AddAttrs(r.Context(),
			slog.Int("rows", exportedRows),
			slog.Bool("trashed", trashed),
		)
	}()
	csvx.StreamHTTP(w, r, streamOpts, func(ctx context.Context, emit func([]string) error) error {
		batch := firstBatch
		for {
			hasMore := len(batch) > linkExportBatchSize
			if hasMore {
				batch = batch[:linkExportBatchSize]
			}
			for _, item := range batch {
				if emitErr := emit(formatLinkCSVRow(item, h.analyticsEnabled, exportNow)); emitErr != nil {
					return emitErr
				}
				exportedRows++
			}
			if !hasMore || len(batch) == 0 || ctx.Err() != nil {
				return ctx.Err()
			}
			if opts.Query != "" && exportedRows >= 1000 {
				opts.SkipSearchProbe = true
			}
			opts.Cursor = nextLinkExportCursor(opts.Trashed, batch[len(batch)-1])
			batch, err = h.admin.List(ctx, opts)
			if err != nil {
				return err
			}
		}
	})
}

func nextLinkExportCursor(trashed bool, last link.AdminLink) *link.ListCursor {
	if trashed && last.DeletedAt != nil {
		deletedAt := last.DeletedAt.UTC()
		return &link.ListCursor{ID: last.ID, DeletedAt: &deletedAt}
	}
	return &link.ListCursor{ID: last.ID}
}

func formatLinkCSVRow(item link.AdminLink, includeAnalytics bool, now time.Time) []string {
	var tagNames string
	if len(item.Tags) > 0 {
		names := make([]string, len(item.Tags))
		for i, t := range item.Tags {
			names[i] = t.Name
		}
		tagNames = strings.Join(names, ";")
	}

	row := []string{
		item.Code,
		item.DomainHost,
		item.URL,
		item.Title,
		string(item.Status(now)),
		formatOptionalRFC3339(item.ExpiresAt),
		formatOptionalRFC3339(item.DisabledAt),
		item.CreatedAt.UTC().Format(time.RFC3339),
		formatOptionalRFC3339(item.DeletedAt),
		tagNames,
	}
	if includeAnalytics {
		row = append(row,
			strconv.FormatInt(item.Clicks, 10),
			strconv.FormatInt(item.ClicksToday, 10),
			strconv.FormatInt(item.UniqueVisitors, 10),
		)
	}
	return row
}

func formatOptionalRFC3339(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
