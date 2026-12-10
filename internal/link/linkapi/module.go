// Package linkapi 实现管理进程（console）的短链 CRUD 与标签管理 HTTP 业务模块。
package linkapi

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/link"
)

/*
LinkCreator 是管理创建接口需要的存储能力。
接口定义在使用方；内存版、PostgreSQL 版和装饰器都只要满足它。
*/
type LinkCreator interface {
	Create(ctx context.Context, l *link.Link) error
}

/*
LinkAdminStore 是管理接口的存储能力。
所有方法都带 tenantID，由 handler 从鉴权 context 取出，不能来自请求体。
*/
type LinkAdminStore interface {
	List(ctx context.Context, opts link.ListOptions) ([]link.AdminLink, error)
	GetForTenant(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error)
	Update(ctx context.Context, tenantID int64, code string, domainID *int64, u link.Update) (*link.AdminLink, error)
	Delete(ctx context.Context, tenantID int64, code string, domainID *int64) (link.DeleteResult, error)
	Restore(ctx context.Context, tenantID int64, code string, domainID *int64) (*link.AdminLink, error)
	PermanentDelete(ctx context.Context, tenantID int64, code string, domainID *int64) (link.DeleteResult, error)
	BulkAction(ctx context.Context, tenantID int64, req link.BulkActionRequest) (*link.BulkActionResult, error)
}

// LinkStore 是管理进程核心短链接口需要的存储能力。
type LinkStore interface {
	LinkCreator
	LinkAdminStore
}

// TagStore 定义短链标签管理 HTTP 接口所需的存储能力，由 linkpg.Store 实现。
type TagStore interface {
	ListTags(ctx context.Context, tenantID int64) ([]link.Tag, error)
	CreateTag(ctx context.Context, tenantID int64, name string, color link.TagColor) (*link.Tag, error)
	UpdateTag(ctx context.Context, tenantID, tagID int64, u link.TagUpdate) (*link.Tag, error)
	DeleteTag(ctx context.Context, tenantID, tagID int64) error
}

// TitleFetcher 抽象安全抓取目标网页标题的能力（含可选 3xx 重定向目标校验，如演示沙盒白名单），
// 避免 linkapi 直接依赖出站网络与 SSRF 实现。
type TitleFetcher interface {
	FetchTitleWithCheck(ctx context.Context, rawURL string, checkURL func(*url.URL) error) (string, error)
}

type linkHandler struct {
	logger           *slog.Logger
	store            LinkCreator
	admin            LinkAdminStore
	titleFetcher     TitleFetcher
	demoSandbox      *console.DemoSandboxPolicy
	authz            console.Authorizer
	analyticsEnabled bool
	shutdownCh       <-chan struct{}
}

/*
handleAdminStoreError 统一管理接口的存储错误映射：
找不到（包括其他租户）一律 404；被封禁的链接 403，链接存在这件事不需要隐藏，
租户要能分清是自己删了还是被封了；其余交给 httpx.HandleStoreError。
*/
func (h *linkHandler) handleAdminStoreError(w http.ResponseWriter, r *http.Request, op string, err error, code string) {
	console.WriteMappedError(h.logger, w, r, op, err, "code", code)
}

// LinksOption 配置核心短链 HTTP 模块的可选依赖。
type LinksOption func(*linksModule)

// WithTitleFetcher 为 POST /api/v1/links/fetch-title 注入目标网页标题抓取器。
func WithTitleFetcher(fetcher TitleFetcher) LinksOption {
	return func(m *linksModule) {
		m.titleFetcher = fetcher
	}
}

// WithLinkDemoSandbox 注入演示沙盒策略，在演示组织创建、更新或抓取标题时限制目标 URL 仅指向白名单域名。
func WithLinkDemoSandbox(policy *console.DemoSandboxPolicy) LinksOption {
	return func(m *linksModule) {
		m.demoSandbox = policy
	}
}

type linksModule struct {
	store        LinkStore
	titleFetcher TitleFetcher
	demoSandbox  *console.DemoSandboxPolicy
}

// NewLinksModule 构造核心短链 CRUD 管理模块（/api/v1/links*，同时支持会话与 API Key 鉴权）。
func NewLinksModule(store LinkStore, opts ...LinksOption) console.Module {
	if store == nil {
		return nil
	}
	m := &linksModule{store: store}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *linksModule) Name() string { return console.ModuleLinks }

func (m *linksModule) ErrorCodes() []string { return LinkErrorCodes() }

func (m *linksModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

// StreamRoutes 声明需要豁免全局短超时的短链流式 CSV 导出路由。
func (m *linksModule) StreamRoutes() []string {
	return []string{"GET " + console.APIV1Prefix + "/links/export"}
}

func (m *linksModule) RegisterRoutes(r console.RouteRegistrar) {
	h := &linkHandler{
		logger:           r.Logger,
		store:            m.store,
		admin:            m.store,
		titleFetcher:     m.titleFetcher,
		demoSandbox:      m.demoSandbox,
		authz:            r.Authorizer,
		analyticsEnabled: r.HasModule != nil && r.HasModule(console.ModuleAnalytics),
		shutdownCh:       r.ShutdownCh,
	}
	r.Mux.Handle("POST "+console.APIV1Prefix+"/links", r.Console(identity.PermLinksWrite, console.WrapModuleIdempotency(r, console.IdempotencyScopeTenant, "POST "+console.APIV1Prefix+"/links", h.handleCreate)))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/links/fetch-title", r.Console(identity.PermLinksWrite, h.handleFetchTitle))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/links/bulk", r.Console(identity.PermLinksWrite, h.handleBulkAction))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/links/export", r.StreamConsole(identity.PermLinksRead, h.handleExport))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/links", r.Console(identity.PermLinksRead, h.handleList))
	r.Mux.Handle("GET "+console.APIV1Prefix+"/links/{code}", r.Console(identity.PermLinksRead, h.handleGet))
	r.Mux.Handle("PATCH "+console.APIV1Prefix+"/links/{code}", r.Console(identity.PermLinksWrite, h.handleUpdate))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/links/{code}", r.Console(identity.PermLinksWrite, h.handleDelete))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/links/{code}/restore", r.Console(identity.PermLinksWrite, h.handleRestore))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/links/{code}/permanent", r.Console(identity.PermLinksWrite, h.handlePermanentDelete))
}

type tagsModule struct {
	tags TagStore
}

// NewTagsModule 构造短链多对多标签管理模块（/api/v1/tags*，同时支持会话与 API Key 鉴权）。
func NewTagsModule(tags TagStore) console.Module {
	if tags == nil {
		return nil
	}
	return &tagsModule{tags: tags}
}

func (m *tagsModule) Name() string { return console.ModuleTags }

func (m *tagsModule) ErrorCodes() []string { return TagErrorCodes() }

func (m *tagsModule) ErrorMapper() *console.ErrorMapper { return sharedErrorMapper }

func (m *tagsModule) RegisterRoutes(r console.RouteRegistrar) {
	h := newTagHandler(r.Logger, m.tags)
	r.Mux.Handle("GET "+console.APIV1Prefix+"/tags", r.Console(identity.PermLinksRead, h.handleList))
	r.Mux.Handle("POST "+console.APIV1Prefix+"/tags", r.Console(identity.PermLinksWrite, console.WrapModuleIdempotency(r, console.IdempotencyScopeTenant, "POST "+console.APIV1Prefix+"/tags", h.handleCreate)))
	r.Mux.Handle("PATCH "+console.APIV1Prefix+"/tags/{id}", r.Console(identity.PermLinksWrite, h.handleUpdate))
	r.Mux.Handle("DELETE "+console.APIV1Prefix+"/tags/{id}", r.Console(identity.PermLinksWrite, h.handleDelete))
}
