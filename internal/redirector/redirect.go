package redirector

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

/*
handlePrefixedRedirect 与 handleRootRedirect 分别处理 /r/{code} 与自定义品牌域名根路径 /{code}。
短码不存在、未命中当前域名或已过期映射成 404，存储故障映射成 500，处理超时映射成 504。
客户端断开时直接返回，不写响应，也不记点击。
ServeMux 的 GET 模式同时匹配 HEAD。点击只统计 GET：探针、预览和扫描器的 HEAD 仍返回 302。
*/
func (s *Server) handlePrefixedRedirect(w http.ResponseWriter, r *http.Request) {
	s.handleRedirect(w, r, false)
}

func (s *Server) handleRootRedirect(w http.ResponseWriter, r *http.Request) {
	s.handleRedirect(w, r, true)
}

/*
resolveLookupHost 按请求 Host 与路径形态决定跳转查询域：
  - 未配置 DefaultHosts 时（单机/开发默认态）全流量视为默认域，仅放行 /r/{code}；
  - 配置 DefaultHosts 后，命中默认域、IP、单标签（localhost/svc）或保留后缀（.local 等）视为默认域，仅放行 /r/{code}；
  - 其余合法公开域名视为租户自定义品牌域名，同时放行 /{slug} 与 /r/{slug}；
  - 畸形 Host 直接返回 false（404，不触发缓存/数据库查询）。
*/
func (s *Server) resolveLookupHost(rawHost string, rootPath bool) (lookupHost string, ok bool) {
	if len(s.defaultHosts) == 0 {
		return "", !rootPath
	}
	reqHost := link.NormalizeRequestHost(rawHost)
	if reqHost == "" {
		return "", false
	}
	if _, isDefault := s.defaultHosts[reqHost]; isDefault || !link.IsCustomDomainHost(reqHost) {
		return "", !rootPath
	}
	return reqHost, true
}

func (s *Server) handleRedirect(w http.ResponseWriter, r *http.Request, rootPath bool) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}

	logx.SetAction(r.Context(), "link.redirect")
	lookupHost, ok := s.resolveLookupHost(r.Host, rootPath)
	if !ok {
		s.writeNotFound(r, w, "invalid_host")
		return
	}

	code := r.PathValue("code")
	// 非法短码或自定义域名根路径下的保留词不可能存在；先 404，避免无效字符串污染缓存与日志。
	if !link.ValidLookupCode(code) || (rootPath && link.IsReservedSlug(code)) {
		s.writeNotFound(r, w, "invalid_code")
		return
	}
	logx.SetResource(r.Context(), "link", code)
	if lookupHost != "" {
		logx.AddAttrs(r.Context(), slog.String("domain_host", lookupHost))
		// 纵深防御：自定义域名先经 L1/L2 验证态门禁（热命中 0 RTT），防止已删/失效域名经残留缓存继续放行或被伪造 Host 探测污染短链缓存。
		verified, err := s.store.IsVerifiedDomain(r.Context(), lookupHost)
		if err != nil {
			httpx.HandleStoreError(s.logger, w, r, "check verified domain", err, "code", code, "domain_host", lookupHost)
			return
		}
		if !verified {
			s.writeNotFound(r, w, "unverified_domain")
			return
		}
	}

	l, err := s.store.GetByHostCode(r.Context(), lookupHost, code)
	if err != nil {
		if errors.Is(err, link.ErrNotFound) {
			s.writeNotFound(r, w, "not_found")
			return
		}
		if lookupHost != "" {
			httpx.HandleStoreError(s.logger, w, r, "get link", err, "code", code, "domain_host", lookupHost)
		} else {
			httpx.HandleStoreError(s.logger, w, r, "get link", err, "code", code)
		}
		return
	}

	logx.SetTenantID(r.Context(), l.TenantID)
	logx.AddAttrs(r.Context(),
		slog.Int64("link_id", l.ID),
		slog.String("dest_host", logx.URLHost(l.URL)),
	)

	/*
		查询返回之后再看一次。singleflight 不接收等待者的 ctx，
		等待期间断开的请求仍会拿到领头请求的链接。
		连接已经不在，这次跳转没有发生。
	*/
	if httpx.IsClientGone(s.logger, r) {
		return
	}
	if r.Method == http.MethodGet {
		s.recordClick(r, l.TenantID, l.ID)
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	// 入库 URL 已由 link.ValidateURL 保证为合法 http/https 绝对地址且无控制字符；
	// 常规纯 ASCII URL 直接写 Location + 302，省去 http.Redirect 内部的 url.Parse、HTML 转义与 81B 无效 body。
	// 含非 ASCII 字符或非标准地址回退 http.Redirect 以保留百分号转义兼容。
	if isASCIIAbsoluteHTTPURL(l.URL) {
		h.Set("Location", l.URL)
		w.WriteHeader(http.StatusFound)
		return
	}
	http.Redirect(w, r, l.URL, http.StatusFound)
}

func isASCIIAbsoluteHTTPURL(u string) bool {
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return false
	}
	for i := range len(u) {
		if u[i] < 0x21 || u[i] >= 0x7f {
			return false
		}
	}
	return true
}

func (s *Server) writeNotFound(r *http.Request, w http.ResponseWriter, reason string) {
	if reason != "" {
		logx.AddAttrs(r.Context(), slog.String("not_found_reason", reason))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Add("Vary", "Accept")
	if acceptsHTML(r.Header.Get("Accept")) {
		s.writeNotFoundHTML(r, w)
		return
	}
	httpx.WriteError(s.logger, r.Context(), w, http.StatusNotFound, "LINK_NOT_FOUND", "link not found")
}

/*
recordClick 在知道链接存在之后调用，构造来源、设备、客户端和访客哈希。
时间在进入 Recorder 时取，写库延迟不会把点击挪到第二天。

clicks 为 nil 时跳过。这里认的是接口本身为 nil，
(*click.Recorder)(nil) 放进接口后不等于 nil，调用 Record 会 panic。
*/
func (s *Server) recordClick(r *http.Request, tenantID, id int64) {
	if s.clicks == nil || id <= 0 {
		return
	}
	clientIP := httpx.ClientIPFrom(r.Context())
	trigger := click.TriggerClick
	if rawQuery := r.URL.RawQuery; rawQuery != "" {
		if rawQuery == "qr=1" {
			trigger = click.TriggerQR
		} else {
			trigger = click.TriggerFromQuery(r.URL.Query().Get("qr"))
		}
	}
	s.clicks.Record(click.NewClick(click.Input{
		TenantID:  tenantID,
		LinkID:    id,
		At:        time.Now().UTC(),
		Referer:   r.Referer(),
		UserAgent: r.UserAgent(),
		ClientIP:  clientIP,
		Country:   s.resolveCountry(r, clientIP),
		Trigger:   trigger,
		Salt:      s.visitorSalt,
	}))
}

/*
resolveCountry 优先读取经入口可信代理验真后的国家代码头，
头部未提供或为无效/占位符（如 XX/T1）时回退到本地离线 MMDB，最终兜底 unknown。
*/
func (s *Server) resolveCountry(r *http.Request, clientIP string) string {
	if s.geoCountryHeader != "" && httpx.FromTrustedProxyContext(r.Context()) {
		if code := click.NormalizeCountry(r.Header.Get(s.geoCountryHeader)); code != click.CountryUnknown {
			return code
		}
	}
	if s.geoLookup != nil && clientIP != "" {
		if code := click.NormalizeCountry(s.geoLookup.LookupCountry(clientIP)); code != click.CountryUnknown {
			return code
		}
	}
	return click.CountryUnknown
}
