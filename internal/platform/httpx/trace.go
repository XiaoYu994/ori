package httpx

import (
	"context"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/platform/logx"
)

const httpTracerName = "ori/httpx"

func tracingActive() bool {
	_, isNoop := otel.GetTracerProvider().(noop.TracerProvider)
	return !isNoop
}

func startRequestSpan(ctx context.Context, r *http.Request, route string) (context.Context, trace.Span) {
	if !tracingActive() {
		return ctx, nil
	}
	ctx = otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(r.Header))
	method := methodLabel(r.Method)
	spanName, httpRoute := httpSpanNameAndRoute(method, route)

	ctx, span := otel.Tracer(httpTracerName).Start(ctx, spanName,
		trace.WithSpanKind(trace.SpanKindServer),
	)
	if span.IsRecording() {
		var buf [3]attribute.KeyValue
		attrs := buf[:0]
		attrs = append(attrs, attribute.String("http.request.method", method))
		if httpRoute != "" {
			attrs = append(attrs, attribute.String("http.route", httpRoute))
		}
		if reqID := RequestIDFrom(ctx); reqID != "" {
			attrs = append(attrs, attribute.String("ori.request_id", reqID))
		}
		span.SetAttributes(attrs...)
	}
	return ctx, span
}

func finishRequestSpan(span trace.Span, status, bytesWritten int, snap logx.RequestEventSnapshot) {
	if !span.IsRecording() {
		span.End()
		return
	}
	var buf [9]attribute.KeyValue
	attrs := buf[:0]
	attrs = append(attrs,
		attribute.Int("http.response.status_code", status),
		attribute.Int("http.response.body.size", bytesWritten),
	)
	if snap.TenantID > 0 {
		attrs = append(attrs, attribute.Int64("ori.tenant_id", snap.TenantID))
	}
	if snap.ActorKind != "" {
		attrs = append(attrs, attribute.String("ori.actor.kind", snap.ActorKind))
	}
	if snap.Cache != "" {
		attrs = append(attrs, attribute.String("ori.cache.result", snap.Cache))
	}
	if snap.RateLimited {
		attrs = append(attrs, attribute.Bool("ori.rate_limited", true))
	}
	if snap.Action != "" {
		attrs = append(attrs, attribute.String("ori.action", snap.Action))
	}
	if snap.Resource != "" {
		attrs = append(attrs, attribute.String("ori.resource", snap.Resource))
	}
	if snap.ErrorCode != "" {
		attrs = append(attrs, attribute.String("ori.err_code", snap.ErrorCode))
	}
	span.SetAttributes(attrs...)

	if status >= http.StatusInternalServerError || snap.PanicLogged {
		desc := snap.ErrorCode
		if snap.PanicLogged {
			desc = "panic"
		}
		if desc == "" {
			desc = http.StatusText(status)
		}
		span.SetStatus(codes.Error, desc)
	}
	span.End()
}

func httpSpanNameAndRoute(method, route string) (spanName, httpRoute string) {
	if route == "" || route == routeUnmatched {
		return method, ""
	}
	if _, pat, ok := strings.Cut(route, " "); ok && pat != "" {
		httpRoute = pat
	} else {
		httpRoute = route
	}
	return method + " " + httpRoute, httpRoute
}
