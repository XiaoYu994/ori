package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"time"

	"ori/internal/platform/httpx"
)

// IdempotencyScope 表示幂等键所属的隔离作用域。
type IdempotencyScope string

const (
	// IdempotencyScopeTenant 用于组织作用域写接口（如 POST /api/v1/links、/api/v1/tags）。
	IdempotencyScopeTenant IdempotencyScope = "tenant"
	// IdempotencyScopeUser 用于尚未归属特定组织的纯用户作用域写接口（如 POST /api/v1/orgs）。
	IdempotencyScopeUser IdempotencyScope = "user"
)

// IdempotencyOutcome 表示 BeginIdempotency 抢占或匹配已有记录的结果状态。
type IdempotencyOutcome string

const (
	// IdempotencyOutcomeAcquired 表示当前请求成功拿到 in_progress 租约，应继续执行业务逻辑。
	IdempotencyOutcomeAcquired IdempotencyOutcome = "acquired"
	// IdempotencyOutcomeCompleted 表示相同键与请求摘要已成功完成，可直接重放持久化响应。
	IdempotencyOutcomeCompleted IdempotencyOutcome = "completed"
	// IdempotencyOutcomeInProgress 表示相同键且同请求摘要仍在执行中（未过期）。
	IdempotencyOutcomeInProgress IdempotencyOutcome = "in_progress"
	// IdempotencyOutcomeHashMismatch 表示相同作用域+键+路由被复用了不同的请求体摘要。
	IdempotencyOutcomeHashMismatch IdempotencyOutcome = "hash_mismatch"
)

// IdempotencyBeginParams 描述开始或查询一次幂等执行所需的作用域与摘要。
type IdempotencyBeginParams struct {
	ScopeKind   IdempotencyScope
	ScopeID     int64
	MethodRoute string
	KeyHash     []byte
	RequestHash []byte
	LeaseTTL    time.Duration
}

// IdempotencyResponse 描述幂等完成时持久化的 2xx 响应快照（仅保存白名单响应头）。
type IdempotencyResponse struct {
	StatusCode int
	Headers    map[string]string
	Body       []byte
}

// IdempotencyBeginResult 返回幂等开始判定结果及重放快照或本次占用的 RecordID。
type IdempotencyBeginResult struct {
	Outcome  IdempotencyOutcome
	RecordID int64
	Response *IdempotencyResponse
}

const (
	// IdempotencyHeader 是客户端随写请求发送的幂等键请求头。
	IdempotencyHeader = "Idempotency-Key"
	// IdempotencyReplayedHeader 在命中已完成记录重放时设为 "true"。
	IdempotencyReplayedHeader = "Idempotency-Replayed"

	maxIdempotencyKeyLen      = 128
	idempotencyLeaseTTL       = 30 * time.Second
	idempotencyResultTTL      = 24 * time.Hour
	idempotencyPersistTimeout = 5 * time.Second
)

var idempotencyReplayHeaderWhitelist = []string{"Content-Type", "Location", "ETag", "X-Content-Type-Options"}

// IdempotencyStore 定义管理进程写接口幂等性所需的持久化能力。
type IdempotencyStore interface {
	BeginIdempotency(ctx context.Context, params IdempotencyBeginParams) (IdempotencyBeginResult, error)
	CompleteIdempotency(ctx context.Context, scopeKind IdempotencyScope, scopeID, recordID int64, resp IdempotencyResponse, ttl time.Duration) error
	ReleaseIdempotency(ctx context.Context, scopeKind IdempotencyScope, scopeID, recordID int64) error
}

func validIdempotencyKey(key string) bool {
	if len(key) == 0 || len(key) > maxIdempotencyKeyLen {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x21 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

func computeIdempotencyRequestHash(method, routePattern, rawQuery string, body []byte) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte(method))
	_, _ = h.Write([]byte{'\n'})
	_, _ = h.Write([]byte(routePattern))
	_, _ = h.Write([]byte{'\n'})
	_, _ = h.Write([]byte(rawQuery))
	_, _ = h.Write([]byte{'\n'})
	_, _ = h.Write(body)
	return h.Sum(nil)
}

func idempotencyScopeID(logger *slog.Logger, w http.ResponseWriter, r *http.Request, scope IdempotencyScope) (int64, bool) {
	switch scope {
	case IdempotencyScopeTenant:
		p, ok := PrincipalOrInternalError(logger, w, r)
		if !ok {
			return 0, false
		}
		return p.Tenant.ID, true
	case IdempotencyScopeUser:
		info, ok := SessionInfoOrInternalError(logger, w, r)
		if !ok {
			return 0, false
		}
		return info.User.ID, true
	default:
		if logger != nil {
			logger.ErrorContext(r.Context(), "unsupported idempotency scope", "scope", scope)
		}
		httpx.WriteError(logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
		return 0, false
	}
}

/*
requireIdempotency 为非一次性敏感写接口提供 Idempotency-Key 幂等去重与 2xx 响应重放。
必须挂在鉴权、限流、权限与 CSRF 校验之后：只有合法调用方才会分配幂等槽位，未带头直接零开销放行。
*/
func requireIdempotency(
	logger *slog.Logger,
	store IdempotencyStore,
	scope IdempotencyScope,
	routePattern string,
	next http.HandlerFunc,
) http.HandlerFunc {
	return requireIdempotencyWithLimit(logger, store, scope, routePattern, int64(MaxRequestBodyBytes), next)
}

func requireIdempotencyWithLimit(
	logger *slog.Logger,
	store IdempotencyStore,
	scope IdempotencyScope,
	routePattern string,
	maxBodyBytes int64,
	next http.HandlerFunc,
) http.HandlerFunc {
	if store == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		vals := r.Header.Values(IdempotencyHeader)
		if len(vals) == 0 {
			next(w, r)
			return
		}
		if len(vals) > 1 {
			httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, CodeInvalidIdempotencyKey, "duplicate Idempotency-Key header")
			return
		}
		rawKey := vals[0]
		if !validIdempotencyKey(rawKey) {
			httpx.WriteError(logger, r.Context(), w, http.StatusBadRequest, CodeInvalidIdempotencyKey, "invalid Idempotency-Key header")
			return
		}
		if httpx.IsClientGone(logger, r) {
			return
		}

		if r.Body == nil {
			r.Body = http.NoBody
		}
		body, ok := ReadRequestBodyWithLimit(logger, w, r, maxBodyBytes)
		if !ok {
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		scopeID, ok := idempotencyScopeID(logger, w, r, scope)
		if !ok {
			return
		}

		keySum := sha256.Sum256([]byte(rawKey))
		reqHash := computeIdempotencyRequestHash(r.Method, routePattern, r.URL.RawQuery, body)

		beginRes, err := store.BeginIdempotency(r.Context(), IdempotencyBeginParams{
			ScopeKind:   scope,
			ScopeID:     scopeID,
			MethodRoute: routePattern,
			KeyHash:     keySum[:],
			RequestHash: reqHash,
			LeaseTTL:    idempotencyLeaseTTL,
		})
		if err != nil {
			WriteMappedError(logger, w, r, "begin idempotency", err)
			return
		}

		switch beginRes.Outcome {
		case IdempotencyOutcomeInProgress:
			w.Header().Set("Retry-After", "1")
			httpx.WriteError(logger, r.Context(), w, http.StatusConflict, CodeIdempotencyInProgress, "request with this Idempotency-Key is already in progress")
			return
		case IdempotencyOutcomeHashMismatch:
			httpx.WriteError(logger, r.Context(), w, http.StatusUnprocessableEntity, CodeIdempotencyKeyReused, "Idempotency-Key cannot be reused with a different request payload")
			return
		case IdempotencyOutcomeCompleted:
			if beginRes.Response == nil {
				if logger != nil {
					logger.ErrorContext(r.Context(), "completed idempotency record missing response snapshot")
				}
				httpx.WriteError(logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
				return
			}
			for _, name := range idempotencyReplayHeaderWhitelist {
				if val := beginRes.Response.Headers[name]; val != "" {
					w.Header().Set(name, val)
				}
			}
			if w.Header().Get("X-Content-Type-Options") == "" {
				w.Header().Set("X-Content-Type-Options", "nosniff")
			}
			w.Header().Set(IdempotencyReplayedHeader, "true")
			w.WriteHeader(beginRes.Response.StatusCode)
			if len(beginRes.Response.Body) > 0 {
				_, _ = w.Write(beginRes.Response.Body)
			}
			return
		case IdempotencyOutcomeAcquired:
		default:
			if logger != nil {
				logger.ErrorContext(r.Context(), "unexpected idempotency outcome", "outcome", beginRes.Outcome)
			}
			httpx.WriteError(logger, r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
			return
		}

		finalized := false
		defer func() {
			if finalized {
				return
			}
			relCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), idempotencyPersistTimeout)
			defer cancel()
			if relErr := store.ReleaseIdempotency(relCtx, scope, scopeID, beginRes.RecordID); relErr != nil && logger != nil {
				logger.WarnContext(r.Context(), "release idempotency key", "err", relErr, "record_id", beginRes.RecordID)
			}
		}()

		rec := newIdempotencyRecorder()
		next(rec, r)

		if !rec.wroteHeader && r.Context().Err() != nil {
			return
		}
		status := rec.statusCode
		if !rec.wroteHeader {
			status = http.StatusOK
		}

		if status >= 200 && status <= 299 {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), idempotencyPersistTimeout)
			compErr := store.CompleteIdempotency(persistCtx, scope, scopeID, beginRes.RecordID, IdempotencyResponse{
				StatusCode: status,
				Headers:    extractIdempotencyHeaders(rec.header),
				Body:       rec.buf.Bytes(),
			}, idempotencyResultTTL)
			cancel()
			if compErr != nil && logger != nil {
				logger.WarnContext(r.Context(), "complete idempotency key", "err", compErr, "record_id", beginRes.RecordID)
			}
			finalized = true
		} else {
			relCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), idempotencyPersistTimeout)
			relErr := store.ReleaseIdempotency(relCtx, scope, scopeID, beginRes.RecordID)
			cancel()
			if relErr != nil && logger != nil {
				logger.WarnContext(r.Context(), "release failed idempotency key", "err", relErr, "record_id", beginRes.RecordID)
			}
			finalized = true
		}

		copyHTTPHeaders(w.Header(), rec.header)
		if rec.wroteHeader {
			w.WriteHeader(rec.statusCode)
		}
		if rec.buf.Len() > 0 {
			_, _ = w.Write(rec.buf.Bytes())
		}
	}
}

type idempotencyRecorder struct {
	header      http.Header
	statusCode  int
	wroteHeader bool
	buf         bytes.Buffer
}

func newIdempotencyRecorder() *idempotencyRecorder {
	return &idempotencyRecorder{header: make(http.Header)}
}

func (r *idempotencyRecorder) Header() http.Header {
	return r.header
}

func (r *idempotencyRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.statusCode = code
	r.wroteHeader = true
}

func (r *idempotencyRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	return r.buf.Write(p)
}

func extractIdempotencyHeaders(src http.Header) map[string]string {
	out := make(map[string]string, len(idempotencyReplayHeaderWhitelist))
	for _, name := range idempotencyReplayHeaderWhitelist {
		if val := src.Get(name); val != "" {
			out[name] = val
		}
	}
	return out
}

func copyHTTPHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}
