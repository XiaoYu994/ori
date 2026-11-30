package httpx

import (
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/platform/logx"
)

type benchResponseWriter struct {
	header http.Header
	status int
}

func newBenchResponseWriter() *benchResponseWriter {
	return &benchResponseWriter{header: make(http.Header, 8)}
}

func (w *benchResponseWriter) Header() http.Header         { return w.header }
func (w *benchResponseWriter) WriteHeader(code int)        { w.status = code }
func (w *benchResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *benchResponseWriter) reset() {
	clear(w.header)
	w.status = 0
}

func BenchmarkMiddlewareStack(b *testing.B) {
	runBench := func(b *testing.B, parallel bool) {
		logger, _ := logx.New(io.Discard, logx.Options{
			Format:  logx.FormatJSON,
			Level:   slog.LevelInfo,
			Service: "redirector",
		})
		srv := New(logger, 5*time.Second, prometheus.NewRegistry())
		srv.SetTrustedProxies(true, nil)
		srv.SetAccessLog(AccessLogOptions{
			SampleRate:     0.01,
			SlowThreshold:  200 * time.Millisecond,
			Treat404AsInfo: true,
		})
		handler := srv.BusinessHandler(func(mux *http.ServeMux) {
			mux.HandleFunc("GET /r/{code}", func(w http.ResponseWriter, r *http.Request) {
				logx.SetAction(r.Context(), "link.redirect")
				logx.SetResource(r.Context(), "link", r.PathValue("code"))
				logx.SetTenantID(r.Context(), 1)
				logx.SetCacheResult(r.Context(), "hit")
				logx.AddAttrs(r.Context(),
					slog.Int64("link_id", 42),
					slog.String("dest_host", "example.com"),
				)
				w.Header().Set("Location", "https://example.com/target")
				w.WriteHeader(http.StatusFound)
			})
		})

		baseReq, err := http.NewRequest(http.MethodGet, "http://ori.local/r/AbC123xy", nil)
		if err != nil {
			b.Fatal(err)
		}
		baseReq.RemoteAddr = "10.0.0.1:54321"
		baseReq.Header.Set("X-Forwarded-For", "203.0.113.42")

		b.ReportAllocs()
		if !parallel {
			rw := newBenchResponseWriter()
			b.ResetTimer()
			for b.Loop() {
				rw.reset()
				req := *baseReq
				handler.ServeHTTP(rw, &req)
			}
			return
		}

		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			rw := newBenchResponseWriter()
			for pb.Next() {
				rw.reset()
				req := *baseReq
				handler.ServeHTTP(rw, &req)
			}
		})
	}

	b.Run("DefaultGlobal_Serial", func(b *testing.B) {
		runBench(b, false)
	})
	b.Run("DefaultGlobal_Parallel", func(b *testing.B) {
		runBench(b, true)
	})
	b.Run("NoopProvider_Serial", func(b *testing.B) {
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		runBench(b, false)
	})
	b.Run("NoopProvider_Parallel", func(b *testing.B) {
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		runBench(b, true)
	})
	b.Run("SDKUnsampled_Serial", func(b *testing.B) {
		tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))
		otel.SetTracerProvider(tp)
		otel.SetTextMapPropagator(propagation.TraceContext{})
		b.Cleanup(func() {
			_ = tp.Shutdown(b.Context())
			otel.SetTracerProvider(noop.NewTracerProvider())
			otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		})
		runBench(b, false)
	})
}

func BenchmarkClientIP(b *testing.B) {
	reqDirect, _ := http.NewRequest(http.MethodGet, "http://ori.local/r/AbC123xy", nil)
	reqDirect.RemoteAddr = "203.0.113.42:54321"

	reqSingleProxy, _ := http.NewRequest(http.MethodGet, "http://ori.local/r/AbC123xy", nil)
	reqSingleProxy.RemoteAddr = "10.0.0.1:54321"
	reqSingleProxy.Header.Set("X-Forwarded-For", "203.0.113.42")

	reqMultiProxy, _ := http.NewRequest(http.MethodGet, "http://ori.local/r/AbC123xy", nil)
	reqMultiProxy.RemoteAddr = "10.0.0.5:54321"
	reqMultiProxy.Header.Set("X-Forwarded-For", "198.51.100.9, 10.0.0.2, 10.0.0.3")
	cidrs := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}

	b.Run("Direct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ClientIPWithTrustedProxies(reqDirect, false, nil)
		}
	})
	b.Run("SingleProxy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ClientIPWithTrustedProxies(reqSingleProxy, true, nil)
		}
	})
	b.Run("MultiProxyCIDR", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = ClientIPWithTrustedProxies(reqMultiProxy, true, cidrs)
		}
	})
}
