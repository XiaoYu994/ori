package httpx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"

	"ori/internal/platform/logx"
)

// requestIDHeader 是响应里带回的请求编号，调用方报障时可以拿出这个值来查日志。
// 预规范化为 CanonicalMIMEHeaderKey 形式（"X-Request-Id"），与 HTTP 线上传输一致且避免热路径每次 Header Get/Set 重复分配规范化字符串。
const requestIDHeader = "X-Request-Id"

// maxRequestIDLen 限制调用方传入的编号长度，避免超长字符串把日志撑爆。
const maxRequestIDLen = 128

/*
attachRequestID 为每个请求生成服务端权威编号，写进响应头并返回挂载了 request_id 的 context。
客户端传来的 X-Request-ID 即使字符合法也不再覆写服务端 request_id 或审计表 request_id，
而是在通过字符校验后额外挂进 client_request_id 日志字段，保留跨系统排障线索。

由 observe 中间件在入口统一调用并与 RequestEvent / requestMeta 合并为单次 r.WithContext，
避免多中间件层重复浅拷贝 http.Request。
*/
func attachRequestID(w http.ResponseWriter, r *http.Request) context.Context {
	id := newRequestID()
	ctx := withRequestID(r.Context(), id)
	if clientID := r.Header.Get(requestIDHeader); validRequestID(clientID) {
		ctx = logx.WithClientRequestID(ctx, clientID)
	}
	w.Header().Set(requestIDHeader, id)
	return ctx
}

func withRequestID(ctx context.Context, id string) context.Context {
	return logx.WithRequestID(ctx, id)
}

// RequestIDFrom 从请求 context 取出服务端签发的请求编号；不存在时返回空字符串。
func RequestIDFrom(ctx context.Context) string {
	return logx.RequestIDFrom(ctx)
}

// ClientRequestIDFrom 从请求 context 取出调用方传入的合法 X-Request-ID；未传入或非法时返回空字符串。
func ClientRequestIDFrom(ctx context.Context) string {
	return logx.ClientRequestIDFrom(ctx)
}

// validRequestID 只接受短的可见 ASCII，拒绝空格、换行和其他符号。
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.':
		default:
			return false
		}
	}
	return true
}

// newRequestID 生成 32 位十六进制编号；Go 1.24+ 保证 crypto/rand.Read 永不返回错误。
// 使用栈上 [32]byte 数组编码再转 string，省去 hex.EncodeToString 的中间堆切片分配。
func newRequestID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	var dst [32]byte
	hex.Encode(dst[:], buf[:])
	return string(dst[:])
}
