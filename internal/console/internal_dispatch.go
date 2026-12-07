package console

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"ori/internal/identity"
	"ori/internal/platform/logx"
)

type internalAPIKeyDispatchKey struct{}

func withInternalAPIKeyDispatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalAPIKeyDispatchKey{}, struct{}{})
}

func isInternalAPIKeyDispatch(ctx context.Context) bool {
	return ctx != nil && ctx.Value(internalAPIKeyDispatchKey{}) != nil
}

/*
internalAPITransport 在同一 console 进程内把已通过外层 APIKeyOnly 鉴权与限流的子请求
（如远程 MCP 工具调用）直接分发到注册好的 REST 路由，复用完整的参数校验、权限白名单、
幂等键与领域错误映射，同时避免重复消耗 IP/租户限流额度或二次查库鉴权。
*/
type internalAPITransport struct {
	target http.Handler
}

func (s *Server) newInternalAPITransport(mux *http.ServeMux) http.RoundTripper {
	return &internalAPITransport{
		target: s.wrapErrorMappers(mux),
	}
}

func (t *internalAPITransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.Body != nil {
		defer func() { _ = req.Body.Close() }()
	}
	if req == nil || req.URL == nil {
		return nil, errors.New("internal api dispatch: request and URL are required")
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	cleanPath := path.Clean("/" + req.URL.Path)
	if !strings.HasPrefix(cleanPath, APIV1Prefix+"/") ||
		cleanPath == APIV1Prefix+"/mcp" ||
		strings.HasPrefix(cleanPath, APIV1Prefix+"/mcp/") {
		return nil, fmt.Errorf("internal api dispatch: path %q is not allowed", cleanPath)
	}
	p, ok := principalFrom(req.Context())
	if !ok || !identity.ValidAPIKeyPrincipal(p) {
		return nil, errors.New("internal api dispatch: missing authenticated api key principal")
	}

	// 为内部子请求挂接独立 RequestEvent，避免子路由的 SetAction/SetErrorCode 覆写外层 /api/v1/mcp 访问日志。
	subCtx, _ := logx.WithRequestEvent(req.Context())
	subCtx = withInternalAPIKeyDispatch(subCtx)
	subReq := req.Clone(subCtx)
	subReq.RequestURI = ""
	if subReq.Body == nil {
		subReq.Body = http.NoBody
	}

	rw := &inMemoryResponseWriter{
		header: make(http.Header),
		status: http.StatusOK,
	}
	t.target.ServeHTTP(rw, subReq)

	bodyBytes := rw.body.Bytes()
	return &http.Response{
		StatusCode:    rw.status,
		Status:        fmt.Sprintf("%d %s", rw.status, http.StatusText(rw.status)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        rw.header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(bodyBytes)),
		ContentLength: int64(len(bodyBytes)),
		Request:       req,
	}, nil
}

type inMemoryResponseWriter struct {
	header      http.Header
	body        bytes.Buffer
	status      int
	wroteHeader bool
}

func (w *inMemoryResponseWriter) Header() http.Header {
	return w.header
}

func (w *inMemoryResponseWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	w.status = statusCode
	w.wroteHeader = true
}

func (w *inMemoryResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(p)
}

func (w *inMemoryResponseWriter) Flush() {}
