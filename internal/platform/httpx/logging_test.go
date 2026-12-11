package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/trace"

	"ori/internal/platform/logx"
)

func TestLoggingRecordsStatus(t *testing.T) {
	tests := []struct {
		name   string
		handle func(http.ResponseWriter, *http.Request)
		want   int
	}{
		{
			name:   "explicit status",
			handle: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) },
			want:   http.StatusNoContent,
		},
		{
			name: "body without header",
			handle: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("ok"))
			},
			want: http.StatusOK,
		},
		{
			name: "first header wins",
			handle: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusCreated)
				w.WriteHeader(http.StatusInternalServerError)
			},
			want: http.StatusCreated,
		},
		{
			name: "handler writes nothing",
			// 没写响应时，服务器最终会补 200。NewRecorder 的 Code 也从 200 起。
			handle: func(http.ResponseWriter, *http.Request) {},
			want:   http.StatusOK,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 5*time.Second, newTestRegistry())
			handler := srv.Handler(func(mux *http.ServeMux) {
				mux.HandleFunc("POST /api/v1/links", tt.handle)
			})

			req := httptest.NewRequest(http.MethodPost, "/api/v1/links?token=secret", nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
			if strings.Contains(buf.String(), "secret") {
				t.Errorf("log contains query secret: %s", buf.String())
			}
			entry := oneLogEntry(t, &buf)
			if entry["msg"] != "request" {
				t.Errorf("msg = %v, want request", entry["msg"])
			}
			if entry["method"] != http.MethodPost {
				t.Errorf("method = %v, want %s", entry["method"], http.MethodPost)
			}
			if entry["path"] != "/api/v1/links" {
				t.Errorf("path = %v, want /api/v1/links", entry["path"])
			}
			if got := logStatus(t, entry); got != tt.want {
				t.Errorf("logged status = %d, want %d", got, tt.want)
			}
			ms, ok := entry["duration_ms"].(float64)
			if !ok || ms < 0 {
				t.Errorf("log duration_ms = %#v, want non-negative number", entry["duration_ms"])
			}
			if _, ok := entry["bytes"].(float64); !ok {
				t.Errorf("log missing numeric bytes: %+v", entry)
			}
		})
	}
}

func TestRoutesLogRequest(t *testing.T) {
	var buf bytes.Buffer
	srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 5*time.Second, newTestRegistry())

	rec := httptest.NewRecorder()
	handler := srv.Handler(func(mux *http.ServeMux) {
		mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("pong"))
		})
	})
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.RemoteAddr = "198.51.100.9:12345"
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	entry := oneLogEntry(t, &buf)
	if entry["path"] != "/ping" || entry["route"] != "GET /ping" || entry["ip"] != "198.51.100.9" {
		t.Errorf("access log = %+v", entry)
	}
	if entry["bytes"] != float64(4) {
		t.Errorf("bytes = %v, want 4", entry["bytes"])
	}
	if got := logStatus(t, entry); got != http.StatusOK {
		t.Errorf("logged status = %d, want %d", got, http.StatusOK)
	}
}

func TestLoggingProbeLevels(t *testing.T) {
	t.Run("2xx healthz and readyz suppressed at info and logged at debug", func(t *testing.T) {
		var buf bytes.Buffer
		var level slog.LevelVar
		level.Set(slog.LevelInfo)
		srv := New(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: &level})), 5*time.Second, newTestRegistry())
		srv.SetReadiness()
		handler := srv.Handler(nil)

		for _, path := range []string{"/healthz", "/readyz"} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", path, rec.Code)
			}
		}
		if buf.Len() != 0 {
			t.Fatalf("probe 200 logged at info level: %s", buf.String())
		}

		level.Set(slog.LevelDebug)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		entry := oneLogEntry(t, &buf)
		if entry["level"] != "DEBUG" || entry["path"] != "/healthz" {
			t.Errorf("probe debug log = %+v", entry)
		}
	})

	t.Run("non-2xx readyz still logged at info level", func(t *testing.T) {
		var buf bytes.Buffer
		srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 5*time.Second, newTestRegistry())
		handler := srv.Handler(nil)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET /readyz = %d, want 503", rec.Code)
		}

		entries := logEntries(t, &buf)
		var access map[string]any
		for _, entry := range entries {
			if entry["msg"] == "request" {
				access = entry
			}
		}
		if access == nil {
			t.Fatalf("missing access log: %s", buf.String())
		}
		if access["level"] != "INFO" || logStatus(t, access) != http.StatusServiceUnavailable {
			t.Errorf("probe non-2xx access log = %+v", access)
		}
	})
}

func TestLoggingSkipsMetrics(t *testing.T) {
	var buf bytes.Buffer
	srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 5*time.Second, newTestRegistry())
	handler := srv.Handler(nil)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, metricsPath, nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want %d", metricsPath, rec.Code, http.StatusOK)
	}
	if buf.Len() != 0 {
		t.Errorf("metrics request was logged: %s", buf.String())
	}
}

func oneLogEntry(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	entries := logEntries(t, buf)
	if len(entries) != 1 {
		t.Fatalf("log lines = %d, want 1\n%s", len(entries), buf.String())
	}
	return entries[0]
}

func logEntries(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	entries := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("decode log: %v\n%s", err, line)
		}
		entries = append(entries, entry)
	}
	return entries
}

func logStatus(t *testing.T, entry map[string]any) int {
	t.Helper()
	status, ok := entry["status"].(float64)
	if !ok {
		t.Fatalf("status = %#v, want number", entry["status"])
	}
	return int(status)
}

// TestLoggingRecordsClientCanceled 验证客户端断开、handler 没写响应时，访问日志记 499 而不是 200。
func TestLoggingRecordsClientCanceled(t *testing.T) {
	var buf bytes.Buffer
	srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 5*time.Second, newTestRegistry())
	handler := srv.Handler(func(mux *http.ServeMux) {
		mux.HandleFunc("GET /r/{code}", func(http.ResponseWriter, *http.Request) {
			// 真实 handler 在 IsClientGone 为 true 时直接 return，什么都不写。
		})
	})

	req := httptest.NewRequest(http.MethodGet, "/r/abc", nil)
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	req = req.WithContext(ctx)

	handler.ServeHTTP(httptest.NewRecorder(), req)

	entry := oneLogEntry(t, &buf)
	if got := logStatus(t, entry); got != statusClientClosedRequest {
		t.Errorf("logged status = %d, want %d", got, statusClientClosedRequest)
	}
	if entry["level"] != "INFO" {
		t.Errorf("level = %v, want INFO", entry["level"])
	}
}

func TestCanonicalLogLineEnrichmentAndGrading(t *testing.T) {
	tests := []struct {
		name           string
		treat404AsInfo bool
		slowThreshold  time.Duration
		handle         func(srv *Server, w http.ResponseWriter, r *http.Request)
		wantLevel      string
		check          func(t *testing.T, entry map[string]any)
	}{
		{
			name:      "2xx with cache and actor",
			wantLevel: "INFO",
			handle: func(_ *Server, w http.ResponseWriter, r *http.Request) {
				logx.SetActor(r.Context(), 7, "api_key", 10)
				logx.SetCacheResult(r.Context(), "hit")
				w.WriteHeader(http.StatusFound)
			},
			check: func(t *testing.T, entry map[string]any) {
				if entry["tenant_id"] != float64(7) || entry["actor"] != "api_key:10" || entry["cache"] != "hit" {
					t.Errorf("enriched entry = %+v", entry)
				}
			},
		},
		{
			name:      "403 error includes err_code at warn level",
			wantLevel: "WARN",
			handle: func(srv *Server, w http.ResponseWriter, r *http.Request) {
				logx.SetActor(r.Context(), 9, "user", 3)
				logx.SetAction(r.Context(), "link.delete")
				logx.SetResource(r.Context(), "link", "AbC123xy")
				logx.AddAttrs(r.Context(), slog.String("dest_host", "example.com"))
				WriteError(srv.Logger(), r.Context(), w, http.StatusForbidden, CodeForbidden, "forbidden")
			},
			check: func(t *testing.T, entry map[string]any) {
				if entry["err_code"] != CodeForbidden || entry["actor"] != "user:3" || entry["tenant_id"] != float64(9) ||
					entry["action"] != "link.delete" || entry["resource"] != "link:AbC123xy" || entry["dest_host"] != "example.com" {
					t.Errorf("403 entry = %+v", entry)
				}
			},
		},
		{
			name:      "429 rate limited includes retry_after",
			wantLevel: "WARN",
			handle: func(srv *Server, w http.ResponseWriter, r *http.Request) {
				logx.SetRateLimited(r.Context(), 5)
				WriteError(srv.Logger(), r.Context(), w, http.StatusTooManyRequests, CodeRateLimitExceeded, "rate limit exceeded")
			},
			check: func(t *testing.T, entry map[string]any) {
				if entry["retry_after"] != float64(5) || entry["err_code"] != CodeRateLimitExceeded {
					t.Errorf("429 entry = %+v", entry)
				}
			},
		},
		{
			name:           "404 default warn vs treat404AsInfo",
			treat404AsInfo: false,
			wantLevel:      "WARN",
			handle: func(srv *Server, w http.ResponseWriter, r *http.Request) {
				WriteError(srv.Logger(), r.Context(), w, http.StatusNotFound, CodeNotFound, "link not found")
			},
		},
		{
			name:           "redirector 404 stays info",
			treat404AsInfo: true,
			wantLevel:      "INFO",
			handle: func(srv *Server, w http.ResponseWriter, r *http.Request) {
				WriteError(srv.Logger(), r.Context(), w, http.StatusNotFound, CodeNotFound, "link not found")
			},
		},
		{
			name:      "500 error level",
			wantLevel: "ERROR",
			handle: func(srv *Server, w http.ResponseWriter, r *http.Request) {
				WriteError(srv.Logger(), r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
			},
		},
		{
			name:          "slow 200 promoted to warn",
			slowThreshold: time.Millisecond,
			wantLevel:     "WARN",
			handle: func(_ *Server, w http.ResponseWriter, _ *http.Request) {
				time.Sleep(5 * time.Millisecond)
				w.WriteHeader(http.StatusOK)
			},
			check: func(t *testing.T, entry map[string]any) {
				if entry["slow"] != true {
					t.Errorf("slow = %v, want true", entry["slow"])
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var buf bytes.Buffer
				srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 5*time.Second, newTestRegistry())
				srv.SetAccessLog(AccessLogOptions{
					SampleRate:     1,
					SlowThreshold:  tt.slowThreshold,
					Treat404AsInfo: tt.treat404AsInfo,
				})
				handler := srv.Handler(func(mux *http.ServeMux) {
					mux.HandleFunc("GET /test", func(w http.ResponseWriter, r *http.Request) {
						tt.handle(srv, w, r)
					})
				})
				handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/test", nil))

				entry := oneLogEntry(t, &buf)
				if entry["level"] != tt.wantLevel {
					t.Errorf("level = %v, want %s (entry=%+v)", entry["level"], tt.wantLevel, entry)
				}
				if tt.check != nil {
					tt.check(t, entry)
				}
			})
		})
	}
}

func TestAccessLogSamplingRetainsErrorsAndSlowRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		srv := New(slog.New(slog.NewJSONHandler(&buf, nil)), 5*time.Second, newTestRegistry())
		srv.SetAccessLog(AccessLogOptions{
			SampleRate:     0,
			SlowThreshold:  2 * time.Millisecond,
			Treat404AsInfo: true,
		})
		handler := srv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /ok", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			mux.HandleFunc("GET /missing", func(w http.ResponseWriter, r *http.Request) {
				WriteError(srv.Logger(), r.Context(), w, http.StatusNotFound, CodeNotFound, "link not found")
			})
			mux.HandleFunc("GET /forbidden", func(w http.ResponseWriter, r *http.Request) {
				WriteError(srv.Logger(), r.Context(), w, http.StatusForbidden, CodeForbidden, "forbidden")
			})
			mux.HandleFunc("GET /boom", func(w http.ResponseWriter, r *http.Request) {
				WriteError(srv.Logger(), r.Context(), w, http.StatusInternalServerError, CodeInternalError, "internal error")
			})
			mux.HandleFunc("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(5 * time.Millisecond)
				w.WriteHeader(http.StatusOK)
			})
		})

		for _, path := range []string{"/ok", "/missing", "/forbidden", "/boom", "/slow"} {
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		}

		entries := logEntries(t, &buf)
		if len(entries) != 3 {
			t.Fatalf("sampled entries = %d, want 3 (/forbidden, /boom, /slow):\n%s", len(entries), buf.String())
		}
		gotPaths := map[string]bool{}
		for _, entry := range entries {
			p, _ := entry["path"].(string)
			gotPaths[p] = true
		}
		for _, want := range []string{"/forbidden", "/boom", "/slow"} {
			if !gotPaths[want] {
				t.Errorf("missing retained path %s in %+v", want, gotPaths)
			}
		}
	})
}

func TestAccessLogSamplingTraceAlignedAndEmitsSampleRate(t *testing.T) {
	t.Run("sampled trace always retains info log without sample_rate", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := New(logger, 5*time.Second, newTestRegistry())
		srv.SetAccessLog(AccessLogOptions{SampleRate: 0, SlowThreshold: time.Hour})
		handler := srv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /ok", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		})

		traceID, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
		spanID, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
		sampledSC := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    traceID,
			SpanID:     spanID,
			TraceFlags: trace.FlagsSampled,
		})
		req := httptest.NewRequest(http.MethodGet, "/ok", nil)
		req = req.WithContext(trace.ContextWithSpanContext(req.Context(), sampledSC))
		handler.ServeHTTP(httptest.NewRecorder(), req)

		entry := oneLogEntry(t, &buf)
		if entry["status"] != float64(200) || entry["trace_sampled"] != true {
			t.Errorf("entry = %+v, want status=200 trace_sampled=true", entry)
		}
		if _, hasSR := entry["sample_rate"]; hasSR {
			t.Errorf("trace-forced log should not emit sample_rate: %+v", entry)
		}
	})

	t.Run("kept randomly sampled info log emits sample_rate", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := New(logger, 5*time.Second, newTestRegistry())
		srv.SetAccessLog(AccessLogOptions{SampleRate: 0.999999, SlowThreshold: time.Hour})
		handler := srv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /ok", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		})

		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ok", nil))
		entry := oneLogEntry(t, &buf)
		if entry["sample_rate"] != 0.999999 {
			t.Errorf("sample_rate = %v, want 0.999999", entry["sample_rate"])
		}
	})
}

func TestHandleStoreErrorSingleErrorLogAndPanicNotDoubleError(t *testing.T) {
	t.Run("store error emits single ERROR canonical log line when RequestEvent is mounted", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := New(logger, 5*time.Second, newTestRegistry())
		handler := srv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /fail", func(w http.ResponseWriter, r *http.Request) {
				HandleStoreError(srv.Logger(), w, r, "get link", errors.New("connection refused"), "code", "AbC123xy")
			})
		})

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fail", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}

		entry := oneLogEntry(t, &buf)
		if entry["level"] != "ERROR" || entry["msg"] != "request" || entry["op"] != "get link" ||
			entry["err_code"] != CodeInternalError || entry["err"] != "connection refused" || entry["code"] != "AbC123xy" {
			t.Errorf("canonical error log = %+v", entry)
		}
	})

	t.Run("store error falls back to direct log when RequestEvent is absent", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/fail", nil)
		HandleStoreError(logger, rec, req, "get link", errors.New("boom"))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		entry := oneLogEntry(t, &buf)
		if entry["level"] != "ERROR" || entry["msg"] != "get link" || entry["err"] != "boom" {
			t.Errorf("fallback log = %+v", entry)
		}
	})

	t.Run("panic emits recoverer ERROR stack plus WARN canonical log without double ERROR", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := New(logger, 5*time.Second, newTestRegistry())
		handler := srv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /panic", func(http.ResponseWriter, *http.Request) {
				panic("kaboom")
			})
		})

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panic", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}

		entries := logEntries(t, &buf)
		if len(entries) != 2 {
			t.Fatalf("entries = %d, want 2: %s", len(entries), buf.String())
		}
		errorCount := 0
		var sawPanic, sawAccess bool
		for _, e := range entries {
			if e["level"] == "ERROR" {
				errorCount++
			}
			switch e["msg"] {
			case "panic":
				sawPanic = true
				if e["level"] != "ERROR" {
					t.Errorf("panic log level = %v, want ERROR", e["level"])
				}
			case "request":
				sawAccess = true
				if e["level"] != "WARN" || e["panic"] != true || e["op"] != "panic" || e["err_code"] != CodeInternalError {
					t.Errorf("access log after panic = %+v", e)
				}
			}
		}
		if errorCount != 1 || !sawPanic || !sawAccess {
			t.Fatalf("errorCount=%d sawPanic=%v sawAccess=%v entries=%+v", errorCount, sawPanic, sawAccess, entries)
		}
	})

	t.Run("slow 499 client cancel promoted to WARN and retained under sampling", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var buf bytes.Buffer
			logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
			srv := New(logger, 5*time.Second, newTestRegistry())
			srv.SetAccessLog(AccessLogOptions{
				SampleRate:    0,
				SlowThreshold: 2 * time.Millisecond,
			})
			handler := srv.Handler(func(mux *http.ServeMux) {
				mux.HandleFunc("GET /slow-cancel", func(_ http.ResponseWriter, r *http.Request) {
					time.Sleep(5 * time.Millisecond)
					_ = r.Context().Err()
				})
			})

			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				time.Sleep(4 * time.Millisecond)
				cancel()
			}()
			req := httptest.NewRequest(http.MethodGet, "/slow-cancel", nil).WithContext(ctx)
			handler.ServeHTTP(httptest.NewRecorder(), req)

			entry := oneLogEntry(t, &buf)
			if entry["level"] != "WARN" || logStatus(t, entry) != statusClientClosedRequest || entry["slow"] != true {
				t.Errorf("slow 499 log = %+v, want WARN status=499 slow=true", entry)
			}
		})
	})

	t.Run("committed-header panic logs tenant and action on ERROR panic and WARN canonical log", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := New(logger, 5*time.Second, newTestRegistry())
		srv.SetAccessLog(AccessLogOptions{SampleRate: 0, SlowThreshold: time.Hour})
		handler := srv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /stream-panic", func(w http.ResponseWriter, r *http.Request) {
				logx.SetActor(r.Context(), 19, "user", 7)
				logx.SetAction(r.Context(), "audit.export")
				logx.SetResource(r.Context(), "audit", "tenant-19")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("partial"))
				panic("stream exploded")
			})
		})

		var caught any
		func() {
			defer func() { caught = recover() }()
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/stream-panic", nil))
		}()
		err, ok := caught.(error)
		if !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Fatalf("recover() = %v, want http.ErrAbortHandler", caught)
		}

		entries := logEntries(t, &buf)
		if len(entries) != 2 {
			t.Fatalf("entries = %d, want 2:\n%s", len(entries), buf.String())
		}
		var panicLog, accessLog map[string]any
		for _, e := range entries {
			switch e["msg"] {
			case "panic":
				panicLog = e
			case "request":
				accessLog = e
			}
		}
		if panicLog == nil || panicLog["level"] != "ERROR" ||
			panicLog["tenant_id"] != float64(19) || panicLog["actor"] != "user:7" ||
			panicLog["action"] != "audit.export" || panicLog["resource"] != "audit:tenant-19" {
			t.Errorf("panic log = %+v, want ERROR with tenant_id/actor/action/resource", panicLog)
		}
		if accessLog == nil || accessLog["level"] != "WARN" || accessLog["panic"] != true || logStatus(t, accessLog) != http.StatusOK {
			t.Errorf("access log after committed panic = %+v, want WARN panic=true status=200", accessLog)
		}
	})

	t.Run("WriteJSON marshal failure emits single ERROR canonical log line", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := New(logger, 5*time.Second, newTestRegistry())
		handler := srv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /bad-json", func(w http.ResponseWriter, r *http.Request) {
				WriteJSON(srv.Logger(), r.Context(), w, http.StatusOK, make(chan int))
			})
		})

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/bad-json", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}

		entry := oneLogEntry(t, &buf)
		if entry["level"] != "ERROR" || entry["msg"] != "request" ||
			entry["op"] != "marshal JSON response" || entry["err_code"] != CodeInternalError || entry["err"] == nil {
			t.Errorf("marshal failure canonical log = %+v", entry)
		}
	})
}

func TestExpectedClientErrorDowngradesToDebugUnlessSlowOr5xx(t *testing.T) {
	t.Run("fast expected 4xx is silent at INFO and emits DEBUG at DEBUG level", func(t *testing.T) {
		var infoBuf bytes.Buffer
		infoLogger, _ := logx.New(&infoBuf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		infoSrv := New(infoLogger, 5*time.Second, newTestRegistry())
		infoHandler := infoSrv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /gate", func(w http.ResponseWriter, r *http.Request) {
				logx.MarkExpectedClientError(r.Context())
				WriteError(infoSrv.Logger(), r.Context(), w, http.StatusForbidden, "GATE_DENIED", "denied")
			})
		})
		rec := httptest.NewRecorder()
		infoHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gate", nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if infoBuf.Len() != 0 {
			t.Fatalf("expected 0 logs at INFO level for expected 4xx, got:\n%s", infoBuf.String())
		}

		var dbgBuf bytes.Buffer
		dbgLogger, _ := logx.New(&dbgBuf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelDebug})
		dbgSrv := New(dbgLogger, 5*time.Second, newTestRegistry())
		dbgHandler := dbgSrv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /gate", func(w http.ResponseWriter, r *http.Request) {
				logx.MarkExpectedClientError(r.Context())
				WriteError(dbgSrv.Logger(), r.Context(), w, http.StatusForbidden, "GATE_DENIED", "denied")
			})
		})
		dbgHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/gate", nil))
		entry := oneLogEntry(t, &dbgBuf)
		if entry["level"] != "DEBUG" || logStatus(t, entry) != http.StatusForbidden || entry["err_code"] != "GATE_DENIED" {
			t.Errorf("debug log = %+v, want DEBUG 403 GATE_DENIED", entry)
		}
	})

	t.Run("slow expected 4xx still promotes to WARN", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var buf bytes.Buffer
			logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
			srv := New(logger, 5*time.Second, newTestRegistry())
			srv.SetAccessLog(AccessLogOptions{SampleRate: 0, SlowThreshold: 2 * time.Millisecond})
			handler := srv.Handler(func(mux *http.ServeMux) {
				mux.HandleFunc("GET /slow-gate", func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(5 * time.Millisecond)
					logx.MarkExpectedClientError(r.Context())
					WriteError(srv.Logger(), r.Context(), w, http.StatusForbidden, "GATE_DENIED", "denied")
				})
			})
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/slow-gate", nil))
			entry := oneLogEntry(t, &buf)
			if entry["level"] != "WARN" || logStatus(t, entry) != http.StatusForbidden || entry["slow"] != true {
				t.Errorf("slow expected 4xx log = %+v, want WARN 403 slow=true", entry)
			}
		})
	})

	t.Run("5xx always logs ERROR even if expected flag was set", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo})
		srv := New(logger, 5*time.Second, newTestRegistry())
		handler := srv.Handler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /err", func(w http.ResponseWriter, r *http.Request) {
				logx.MarkExpectedClientError(r.Context())
				HandleStoreError(srv.Logger(), w, r, "check gate", errors.New("db down"))
			})
		})
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/err", nil))
		entry := oneLogEntry(t, &buf)
		if entry["level"] != "ERROR" || logStatus(t, entry) != http.StatusInternalServerError {
			t.Errorf("5xx log = %+v, want ERROR 500", entry)
		}
	})
}
