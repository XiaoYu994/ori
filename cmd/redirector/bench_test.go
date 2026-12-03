package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/link/linkcache"
	"ori/internal/platform/logx"
	"ori/internal/platform/redisdb"
	"ori/internal/redirector"
)

type benchOriginNotFound struct{}

func (benchOriginNotFound) GetByHostCode(context.Context, string, string) (*link.Link, error) {
	return nil, link.ErrNotFound
}

func (benchOriginNotFound) IsVerifiedDomain(context.Context, string) (bool, error) {
	return false, nil
}

type benchDiscardClicks struct{}

func (benchDiscardClicks) Record(click.Click) {}

func benchRedisTotalCommands(tb testing.TB, rdb *redis.Client) int64 {
	tb.Helper()
	info, err := rdb.Info(context.Background(), "stats").Result()
	if err != nil {
		tb.Fatalf("redis INFO stats: %v", err)
	}
	for line := range strings.SplitSeq(info, "\n") {
		if strings.HasPrefix(line, "total_commands_processed:") {
			raw := strings.TrimSpace(strings.TrimPrefix(line, "total_commands_processed:"))
			n, convErr := strconv.ParseInt(raw, 10, 64)
			if convErr != nil {
				tb.Fatalf("parse total_commands_processed %q: %v", raw, convErr)
			}
			return n
		}
	}
	return 0
}

/*
BenchmarkRedirectLiveRedis_L2vsL1 在真实本机回环 HTTP + 真实 Redis 7 链路上对拍关闭 L1（纯 L2 Redis）与开启 L1（otter/v2 + Pub/Sub）
的完整 302 跳转吞吐、P50/P95/P99 尾延迟与 Redis 实际命令消耗。
*/
func BenchmarkRedirectLiveRedis_L2vsL1(b *testing.B) {
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		b.Skip("TEST_REDIS_URL is not set")
	}
	otel.SetTracerProvider(noop.NewTracerProvider())
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())

	ctx := context.Background()
	rdb, err := redisdb.Open(ctx, redisURL)
	if err != nil {
		b.Fatalf("open test redis: %v", err)
	}
	b.Cleanup(func() { _ = rdb.Close() })

	code := "AbC123xy"
	future := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	raw, err := json.Marshal(&link.Link{
		ID:        42,
		Code:      code,
		URL:       "https://example.com/landing/spring-campaign?utm_source=ori",
		Title:     "Spring Campaign",
		ExpiresAt: &future,
		CreatedAt: time.Now().Add(-time.Hour).UTC().Truncate(time.Second),
		TenantID:  7,
		Version:   3,
	})
	if err != nil {
		b.Fatal(err)
	}
	if err := rdb.Set(ctx, "ori:v2:link:_:"+code, raw, 5*time.Minute).Err(); err != nil {
		b.Fatalf("seed redis: %v", err)
	}
	b.Cleanup(func() { _ = rdb.Del(context.Background(), "ori:v2:link:_:"+code).Err() })

	runHTTP := func(b *testing.B, enableL1 bool) {
		logger, _ := logx.New(io.Discard, logx.Options{
			Format:  logx.FormatJSON,
			Level:   slog.LevelInfo,
			Service: "redirector",
		})
		reg := prometheus.NewRegistry()
		cacheReader := linkcache.NewReader(benchOriginNotFound{}, rdb, reg, linkcache.Options{
			Logger: logger,
			LocalCache: linkcache.LocalCacheOptions{
				Enabled:     enableL1,
				MaxEntries:  linkcache.DefaultLocalCacheMaxEntries,
				PositiveTTL: linkcache.DefaultLocalCachePositiveTTL,
				NegativeTTL: linkcache.DefaultLocalCacheNegativeTTL,
			},
		})
		b.Cleanup(cacheReader.Close)

		sampleRate := 0.01
		srv := redirector.New(logger, cacheReader, 5*time.Second, reg, redirector.Options{
			Clicks:                 benchDiscardClicks{},
			VisitorSalt:            []byte("bench-salt-32-bytes-0123456789ab"),
			TrustProxyHeaders:      true,
			AccessLogSampleRate:    &sampleRate,
			AccessLogSlowThreshold: 200 * time.Millisecond,
			GeoCountryHeader:       "CF-IPCountry",
		})
		ts := httptest.NewServer(srv.RoutesBusiness())
		b.Cleanup(ts.Close)

		const concurrency = 64
		const duration = 3 * time.Second
		transport := &http.Transport{
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
			MaxConnsPerHost:     concurrency * 2,
		}
		client := &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		b.Cleanup(transport.CloseIdleConnections)

		targetURL := ts.URL + "/r/" + code
		for range 10 {
			req, _ := http.NewRequest(http.MethodGet, targetURL, nil)
			resp, reqErr := client.Do(req)
			if reqErr != nil || resp.StatusCode != http.StatusFound {
				b.Fatalf("warmup = (%v, %v)", resp, reqErr)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}

		var (
			total  atomic.Int64
			errs   atomic.Int64
			stopCh = make(chan struct{})
			wg     sync.WaitGroup
			latAll = make([][]int64, concurrency)
		)

		cmdsBefore := benchRedisTotalCommands(b, rdb)
		start := time.Now()
		b.ResetTimer()
		for i := range concurrency {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				lats := make([]int64, 0, 8192)
				for {
					select {
					case <-stopCh:
						latAll[idx] = lats
						return
					default:
					}
					t0 := time.Now()
					req, _ := http.NewRequest(http.MethodGet, targetURL, nil)
					req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/131.0.0.0 Safari/537.36")
					req.Header.Set("Referer", "https://www.google.com/search?q=ori")
					req.Header.Set("X-Forwarded-For", "203.0.113.42")
					req.Header.Set("CF-IPCountry", "US")
					resp, reqErr := client.Do(req)
					if reqErr != nil {
						errs.Add(1)
						continue
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusFound {
						errs.Add(1)
						continue
					}
					total.Add(1)
					lats = append(lats, time.Since(t0).Microseconds())
				}
			}(i)
		}
		time.Sleep(duration)
		close(stopCh)
		wg.Wait()
		elapsed := time.Since(start)
		b.StopTimer()

		if errCnt := errs.Load(); errCnt != 0 {
			b.Fatalf("unexpected HTTP errors: %d", errCnt)
		}
		cmdsDelta := benchRedisTotalCommands(b, rdb) - cmdsBefore - 1
		if cmdsDelta < 0 {
			cmdsDelta = 0
		}

		merged := make([]int64, 0, total.Load())
		for _, s := range latAll {
			merged = append(merged, s...)
		}
		slices.Sort(merged)
		pct := func(p float64) float64 {
			if len(merged) == 0 {
				return 0
			}
			idx := min(len(merged)-1, int(float64(len(merged))*p))
			return float64(merged[idx]) / 1000.0
		}
		rps := float64(total.Load()) / elapsed.Seconds()
		b.ReportMetric(rps, "req/s")
		b.ReportMetric(pct(0.50), "p50_ms")
		b.ReportMetric(pct(0.95), "p95_ms")
		b.ReportMetric(pct(0.99), "p99_ms")
		b.ReportMetric(float64(cmdsDelta), "redis_cmds")
		b.Logf("enableL1=%v reqs=%d RPS=%.0f P50=%.2fms P95=%.2fms P99=%.2fms redis_cmds=%d",
			enableL1, total.Load(), rps, pct(0.50), pct(0.95), pct(0.99), cmdsDelta)
	}

	b.Run("L2_RedisOnly", func(b *testing.B) {
		for range b.N {
			runHTTP(b, false)
		}
	})
	b.Run("L1_LocalCache_Enabled", func(b *testing.B) {
		for range b.N {
			runHTTP(b, true)
		}
	})
}
