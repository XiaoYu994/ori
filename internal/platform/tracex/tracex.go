/*
Package tracex 是全仓唯一持有 OpenTelemetry SDK 与 OTLP 导出器的初始化包。

仅由进程组合根（cmd/redirector、cmd/console）调用；其余业务与底座包只依赖
go.opentelemetry.io/otel 与 trace API，不引入 sdk 或 exporter，由 make arch-check 强制检查。
*/
package tracex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.opentelemetry.io/otel/trace/noop"
)

const exportTimeout = 5 * time.Second

// Options 控制进程级 OpenTelemetry TracerProvider 的装配参数。
type Options struct {
	ServiceName    string
	ServiceVersion string
	Environment    string
	Endpoint       string
	SampleRate     float64
	Logger         *slog.Logger
	// Exporter 仅用于测试注入内存导出器（如 tracetest.NewInMemoryExporter），生产留空使用 OTLP/HTTP。
	Exporter sdktrace.SpanExporter
}

/*
Init 根据配置初始化全局 OpenTelemetry TracerProvider 与 W3C TraceContext 传播器。

当 Endpoint 为空且未注入测试 Exporter 时显式安装无锁 noop.TracerProvider 与空传播器并返回 (noop, false, nil)：
不创建 BatchSpanProcessor、不起后台协程、不连网络，同时替换 OTel 默认的带全局互斥锁占位符
（otel/internal/global.*tracerProvider / *textMapPropagator），避免高并发请求路径在关闭追踪时争抢全局锁。
*/
func Init(ctx context.Context, opts Options) (shutdown func(context.Context) error, enabled bool, err error) {
	noopShutdown := func(context.Context) error { return nil }
	if strings.TrimSpace(opts.Endpoint) == "" && opts.Exporter == nil {
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		return noopShutdown, false, nil
	}
	if strings.TrimSpace(opts.ServiceName) == "" {
		return nil, false, errors.New("tracex: service name is required")
	}

	exp := opts.Exporter
	if exp == nil {
		endpointURL, err := normalizeTracesEndpointURL(opts.Endpoint)
		if err != nil {
			return nil, false, err
		}
		exp, err = otlptracehttp.New(ctx,
			otlptracehttp.WithEndpointURL(endpointURL),
			otlptracehttp.WithTimeout(exportTimeout),
		)
		if err != nil {
			return nil, false, fmt.Errorf("tracex: create otlp http exporter: %w", err)
		}
	}

	resAttrs := make([]attribute.KeyValue, 0, 3)
	resAttrs = append(resAttrs, semconv.ServiceName(opts.ServiceName))
	if v := strings.TrimSpace(opts.ServiceVersion); v != "" {
		resAttrs = append(resAttrs, semconv.ServiceVersion(v))
	}
	if env := strings.TrimSpace(opts.Environment); env != "" {
		resAttrs = append(resAttrs, semconv.DeploymentEnvironmentName(env))
	}
	// 使用 NewSchemaless 避免 resource.Default() 与不同 semconv 版本的 SchemaURL 冲突报错。
	res := resource.NewSchemaless(resAttrs...)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(buildSampler(opts.SampleRate)),
	)

	if opts.Logger != nil {
		otelLogger := opts.Logger.With("component", "otel")
		otel.SetLogger(logr.FromSlogHandler(otelLogger.Handler()))
		otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
			otelLogger.Warn("otel tracing error", "err", err)
		}))
	}
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return tp.Shutdown, true, nil
}

func normalizeTracesEndpointURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("tracex: invalid OTLP endpoint URL %q", raw)
	}
	if !strings.HasSuffix(u.Path, "/v1/traces") {
		u.Path = path.Join(u.Path, "/v1/traces")
	}
	return u.String(), nil
}

func buildSampler(rate float64) sdktrace.Sampler {
	var root sdktrace.Sampler
	switch {
	case rate <= 0:
		root = sdktrace.NeverSample()
	case rate >= 1:
		root = sdktrace.AlwaysSample()
	default:
		root = sdktrace.TraceIDRatioBased(rate)
	}
	return sdktrace.ParentBased(root)
}
