package linkcache

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/link"
)

func BenchmarkReadCacheHit(b *testing.B) {
	future := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	rawPos, err := json.Marshal(&link.Link{
		ID:        42,
		Code:      "AbC123xy",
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
	rawNeg, err := json.Marshal((*link.Link)(nil))
	if err != nil {
		b.Fatal(err)
	}

	hook := &memoryRedisHook{
		data: map[string]string{
			linkRedisKey("", "AbC123xy"): string(rawPos),
			linkRedisKey("", "Neg00001"): string(rawNeg),
		},
	}
	rdb := newMemoryRedisClient(hook)
	b.Cleanup(func() { _ = rdb.Close() })

	reader := NewReader(&fakeStore{}, rdb, prometheus.NewRegistry(), Options{})
	ctx := context.Background()

	b.Run("Positive_DefaultGlobal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			l, err := reader.GetByHostCode(ctx, "", "AbC123xy")
			if err != nil || l == nil {
				b.Fatalf("GetByHostCode = (%v, %v)", l, err)
			}
		}
	})
	b.Run("Positive_NoopProvider", func(b *testing.B) {
		otel.SetTracerProvider(noop.NewTracerProvider())
		b.ReportAllocs()
		for b.Loop() {
			l, err := reader.GetByHostCode(ctx, "", "AbC123xy")
			if err != nil || l == nil {
				b.Fatalf("GetByHostCode = (%v, %v)", l, err)
			}
		}
	})
	b.Run("Negative_NoopProvider", func(b *testing.B) {
		otel.SetTracerProvider(noop.NewTracerProvider())
		b.ReportAllocs()
		for b.Loop() {
			_, err := reader.GetByHostCode(ctx, "", "Neg00001")
			if !errors.Is(err, link.ErrNotFound) {
				b.Fatalf("GetByHostCode neg err = %v", err)
			}
		}
	})
}
