// Package auditapi 提供组织审计日志检索 HTTP 模块（GET /api/v1/audit-logs）。
package auditapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"ori/internal/audit"
	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/csvx"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// Reader 定义查询组织审计日志所需的只读存储能力。
type Reader interface {
	ListAuditLogs(ctx context.Context, opts audit.ListOptions) ([]audit.Event, error)
}

type module struct {
	logs Reader
}

// NewModule 构造组织审计日志查询模块（GET /api/v1/audit-logs）。
func NewModule(logs Reader) console.Module {
	if logs == nil {
		return nil
	}
	return &module{logs: logs}
}

func (m *module) Name() string { return console.ModuleAudit }

// StreamRoutes 声明需要豁免全局短超时的审计日志流式 CSV 导出路由。
func (m *module) StreamRoutes() []string {
	return []string{"GET " + console.APIV1Prefix + "/audit-logs/export"}
}

func (m *module) RegisterRoutes(r console.RouteRegistrar) {
	h := newAuditHandler(r.Logger, m.logs)
	h.shutdownCh = r.ShutdownCh
	r.Mux.Handle("GET "+console.APIV1Prefix+"/audit-logs", r.UserConsole(identity.PermAuditRead, h.handleList))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/audit-logs/export", r.StreamUserConsole(identity.PermAuditRead, h.handleExport))
}

/*
auditHandler 独立承接 GET /api/v1/audit-logs 与 /audit-logs/export。
仅允许拥有 audit:read 的会话用户（owner、admin）调用，并在路由层做 ActorUser 纵深防御；
响应一律带 Cache-Control: no-store。
*/
type auditHandler struct {
	logger     *slog.Logger
	logs       Reader
	now        func() time.Time
	shutdownCh <-chan struct{}
}

func newAuditHandler(logger *slog.Logger, logs Reader) *auditHandler {
	return &auditHandler{
		logger: logger,
		logs:   logs,
		now:    time.Now,
	}
}

type auditLogResponse struct {
	ID         int64           `json:"id"`
	ActorKind  string          `json:"actor_kind"`
	ActorID    *int64          `json:"actor_id,omitempty"`
	ActorEmail string          `json:"actor_email,omitempty"`
	ActorName  string          `json:"actor_name,omitempty"`
	Action     string          `json:"action"`
	TargetType string          `json:"target_type"`
	TargetID   string          `json:"target_id"`
	RequestID  string          `json:"request_id,omitempty"`
	Metadata   json.RawMessage `json:"metadata"`
	CreatedAt  time.Time       `json:"created_at"`
}

type listAuditLogsResponse struct {
	Items      []auditLogResponse `json:"items"`
	NextCursor string             `json:"next_cursor,omitempty"`
}

func newAuditLogResponse(ev audit.Event) auditLogResponse {
	meta := ev.Metadata
	if len(meta) == 0 {
		meta = json.RawMessage("{}")
	}
	return auditLogResponse{
		ID:         ev.ID,
		ActorKind:  string(ev.ActorKind),
		ActorID:    ev.ActorID,
		ActorEmail: ev.ActorEmail,
		ActorName:  ev.ActorName,
		Action:     string(ev.Action),
		TargetType: string(ev.TargetType),
		TargetID:   ev.TargetID,
		RequestID:  ev.RequestID,
		Metadata:   meta,
		CreatedAt:  ev.CreatedAt.UTC(),
	}
}

func (h *auditHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "audit.list")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	opts, err := parseAuditListOptions(r, p.Tenant.ID, h.now())
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "parse audit list", err)
		return
	}
	pageLimit := opts.Limit - 1

	items, err := h.logs.ListAuditLogs(r.Context(), opts)
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "list audit logs", err)
		return
	}

	hasNext := len(items) > pageLimit
	if hasNext {
		items = items[:pageLimit]
	}
	resp := listAuditLogsResponse{
		Items: make([]auditLogResponse, 0, len(items)),
	}
	for _, item := range items {
		resp.Items = append(resp.Items, newAuditLogResponse(item))
	}
	if hasNext {
		resp.NextCursor = encodeAuditCursor(items[len(items)-1])
	}
	logx.AddAttrs(r.Context(), slog.Int("rows", len(resp.Items)))
	if opts.Action != "" {
		logx.AddAttrs(r.Context(), slog.String("filter_action", string(opts.Action)))
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

const auditExportBatchSize = 500

/*
handleExport 按当前筛选条件以 Keyset 游标分批流式导出组织审计日志 CSV：
1. 未传 to 时在首包查询前锚定统一 nowUTC 上界，保障多批翻页期间快照一致且不丢分区裁剪条件；
2. 先查首批再进入 csvx.StreamHTTP，使参数校验失败或首包查库失败仍能返回标准 JSON 错误响应。
*/
func (h *auditHandler) handleExport(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "audit.export")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	nowUTC := h.now().UTC()
	opts, err := parseAuditFilterOptions(r, p.Tenant.ID, nowUTC)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "parse audit export", err)
		return
	}
	opts.Limit = auditExportBatchSize + 1
	opts.Cursor = nil
	if opts.To == nil && opts.From != nil && !opts.From.After(nowUTC) {
		toAnchor := nowUTC
		opts.To = &toAnchor
	}

	firstCtx, cancelFirst, isShutdown := csvx.WithFirstBatchContext(r.Context(), h.shutdownCh, csvx.FirstBatchTimeout)
	firstBatch, err := h.logs.ListAuditLogs(firstCtx, opts)
	cancelFirst()
	if err != nil {
		if isShutdown() && r.Context().Err() == nil {
			httpx.WriteError(h.logger, r.Context(), w, http.StatusServiceUnavailable, httpx.CodeServiceOverloaded, "server is shutting down")
			return
		}
		httpx.HandleStoreError(h.logger, w, r, "export audit logs", err)
		return
	}

	streamOpts := csvx.StreamOptions{
		Filename:   "audit-logs.csv",
		Header:     []string{"id", "created_at", "actor_kind", "actor_id", "actor_email", "actor_name", "action", "target_type", "target_id", "request_id", "metadata"},
		ShutdownCh: h.shutdownCh,
		OnError: func(streamErr error) {
			if h.logger != nil {
				h.logger.WarnContext(r.Context(), "stream audit logs csv export", "err", streamErr)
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
			hasMore := len(batch) > auditExportBatchSize
			if hasMore {
				batch = batch[:auditExportBatchSize]
			}
			for _, item := range batch {
				if emitErr := emit(formatAuditCSVRow(item)); emitErr != nil {
					return emitErr
				}
				exportedRows++
			}
			if !hasMore || len(batch) == 0 || ctx.Err() != nil {
				return ctx.Err()
			}
			if exportedRows >= 1000 {
				opts.SkipSearchProbe = true
			}
			last := batch[len(batch)-1]
			opts.Cursor = &audit.ListCursor{
				CreatedAt: last.CreatedAt.UTC(),
				ID:        last.ID,
			}
			batch, err = h.logs.ListAuditLogs(ctx, opts)
			if err != nil {
				return err
			}
		}
	})
}

func formatAuditCSVRow(ev audit.Event) []string {
	actorID := ""
	if ev.ActorID != nil {
		actorID = strconv.FormatInt(*ev.ActorID, 10)
	}
	return []string{
		strconv.FormatInt(ev.ID, 10),
		ev.CreatedAt.UTC().Format(time.RFC3339),
		string(ev.ActorKind),
		actorID,
		ev.ActorEmail,
		ev.ActorName,
		string(ev.Action),
		string(ev.TargetType),
		ev.TargetID,
		ev.RequestID,
		compactAuditMetadata(ev.Metadata),
	}
}

func compactAuditMetadata(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err == nil {
		return buf.String()
	}
	return string(trimmed)
}

func isValidAuditFilterText(s string, maxBytes int) bool {
	return utf8.ValidString(s) && len(s) <= maxBytes && !strings.ContainsFunc(s, unicode.IsControl)
}

func encodeAuditCursor(last audit.Event) string {
	return strconv.FormatInt(last.CreatedAt.UTC().UnixNano(), 10) + ":" + strconv.FormatInt(last.ID, 10)
}

func decodeAuditCursor(raw string) (*audit.ListCursor, error) {
	if raw == "" {
		return nil, nil
	}
	tsPart, idPart, ok := strings.Cut(raw, ":")
	if !ok {
		return nil, console.InvalidRequestError("invalid cursor")
	}
	tsNano, ok := console.ParsePositiveInt64(tsPart)
	if !ok {
		return nil, console.InvalidRequestError("invalid cursor")
	}
	id, ok := console.ParsePositiveInt64(idPart)
	if !ok {
		return nil, console.InvalidRequestError("invalid cursor")
	}
	return &audit.ListCursor{
		CreatedAt: time.Unix(0, tsNano).UTC(),
		ID:        id,
	}, nil
}

func parseAuditListOptions(r *http.Request, tenantID int64, now time.Time) (audit.ListOptions, error) {
	query := r.URL.Query()
	pageLimit := console.DefaultListLimit
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > console.MaxListLimit {
			return audit.ListOptions{}, console.InvalidRequestError("invalid limit")
		}
		pageLimit = n
	}

	opts, err := parseAuditFilterOptions(r, tenantID, now)
	if err != nil {
		return audit.ListOptions{}, err
	}

	cursor, err := decodeAuditCursor(query.Get("cursor"))
	if err != nil {
		return audit.ListOptions{}, err
	}
	opts.Limit = pageLimit + 1
	opts.Cursor = cursor
	// 未显式传 to 且未使用复合游标翻页时，附加 now+1m 上界裁剪未来预建月分区与 audit_logs_default，
	// 同时预留 1 分钟容忍应用与数据库之间的轻微时钟漂移，避免刚落库事件不可见。
	if opts.To == nil && opts.Cursor == nil && opts.From != nil && !opts.From.After(now.UTC()) {
		defaultTo := now.UTC().Add(time.Minute)
		opts.To = &defaultTo
	}
	return opts, nil
}

func parseAuditFilterOptions(r *http.Request, tenantID int64, now time.Time) (audit.ListOptions, error) {
	query := r.URL.Query()
	nowUTC := now.UTC()

	var action audit.Action
	if raw := query.Get("action"); raw != "" {
		action = audit.Action(raw)
		if !action.Valid() {
			return audit.ListOptions{}, console.InvalidRequestError("invalid action")
		}
	}

	var actorKind audit.ActorKind
	if raw := query.Get("actor_kind"); raw != "" {
		actorKind = audit.ActorKind(raw)
		if !actorKind.Valid() {
			return audit.ListOptions{}, console.InvalidRequestError("invalid actor_kind")
		}
	}
	var actorID *int64
	if raw := query.Get("actor_id"); raw != "" {
		if actorKind != audit.ActorUser && actorKind != audit.ActorAPIKey {
			return audit.ListOptions{}, console.InvalidRequestError("actor_id requires actor_kind user or api_key")
		}
		parsedID, ok := console.ParsePositiveInt64(raw)
		if !ok {
			return audit.ListOptions{}, console.InvalidRequestError("invalid actor_id")
		}
		actorID = &parsedID
	}

	var (
		fromTime *time.Time
		toTime   *time.Time
	)
	if raw := query.Get("from"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return audit.ListOptions{}, console.InvalidRequestError("invalid from")
		}
		t := parsed.UTC()
		fromTime = &t
	}
	if raw := query.Get("to"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return audit.ListOptions{}, console.InvalidRequestError("invalid to")
		}
		t := parsed.UTC()
		toTime = &t
	}
	if fromTime != nil && toTime != nil && fromTime.After(*toTime) {
		return audit.ListOptions{}, console.InvalidRequestError("from must not be after to")
	}
	if fromTime == nil {
		anchor := nowUTC
		if toTime != nil {
			anchor = *toTime
		}
		defaultFrom := anchor.Add(-audit.DefaultListWindow)
		fromTime = &defaultFrom
	}
	spanEnd := nowUTC
	if toTime != nil {
		spanEnd = *toTime
	}
	if spanEnd.Sub(*fromTime) > audit.MaxListWindow {
		return audit.ListOptions{}, console.InvalidRequestError("time range exceeds 366 days")
	}

	var targetType audit.TargetType
	if raw := query.Get("target_type"); raw != "" {
		targetType = audit.TargetType(raw)
		if !targetType.Valid() {
			return audit.ListOptions{}, console.InvalidRequestError("invalid target_type")
		}
	}
	targetID := query.Get("target_id")
	if targetID != "" {
		if targetType == "" {
			return audit.ListOptions{}, console.InvalidRequestError("target_id requires target_type")
		}
		if !isValidAuditFilterText(targetID, audit.MaxTargetIDLen) {
			return audit.ListOptions{}, console.InvalidRequestError("invalid target_id")
		}
	}

	requestID := query.Get("request_id")
	if requestID != "" {
		if !isValidAuditFilterText(requestID, audit.MaxRequestIDLen) {
			return audit.ListOptions{}, console.InvalidRequestError("invalid request_id")
		}
	}

	metaKeyRaw := query.Get("meta_key")
	metaValue := query.Get("meta_value")
	if (metaKeyRaw == "") != (metaValue == "") {
		return audit.ListOptions{}, console.InvalidRequestError("meta_key and meta_value must be provided together")
	}
	var metaKey audit.MetaFilterKey
	if metaKeyRaw != "" {
		metaKey = audit.MetaFilterKey(metaKeyRaw)
		if !metaKey.Valid() {
			return audit.ListOptions{}, console.InvalidRequestError("invalid meta_key")
		}
		if !isValidAuditFilterText(metaValue, audit.MaxMetaValueLen) {
			return audit.ListOptions{}, console.InvalidRequestError("invalid meta_value")
		}
	}

	return audit.ListOptions{
		TenantID:   tenantID,
		Action:     action,
		ActorKind:  actorKind,
		ActorID:    actorID,
		From:       fromTime,
		To:         toTime,
		TargetType: targetType,
		TargetID:   targetID,
		RequestID:  requestID,
		MetaKey:    metaKey,
		MetaValue:  metaValue,
	}, nil
}
