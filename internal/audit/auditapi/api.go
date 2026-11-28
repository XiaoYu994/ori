// Package auditapi 提供组织审计日志检索 HTTP 模块（GET /api/v1/audit-logs）。
package auditapi

import (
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
	"ori/internal/platform/httpx"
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

func (m *module) RegisterRoutes(r console.RouteRegistrar) {
	h := newAuditHandler(r.Logger, m.logs)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/audit-logs", r.UserConsole(identity.PermAuditRead, h.handleList))
}

/*
auditHandler 独立承接 GET /api/v1/audit-logs。
仅允许拥有 audit:read 的会话用户（owner、admin）调用，并在路由层做 ActorUser 纵深防御；
响应一律带 Cache-Control: no-store。
*/
type auditHandler struct {
	logger *slog.Logger
	logs   Reader
	now    func() time.Time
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
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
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
	nowUTC := now.UTC()

	pageLimit := console.DefaultListLimit
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > console.MaxListLimit {
			return audit.ListOptions{}, console.InvalidRequestError("invalid limit")
		}
		pageLimit = n
	}

	var action audit.Action
	if raw := query.Get("action"); raw != "" {
		action = audit.Action(raw)
		if !action.Valid() {
			return audit.ListOptions{}, console.InvalidRequestError("invalid action")
		}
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

	cursor, err := decodeAuditCursor(query.Get("cursor"))
	if err != nil {
		return audit.ListOptions{}, err
	}

	return audit.ListOptions{
		TenantID:   tenantID,
		Action:     action,
		From:       fromTime,
		To:         toTime,
		TargetType: targetType,
		TargetID:   targetID,
		RequestID:  requestID,
		MetaKey:    metaKey,
		MetaValue:  metaValue,
		Limit:      pageLimit + 1,
		Cursor:     cursor,
	}, nil
}
