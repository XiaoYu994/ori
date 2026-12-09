package httpx

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecovererPassesThrough(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	handler := recoverer(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusCreated)
	}
	if buf.Len() != 0 {
		t.Errorf("log = %s, want empty", buf.String())
	}
}

func TestRecovererTurnsPanicIntoInternalError(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	handler := recoverer(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/r/abc", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if got, want := strings.TrimSpace(rec.Body.String()), `{"code":"INTERNAL_ERROR","message":"internal error"}`; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}

	entry := oneLogEntry(t, &buf)
	if entry["msg"] != "panic" {
		t.Errorf("msg = %v, want panic", entry["msg"])
	}
	if entry["err"] != "boom" {
		t.Errorf("err = %v, want boom", entry["err"])
	}
	if entry["path"] != "/r/abc" {
		t.Errorf("path = %v, want /r/abc", entry["path"])
	}
	stack, _ := entry["stack"].(string)
	if !strings.Contains(stack, "recoverer") {
		t.Errorf("stack = %q, want it to include recoverer", stack)
	}
}

func TestRecovererRepanicsAbortHandler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := recoverer(logger)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))

	defer func() {
		rec := recover()
		err, ok := rec.(error)
		if !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Fatalf("recover() = %v, want http.ErrAbortHandler", rec)
		}
	}()

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/r/abc", nil))
	t.Fatal("ServeHTTP returned, want panic")
}

func TestRecovererAbortsWithoutCorruptingCommittedResponse(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	handler := recoverer(logger)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "id,code\n1,abc\n")
		panic("mid-response boom")
	}))

	rec := httptest.NewRecorder()
	sw := acquireStatusWriter(rec)
	defer releaseStatusWriter(sw)

	var caught any
	func() {
		defer func() { caught = recover() }()
		handler.ServeHTTP(sw, httptest.NewRequest(http.MethodGet, "/export", nil))
	}()

	err, ok := caught.(error)
	if !ok || !errors.Is(err, http.ErrAbortHandler) {
		t.Fatalf("recover() = %v, want http.ErrAbortHandler", caught)
	}
	if rec.Body.String() != "id,code\n1,abc\n" {
		t.Fatalf("body = %q, must not append JSON error to committed 200 body", rec.Body.String())
	}
	entry := oneLogEntry(t, &buf)
	if entry["msg"] != "panic" || entry["err"] != "mid-response boom" {
		t.Fatalf("log entry = %+v, want panic with mid-response boom", entry)
	}
}
