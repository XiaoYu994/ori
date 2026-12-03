package redirector

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/platform/logx"
)

type benchHitStore struct {
	item *link.Link
}

func (s *benchHitStore) GetByHostCode(_ context.Context, _, _ string) (*link.Link, error) {
	return s.item, nil
}

func (s *benchHitStore) IsVerifiedDomain(context.Context, string) (bool, error) {
	return false, nil
}

type benchDiscardClicks struct{}

func (benchDiscardClicks) Record(click.Click) {}

type benchRW struct {
	header http.Header
	status int
}

func newBenchRW() *benchRW                     { return &benchRW{header: make(http.Header, 8)} }
func (w *benchRW) Header() http.Header         { return w.header }
func (w *benchRW) WriteHeader(code int)        { w.status = code }
func (w *benchRW) Write(b []byte) (int, error) { return len(b), nil }
func (w *benchRW) reset()                      { clear(w.header); w.status = 0 }

func BenchmarkRedirectHotPath(b *testing.B) {
	run := func(b *testing.B, parallel bool) {
		logger, _ := logx.New(io.Discard, logx.Options{
			Format:  logx.FormatJSON,
			Level:   slog.LevelInfo,
			Service: "redirector",
		})
		sampleRate := 0.01
		store := &benchHitStore{
			item: &link.Link{
				ID:       42,
				Code:     "AbC123xy",
				URL:      "https://example.com/landing/spring-campaign?utm_source=ori",
				TenantID: 7,
			},
		}
		srv := New(logger, store, 5*time.Second, prometheus.NewRegistry(), Options{
			Clicks:                 benchDiscardClicks{},
			VisitorSalt:            []byte("benchmark-visitor-salt-32-bytes!"),
			TrustProxyHeaders:      true,
			AccessLogSampleRate:    &sampleRate,
			AccessLogSlowThreshold: 200 * time.Millisecond,
			GeoCountryHeader:       "CF-IPCountry",
		})
		handler := srv.RoutesBusiness()

		baseReq, err := http.NewRequest(http.MethodGet, "http://ori.local/r/AbC123xy", nil)
		if err != nil {
			b.Fatal(err)
		}
		baseReq.RemoteAddr = "10.0.0.1:54321"
		baseReq.Header.Set("X-Forwarded-For", "203.0.113.42")
		baseReq.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
		baseReq.Header.Set("Referer", "https://www.google.com/search?q=ori")
		baseReq.Header.Set("CF-IPCountry", "US")

		b.ReportAllocs()
		if !parallel {
			rw := newBenchRW()
			b.ResetTimer()
			for b.Loop() {
				rw.reset()
				req := *baseReq
				handler.ServeHTTP(rw, &req)
				if rw.status != http.StatusFound {
					b.Fatalf("status = %d, want 302", rw.status)
				}
			}
			return
		}

		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			rw := newBenchRW()
			for pb.Next() {
				rw.reset()
				req := *baseReq
				handler.ServeHTTP(rw, &req)
				if rw.status != http.StatusFound {
					b.Fatalf("status = %d, want 302", rw.status)
				}
			}
		})
	}

	b.Run("DefaultGlobal_Serial", func(b *testing.B) {
		run(b, false)
	})
	b.Run("DefaultGlobal_Parallel", func(b *testing.B) {
		run(b, true)
	})
	b.Run("NoopProvider_Serial", func(b *testing.B) {
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		run(b, false)
	})
	b.Run("NoopProvider_Parallel", func(b *testing.B) {
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		run(b, true)
	})
}
