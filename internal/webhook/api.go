package webhook

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
	"ori/internal/platform/safehttp"
)

// Webhook 模块暴露给 OpenAPI 契约的机器可读错误码。
const (
	CodeNotFound           = "WEBHOOK_NOT_FOUND"
	CodeLimitExceeded      = "WEBHOOK_LIMIT_EXCEEDED"
	CodeInvalidURL         = "INVALID_WEBHOOK_URL"
	CodeInvalidDescription = "INVALID_WEBHOOK_DESCRIPTION"
	CodeInvalidEvents      = "INVALID_WEBHOOK_EVENTS"
)

// ErrorCodes 返回 Webhook 模块全部稳定错误码（固定升序，供契约测试汇总校验）。
func ErrorCodes() []string {
	return []string{
		CodeInvalidDescription,
		CodeInvalidEvents,
		CodeInvalidURL,
		CodeLimitExceeded,
		CodeNotFound,
	}
}

// Reader 定义 Webhook 与投递记录只读查询能力。
type Reader interface {
	ListWebhooks(ctx context.Context, tenantID int64) ([]Subscription, error)
	ListWebhookDeliveries(ctx context.Context, opts DeliveryListOptions) ([]Delivery, error)
}

// Writer 定义 Webhook 创建、更新、轮换与删除存储能力。
type Writer interface {
	CreateWebhook(ctx context.Context, p CreateParams) (Subscription, error)
	UpdateWebhook(ctx context.Context, p UpdateParams) (Subscription, error)
	DeleteWebhook(ctx context.Context, tenantID, webhookID int64) error
	RotateWebhookSecret(ctx context.Context, tenantID, webhookID int64, ciphertext []byte, prefix string) (Subscription, error)
}

// Tester 定义手动触发测试 Ping 的入队能力。
type Tester interface {
	EnqueueWebhookTest(ctx context.Context, tenantID, webhookID int64) (TestEnqueueResult, error)
}

// APIStore 汇总 Webhook 管理接口所需全部存储能力，由 webhook.Store 实现。
type APIStore interface {
	Reader
	Writer
	Tester
}

// ConsoleOption 配置 Webhook 控制面模块的可选安全策略。
type ConsoleOption func(*consoleModule)

// WithDemoSandbox 注入演示沙盒策略，禁止在演示组织内新建、修改或主动触发外部 Webhook 投递。
func WithDemoSandbox(policy *console.DemoSandboxPolicy) ConsoleOption {
	return func(m *consoleModule) {
		m.demoSandbox = policy
	}
}

type consoleModule struct {
	store       APIStore
	cipher      *SecretCipher
	urlOpts     safehttp.URLValidationOptions
	demoSandbox *console.DemoSandboxPolicy
}

// NewConsoleModule 构造 Webhook 订阅与投递记录管理模块（/api/v1/webhooks*）。
func NewConsoleModule(store APIStore, cipher *SecretCipher, urlOpts safehttp.URLValidationOptions, opts ...ConsoleOption) console.Module {
	if store == nil || cipher == nil {
		return nil
	}
	m := &consoleModule{store: store, cipher: cipher, urlOpts: urlOpts}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *consoleModule) Name() string { return console.ModuleWebhooks }

var sharedErrorMapper = console.NewErrorMapper(mapError)

func (m *consoleModule) ErrorCodes() []string { return ErrorCodes() }

func (m *consoleModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *consoleModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newAPIHandler(r.Logger, m.store, m.cipher, m.urlOpts, m.demoSandbox)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/webhooks", r.UserConsole(identity.PermWebhooksRead, h.handleList))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/webhooks", r.UserConsole(identity.PermWebhooksWrite, h.handleCreate))
	r.Mux.Handle("PATCH "+console.APIV1Prefix+"/webhooks/{id}", r.UserConsole(identity.PermWebhooksWrite, h.handleUpdate))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/webhooks/{id}", r.UserConsole(identity.PermWebhooksWrite, h.handleDelete))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/webhooks/{id}/rotate-secret", r.UserConsole(identity.PermWebhooksWrite, h.handleRotateSecret))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/webhooks/{id}/test", r.UserConsole(identity.PermWebhooksWrite, h.handleTest))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/webhooks/{id}/deliveries", r.UserConsole(identity.PermWebhooksRead, h.handleListDeliveries))
}

/*
apiHandler 承接 /api/v1/webhooks* 的订阅管理、密钥轮换、异步测试 Ping 与投递记录查询。
仅允许拥有 webhooks:read / webhooks:write 的会话用户（owner、admin）调用，UserConsole 中间件会阻止 API Key 越权访问。
*/
type apiHandler struct {
	logger      *slog.Logger
	webhooks    APIStore
	cipher      *SecretCipher
	urlOpts     safehttp.URLValidationOptions
	demoSandbox *console.DemoSandboxPolicy
}

func newAPIHandler(logger *slog.Logger, webhooks APIStore, cipher *SecretCipher, urlOpts safehttp.URLValidationOptions, demoSandbox *console.DemoSandboxPolicy) *apiHandler {
	return &apiHandler{
		logger:      logger,
		webhooks:    webhooks,
		cipher:      cipher,
		urlOpts:     urlOpts,
		demoSandbox: demoSandbox,
	}
}

type webhookResponse struct {
	ID                  int64      `json:"id"`
	URL                 string     `json:"url"`
	Description         string     `json:"description,omitempty"`
	Events              []string   `json:"events"`
	SecretPrefix        string     `json:"secret_prefix"`
	Enabled             bool       `json:"enabled"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	DisabledReason      string     `json:"disabled_reason,omitempty"`
	DisabledAt          *time.Time `json:"disabled_at,omitempty"`
	CreatedBy           *int64     `json:"created_by,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

type listWebhooksResponse struct {
	Items []webhookResponse `json:"items"`
}

type webhookWithSecretResponse struct {
	webhookResponse
	Secret string `json:"secret"`
}

type createWebhookRequest struct {
	URL         string   `json:"url"`
	Description string   `json:"description,omitempty"`
	Events      []string `json:"events"`
}

type updateWebhookRequest struct {
	URL         httpx.PatchField[string]   `json:"url"`
	Description httpx.PatchField[string]   `json:"description"`
	Events      httpx.PatchField[[]string] `json:"events"`
	Enabled     httpx.PatchField[bool]     `json:"enabled"`
}

type testWebhookResponse struct {
	JobID      int64  `json:"job_id"`
	DeliveryID string `json:"delivery_id"`
}

type webhookDeliveryResponse struct {
	ID              int64     `json:"id"`
	WebhookID       int64     `json:"webhook_id"`
	JobID           int64     `json:"job_id"`
	DeliveryID      string    `json:"delivery_id"`
	Event           string    `json:"event"`
	Attempt         int       `json:"attempt"`
	Status          string    `json:"status"`
	HTTPStatus      *int      `json:"http_status,omitempty"`
	DurationMs      int       `json:"duration_ms"`
	ErrorMessage    string    `json:"error_message,omitempty"`
	ResponseSnippet string    `json:"response_snippet,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

type listWebhookDeliveriesResponse struct {
	Items      []webhookDeliveryResponse `json:"items"`
	NextCursor string                    `json:"next_cursor,omitempty"`
}

func newWebhookResponse(sub Subscription) webhookResponse {
	events := make([]string, len(sub.Events))
	for i, ev := range sub.Events {
		events[i] = string(ev)
	}
	return webhookResponse{
		ID:                  sub.ID,
		URL:                 sub.URL,
		Description:         sub.Description,
		Events:              events,
		SecretPrefix:        sub.SecretPrefix,
		Enabled:             sub.Enabled,
		ConsecutiveFailures: sub.ConsecutiveFailures,
		DisabledReason:      string(sub.DisabledReason),
		DisabledAt:          sub.DisabledAt,
		CreatedBy:           sub.CreatedBy,
		CreatedAt:           sub.CreatedAt.UTC(),
		UpdatedAt:           sub.UpdatedAt.UTC(),
	}
}

func newWebhookDeliveryResponse(d Delivery) webhookDeliveryResponse {
	return webhookDeliveryResponse{
		ID:              d.ID,
		WebhookID:       d.WebhookID,
		JobID:           d.JobID,
		DeliveryID:      d.DeliveryID,
		Event:           string(d.Event),
		Attempt:         d.Attempt,
		Status:          string(d.Status),
		HTTPStatus:      d.HTTPStatus,
		DurationMs:      d.DurationMs,
		ErrorMessage:    d.ErrorMessage,
		ResponseSnippet: d.ResponseSnippet,
		CreatedAt:       d.CreatedAt.UTC(),
	}
}

func mapError(err error) (*httpx.APIError, bool) {
	if err == nil {
		return nil, false
	}
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrTenantNotFound):
		return httpx.NewAPIError(http.StatusNotFound, CodeNotFound, ErrNotFound.Error()), true
	case errors.Is(err, ErrLimitExceeded):
		return httpx.NewAPIError(http.StatusConflict, CodeLimitExceeded, ErrLimitExceeded.Error()), true
	case errors.Is(err, ErrInvalidURL):
		return console.InvalidFieldError(CodeInvalidURL, ErrInvalidURL.Error(), "url"), true
	case errors.Is(err, ErrInvalidDescription):
		return console.InvalidFieldError(CodeInvalidDescription, ErrInvalidDescription.Error(), "description"), true
	case errors.Is(err, ErrInvalidEvents):
		return console.InvalidFieldError(CodeInvalidEvents, ErrInvalidEvents.Error(), "events"), true
	default:
		return nil, false
	}
}

func (h *apiHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "webhook.list")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	items, err := h.webhooks.ListWebhooks(r.Context(), p.Tenant.ID)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "list webhooks", err)
		return
	}
	resp := listWebhooksResponse{Items: make([]webhookResponse, 0, len(items))}
	for _, sub := range items {
		resp.Items = append(resp.Items, newWebhookResponse(sub))
	}
	logx.AddAttrs(r.Context(), slog.Int("rows", len(resp.Items)))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *apiHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "webhook.create")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "webhooks cannot be modified or triggered in demo organizations")
		return
	}

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req createWebhookRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, console.DecodeErrorMessage(err))
		return
	}

	normURL, ok := h.validateWebhookURL(w, r, req.URL)
	if !ok {
		return
	}
	desc, err := NormalizeDescription(req.Description)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "validate webhook description", err)
		return
	}
	events, err := normalizeRequestEvents(req.Events)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "validate webhook events", err)
		return
	}

	plainSecret, prefix, err := GenerateSecret()
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "generate webhook secret", err)
		return
	}
	ct, err := h.cipher.Encrypt(p.Tenant.ID, plainSecret)
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "encrypt webhook secret", err)
		return
	}

	createdBy := p.ActorID
	created, err := h.webhooks.CreateWebhook(r.Context(), CreateParams{
		TenantID:         p.Tenant.ID,
		URL:              normURL,
		Description:      desc,
		Events:           events,
		SecretCiphertext: ct,
		SecretPrefix:     prefix,
		CreatedBy:        &createdBy,
	})
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "create webhook", err)
		return
	}
	logx.SetResource(r.Context(), "webhook", strconv.FormatInt(created.ID, 10))
	logx.AddAttrs(r.Context(),
		slog.String("dest_host", logx.URLHost(created.URL)),
		slog.Int("events_count", len(created.Events)),
	)
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusCreated, webhookWithSecretResponse{
		webhookResponse: newWebhookResponse(created),
		Secret:          plainSecret,
	})
}

func (h *apiHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "webhook.update")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "webhooks cannot be modified or triggered in demo organizations")
		return
	}

	webhookID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid webhook id")
		return
	}
	logx.SetResource(r.Context(), "webhook", strconv.FormatInt(webhookID, 10))
	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req updateWebhookRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, console.DecodeErrorMessage(err))
		return
	}
	if !req.URL.Set && !req.Description.Set && !req.Events.Set && !req.Enabled.Set {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "at least one field is required")
		return
	}

	params := UpdateParams{
		TenantID:  p.Tenant.ID,
		WebhookID: webhookID,
	}
	if req.URL.Set {
		rawURL, ok := req.URL.Value()
		if !ok {
			console.WriteMappedError(h.logger, w, r, "validate webhook url", ErrInvalidURL)
			return
		}
		normURL, ok := h.validateWebhookURL(w, r, rawURL)
		if !ok {
			return
		}
		params.URL = &normURL
	}
	if req.Description.Set {
		rawDesc, ok := req.Description.Value()
		if !ok {
			console.WriteMappedError(h.logger, w, r, "validate webhook description", ErrInvalidDescription)
			return
		}
		desc, err := NormalizeDescription(rawDesc)
		if err != nil {
			console.WriteMappedError(h.logger, w, r, "validate webhook description", err)
			return
		}
		params.Description = &desc
	}
	if req.Events.Set {
		rawEvents, ok := req.Events.Value()
		if !ok {
			console.WriteMappedError(h.logger, w, r, "validate webhook events", ErrInvalidEvents)
			return
		}
		events, err := normalizeRequestEvents(rawEvents)
		if err != nil {
			console.WriteMappedError(h.logger, w, r, "validate webhook events", err)
			return
		}
		params.Events = events
	}
	if req.Enabled.Set {
		enabled, ok := req.Enabled.Value()
		if !ok {
			console.WriteMappedError(h.logger, w, r, "validate webhook enabled", console.InvalidFieldError(console.CodeInvalidRequest, "enabled must be a boolean", "enabled"))
			return
		}
		params.Enabled = &enabled
	}

	updated, err := h.webhooks.UpdateWebhook(r.Context(), params)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "update webhook", err)
		return
	}
	logx.AddAttrs(r.Context(),
		slog.Bool("enabled", updated.Enabled),
		slog.Int("events_count", len(updated.Events)),
	)
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, newWebhookResponse(updated))
}

func (h *apiHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "webhook.delete")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "webhooks cannot be deleted in demo organizations")
		return
	}

	webhookID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid webhook id")
		return
	}
	logx.SetResource(r.Context(), "webhook", strconv.FormatInt(webhookID, 10))
	if err := h.webhooks.DeleteWebhook(r.Context(), p.Tenant.ID, webhookID); err != nil {
		console.WriteMappedError(h.logger, w, r, "delete webhook", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *apiHandler) handleRotateSecret(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "webhook.rotate_secret")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "webhook secrets cannot be rotated in demo organizations")
		return
	}

	webhookID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid webhook id")
		return
	}
	logx.SetResource(r.Context(), "webhook", strconv.FormatInt(webhookID, 10))
	plainSecret, prefix, err := GenerateSecret()
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "generate webhook secret", err)
		return
	}
	ct, err := h.cipher.Encrypt(p.Tenant.ID, plainSecret)
	if err != nil {
		httpx.HandleStoreError(h.logger, w, r, "encrypt webhook secret", err)
		return
	}
	updated, err := h.webhooks.RotateWebhookSecret(r.Context(), p.Tenant.ID, webhookID, ct, prefix)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "rotate webhook secret", err)
		return
	}
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, webhookWithSecretResponse{
		webhookResponse: newWebhookResponse(updated),
		Secret:          plainSecret,
	})
}

func (h *apiHandler) handleTest(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "webhook.test")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "webhooks cannot be modified or triggered in demo organizations")
		return
	}

	webhookID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid webhook id")
		return
	}
	logx.SetResource(r.Context(), "webhook", strconv.FormatInt(webhookID, 10))
	res, err := h.webhooks.EnqueueWebhookTest(r.Context(), p.Tenant.ID, webhookID)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "test webhook", err)
		return
	}
	logx.AddAttrs(r.Context(), slog.String("delivery_id", res.DeliveryID))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusAccepted, testWebhookResponse(res))
}

func (h *apiHandler) handleListDeliveries(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "webhook.list_deliveries")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	webhookID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteError(h.logger, r.Context(), w, http.StatusBadRequest, console.CodeInvalidRequest, "invalid webhook id")
		return
	}
	logx.SetResource(r.Context(), "webhook", strconv.FormatInt(webhookID, 10))
	opts, err := parseWebhookDeliveryListOptions(r, p.Tenant.ID, webhookID)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "parse webhook deliveries", err)
		return
	}
	pageLimit := opts.Limit - 1
	items, err := h.webhooks.ListWebhookDeliveries(r.Context(), opts)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "list webhook deliveries", err)
		return
	}
	hasNext := len(items) > pageLimit
	if hasNext {
		items = items[:pageLimit]
	}
	resp := listWebhookDeliveriesResponse{
		Items: make([]webhookDeliveryResponse, 0, len(items)),
	}
	for _, d := range items {
		resp.Items = append(resp.Items, newWebhookDeliveryResponse(d))
	}
	if hasNext {
		resp.NextCursor = strconv.FormatInt(items[len(items)-1].ID, 10)
	}
	logx.AddAttrs(r.Context(), slog.Int("rows", len(resp.Items)))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *apiHandler) validateWebhookURL(w http.ResponseWriter, r *http.Request, raw string) (string, bool) {
	if _, err := safehttp.ValidateURL(raw, h.urlOpts); err != nil {
		console.WriteMappedError(h.logger, w, r, "validate webhook url", ErrInvalidURL)
		return "", false
	}
	return strings.TrimSpace(raw), true
}

func normalizeRequestEvents(raw []string) ([]EventType, error) {
	events := make([]EventType, len(raw))
	for i, ev := range raw {
		events[i] = EventType(ev)
	}
	return NormalizeSubscribableEvents(events)
}

func parseWebhookDeliveryListOptions(r *http.Request, tenantID, webhookID int64) (DeliveryListOptions, error) {
	query := r.URL.Query()
	pageLimit := console.DefaultListLimit
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > console.MaxListLimit {
			return DeliveryListOptions{}, console.InvalidRequestError("invalid limit")
		}
		pageLimit = n
	}

	var cursor *DeliveryListCursor
	if raw := query.Get("cursor"); raw != "" {
		id, ok := console.ParsePositiveInt64(raw)
		if !ok {
			return DeliveryListOptions{}, console.InvalidRequestError("invalid cursor")
		}
		cursor = &DeliveryListCursor{ID: id}
	}

	return DeliveryListOptions{
		TenantID:  tenantID,
		WebhookID: webhookID,
		Limit:     pageLimit + 1,
		Cursor:    cursor,
	}, nil
}
