package linkapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	"ori/internal/console"
	"ori/internal/link"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

type redirectCheckingTitleFetcher interface {
	FetchTitleWithCheck(ctx context.Context, rawURL string, checkURL func(*url.URL) error) (string, error)
}

var errDemoSandboxRedirectBlocked = errors.New("demo sandbox blocked redirect target")

type fetchTitleRequest struct {
	URL string `json:"url"`
}

type fetchTitleResponse struct {
	Title string `json:"title"`
}

/*
handleFetchTitle 校验目标 URL 语法后尽力抓取网页标题（og:title / twitter:title / <title>）。
仅在 URL 语法非法时返回 400；目标站不可达、超时、被 SSRF 拦截或非 HTML 均温和降级返回 200 {"title":""}，
确保创链流程永远不被外部页面异常阻断。
*/
func (h *linkHandler) handleFetchTitle(w http.ResponseWriter, r *http.Request) {
	if httpx.IsClientGone(h.logger, r) {
		return
	}
	logx.SetAction(r.Context(), "link.fetch_title")
	p, ok := console.PrincipalOrInternalError(h.logger, w, r)
	if !ok {
		return
	}

	body, ok := console.ReadSmallRequestBody(h.logger, w, r)
	if !ok {
		return
	}
	var req fetchTitleRequest
	if err := console.DecodeStrict(body, &req); err != nil {
		if console.IsJSONFieldError(err, "url") {
			httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidFieldError(CodeInvalidURL, "invalid url", "url"))
			return
		}
		httpx.WriteAPIError(h.logger, r.Context(), w, console.InvalidRequestError(console.DecodeErrorMessage(err)))
		return
	}

	validURL, err := link.ValidateURL(req.URL)
	if err != nil {
		console.WriteMappedError(h.logger, w, r, "validate fetch-title url", err)
		return
	}
	logx.AddAttrs(r.Context(), slog.String("dest_host", logx.URLHost(validURL)))
	isDemoOrg := h.demoSandbox.IsDemoOrg(p.Tenant.ExternalID)
	if isDemoOrg && !h.demoSandbox.AllowsTargetURL(validURL) {
		console.WriteDemoSandboxRestricted(h.logger, w, r, "demo sandbox only allows target URLs on allowlisted showcase domains")
		return
	}

	title := ""
	if h.titleFetcher != nil {
		var (
			fetched  string
			fetchErr error
		)
		if isDemoOrg {
			if rcFetcher, ok := h.titleFetcher.(redirectCheckingTitleFetcher); ok {
				fetched, fetchErr = rcFetcher.FetchTitleWithCheck(r.Context(), validURL, func(u *url.URL) error {
					if u == nil || !h.demoSandbox.AllowsTargetURL(u.String()) {
						return errDemoSandboxRedirectBlocked
					}
					return nil
				})
			} else {
				fetched, fetchErr = h.titleFetcher.FetchTitle(r.Context(), validURL)
			}
		} else {
			fetched, fetchErr = h.titleFetcher.FetchTitle(r.Context(), validURL)
		}
		if httpx.IsClientGone(h.logger, r) {
			return
		}
		if fetchErr != nil {
			if errors.Is(fetchErr, errDemoSandboxRedirectBlocked) {
				console.WriteDemoSandboxRestricted(h.logger, w, r, "demo sandbox only allows target URLs on allowlisted showcase domains")
				return
			}
			if h.logger != nil {
				h.logger.DebugContext(r.Context(), "fetch link title failed", "dest_host", logx.URLHost(validURL), "err", fetchErr)
			}
		} else if clean, vErr := link.ValidateTitle(fetched); vErr == nil {
			title = clean
		}
	}

	httpx.WriteJSON(h.logger, r.Context(), w, http.StatusOK, fetchTitleResponse{Title: title})
}
