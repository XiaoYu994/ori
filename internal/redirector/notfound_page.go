package redirector

import (
	"bytes"
	"html/template"
	"net/http"
	"strconv"
	"strings"

	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

const (
	notFoundPageCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	maxDisplayRunes = 64
)

type notFoundPageData struct {
	Path string
}

/*
notFoundPageTmpl 是公开短链 /r/{code} 不可访问时面向浏览器的自包含 404 页面：
- 与控制台保持同一套 Ori（折羽）纸墨手绘 + 荧光笔视觉语言，零外链、零脚本；
- 文案严格统一为「短链接无法访问 / 该短链接不存在或已失效」，不泄露不存在、过期、停用、封禁或软删的内部状态差异。
*/
var notFoundPageTmpl = template.Must(template.New("shortlink-not-found").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>404 · 短链接无法访问 · Ori</title>
  <link rel="icon" type="image/svg+xml" href="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 28 28' fill='none'%3E%3Crect x='1.5' y='1.5' width='25' height='25' rx='6' fill='%23ffffff' stroke='%231f1e1b' stroke-width='2'/%3E%3Cpath d='M22 6L6 13L12.5 15.8L15 22L22 6Z' fill='%23fef08a' stroke='%231f1e1b' stroke-width='1.7' stroke-linejoin='round'/%3E%3C/svg%3E">
  <style>
    :root {
      --paper: #fdfbf6;
      --paper-warm: #f6f1e6;
      --card: #ffffff;
      --ink: #1f1e1b;
      --ink-secondary: #4a4843;
      --ink-muted: #6b6860;
      --border-soft: #e5dfd3;
      --hl-yellow: #fef08a;
      --hl-peach: #fdba74;
    }
    * { box-sizing: border-box; }
    html, body { height: 100%; margin: 0; }
    body {
      font-family: 'PingFang SC', 'Hiragino Sans GB', 'Noto Sans SC', 'Microsoft YaHei', -apple-system, BlinkMacSystemFont, sans-serif;
      color: var(--ink);
      background-color: var(--paper);
      background-image: radial-gradient(rgba(31, 30, 27, 0.11) 1px, transparent 1px);
      background-size: 20px 20px;
      -webkit-font-smoothing: antialiased;
    }
    .page {
      min-height: 100%;
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      padding: 40px 16px;
    }
    .shell {
      width: 100%;
      max-width: 440px;
      display: flex;
      flex-direction: column;
      gap: 16px;
    }
    .topbar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      padding: 0 2px;
      animation: fade-up 280ms cubic-bezier(0.16, 1, 0.3, 1) both;
    }
    .brand {
      display: inline-flex;
      align-items: center;
      gap: 10px;
      user-select: none;
    }
    .brand-icon {
      width: 32px;
      height: 32px;
      border-radius: 8px;
      border: 1.5px solid var(--ink);
      background: var(--card);
      box-shadow: 2px 2px 0 var(--ink);
      display: inline-flex;
      align-items: center;
      justify-content: center;
      flex-shrink: 0;
    }
    .brand-text {
      display: inline-flex;
      align-items: baseline;
      gap: 6px;
    }
    .brand-name {
      font-size: 16px;
      font-weight: 700;
      letter-spacing: -0.02em;
    }
    .brand-sub {
      font-size: 12px;
      font-weight: 600;
      padding: 2px 6px;
      border-radius: 6px 9px 7px 8px;
      background-image: linear-gradient(102deg, rgba(254, 240, 138, 0.28) 0%, rgba(254, 240, 138, 0.92) 8%, rgba(254, 240, 138, 0.88) 92%, rgba(254, 240, 138, 0.3) 100%);
    }
    .topbar-tag {
      font-size: 12px;
      font-weight: 500;
      color: var(--ink-muted);
    }
    .card {
      background: var(--card);
      border: 1.5px solid var(--ink);
      border-radius: 12px 14px 13px 11px / 11px 13px 14px 12px;
      box-shadow: 3px 3px 0 var(--ink);
      overflow: hidden;
      animation: card-enter 320ms cubic-bezier(0.16, 1, 0.3, 1) both;
    }
    .stripe {
      height: 6px;
      width: 100%;
      border-bottom: 1px solid var(--ink);
      background-color: var(--hl-peach);
      background-image: repeating-linear-gradient(
        -55deg,
        rgba(31, 30, 27, 0.16) 0,
        rgba(31, 30, 27, 0.16) 1.5px,
        transparent 1.5px,
        transparent 5.5px
      );
    }
    .content {
      padding: 24px;
      display: flex;
      flex-direction: column;
      gap: 20px;
    }
    .head {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      gap: 12px;
    }
    h1 {
      margin: 0;
      font-size: 20px;
      line-height: 1.3;
      font-weight: 700;
      letter-spacing: -0.02em;
    }
    .brush {
      position: relative;
      display: inline-block;
      z-index: 0;
    }
    .brush::after {
      content: '';
      position: absolute;
      left: -2px;
      right: -2px;
      bottom: 2px;
      height: 7px;
      border-radius: 3px 6px 4px 5px;
      background: var(--hl-yellow);
      z-index: -1;
      transform-origin: left center;
      animation: brush-swipe 420ms cubic-bezier(0.22, 1, 0.36, 1) 150ms both;
    }
    .stamp {
      flex-shrink: 0;
      user-select: none;
      border-radius: 6px;
      border: 1.5px dashed rgba(31, 30, 27, 0.8);
      background: rgba(253, 186, 116, 0.3);
      padding: 4px 8px;
      font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
      font-size: 12px;
      font-weight: 700;
      letter-spacing: 0.04em;
      animation: stamp-land 420ms cubic-bezier(0.16, 1, 0.3, 1) 140ms both;
    }
    .hero {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 16px;
      padding: 16px 20px;
      border-radius: 12px;
      border: 1px dashed rgba(31, 30, 27, 0.3);
      background: var(--paper);
      user-select: none;
    }
    .code404 {
      display: flex;
      align-items: baseline;
      gap: 4px;
      font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
      font-variant-numeric: tabular-nums;
    }
    .digit {
      font-size: 48px;
      line-height: 1;
      font-weight: 700;
      letter-spacing: -0.04em;
    }
    .zero-stamp {
      position: relative;
      display: inline-flex;
      width: 44px;
      height: 44px;
      align-items: center;
      justify-content: center;
      vertical-align: middle;
      margin: 0 -2px;
      transform: rotate(-6deg);
    }
    .zero-stamp svg {
      position: absolute;
      inset: 0;
      width: 100%;
      height: 100%;
    }
    .zero-inner {
      position: relative;
      z-index: 1;
      width: 28px;
      height: 28px;
      display: flex;
      align-items: center;
      justify-content: center;
      border-radius: 2px;
      border: 1px solid rgba(31, 30, 27, 0.8);
      background: rgba(253, 186, 116, 0.55);
      font-size: 18px;
      font-weight: 700;
    }
    .plane-svg {
      width: 148px;
      height: 74px;
      flex-shrink: 0;
    }
    .dash-flow { animation: dash-flow 4.5s linear infinite; }
    .plane-float {
      animation: plane-float 5.2s ease-in-out infinite;
      transform-box: fill-box;
      transform-origin: center;
    }
    .meta {
      display: flex;
      flex-direction: column;
      gap: 10px;
    }
    .desc {
      margin: 0;
      font-size: 14px;
      line-height: 1.6;
      color: var(--ink-secondary);
    }
    .path-pill {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 12px;
      padding: 8px 12px;
      border-radius: 8px;
      border: 1px solid var(--border-soft);
      background: rgba(246, 241, 230, 0.75);
      font-size: 12px;
    }
    .path-label {
      flex-shrink: 0;
      color: var(--ink-muted);
    }
    .path-value {
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
      font-weight: 600;
      color: var(--ink);
    }
    .footer {
      margin: 0;
      text-align: center;
      font-size: 12px;
      color: var(--ink-muted);
      animation: fade-up 280ms cubic-bezier(0.16, 1, 0.3, 1) both;
    }
    @keyframes card-enter {
      from { opacity: 0; transform: translateY(12px) scale(0.988); }
      to { opacity: 1; transform: translateY(0) scale(1); }
    }
    @keyframes fade-up {
      from { opacity: 0; transform: translateY(8px); }
      to { opacity: 1; transform: translateY(0); }
    }
    @keyframes stamp-land {
      0% { opacity: 0; transform: rotate(-12deg) scale(1.22); }
      65% { opacity: 1; transform: rotate(-2.5deg) scale(0.96); }
      100% { opacity: 1; transform: rotate(-4deg) scale(1); }
    }
    @keyframes brush-swipe {
      from { transform: scaleX(0); opacity: 0.4; }
      to { transform: scaleX(1); opacity: 1; }
    }
    @keyframes plane-float {
      0%, 100% { transform: translate(0, 0) rotate(0deg); }
      50% { transform: translate(3px, -5px) rotate(-2deg); }
    }
    @keyframes dash-flow {
      from { stroke-dashoffset: 0; }
      to { stroke-dashoffset: -40; }
    }
    @media (max-width: 420px) {
      .hero { padding: 14px 12px; gap: 8px; }
      .digit { font-size: 40px; }
      .plane-svg { width: 124px; height: 62px; }
    }
    @media (prefers-reduced-motion: reduce) {
      .topbar, .card, .brush::after, .stamp, .dash-flow, .plane-float, .footer {
        animation: none !important;
      }
      .stamp { transform: rotate(-4deg); }
    }
  </style>
</head>
<body>
  <main class="page">
    <div class="shell">
      <div class="topbar">
        <div class="brand">
          <div class="brand-icon" aria-hidden="true">
            <svg viewBox="0 0 28 28" width="20" height="20" fill="none">
              <path d="M4.5 21.5C6.5 21 8 19.8 9.2 18.5" stroke="#FDBA74" stroke-width="2" stroke-linecap="round" stroke-dasharray="2 3"/>
              <path d="M23.5 5.5L5.2 13.1L12.1 16L14.8 22.8L23.5 5.5Z" fill="#FEF08A" stroke="#1F1E1B" stroke-width="1.65" stroke-linejoin="round"/>
              <path d="M23.5 5.5L12.1 16" stroke="#1F1E1B" stroke-width="1.45" stroke-linecap="round"/>
              <path d="M12.1 16L16.3 18.9" stroke="#1F1E1B" stroke-width="1.25" stroke-linecap="round"/>
            </svg>
          </div>
          <div class="brand-text">
            <span class="brand-name">Ori</span>
            <span class="brand-sub">折羽</span>
          </div>
        </div>
        <span class="topbar-tag">短链跳转服务</span>
      </div>

      <section class="card" aria-labelledby="nf-title">
        <div class="stripe" aria-hidden="true"></div>
        <div class="content">
          <div class="head">
            <h1 id="nf-title"><span class="brush">短链接无法访问</span></h1>
            <span class="stamp" aria-hidden="true">RETURN · 404</span>
          </div>

          <div class="hero" aria-hidden="true">
            <div class="code404">
              <span class="digit">4</span>
              <span class="zero-stamp">
                <svg viewBox="0 0 40 40" fill="none">
                  <path d="M4 2H9A2.2 2.2 0 0 0 13 2H18A2.2 2.2 0 0 0 22 2H27A2.2 2.2 0 0 0 31 2H36A2 2 0 0 1 38 4V9A2.2 2.2 0 0 0 38 13V18A2.2 2.2 0 0 0 38 22V27A2.2 2.2 0 0 0 38 31V36A2 2 0 0 1 36 38H31A2.2 2.2 0 0 0 27 38H22A2.2 2.2 0 0 0 18 38H13A2.2 2.2 0 0 0 9 38H4A2 2 0 0 1 2 36V31A2.2 2.2 0 0 0 2 27V22A2.2 2.2 0 0 0 2 18V13A2.2 2.2 0 0 0 2 9V4A2 2 0 0 1 4 2Z" fill="#FFFFFF" stroke="#1F1E1B" stroke-width="1.4"/>
                </svg>
                <span class="zero-inner">0</span>
              </span>
              <span class="digit">4</span>
            </div>

            <svg class="plane-svg" viewBox="0 0 165 88" fill="none">
              <path class="dash-flow" d="M8 70C42 74 72 56 68 38C64 22 42 26 46 42C50 58 92 52 118 30" stroke="#1F1E1B" stroke-opacity="0.52" stroke-width="1.6" stroke-dasharray="4 5" stroke-linecap="round"/>
              <g class="plane-float">
                <path d="M154 14L114 26L128 34L133 48L154 14Z" fill="#FEF08A" stroke="#1F1E1B" stroke-width="1.8" stroke-linejoin="round"/>
                <path d="M154 14L128 34" stroke="#1F1E1B" stroke-width="1.5" stroke-linecap="round"/>
                <path d="M128 34L138 40" stroke="#1F1E1B" stroke-width="1.2" stroke-linecap="round"/>
              </g>
              <path d="M104 14C104 10 110 10 110 14C110 16.5 107 17 107 19.5" stroke="#1F1E1B" stroke-width="1.6" stroke-linecap="round"/>
              <circle cx="107" cy="23" r="1" fill="#1F1E1B"/>
            </svg>
          </div>

          <div class="meta">
            <p class="desc">该短链接不存在或已失效。</p>
            <div class="path-pill">
              <span class="path-label">请求路径</span>
              <code class="path-value" title="{{.Path}}">{{.Path}}</code>
            </div>
          </div>
        </div>
      </section>

      <p class="footer">Ori · 折羽短链</p>
    </div>
  </main>
</body>
</html>
`))

// acceptsHTML 判断客户端是否显式偏好 text/html 响应（浏览器页面导航）：
// 仅在 Accept 显式声明 text/html（排除通配媒体类型）且其权重不低于 application/json 时返回 true，
// 保证 curl、监控探针与 API 客户端始终沿用既有 JSON 错误契约。
func acceptsHTML(accept string) bool {
	if accept == "" {
		return false
	}
	var htmlQ, jsonQ float64
	for part := range strings.SplitSeq(accept, ",") {
		media, params, _ := strings.Cut(part, ";")
		media = strings.ToLower(strings.TrimSpace(media))
		if media != "text/html" && media != "application/json" {
			continue
		}
		q := parseAcceptQuality(params)
		if q <= 0 {
			continue
		}
		switch media {
		case "text/html":
			if q > htmlQ {
				htmlQ = q
			}
		case "application/json":
			if q > jsonQ {
				jsonQ = q
			}
		}
	}
	return htmlQ > 0 && htmlQ >= jsonQ
}

func parseAcceptQuality(params string) float64 {
	if params == "" {
		return 1
	}
	for param := range strings.SplitSeq(params, ";") {
		k, v, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || !(q >= 0 && q <= 1) {
			return 0
		}
		return q
	}
	return 1
}

// formatNotFoundPath 剔除控制字符并截断超长路径，防止畸形超长 /r/{code} 撑大 404 页面。
func formatNotFoundPath(rawPath string) string {
	var b strings.Builder
	count := 0
	for _, r := range rawPath {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if count >= maxDisplayRunes {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		count++
	}
	if b.Len() == 0 {
		return redirectPrefix
	}
	return b.String()
}

func (s *Server) writeNotFoundHTML(r *http.Request, w http.ResponseWriter) {
	var buf bytes.Buffer
	if err := notFoundPageTmpl.Execute(&buf, notFoundPageData{
		Path: formatNotFoundPath(r.URL.Path),
	}); err != nil {
		s.logger.ErrorContext(r.Context(), "render shortlink not found page", "err", err)
		httpx.WriteError(s.logger, r.Context(), w, http.StatusNotFound, "LINK_NOT_FOUND", "link not found")
		return
	}

	// 与 httpx.WriteError 对齐：将业务错误码写入请求宽事件与链路追踪。
	logx.SetErrorCode(r.Context(), "LINK_NOT_FOUND")
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", notFoundPageCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusNotFound)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(buf.Bytes())
}
