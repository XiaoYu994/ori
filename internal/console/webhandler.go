package console

import (
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"

	"ori/internal/platform/httpx"
)

const webContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

/*
newWebSPAHandler 托管前端构建产物目录（WEB_DIST_DIR）。
- 严格放行 /api、/r、/healthz、/readyz、/metrics 的 404 语义，绝不把不存在的 API 或短链路径回退到 index.html；
- 命中 /api/* 未知端点时统一返回 JSON {code: "NOT_FOUND", message: "not found"}（含非 GET/HEAD 请求）；
- 非 API 路径只接受 GET/HEAD，命中真实静态文件直接返回，否则回退 index.html 支撑前端路由。
*/
func newWebSPAHandler(distDir string, logger *slog.Logger) http.Handler {
	fsys := os.DirFS(distDir)
	fileServer := http.FileServerFS(fsys)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleanPath := path.Clean("/" + r.URL.Path)
		if isReservedAPIPath(cleanPath) {
			httpx.WriteError(logger, r.Context(), w, http.StatusNotFound, CodeNotFound, "not found")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		if isReservedBackendPath(cleanPath) {
			http.NotFound(w, r)
			return
		}

		rel := strings.TrimPrefix(cleanPath, "/")
		if rel != "" {
			if info, err := fs.Stat(fsys, rel); err == nil && !info.IsDir() {
				setWebSecurityHeaders(w)
				if strings.HasPrefix(rel, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				fileServer.ServeHTTP(w, r)
				return
			}
		}

		// 前端路由回退到 index.html，不缓存以便发布新版本后立刻生效。
		indexBytes, err := fs.ReadFile(fsys, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		setWebSecurityHeaders(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(indexBytes)
		}
	})
}

func setWebSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", webContentSecurityPolicy)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
}

func isReservedAPIPath(cleanPath string) bool {
	return cleanPath == "/api" || strings.HasPrefix(cleanPath, "/api/")
}

func isReservedBackendPath(cleanPath string) bool {
	return cleanPath == "/r" || strings.HasPrefix(cleanPath, "/r/") ||
		cleanPath == "/healthz" || cleanPath == "/readyz" || cleanPath == "/metrics"
}
