package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAPIErrorBehaviorAndSerialization(t *testing.T) {
	cause := errors.New("sql: secret constraint details")
	base := NewAPIError(http.StatusConflict, CodeConflict, "conflict detected")
	derived := base.WithField("url").WithDetails(map[string]any{"current_version": 5}).WithCause(cause)

	// 原型不可被链式调用原地篡改。
	if len(base.Details) != 0 || base.Cause != nil {
		t.Fatalf("base mutated: %+v", base)
	}
	if !errors.Is(derived, cause) {
		t.Fatal("errors.Is did not unwrap Cause")
	}

	raw, err := json.Marshal(derived)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	body := string(raw)
	if strings.Contains(body, "secret") || strings.Contains(body, `"error"`) || strings.Contains(body, "409") {
		t.Fatalf("unexpected leakage or legacy key in json: %s", body)
	}

	var decoded struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded.Code != CodeConflict || decoded.Message != "conflict detected" ||
		decoded.Details["field"] != "url" || decoded.Details["current_version"] != float64(5) {
		t.Fatalf("decoded = %+v", decoded)
	}
}

func TestWriteAPIErrorSetsRequestEventCodeCauseSpanAndNosniff(t *testing.T) {
	exp := setupHTTPTestTracer(t)

	var buf bytes.Buffer
	srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 5*time.Second, newTestRegistry())
	cause := errors.New("db constraint violated")
	handler := srv.Handler(func(mux *http.ServeMux) {
		mux.HandleFunc("GET /bad", func(w http.ResponseWriter, r *http.Request) {
			WriteAPIError(srv.Logger(), r.Context(), w, NewAPIError(http.StatusBadRequest, CodeInvalidRequest, "bad input").WithCause(cause))
		})
	})

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/bad", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got, want := rec.Body.String(), `{"code":"INVALID_REQUEST","message":"bad input"}`; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
	entry := oneLogEntry(t, &buf)
	if entry["err_code"] != CodeInvalidRequest {
		t.Fatalf("err_code = %v, want %s", entry["err_code"], CodeInvalidRequest)
	}
	if entry["err"] != cause.Error() {
		t.Fatalf("err = %v, want %q", entry["err"], cause.Error())
	}
	spans := exp.GetSpans()
	if len(spans) != 1 || len(spans[0].Events) == 0 {
		t.Fatalf("expected span to record cause error event, spans = %+v", spans)
	}
}
