package console

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"

	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
)

/*
MaxRequestBodyBytes 限制创建与轻量管理 JSON 请求体的大小（16 KiB）。
JSON 可以把每个字符写成 \uXXXX，2048 字节 URL 与 200 字节标题最坏膨胀约 13.8 KiB，
16 KiB 在留足合法裕度的同时避免 console 壳层反向依赖 link 包常量。
*/
const (
	// DefaultListLimit 是管理列表接口的默认分页条数。
	DefaultListLimit = 20
	// MaxListLimit 是管理列表接口允许的最大分页条数。
	MaxListLimit = 100

	// MaxRequestBodyBytes 是 ReadSmallRequestBody 允许的最大单次请求体字节数。
	MaxRequestBodyBytes = 16 << 10
)

/*
DecodeExpiresAtError 把带 expires_at 字段的 JSON 解码错误收口为字段级结构化错误。
*/
func DecodeExpiresAtError(err error) *httpx.APIError {
	if IsJSONFieldError(err, "expires_at") {
		return InvalidFieldError(CodeInvalidExpiresAt, "invalid expires_at", "expires_at")
	}
	return InvalidRequestError(DecodeErrorMessage(err))
}

/*
DecodeStrict 按严格模式解码单个 JSON 值：
使用 Go 标准库 encoding/json/v2 一次性拒绝未知字段、重复键、大小写偏差与尾部多余内容，
并保留带 JSON Pointer 与哨兵错误的结构化 *jsonv2.SemanticError，避免靠截取 err.Error() 字符串分流。
*/
func DecodeStrict(body []byte, dst any) error {
	return jsonv2.Unmarshal(body, dst, jsonv2.RejectUnknownMembers(true))
}

// IsJSONFieldError 报告 err 是否是指定顶层 JSON 字段的值解码失败（不含未知字段错误）。
func IsJSONFieldError(err error, field string) bool {
	serr, ok := errors.AsType[*jsonv2.SemanticError](err)
	if !ok || errors.Is(serr.Err, jsonv2.ErrUnknownName) {
		return false
	}
	return serr.JSONPointer == jsontext.Pointer("/"+field)
}

// DecodeErrorMessage 把通用 JSON 解码错误收成给客户端的短句。
// 未知字段返回字段名（防止 expires_at 拼错成 expire_at 时静默忽略），其余语法与类型错统一收成 invalid JSON body。
// 需要按字段返回专属提示的接口先用 IsJSONFieldError 映射，再回落到这里。
func DecodeErrorMessage(err error) string {
	if serr, ok := errors.AsType[*jsonv2.SemanticError](err); ok && errors.Is(serr.Err, jsonv2.ErrUnknownName) {
		return fmt.Sprintf("unknown field %q", serr.JSONPointer.LastToken())
	}
	return "invalid JSON body"
}

/*
ReadSmallRequestBody 读取管理 API 共用的小型 JSON 请求体，并限制大小。
返回 false 表示已经处理完响应（客户端断开、413、408、400 或服务端误关 body 的 500），handler 直接返回。

一次读完整个 body：MaxBytesReader 的超限错误才能暴露出来，
不会只解析第一个 JSON 值就把没读的尾巴放过去。
客户端引发的读体失败（畸形 chunked、慢速读超时等）只记 Warn，不记 Error，
避免状态码 4xx 与服务端 Error 告警级别冲突。
*/
func ReadSmallRequestBody(logger *slog.Logger, w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	return ReadRequestBodyWithLimit(logger, w, r, int64(MaxRequestBodyBytes))
}

// ReadRequestBodyWithLimit 按指定字节上限读取请求体，统一处理断连、413、408 与 400。
func ReadRequestBodyWithLimit(logger *slog.Logger, w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, bool) {
	if maxBytes <= 0 {
		maxBytes = int64(MaxRequestBodyBytes)
	}
	if httpx.IsClientGone(logger, r) {
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if httpx.IsClientGone(logger, r) {
			return nil, false
		}
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			httpx.WriteError(logger, r.Context(), w, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "request body too large")
			return nil, false
		}
		if errors.Is(err, http.ErrBodyReadAfterClose) {
			WriteMappedError(logger, w, r, "read request body", err)
			return nil, false
		}
		if isReadBodyTimeout(r.Context(), err) {
			if logx.RequestEventFrom(r.Context()) != nil {
				logx.SetOp(r.Context(), "read request body")
			} else if logger != nil {
				logger.WarnContext(r.Context(), "read request body timed out", "err", err)
			}
			httpx.WriteAPIError(logger, r.Context(), w,
				httpx.NewAPIError(http.StatusRequestTimeout, CodeRequestTimeout, "request timed out").WithCause(err))
			return nil, false
		}
		if logx.RequestEventFrom(r.Context()) != nil {
			logx.SetOp(r.Context(), "read request body")
		} else if logger != nil {
			logger.WarnContext(r.Context(), "read request body", "err", err)
		}
		httpx.WriteAPIError(logger, r.Context(), w,
			httpx.NewAPIError(http.StatusBadRequest, CodeInvalidRequest, "read request body").WithCause(err))
		return nil, false
	}
	return body, true
}

func isReadBodyTimeout(ctx context.Context, err error) bool {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return true
	}
	return false
}
