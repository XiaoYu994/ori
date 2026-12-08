package bulkimport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/csvx"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

const importErrorsCSVBatchSize = 500

// APIStore 定义 HTTP 控制面依赖的批量导入作业存储能力，由 *Store 实现。
type APIStore interface {
	CreateImportJob(ctx context.Context, tenantID int64, filename string, sourceCSV []byte, totalRows int) (ImportJob, error)
	GetImportJob(ctx context.Context, tenantID, jobID int64) (ImportJob, error)
	ListImportJobs(ctx context.Context, opts ListJobsOptions) ([]ImportJob, error)
	ListImportJobErrors(ctx context.Context, tenantID, jobID int64, afterRow, limit int) ([]ImportJobError, error)
}

// ConsoleOption 配置批量导入 HTTP 模块的可选安全策略。
type ConsoleOption func(*consoleModule)

// WithDemoSandbox 注入演示沙盒策略，在演示组织提交 CSV 批量导入前校验所有行目标 URL 均命中白名单域名。
func WithDemoSandbox(policy *console.DemoSandboxPolicy) ConsoleOption {
	return func(m *consoleModule) {
		m.demoSandbox = policy
	}
}

type consoleModule struct {
	store       APIStore
	demoSandbox *console.DemoSandboxPolicy
}

// NewConsoleModule 构造 CSV 批量导入短链管理 HTTP 模块（/api/v1/link-imports*）。
func NewConsoleModule(store APIStore, opts ...ConsoleOption) console.Module {
	if store == nil {
		return nil
	}
	m := &consoleModule{store: store}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *consoleModule) Name() string { return console.ModuleBulkImport }

var sharedErrorMapper = console.NewErrorMapper(mapError)

// ErrorCodes 返回 bulkimport 模块向 OpenAPI 契约暴露的全部稳定错误码。
func (m *consoleModule) ErrorCodes() []string { return ErrorCodes() }

// ErrorMapper 返回 bulkimport 领域与 CSV 校验错误映射器。
func (m *consoleModule) ErrorMapper() *console.ErrorMapper {
	return sharedErrorMapper
}

// StreamRoutes 声明需要豁免全局短超时的失败行流式 CSV 导出路由。
func (m *consoleModule) StreamRoutes() []string {
	return []string{"GET " + console.APIV1Prefix + "/link-imports/{id}/errors.csv"}
}

func (m *consoleModule) RegisterRoutes(r console.RouteRegistrar) {
	h := &apiHandler{
		logger:      r.Logger,
		store:       m.store,
		demoSandbox: m.demoSandbox,
		shutdownCh:  r.ShutdownCh,
	}
	r.Mux.Handle("POST "+console.APIV1Prefix+"/link-imports",
		r.Console(identity.PermLinksWrite, console.WrapModuleIdempotencyWithLimit(r, console.IdempotencyScopeTenant, "POST "+console.APIV1Prefix+"/link-imports", MaxCSVBytes, h.handleCreate)))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/link-imports", r.Console(identity.PermLinksRead, h.handleList))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/link-imports/{id}", r.Console(identity.PermLinksRead, h.handleGet))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/link-imports/{id}/errors", r.Console(identity.PermLinksRead, h.handleListErrors))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/link-imports/{id}/errors.csv", r.StreamConsole(identity.PermLinksRead, h.handleExportErrorsCSV))
}

type apiHandler struct {
	logger      *slog.Logger
	store       APIStore
	demoSandbox *console.DemoSandboxPolicy
	shutdownCh  <-chan struct{}
}

type importJobResponse struct {
	ID               int64      `json:"id"`
	Filename         string     `json:"filename"`
	Status           string     `json:"status"`
	TotalRows        int        `json:"total_rows"`
	ProcessedRows    int        `json:"processed_rows"`
	SucceededRows    int        `json:"succeeded_rows"`
	FailedRows       int        `json:"failed_rows"`
	LastProcessedRow int        `json:"last_processed_row"`
	ErrorMessage     string     `json:"error_message,omitempty"`
	CreatedBy        *int64     `json:"created_by,omitempty"`
	ActorKind        string     `json:"actor_kind"`
	ActorID          *int64     `json:"actor_id,omitempty"`
	RequestID        string     `json:"request_id,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	StartedAt        *time.Time `json:"started_at,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
}

type listImportJobsResponse struct {
	Items      []importJobResponse `json:"items"`
	NextCursor string              `json:"next_cursor,omitempty"`
}

type importJobErrorResponse struct {
	RowNumber    int       `json:"row_number"`
	RawURL       string    `json:"raw_url"`
	RawTitle     string    `json:"raw_title,omitempty"`
	RawExpires   string    `json:"raw_expires,omitempty"`
	RawTags      string    `json:"raw_tags,omitempty"`
	ErrorCode    string    `json:"error_code"`
	ErrorMessage string    `json:"error_message"`
	CreatedAt    time.Time `json:"created_at"`
}

type listImportJobErrorsResponse struct {
	Items      []importJobErrorResponse `json:"items"`
	NextCursor string                   `json:"next_cursor,omitempty"`
}

func newImportJobResponse(j ImportJob) importJobResponse {
	return importJobResponse{
		ID:               j.ID,
		Filename:         j.Filename,
		Status:           string(j.Status),
		TotalRows:        j.TotalRows,
		ProcessedRows:    j.ProcessedRows,
		SucceededRows:    j.SucceededRows,
		FailedRows:       j.FailedRows,
		LastProcessedRow: j.LastProcessedRow,
		ErrorMessage:     j.ErrorMessage,
		CreatedBy:        j.CreatedBy,
		ActorKind:        j.ActorKind,
		ActorID:          j.ActorID,
		RequestID:        j.RequestID,
		CreatedAt:        j.CreatedAt.UTC(),
		UpdatedAt:        j.UpdatedAt.UTC(),
		StartedAt:        j.StartedAt,
		FinishedAt:       j.FinishedAt,
	}
}

func newImportJobErrorResponse(e ImportJobError) importJobErrorResponse {
	return importJobErrorResponse{
		RowNumber:    e.RowNumber,
		RawURL:       e.RawURL,
		RawTitle:     e.RawTitle,
		RawExpires:   e.RawExpires,
		RawTags:      e.RawTags,
		ErrorCode:    e.ErrorCode,
		ErrorMessage: e.ErrorMessage,
		CreatedAt:    e.CreatedAt.UTC(),
	}
}

func (h *apiHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "import_job.create")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	ctHeader := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType, _, mediaErr := mime.ParseMediaType(ctHeader)
	if mediaErr != nil || mediaType != "text/csv" {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, CodeInvalidImportCSV, "Content-Type must be text/csv")
		return
	}

	filename, fnErr := NormalizeFilename(r.URL.Query().Get("filename"))
	if fnErr != nil {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, CodeInvalidImportCSV, "invalid filename")
		return
	}

	body, ok := console.ReadRequestBodyWithLimit(h.logger, w, r, MaxCSVBytes)
	if !ok {
		return
	}
	rows, parseErr := ParseCSV(body)
	if parseErr != nil {
		console.WriteMappedError(h.logger, w, r, "parse import csv", parseErr)
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		for _, row := range rows {
			if !h.demoSandbox.AllowsTargetURL(row.RawURL) {
				console.WriteDemoSandboxRestricted(h.logger, w, r, "demo sandbox only allows target URLs on allowlisted showcase domains")
				return
			}
		}
	}

	created, err := h.store.CreateImportJob(r.Context(), p.Tenant.ID, filename, body, len(rows))
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "create import job", err)
		return
	}
	logx.SetResource(r.Context(), "import_job", strconv.FormatInt(created.ID, 10))
	logx.AddAttrs(r.Context(), slog.Int("total_rows", created.TotalRows))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusAccepted, newImportJobResponse(created))
}

func (h *apiHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "import_job.list")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	pageLimit, cursorVal, ok := parsePaginationParams(h.logger, w, r)
	if !ok {
		return
	}

	items, err := h.store.ListImportJobs(r.Context(), ListJobsOptions{
		TenantID: p.Tenant.ID,
		Limit:    pageLimit + 1,
		CursorID: cursorVal,
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "list import jobs", err)
		return
	}

	hasNext := len(items) > pageLimit
	if hasNext {
		items = items[:pageLimit]
	}
	resp := listImportJobsResponse{
		Items: make([]importJobResponse, 0, len(items)),
	}
	for _, item := range items {
		resp.Items = append(resp.Items, newImportJobResponse(item))
	}
	if hasNext {
		resp.NextCursor = strconv.FormatInt(items[len(items)-1].ID, 10)
	}
	logx.AddAttrs(r.Context(), slog.Int("rows", len(resp.Items)))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *apiHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "import_job.get")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	jobID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid import job id")
		return
	}
	logx.SetResource(r.Context(), "import_job", strconv.FormatInt(jobID, 10))

	item, err := h.store.GetImportJob(r.Context(), p.Tenant.ID, jobID)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "get import job", err)
		return
	}
	logx.AddAttrs(r.Context(), slog.String("job_status", string(item.Status)))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newImportJobResponse(item))
}

func (h *apiHandler) handleListErrors(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "import_job.list_errors")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	jobID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid import job id")
		return
	}
	logx.SetResource(r.Context(), "import_job", strconv.FormatInt(jobID, 10))

	pageLimit, cursorVal, ok := parsePaginationParams(h.logger, w, r)
	if !ok {
		return
	}
	if cursorVal > math.MaxInt32 {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid cursor")
		return
	}

	items, err := h.store.ListImportJobErrors(r.Context(), p.Tenant.ID, jobID, int(cursorVal), pageLimit+1)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "list import job errors", err)
		return
	}

	hasNext := len(items) > pageLimit
	if hasNext {
		items = items[:pageLimit]
	}
	resp := listImportJobErrorsResponse{
		Items: make([]importJobErrorResponse, 0, len(items)),
	}
	for _, item := range items {
		resp.Items = append(resp.Items, newImportJobErrorResponse(item))
	}
	if hasNext {
		resp.NextCursor = strconv.Itoa(items[len(items)-1].RowNumber)
	}
	logx.AddAttrs(r.Context(), slog.Int("rows", len(resp.Items)))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *apiHandler) handleExportErrorsCSV(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "import_job.export_errors")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	jobID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid import job id")
		return
	}
	logx.SetResource(r.Context(), "import_job", strconv.FormatInt(jobID, 10))

	firstCtx, cancelFirst, isShutdown := csvx.WithFirstBatchContext(r.Context(), h.shutdownCh, csvx.FirstBatchTimeout)
	firstBatch, err := h.store.ListImportJobErrors(firstCtx, p.Tenant.ID, jobID, 0, importErrorsCSVBatchSize+1)
	cancelFirst()
	if err != nil {
		if isShutdown() && r.Context().Err() == nil {
			httpx.WriteError(h.logger, r.Context(), w, http.StatusServiceUnavailable, httpx.CodeServiceOverloaded, "server is shutting down")
			return
		}
		console.WriteMappedError(h.logger, w, r, "export import job errors csv", err)
		return
	}

	streamOpts := csvx.StreamOptions{
		Filename:   fmt.Sprintf("import-%d-errors.csv", jobID),
		Header:     []string{"row_number", "url", "title", "expires_at", "tags", "error_code", "error_message"},
		ShutdownCh: h.shutdownCh,
		OnError: func(streamErr error) {
			if h.logger != nil {
				h.logger.WarnContext(r.Context(), "stream import job errors csv", "err", streamErr, "import_job_id", jobID)
			}
		},
	}

	exportedRows := 0
	defer func() {
		logx.AddAttrs(r.Context(), slog.Int("rows", exportedRows))
	}()
	csvx.StreamHTTP(w, r, streamOpts, func(ctx context.Context, emit func([]string) error) error {
		batch := firstBatch
		for {
			hasMore := len(batch) > importErrorsCSVBatchSize
			if hasMore {
				batch = batch[:importErrorsCSVBatchSize]
			}
			for _, item := range batch {
				if emitErr := emit([]string{
					strconv.Itoa(item.RowNumber),
					item.RawURL,
					item.RawTitle,
					item.RawExpires,
					item.RawTags,
					item.ErrorCode,
					item.ErrorMessage,
				}); emitErr != nil {
					return emitErr
				}
				exportedRows++
			}
			if !hasMore || len(batch) == 0 || ctx.Err() != nil {
				return ctx.Err()
			}
			afterRow := batch[len(batch)-1].RowNumber
			batch, err = h.store.ListImportJobErrors(ctx, p.Tenant.ID, jobID, afterRow, importErrorsCSVBatchSize+1)
			if err != nil {
				return err
			}
		}
	})
}

func parsePaginationParams(logger *slog.Logger, w http.ResponseWriter, r *http.Request) (pageLimit int, cursor int64, ok bool) {
	query := r.URL.Query()
	pageLimit = console.DefaultListLimit
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > console.MaxListLimit {
			httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid limit")
			return 0, 0, false
		}
		pageLimit = n
	}
	if raw := query.Get("cursor"); raw != "" {
		c, valid := console.ParsePositiveInt64(raw)
		if !valid {
			httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid cursor")
			return 0, 0, false
		}
		cursor = c
	}
	return pageLimit, cursor, true
}

func mapError(err error) (*httpx.APIError, bool) {
	switch {
	case errors.Is(err, ErrNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeImportJobNotFound, ErrNotFound.Error()), true
	case errors.Is(err, ErrActiveLimitExceeded):
		return httpx.NewAPIError(http.StatusTooManyRequests, CodeImportActiveLimitExceeded, ErrActiveLimitExceeded.Error()), true
	case errors.Is(err, ErrRowLimitExceeded):
		return httpx.NewAPIError(http.StatusBadRequest, CodeImportRowLimitExceeded, ErrRowLimitExceeded.Error()), true
	case errors.Is(err, ErrInvalidCSV), errors.Is(err, ErrInvalidFilename):
		return httpx.NewAPIError(http.StatusBadRequest, CodeInvalidImportCSV, err.Error()), true
	default:
		return nil, false
	}
}
