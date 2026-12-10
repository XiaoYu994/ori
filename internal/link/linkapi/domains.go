package linkapi

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

// DomainStore 定义自定义品牌域名 HTTP 管理模块依赖的 PostgreSQL 存储接口。
type DomainStore interface {
	ListDomains(ctx context.Context, tenantID int64) ([]link.Domain, error)
	CreateDomain(ctx context.Context, tenantID int64, host string, createdBy *int64, maxDomains int) (*link.Domain, error)
	RequestDomainVerify(ctx context.Context, tenantID, domainID int64) (*link.Domain, error)
	DeleteDomain(ctx context.Context, tenantID, domainID int64, force bool) (link.DeleteDomainResult, error)
}

// DomainCacheInvalidator 在强制删除域名后同步失效域名验证缓存与受影响短链缓存。
type DomainCacheInvalidator interface {
	InvalidateDomain(ctx context.Context, host string, activeCodes []string)
}

// DomainsOption 配置自定义域名 HTTP 模块的可选行为。
type DomainsOption func(*domainsModule)

// WithDomainCacheInvalidator 注入删除域名时的同步缓存失效器。
func WithDomainCacheInvalidator(cache DomainCacheInvalidator) DomainsOption {
	return func(m *domainsModule) {
		m.cache = cache
	}
}

// WithReservedDomainHosts 配置平台保留域名列表（如控制台和默认短链域名），禁止租户重复绑定。
func WithReservedDomainHosts(hosts ...string) DomainsOption {
	return func(m *domainsModule) {
		if m.reservedHosts == nil {
			m.reservedHosts = make(map[string]struct{}, len(hosts))
		}
		for _, h := range hosts {
			if norm := link.NormalizeRequestHost(h); norm != "" {
				m.reservedHosts[norm] = struct{}{}
			}
		}
	}
}

// WithDomainMaxPerTenant 覆盖单租户最多绑定的活跃自定义域名数量（<=0 回退默认值）。
func WithDomainMaxPerTenant(maxDomains int) DomainsOption {
	return func(m *domainsModule) {
		if maxDomains > 0 {
			m.maxPerTenant = maxDomains
		}
	}
}

// WithDomainCNAMETarget 设置向租户展示的可选推荐 CNAME 指向目标主机名。
func WithDomainCNAMETarget(target string) DomainsOption {
	return func(m *domainsModule) {
		m.cnameTarget = link.NormalizeRequestHost(target)
	}
}

// WithDomainDemoSandbox 注入演示沙盒策略，禁止在演示组织内绑定新的自定义品牌域名。
func WithDomainDemoSandbox(policy *console.DemoSandboxPolicy) DomainsOption {
	return func(m *domainsModule) {
		m.demoSandbox = policy
	}
}

type domainsModule struct {
	store         DomainStore
	cache         DomainCacheInvalidator
	reservedHosts map[string]struct{}
	maxPerTenant  int
	cnameTarget   string
	demoSandbox   *console.DemoSandboxPolicy
}

// NewDomainsModule 构造自定义品牌域名管理 HTTP 模块（/api/v1/domains*）。
func NewDomainsModule(store DomainStore, opts ...DomainsOption) console.Module {
	if store == nil {
		return nil
	}
	m := &domainsModule{
		store: store,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *domainsModule) Name() string { return console.ModuleDomains }

func (m *domainsModule) ErrorCodes() []string { return DomainErrorCodes() }

func (m *domainsModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *domainsModule) RegisterRoutes(r console.RouteRegistrar) {
	h := &domainHandler{
		logger:        r.Logger,
		domains:       m.store,
		cache:         m.cache,
		reservedHosts: m.reservedHosts,
		maxPerTenant:  m.maxPerTenant,
		cnameTarget:   m.cnameTarget,
		demoSandbox:   m.demoSandbox,
	}
	r.Mux.Handle("GET "+console.APIV1Prefix+"/domains", r.Console(identity.PermLinksRead, h.handleList))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/domains", r.UserConsole(identity.PermDomainsWrite, console.WrapModuleIdempotency(r, console.IdempotencyScopeTenant, "POST "+console.APIV1Prefix+"/domains", h.handleCreate)))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/domains/{id}/verify", r.UserConsole(identity.PermDomainsWrite, h.handleVerify))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/domains/{id}", r.UserConsole(identity.PermDomainsWrite, h.handleDelete))
}

type domainHandler struct {
	logger        *slog.Logger
	domains       DomainStore
	cache         DomainCacheInvalidator
	reservedHosts map[string]struct{}
	maxPerTenant  int
	cnameTarget   string
	demoSandbox   *console.DemoSandboxPolicy
}

type createDomainRequest struct {
	Host string `json:"host"`
}

type domainResponse struct {
	ID                int64             `json:"id"`
	Host              string            `json:"host"`
	Status            link.DomainStatus `json:"status"`
	TXTRecordHost     string            `json:"txt_record_host"`
	VerificationToken string            `json:"verification_token"`
	CNAMETarget       string            `json:"cname_target,omitempty"`
	LastError         string            `json:"last_error,omitempty"`
	VerifiedAt        *time.Time        `json:"verified_at,omitempty"`
	LastCheckedAt     *time.Time        `json:"last_checked_at,omitempty"`
	ActiveLinkCount   int64             `json:"active_link_count"`
	CreatedAt         time.Time         `json:"created_at"`
	UpdatedAt         time.Time         `json:"updated_at"`
}

type listDomainsResponse struct {
	Items []domainResponse `json:"items"`
}

func newDomainResponse(d link.Domain, cnameTarget string) domainResponse {
	return domainResponse{
		ID:                d.ID,
		Host:              d.Host,
		Status:            d.Status,
		TXTRecordHost:     link.VerifyTXTRecordHost(d.Host),
		VerificationToken: d.VerificationToken,
		CNAMETarget:       cnameTarget,
		LastError:         d.LastError,
		VerifiedAt:        d.VerifiedAt,
		LastCheckedAt:     d.LastCheckedAt,
		ActiveLinkCount:   d.ActiveLinkCount,
		CreatedAt:         d.CreatedAt,
		UpdatedAt:         d.UpdatedAt,
	}
}

func (h *domainHandler) handleList(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "domain.list")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	items, err := h.domains.ListDomains(r.Context(), p.Tenant.ID)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "list domains", err)
		return
	}
	resp := listDomainsResponse{Items: make([]domainResponse, 0, len(items))}
	for _, item := range items {
		resp.Items = append(resp.Items, newDomainResponse(item, h.cnameTarget))
	}
	logx.AddAttrs(r.Context(), slog.Int("rows", len(resp.Items)))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, resp)
}

func (h *domainHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "domain.create")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	if h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "custom domains cannot be bound in demo organizations")
		return
	}
	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req createDomainRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		var apiErr *httpx.APIError
		if console.IsJSONFieldError(err, "host") {
			apiErr = console.InvalidFieldError(CodeInvalidDomainHost, "invalid host", "host")
		} else {
			apiErr = console.InvalidRequestError(console.DecodeErrorMessage(err))
		}
		httpx.WriteAPIError(h.logger, r.Context(), w, apiErr)
		return
	}

	host, err := link.NormalizeHost(req.Host)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "normalize domain host", err)
		return
	}
	if _, reserved := h.reservedHosts[host]; reserved {
		console.WriteMappedError(h.logger, w, r, "create domain", link.ErrDomainReserved)
		return
	}

	var createdBy *int64
	if p.ActorKind == identity.ActorUser && p.ActorID > 0 {
		uid := p.ActorID
		createdBy = &uid
	}
	maxDomains := h.maxPerTenant
	if maxDomains <= 0 {
		maxDomains = p.Tenant.Entitlements().MaxDomains
	}
	created, err := h.domains.CreateDomain(r.Context(), p.Tenant.ID, host, createdBy, maxDomains)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "create domain", err, "domain_host", host)
		return
	}

	logx.SetResource(r.Context(), "domain", strconv.FormatInt(created.ID, 10))
	logx.AddAttrs(r.Context(), slog.String("domain_host", created.Host))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusCreated, newDomainResponse(*created, h.cnameTarget))
}

func (h *domainHandler) handleVerify(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "domain.verify")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	domainID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidFieldError(CodeInvalidDomainID, "invalid domain id", "domain_id"))
		return
	}
	logx.SetResource(r.Context(), "domain", strconv.FormatInt(domainID, 10))

	dom, err := h.domains.RequestDomainVerify(r.Context(), p.Tenant.ID, domainID)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "verify domain", err, "domain_id", domainID)
		return
	}
	logx.AddAttrs(r.Context(), slog.String("domain_host", dom.Host))
	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusAccepted, newDomainResponse(*dom, h.cnameTarget))
}

func (h *domainHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "domain.delete")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}
	domainID, ok := console.ParsePositiveInt64(r.PathValue("id"))
	if !ok {
		httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidFieldError(CodeInvalidDomainID, "invalid domain id", "domain_id"))
		return
	}
	force, apiErr := parseBoolQueryParam(r.URL.Query().Get("force"))
	if apiErr != nil {
		httpx.WriteAPIError(h.logger, r.Context(), w, apiErr)
		return
	}
	logx.SetResource(r.Context(), "domain", strconv.FormatInt(domainID, 10))
	logx.AddAttrs(r.Context(), slog.Bool("force", force))

	res, err := h.domains.DeleteDomain(r.Context(), p.Tenant.ID, domainID, force)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "delete domain", err, "domain_id", domainID)
		return
	}
	if res.Host != "" {
		logx.AddAttrs(r.Context(), slog.String("domain_host", res.Host))
		// 仅当删除前该行持有全局 verified 资格时才写域负缓存并驱逐短链，
		// 防止他租户反复创建并删除同名 pending/failed 域名打瘫已验证域名。
		if h.cache != nil && res.WasVerified {
			h.cache.InvalidateDomain(r.Context(), res.Host, res.AffectedCodes)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func parseBoolQueryParam(raw string) (bool, *httpx.APIError) {
	switch strings.TrimSpace(raw) {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	default:
		return false, console.InvalidRequestError("invalid force parameter")
	}
}
