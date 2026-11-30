package redirector

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

/*
handleRedirect 把 /r/{code} 302 跳转到原始 URL。
短码不存在或已过期映射成 404，存储故障映射成 500，处理超时映射成 504。
客户端断开时直接返回，不写响应，也不记点击。
ServeMux 的 GET 模式同时匹配 HEAD。点击只统计 GET：探针、预览和扫描器的 HEAD 仍返回 302。
*/
func (s *Server) handleRedirect(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}

	logx.SetAction(r.Context(), "link.redirect")
	code := r.PathValue("code")
	// 非法短码不可能存在。先 404，避免超长 code 变成超长缓存 key 或污染日志资源字段。
	if !link.ValidCode(code) {
		s.writeNotFound(r, w)
		return
	}
	logx.SetResource(r.Context(), "link", code)

	l, err := s.store.GetByCode(r.Context(), code)
	if err != nil {
		if errors.Is(err, link.ErrNotFound) {
			s.writeNotFound(r, w)
			return
		}
		httpx.HandleStoreError(s.logger, w, r, "get link", err, "code", code)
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
		s.recordClick(r, l.ID)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.Redirect(w, r, l.URL, http.StatusFound)
}

func (s *Server) writeNotFound(r *http.Request, w http.ResponseWriter) {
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
func (s *Server) recordClick(r *http.Request, id int64) {
	if s.clicks == nil || id <= 0 {
		return
	}
	clientIP := httpx.ClientIPFrom(r.Context())
	s.clicks.Record(click.NewClick(click.Input{
		LinkID:    id,
		At:        time.Now().UTC(),
		Referer:   r.Referer(),
		UserAgent: r.UserAgent(),
		ClientIP:  clientIP,
		Country:   s.resolveCountry(r, clientIP),
		Trigger:   click.TriggerFromQuery(r.URL.Query().Get("qr")),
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
