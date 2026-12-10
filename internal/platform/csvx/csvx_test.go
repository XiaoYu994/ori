package csvx

import (
	"context"
	"encoding/csv"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func runStreamHTTPExpectAbort(t *testing.T, fn func()) {
	t.Helper()
	var panicked any
	func() {
		defer func() {
			panicked = recover()
		}()
		fn()
	}()
	err, ok := panicked.(error)
	if !ok || !errors.Is(err, http.ErrAbortHandler) || errors.Unwrap(err) != nil {
		t.Fatalf("panic = %v, want unwrapped http.ErrAbortHandler", panicked)
	}
}

func TestSanitizeCellAndRow(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "normal url", in: "https://example.com/path?a=1+2&b=-3", want: "https://example.com/path?a=1+2&b=-3"},
		{name: "leading equals", in: "=SUM(A1:A2)", want: "'=SUM(A1:A2)"},
		{name: "leading plus", in: "+1+1", want: "'+1+1"},
		{name: "leading minus", in: "-100", want: "'-100"},
		{name: "leading at", in: "@cmd", want: "'@cmd"},
		{name: "leading tab", in: "\tfoo", want: "'\tfoo"},
		{name: "leading cr", in: "\rfoo", want: "'\rfoo"},
		{name: "spaces before formula", in: "  \t=HYPERLINK(\"http://evil\")", want: "'  \t=HYPERLINK(\"http://evil\")"},
		{name: "newline before formula", in: "\n+1", want: "'\n+1"},
		{name: "spaces only", in: "   ", want: "   "},
		{name: "strip nul before formula", in: "\x00=1+1", want: "'=1+1"},
		{name: "strip nul normal", in: "abc\x00def", want: "abcdef"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeCell(tc.in); got != tc.want {
				t.Fatalf("SanitizeCell(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	if got := SanitizeRow(nil); got != nil {
		t.Fatalf("SanitizeRow(nil) = %v, want nil", got)
	}
	orig := []string{"=1+1", "safe, \"quoted\"\nline"}
	sanitized := SanitizeRow(orig)
	if orig[0] != "=1+1" {
		t.Fatal("SanitizeRow mutated input slice")
	}
	if sanitized[0] != "'=1+1" || sanitized[1] != "safe, \"quoted\"\nline" {
		t.Fatalf("SanitizeRow = %v", sanitized)
	}
}

func TestStreamHTTPSuccessHeadAndSanitization(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/export", nil)
	rec := httptest.NewRecorder()

	StreamHTTP(rec, req, StreamOptions{
		Filename: "evil\";\r\nname/report.csv",
		Header:   []string{"code", "title", "note"},
	}, func(_ context.Context, emit func([]string) error) error {
		if err := emit([]string{"AbC12345", "=cmd|' /C calc'!A0", "hello, \"world\"\n2"}); err != nil {
			return err
		}
		return emit([]string{"XyZ98765", "  @SUM(1,2)", "normal"})
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="evilnamereport.csv"` {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", xcto)
	}
	if xab := rec.Header().Get("X-Accel-Buffering"); xab != "no" {
		t.Fatalf("X-Accel-Buffering = %q", xab)
	}

	records, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("parse streamed csv: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("rows = %d, want 3: %v", len(records), records)
	}
	if records[1][1] != "'=cmd|' /C calc'!A0" {
		t.Fatalf("row 1 formula not escaped: %q", records[1][1])
	}
	if records[1][2] != "hello, \"world\"\n2" {
		t.Fatalf("row 1 quoted/multiline corrupted: %q", records[1][2])
	}
	if records[2][1] != "'  @SUM(1,2)" {
		t.Fatalf("row 2 formula not escaped: %q", records[2][1])
	}

	// HEAD 只发响应头，不调用 produce。
	headCalled := false
	headReq := httptest.NewRequest(http.MethodHead, "/export", nil)
	headRec := httptest.NewRecorder()
	StreamHTTP(headRec, headReq, StreamOptions{
		Filename: "links.csv",
		Header:   []string{"code"},
	}, func(context.Context, func([]string) error) error {
		headCalled = true
		return nil
	})
	if headCalled {
		t.Fatal("HEAD request must not invoke produce")
	}
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD response = (%d, len=%d)", headRec.Code, headRec.Body.Len())
	}
}

type failingStreamWriter struct {
	header      http.Header
	failAfterN  int
	writesCount int
}

func (w *failingStreamWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingStreamWriter) WriteHeader(int) {}

func (w *failingStreamWriter) Write(p []byte) (int, error) {
	w.writesCount++
	if w.writesCount > w.failAfterN {
		return 0, errors.New("client disconnected")
	}
	return len(p), nil
}

func TestStreamHTTPClientDisconnectCancelsProducerAndAvoidsExtraBatches(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/export", nil)
	w := &failingStreamWriter{failAfterN: 1}

	var batchesFetched atomic.Int32
	producerDone := make(chan struct{})

	runStreamHTTPExpectAbort(t, func() {
		StreamHTTP(w, req, StreamOptions{
			Filename: "links.csv",
			Header:   []string{"code", "url"},
		}, func(ctx context.Context, emit func([]string) error) error {
			defer close(producerDone)
			for batch := range 10 {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				batchesFetched.Add(1)
				for range csvFlushIntervalRows {
					if err := emit([]string{"code" + strings.Repeat("x", 100), "https://example.com/" + strings.Repeat("y", 100)}); err != nil {
						return err
					}
				}
				_ = batch
			}
			return nil
		})
	})

	select {
	case <-producerDone:
	case <-time.After(time.Second):
		t.Fatal("producer goroutine did not exit after client disconnect")
	}
	if got := batchesFetched.Load(); got > 2 {
		t.Fatalf("batchesFetched = %d, expected cancellation after early write failure", got)
	}
}

func TestStreamHTTPShutdownChCancelsAndReportsProduceError(t *testing.T) {
	shutdownCh := make(chan struct{})
	req := httptest.NewRequest(http.MethodGet, "/export", nil)
	rec := httptest.NewRecorder()

	started := make(chan struct{})
	go func() {
		<-started
		close(shutdownCh)
	}()

	var gotOnError atomic.Bool
	runStreamHTTPExpectAbort(t, func() {
		StreamHTTP(rec, req, StreamOptions{
			Filename:   "audit.csv",
			Header:     []string{"id"},
			ShutdownCh: shutdownCh,
			OnError: func(error) {
				gotOnError.Store(true)
			},
		}, func(ctx context.Context, _ func([]string) error) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
	})
	if gotOnError.Load() {
		t.Fatal("expected context.Canceled from shutdown not to trigger OnError")
	}

	// 挂载未关闭的 ShutdownCh 正常流式导出结束后不得卡死在 WaitGroup 上。
	openShutdown := make(chan struct{})
	reqOpen := httptest.NewRequest(http.MethodGet, "/export", nil)
	recOpen := httptest.NewRecorder()
	StreamHTTP(recOpen, reqOpen, StreamOptions{
		Filename:   "links.csv",
		Header:     []string{"id"},
		ShutdownCh: openShutdown,
	}, func(_ context.Context, emit func([]string) error) error {
		return emit([]string{"1"})
	})
	if recOpen.Code != http.StatusOK || !strings.Contains(recOpen.Body.String(), "id\n1\n") {
		t.Fatalf("unexpected open ShutdownCh response: status=%d body=%q", recOpen.Code, recOpen.Body.String())
	}

	// 非取消型错误应回调 OnError，并通过 panic(http.ErrAbortHandler) 阻断正常 200 EOF。
	wantErr := errors.New("db query failed")
	var recorded error
	req2 := httptest.NewRequest(http.MethodGet, "/export", nil)
	rec2 := httptest.NewRecorder()
	runStreamHTTPExpectAbort(t, func() {
		StreamHTTP(rec2, req2, StreamOptions{
			Filename: "audit.csv",
			Header:   []string{"id"},
			OnError: func(err error) {
				recorded = err
			},
		}, func(context.Context, func([]string) error) error {
			return wantErr
		})
	})
	if !errors.Is(recorded, wantErr) {
		t.Fatalf("OnError got %v, want %v", recorded, wantErr)
	}
}

func TestStreamHTTPMidStreamErrorAbortsWireConnection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		StreamHTTP(w, r, StreamOptions{
			Filename: "partial.csv",
			Header:   []string{"id", "val"},
		}, func(_ context.Context, emit func([]string) error) error {
			for range csvFlushIntervalRows {
				if err := emit([]string{"1", strings.Repeat("x", 64)}); err != nil {
					return err
				}
			}
			return errors.New("mid-stream db error")
		})
	}))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatalf("Get error = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("io.ReadAll succeeded cleanly on aborted mid-stream CSV, want error (truncated stream must not return EOF)")
	}
}

func TestWithFirstBatchContextShutdownAndTimeout(t *testing.T) {
	shutdownCh := make(chan struct{})
	ctx, cancel, isShutdown := WithFirstBatchContext(context.Background(), shutdownCh, time.Second)
	defer cancel()
	if isShutdown() {
		t.Fatal("expected isShutdown false initially")
	}
	close(shutdownCh)
	<-ctx.Done()
	if !isShutdown() {
		t.Fatal("expected isShutdown true after ShutdownCh close")
	}
}

func TestStreamHTTPProducerPanicRecoveredWithoutCrashingProcess(t *testing.T) {
	var reported error
	req := httptest.NewRequest(http.MethodGet, "/export", nil)
	rec := httptest.NewRecorder()

	runStreamHTTPExpectAbort(t, func() {
		StreamHTTP(rec, req, StreamOptions{
			Filename: "panic.csv",
			Header:   []string{"id"},
			OnError: func(err error) {
				reported = err
			},
		}, func(_ context.Context, emit func([]string) error) error {
			_ = emit([]string{"1"})
			panic("boom in csv producer")
		})
	})
	if reported == nil || !strings.Contains(reported.Error(), "boom in csv producer") {
		t.Fatalf("OnError = %v, want panic message captured", reported)
	}
}

func TestStreamHTTPHeadAndClearedWriteTimeoutOnRealServer(t *testing.T) {
	// 构造 WriteTimeout=80ms 的真实 http.Server，模拟首包耗时 180ms 超过默认写超时的场景：
	// 若上层（streamConsoleRoute）已清除默认 WriteTimeout，则 HEAD 与流式输出必须正常完成而不被 80ms 截断。
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		time.Sleep(180 * time.Millisecond)
		StreamHTTP(w, r, StreamOptions{
			Filename:          "slow-first-batch.csv",
			Header:            []string{"id"},
			ChunkWriteTimeout: time.Second,
		}, func(_ context.Context, emit func([]string) error) error {
			return emit([]string{"ok"})
		})
	}))
	srv.Config.WriteTimeout = 80 * time.Millisecond
	srv.Start()
	defer srv.Close()

	headResp, err := srv.Client().Head(srv.URL)
	if err != nil {
		t.Fatalf("HEAD after slow first batch failed: %v", err)
	}
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || headResp.Header.Get("Content-Type") != "text/csv; charset=utf-8" {
		t.Fatalf("HEAD status=%d ct=%q, want 200 text/csv", headResp.StatusCode, headResp.Header.Get("Content-Type"))
	}

	getResp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatalf("GET after slow first batch failed: %v", err)
	}
	defer func() { _ = getResp.Body.Close() }()
	body, err := io.ReadAll(getResp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if getResp.StatusCode != http.StatusOK || string(body) != "id\nok\n" {
		t.Fatalf("GET status=%d body=%q, want 200 id\\nok\\n", getResp.StatusCode, string(body))
	}
}

type shutdownDeadlineWriter struct {
	mu           sync.Mutex
	header       http.Header
	deadlines    []time.Time
	writeCalls   int
	flushCalls   int
	onFirstFlush func()
}

func (w *shutdownDeadlineWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *shutdownDeadlineWriter) WriteHeader(int) {}

func (w *shutdownDeadlineWriter) SetWriteDeadline(d time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadlines = append(w.deadlines, d)
	return nil
}

func (w *shutdownDeadlineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writeCalls++
	w.mu.Unlock()
	return len(p), nil
}

func (w *shutdownDeadlineWriter) Flush() {
	w.mu.Lock()
	w.flushCalls++
	call := w.flushCalls
	cb := w.onFirstFlush
	w.mu.Unlock()
	if call == 1 && cb != nil {
		cb()
	}
}

func TestStreamHTTPShutdownDoesNotOverwriteWriteDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		shutdownCh := make(chan struct{})
		req := httptest.NewRequest(http.MethodGet, "/export", nil)

		var shutdownTriggeredAt int
		w := &shutdownDeadlineWriter{}
		w.onFirstFlush = func() {
			// 等待生产者将第 2 块数据阻塞在 io.Pipe 写端、且 shutdown watcher 阻塞在 ShutdownCh 上。
			synctest.Wait()
			close(shutdownCh)
			// 等待 watcher 完成 cancel() 与 SetWriteDeadline(now)。
			synctest.Wait()
			w.mu.Lock()
			shutdownTriggeredAt = len(w.deadlines)
			w.mu.Unlock()
		}

		var gotOnError atomic.Bool
		runStreamHTTPExpectAbort(t, func() {
			StreamHTTP(w, req, StreamOptions{
				Filename:          "links.csv",
				Header:            []string{"id"},
				ChunkWriteTimeout: 30 * time.Second,
				ShutdownCh:        shutdownCh,
				OnError: func(error) {
					gotOnError.Store(true)
				},
			}, func(_ context.Context, emit func([]string) error) error {
				for range csvFlushIntervalRows + 1 {
					if err := emit([]string{"row"}); err != nil {
						return err
					}
				}
				return nil
			})
		})

		if gotOnError.Load() {
			t.Fatal("shutdown cancellation must not invoke OnError")
		}
		if shutdownTriggeredAt == 0 {
			t.Fatal("expected shutdown watcher to record immediate write deadline before first flush returned")
		}

		w.mu.Lock()
		deadlines := append([]time.Time(nil), w.deadlines...)
		writeCalls := w.writeCalls
		w.mu.Unlock()

		// shutdown watcher 应将写截止时间拉到当前时刻（<= start）。
		if got := deadlines[shutdownTriggeredAt-1]; got.After(start) {
			t.Fatalf("watcher deadline = %v, want <= %v", got, start)
		}
		// 停机生效后，主协程读到管道内剩余分块时绝不可再把写截止延后 30s 或继续向客户端写块。
		for i := shutdownTriggeredAt; i < len(deadlines); i++ {
			if deadlines[i].After(start) {
				t.Fatalf("SetWriteDeadline[%d] after shutdown = %v (start=%v), overwrote immediate shutdown deadline", i, deadlines[i], start)
			}
		}
		if writeCalls != 1 {
			t.Fatalf("writeCalls = %d, want 1 (must not write another chunk after shutdown)", writeCalls)
		}
	})
}
