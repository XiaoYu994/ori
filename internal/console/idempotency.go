package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"time"

	"ori/internal/httpx"
	"ori/internal/identity"
)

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

var idempotencyReplayHeaderWhitelist = []string{"Content-Type", "Location", "ETag"}

// IdempotencyStore 定义管理进程写接口幂等性所需的持久化能力（ADR 0043）。
type IdempotencyStore interface {
	BeginIdempotency(ctx context.Context, params identity.IdempotencyBeginParams) (identity.IdempotencyBeginResult, error)
	CompleteIdempotency(ctx context.Context, scopeKind identity.IdempotencyScope, scopeID, recordID int64, resp identity.IdempotencyResponse, ttl time.Duration) error
	ReleaseIdempotency(ctx context.Context, scopeKind identity.IdempotencyScope, scopeID, recordID int64) error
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

func computeIdempotencyRequestHash(method, routePattern string, body []byte) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte(method))
	_, _ = h.Write([]byte{'\n'})
	_, _ = h.Write([]byte(routePattern))
	_, _ = h.Write([]byte{'\n'})
	_, _ = h.Write(body)
	return h.Sum(nil)
}

func idempotencyScopeID(logger *slog.Logger, w http.ResponseWriter, r *http.Request, scope identity.IdempotencyScope) (int64, bool) {
	switch scope {
	case identity.IdempotencyScopeTenant:
		p, ok := principalOrInternalError(logger, w, r)
		if !ok {
			return 0, false
		}
		return p.Tenant.ID, true
	case identity.IdempotencyScopeUser:
		info, ok := sessionInfoOrInternalError(logger, w, r)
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
requireIdempotency 为非一次性敏感写接口提供 Idempotency-Key 幂等去重与 2xx 响应重放（ADR 0043）。
必须挂在鉴权、限流、权限与 CSRF 校验之后：只有合法调用方才会分配幂等槽位，未带头直接零开销放行。
*/
func requireIdempotency(
	logger *slog.Logger,
	store IdempotencyStore,
	scope identity.IdempotencyScope,
	routePattern string,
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
		body, ok := readSmallRequestBody(logger, w, r)
		if !ok {
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		scopeID, ok := idempotencyScopeID(logger, w, r, scope)
		if !ok {
			return
		}

		keySum := sha256.Sum256([]byte(rawKey))
		reqHash := computeIdempotencyRequestHash(r.Method, routePattern, body)

		beginRes, err := store.BeginIdempotency(r.Context(), identity.IdempotencyBeginParams{
			ScopeKind:   scope,
			ScopeID:     scopeID,
			MethodRoute: routePattern,
			KeyHash:     keySum[:],
			RequestHash: reqHash,
			LeaseTTL:    idempotencyLeaseTTL,
		})
		if err != nil {
			writeMappedError(logger, w, r, "begin idempotency", err)
			return
		}

		switch beginRes.Outcome {
		case identity.IdempotencyOutcomeInProgress:
			w.Header().Set("Retry-After", "1")
			httpx.WriteError(logger, r.Context(), w, http.StatusConflict, CodeIdempotencyInProgress, "request with this Idempotency-Key is already in progress")
			return
		case identity.IdempotencyOutcomeHashMismatch:
			httpx.WriteError(logger, r.Context(), w, http.StatusUnprocessableEntity, CodeIdempotencyKeyReused, "Idempotency-Key cannot be reused with a different request payload")
			return
		case identity.IdempotencyOutcomeCompleted:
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
			w.Header().Set(IdempotencyReplayedHeader, "true")
			w.WriteHeader(beginRes.Response.StatusCode)
			if len(beginRes.Response.Body) > 0 {
				_, _ = w.Write(beginRes.Response.Body)
			}
			return
		case identity.IdempotencyOutcomeAcquired:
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
			compErr := store.CompleteIdempotency(persistCtx, scope, scopeID, beginRes.RecordID, identity.IdempotencyResponse{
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
