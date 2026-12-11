package console

import (
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"

	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

const webContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

/*
newWebSPAHandler 托管前端构建产物目录（WEB_DIST_DIR）。
- 严格放行 /api、/r、/healthz、/readyz、/metrics 的 404 语义，绝不把不存在的 API 或短链路径回退到 index.html；
- 命中 /api/* 未知端点时统一返回 JSON {code: "NOT_FOUND", message: "not found"}（含非 GET/HEAD 请求）；
- 非 API 路径只接受 GET/HEAD，命中真实静态文件直接返回；缺失的静态文件/点文件/构建产物（/assets/* 或路径含 '.'）直接返回 404 且降级为 DEBUG，其余前端路由回退 index.html。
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
			logx.MarkExpectedClientError(r.Context())
			http.NotFound(w, r)
			return
		}
		if isReservedBackendPath(cleanPath) {
			logx.MarkExpectedClientError(r.Context())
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
			if isMissingStaticFilePath(cleanPath) {
				logx.MarkExpectedClientError(r.Context())
				http.NotFound(w, r)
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

var apiProbeMethods = [...]string{
	http.MethodGet,
	http.MethodHead,
	http.MethodPost,
	http.MethodPut,
	http.MethodPatch,
	http.MethodDelete,
	http.MethodOptions,
}

/*
wrapWebWithAPIMethodCheck 包装 SPA 根路由 "/"，在请求落入 /api/* 且同一 mux 为该路径
注册了其他 HTTP 方法时还原 405 Method Not Allowed + Allow 响应头：
Go 1.22+ ServeMux 在挂载无方法 "/" 兜底后，不会对仅有其他方法注册的精确 API 路由
（如 POST /api/v1/mcp、POST /api/v1/auth/logout）自动合成 405。
*/
func wrapWebWithAPIMethodCheck(mux *http.ServeMux, next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isReservedAPIPath(path.Clean("/" + r.URL.Path)) {
			if allowed := allowedAPIMethods(mux, r); len(allowed) > 0 {
				w.Header().Set("Allow", strings.Join(allowed, ", "))
				w.Header().Set("Cache-Control", "no-store")
				httpx.WriteError(logger, r.Context(), w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "method not allowed")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func allowedAPIMethods(mux *http.ServeMux, r *http.Request) []string {
	if mux == nil || r == nil || r.URL == nil {
		return nil
	}
	probe := *r
	var allowed []string
	for _, m := range apiProbeMethods {
		if m == r.Method {
			continue
		}
		probe.Method = m
		_, pat := mux.Handler(&probe)
		if pat != "" && pat != "/" {
			allowed = append(allowed, m)
		}
	}
	return allowed
}

func isReservedAPIPath(cleanPath string) bool {
	return cleanPath == "/api" || strings.HasPrefix(cleanPath, "/api/")
}

func isReservedBackendPath(cleanPath string) bool {
	return cleanPath == "/r" || strings.HasPrefix(cleanPath, "/r/") ||
		cleanPath == "/healthz" || cleanPath == "/readyz" || cleanPath == "/metrics"
}

// isMissingStaticFilePath 识别未命中磁盘文件的静态资源或隐藏/脚本文件探测（如 /assets/old.js、/phpinfo.php、/mandrill/.env、/.git/config）。
// 本应用前端 SPA 路由与短码 slug 均不含 '.'，因此命中此类路径直接返回 404，避免回退 index.html 误报 200。
func isMissingStaticFilePath(cleanPath string) bool {
	return cleanPath == "/assets" || strings.HasPrefix(cleanPath, "/assets/") || strings.Contains(cleanPath, ".")
}
