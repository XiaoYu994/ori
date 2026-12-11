package redirector

import (
	"io"
	"net/http"

	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

const tlsAskPath = "/internal/tls-ask"

/*
handleTLSAsk 为反向代理（如 Caddy on_demand_tls ask）校验待签发证书的域名是否合法。
该端点只挂载在 OpsHandler，不暴露于 Routes / RoutesBusiness 公网路由；
平台默认主机名直接放行 200（0 DB/Redis 查询），其余域名要求通过 NormalizeHost 并查得 verified 状态。
*/
func (s *Server) handleTLSAsk(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(s.logger, r) {
		return
	}

	logx.SetAction(r.Context(), "domain.tls_ask")
	w.Header().Set("Cache-Control", "no-store")

	host, err := link.NormalizeHost(r.URL.Query().Get("domain"))
	if err != nil {
		// 公网裸 IP 或畸形 SNI 触发 Caddy on_demand_tls 属于常态预期拒绝，非慢请求降级为 DEBUG 防止刷屏 WARN。
		logx.MarkExpectedClientError(r.Context())
		httpx.WriteError(s.logger, r.Context(), w, http.StatusBadRequest, "INVALID_DOMAIN", "invalid domain")
		return
	}
	logx.SetResource(r.Context(), "domain", host)

	if _, isDefault := s.defaultHosts[host]; isDefault {
		writeTLSAskOK(w)
		return
	}

	verified, err := s.store.IsVerifiedDomain(r.Context(), host)
	if err != nil {
		httpx.HandleStoreError(s.logger, w, r, "check verified domain", err, "domain_host", host)
		return
	}
	if !verified {
		logx.MarkExpectedClientError(r.Context())
		httpx.WriteError(s.logger, r.Context(), w, http.StatusForbidden, "DOMAIN_NOT_ALLOWED", "domain is not verified")
		return
	}
	writeTLSAskOK(w)
}

func writeTLSAskOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}
