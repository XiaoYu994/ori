package httpx

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestPprofHandler(t *testing.T) {
	h, stop := NewDebugHandler(DebugOptions{})
	defer stop()
	tests := []struct {
		name string
		path string
		want int
	}{
		{"index", "/debug/pprof/", http.StatusOK},
		{"named profile", "/debug/pprof/goroutine?debug=1", http.StatusOK},
		{"cmdline", "/debug/pprof/cmdline", http.StatusOK},
		{"unknown profile", "/debug/pprof/nope", http.StatusNotFound},
		{"operational route is absent", "/healthz", http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))
			if rec.Code != tt.want {
				t.Fatalf("GET %s = %d, want %d", tt.path, rec.Code, tt.want)
			}
		})
	}
}

// 剖析与动态调级端点只存在于 NewDebugHandler，底座 Handler 默认不注册。
func TestOperationalHandlerDoesNotServePprof(t *testing.T) {
	handler := newTestServer().Handler(nil)
	for _, path := range []string{"/debug/pprof/", "/debug/log/level"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestDebugHandlerLogLevelAndAudit(t *testing.T) {
	t.Run("NewDebugHandler without levelVar returns 404 on log level endpoint", func(t *testing.T) {
		h, stop := NewDebugHandler(DebugOptions{})
		defer stop()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/log/level", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /debug/log/level = %d, want 404", rec.Code)
		}
	})

	t.Run("GET and PUT /debug/log/level audits every transition including ERROR to INFO", func(t *testing.T) {
		var (
			buf   bytes.Buffer
			level slog.LevelVar
		)
		level.Set(slog.LevelInfo)
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: &level}))
		h, stop := NewDebugHandler(DebugOptions{Level: &level, Logger: logger})
		defer stop()

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/log/level", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
		var body logLevelPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Level != "INFO" {
			t.Fatalf("GET body = %q, err = %v", rec.Body.String(), err)
		}

		// 查询参数更新为 error（切换前写审计日志）。
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/debug/log/level?level=error", nil))
		if rec.Code != http.StatusOK || level.Level() != slog.LevelError {
			t.Fatalf("PUT query status=%d level=%v", rec.Code, level.Level())
		}

		// 从 error 切回 debug（切换后写审计日志，保证不被高门槛吞掉）。
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/debug/log/level", strings.NewReader(`{"level":"debug"}`))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || level.Level() != slog.LevelDebug {
			t.Fatalf("PUT json status=%d level=%v", rec.Code, level.Level())
		}

		entries := logEntries(t, &buf)
		if len(entries) != 2 {
			t.Fatalf("audit log lines = %d, want 2:\n%s", len(entries), buf.String())
		}
		if entries[0]["from"] != "INFO" || entries[0]["to"] != "ERROR" || entries[0]["reason"] != "api" {
			t.Errorf("first audit entry = %+v", entries[0])
		}
		if entries[1]["from"] != "ERROR" || entries[1]["to"] != "DEBUG" || entries[1]["reason"] != "api" {
			t.Errorf("second audit entry = %+v", entries[1])
		}

		// 非法级别与非法 ttl 返回 400 且不改变现有级别。
		for _, bad := range []string{`{"level":"verbose"}`, `{"level":"info","ttl":"0s"}`, `{"level":"info","ttl":"-5m"}`, `{"level":"info","ttl":"48h"}`, `{"level":"info","ttl":"bogus"}`} {
			rec = httptest.NewRecorder()
			req = httptest.NewRequest(http.MethodPut, "/debug/log/level", strings.NewReader(bad))
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || level.Level() != slog.LevelDebug {
				t.Fatalf("PUT %s status=%d level=%v, want 400 and DEBUG unchanged", bad, rec.Code, level.Level())
			}
		}
	})
}

func TestDebugHandlerLogLevelTTLAutoRevertDeterministic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			buf       bytes.Buffer
			level     slog.LevelVar
			mu        sync.Mutex
			callbacks [][2]slog.Level
		)
		level.Set(slog.LevelInfo)
		logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: &level}))
		h, stop := NewDebugHandler(DebugOptions{
			Level:  &level,
			Logger: logger,
			OnLevelChange: func(from, to slog.Level) {
				mu.Lock()
				callbacks = append(callbacks, [2]slog.Level{from, to})
				mu.Unlock()
			},
		})
		defer stop()

		// 1. 临时调成 DEBUG 10m。
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/debug/log/level", strings.NewReader(`{"level":"debug","ttl":"10m"}`)))
		if rec.Code != http.StatusOK || level.Level() != slog.LevelDebug {
			t.Fatalf("PUT ttl status=%d level=%v", rec.Code, level.Level())
		}
		var payload logLevelPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload.TTL != "10m0s" || payload.ExpiresAt == "" {
			t.Fatalf("PUT ttl body = %q, err = %v", rec.Body.String(), err)
		}

		// 2. 5 分钟后再次临时续期 8m（应取消旧定时器，且回滚目标仍保持基线 INFO）。
		time.Sleep(5 * time.Minute)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/debug/log/level?level=debug&ttl=8m", nil))
		if rec.Code != http.StatusOK || level.Level() != slog.LevelDebug {
			t.Fatalf("renew PUT status=%d level=%v", rec.Code, level.Level())
		}

		// 3. 过了旧定时器原本到期点（再过 6m，总共 11m），不应提前回滚。
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		if level.Level() != slog.LevelDebug {
			t.Fatalf("level reverted prematurely at 11m: got %v, want DEBUG", level.Level())
		}

		// 4. 再过 2m（新 8m 到期），应自动回滚到 INFO 并记录 ttl_expired 审计日志。
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if level.Level() != slog.LevelInfo {
			t.Fatalf("level after ttl expiry = %v, want INFO", level.Level())
		}

		// 5. 临时调级后立即做永久调级，应取消定时器且到期不再回滚。
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/debug/log/level", strings.NewReader(`{"level":"debug","ttl":"5m"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("temp PUT status=%d", rec.Code)
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/debug/log/level", strings.NewReader(`{"level":"warn"}`)))
		if rec.Code != http.StatusOK || level.Level() != slog.LevelWarn {
			t.Fatalf("perm PUT status=%d level=%v", rec.Code, level.Level())
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if level.Level() != slog.LevelWarn {
			t.Fatalf("permanent WARN overwritten by canceled timer: got %v", level.Level())
		}

		mu.Lock()
		gotCallbacks := append([][2]slog.Level(nil), callbacks...)
		mu.Unlock()
		if len(gotCallbacks) != 5 {
			t.Fatalf("callbacks = %v, want 5 transitions", gotCallbacks)
		}
		if gotCallbacks[2] != [2]slog.Level{slog.LevelDebug, slog.LevelInfo} {
			t.Errorf("auto-revert callback = %v, want DEBUG->INFO", gotCallbacks[2])
		}
		if !strings.Contains(buf.String(), `"reason":"ttl_expired"`) {
			t.Errorf("missing ttl_expired audit log: %s", buf.String())
		}
	})
}

func TestNewLogLevelCollector(t *testing.T) {
	var level slog.LevelVar
	level.Set(slog.LevelInfo)

	reg := prometheus.NewRegistry()
	c := NewLogLevelCollector(&level)
	reg.MustRegister(c)

	if got := testutil.ToFloat64(c); got != float64(slog.LevelInfo) {
		t.Fatalf("ori_log_level = %v, want %v", got, float64(slog.LevelInfo))
	}
	level.Set(slog.LevelDebug)
	if got := testutil.ToFloat64(c); got != float64(slog.LevelDebug) {
		t.Fatalf("ori_log_level = %v, want %v", got, float64(slog.LevelDebug))
	}
	level.Set(slog.LevelError)
	if got := testutil.ToFloat64(c); got != float64(slog.LevelError) {
		t.Fatalf("ori_log_level = %v, want %v", got, float64(slog.LevelError))
	}
}

func TestStartDebugServer(t *testing.T) {
	var level slog.LevelVar
	level.Set(slog.LevelInfo)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	addr, stop, err := StartDebugServer("127.0.0.1:0", logger, &level)
	if err != nil {
		t.Fatalf("StartDebugServer: %v", err)
	}
	defer stop()

	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: time.Second, Transport: tr}
	base := "http://" + addr

	resp, err := client.Get(base + "/debug/pprof/")
	if err != nil {
		t.Fatalf("GET /debug/pprof/: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /debug/pprof/ = %d, want 200", resp.StatusCode)
	}

	req, err := http.NewRequest(http.MethodPut, base+"/debug/log/level", strings.NewReader(`{"level":"debug"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("PUT /debug/log/level: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || level.Level() != slog.LevelDebug {
		t.Fatalf("PUT status=%d level=%v", resp.StatusCode, level.Level())
	}

	// stop 必须幂等。
	stop()
	stop()
}
