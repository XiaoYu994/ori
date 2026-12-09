package webhook

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ori/internal/audit"
	"ori/internal/platform/events"
	"ori/internal/platform/job"
	"ori/internal/platform/logx"
	"ori/internal/platform/safehttp"
)

const (
	webhookTracerName = "ori/webhook"

	deliveriesMetricName   = "ori_webhook_deliveries_total"
	deliveryDurationName   = "ori_webhook_delivery_duration_seconds"
	autoDisabledMetricName = "ori_webhook_auto_disabled_total"
)

var webhookDurationBuckets = prometheus.ExponentialBuckets(0.005, 2, 12)

// DeliveryStore 定义 webhook.deliver 处理器依赖的最小持久化能力，由 webhook.Store 实现。
type DeliveryStore interface {
	GetWebhookForDelivery(ctx context.Context, webhookID int64) (DeliveryTarget, error)
	RecordWebhookDelivery(ctx context.Context, p RecordDeliveryParams) (autoDisabled bool, err error)
}

/*
HandlerOptions 组装 webhook.deliver 任务处理器依赖。
MaxConsecutiveFailures > 0 使用给定阈值，0 使用 DefaultMaxConsecutiveFailures（10），< 0 关闭自动熔断。
*/
type HandlerOptions struct {
	Store                  DeliveryStore
	HTTPClient             *http.Client
	Limiter                *safehttp.HostLimiter
	Cipher                 *SecretCipher
	Events                 events.Publisher
	RetryBaseDelay         time.Duration
	RetryMaxDelay          time.Duration
	MaxConsecutiveFailures int
	Registry               *prometheus.Registry
	Logger                 *slog.Logger
	Now                    func() time.Time
}

type metrics struct {
	deliveries   *prometheus.CounterVec
	duration     *prometheus.HistogramVec
	autoDisabled prometheus.Counter
}

func newMetrics(registry *prometheus.Registry) *metrics {
	m := &metrics{
		deliveries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: deliveriesMetricName,
			Help: "Total number of webhook delivery attempts by event and result.",
		}, []string{"event", "result"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    deliveryDurationName,
			Help:    "Outbound webhook HTTP delivery duration in seconds by event.",
			Buckets: webhookDurationBuckets,
		}, []string{"event"}),
		autoDisabled: prometheus.NewCounter(prometheus.CounterOpts{
			Name: autoDisabledMetricName,
			Help: "Total number of webhooks automatically disabled due to consecutive terminal failures.",
		}),
	}
	if registry != nil {
		registry.MustRegister(m.deliveries, m.duration, m.autoDisabled)
	}
	return m
}

/*
NewHandler 返回消费 webhook.deliver 任务的 job.Handler：
1. 关闭 Webhook 特性时由 worker 模块层挂载 disabledSkipHandler；若 Cipher 为 nil 进入本处理器属于装配错误，直接返回 job.Permanent；
2. 回表查询订阅当前 URL/启用状态/加密密钥（已删或已停用的非 ping 任务返回 job.Skip）；
3. 按目标 host 限速（超限时 job.Defer），构造统一 JSON 信封并带新鲜 HMAC 签名 POST 投递（禁重定向）；
4. 2xx 记成功；3xx / 非 408·429 4xx / SSRF 拦截标记 job.Permanent；网络/408/429/5xx 走独立退避重试；
5. 非 ping 终态失败达到连续阈值时自动停用订阅并写系统审计日志。
*/
func NewHandler(opts HandlerOptions) job.Handler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	client := opts.HTTPClient
	if client == nil {
		client = safehttp.NewClient(safehttp.ClientOptions{
			Timeout:          DefaultTimeout,
			DisableRedirects: true,
		})
	}
	retryBase := opts.RetryBaseDelay
	if retryBase <= 0 {
		retryBase = DefaultRetryBaseDelay
	}
	retryMax := opts.RetryMaxDelay
	if retryMax < retryBase {
		retryMax = max(DefaultRetryMaxDelay, retryBase)
	}
	failureThreshold := opts.MaxConsecutiveFailures
	switch {
	case failureThreshold == 0:
		failureThreshold = DefaultMaxConsecutiveFailures
	case failureThreshold < 0:
		failureThreshold = 0
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	m := newMetrics(opts.Registry)

	inner := job.JSONHandler(func(ctx context.Context, j job.Job, p DeliverPayload) error {
		if p.WebhookID <= 0 || p.EventID == "" || !p.Event.Valid() {
			return job.Permanent(errors.New("webhook payload missing required fields or invalid event"))
		}
		deliveryID := FormatDeliveryID(j.ID)
		logx.AddJobAttrs(ctx,
			slog.Int64("webhook_id", p.WebhookID),
			slog.String("event", string(p.Event)),
			slog.String("delivery_id", deliveryID),
		)
		isPing := p.Event == EventPing
		maxAttempts := j.MaxAttempts
		if maxAttempts <= 0 {
			maxAttempts = DefaultMaxAttempts
		}
		attempt := max(j.Attempts, 1)

		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}

		target, err := opts.Store.GetWebhookForDelivery(ctx, p.WebhookID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				m.deliveries.WithLabelValues(string(p.Event), "skipped").Inc()
				return job.Skip("webhook deleted before delivery")
			}
			return err
		}
		if !target.Enabled && !isPing {
			m.deliveries.WithLabelValues(string(p.Event), "skipped").Inc()
			return job.Skip("webhook disabled before delivery")
		}

		secret, err := opts.Cipher.Decrypt(target.TenantID, target.SecretCiphertext)
		if err != nil {
			return finalizeDeliveryOutcome(ctx, opts, logger, m, j, target, deliveryID, p.Event, attempt, maxAttempts, 0, isPing, failureThreshold, retryBase, retryMax, nowFn, deliveryOutcome{
				permanent: true,
				errMsg:    "failed to decrypt webhook signing secret",
				err:       err,
			})
		}
		u, err := url.Parse(target.URL)
		if err != nil || u.Hostname() == "" {
			parseErr := fmt.Errorf("%w: %q", ErrInvalidURL, target.URL)
			return finalizeDeliveryOutcome(ctx, opts, logger, m, j, target, deliveryID, p.Event, attempt, maxAttempts, 0, isPing, failureThreshold, retryBase, retryMax, nowFn, deliveryOutcome{
				permanent: true,
				errMsg:    "target URL is invalid",
				err:       parseErr,
			})
		}
		logx.AddJobAttrs(ctx, slog.String("dest_host", logx.URLHost(target.URL)))
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		if opts.Limiter != nil {
			if delay, allowed := opts.Limiter.Allow(u.Hostname()); !allowed {
				m.deliveries.WithLabelValues(string(p.Event), "deferred").Inc()
				return job.Defer(delay, "webhook host rate limited: "+u.Hostname())
			}
		}

		data := p.Data
		if len(data) == 0 {
			data = json.RawMessage("{}")
		}
		createdAt := p.OccurredAt
		if createdAt.IsZero() {
			createdAt = nowFn().UTC()
		}
		body, err := json.Marshal(Envelope{
			ID:         p.EventID,
			Event:      p.Event,
			APIVersion: "v1",
			CreatedAt:  createdAt.UTC(),
			TenantID:   target.TenantID,
			Data:       data,
		})
		if err != nil {
			return job.Permanent(fmt.Errorf("marshal webhook envelope: %w", err))
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, bytes.NewReader(body))
		if err != nil {
			reqBuildErr := fmt.Errorf("build webhook request: %w", err)
			return finalizeDeliveryOutcome(ctx, opts, logger, m, j, target, deliveryID, p.Event, attempt, maxAttempts, 0, isPing, failureThreshold, retryBase, retryMax, nowFn, deliveryOutcome{
				permanent: true,
				errMsg:    "target URL is invalid",
				err:       reqBuildErr,
			})
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("User-Agent", UserAgent)
		req.Header.Set(HeaderEvent, string(p.Event))
		req.Header.Set(HeaderDelivery, deliveryID)
		req.Header.Set(HeaderSignature, Sign(secret, nowFn().UTC(), body))

		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}

		httpCtx, httpSpan := otel.Tracer(webhookTracerName).Start(ctx, "webhook.http_deliver",
			trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(
				attribute.String("webhook.event", string(p.Event)),
				attribute.Int64("webhook.id", target.ID),
				attribute.Int("webhook.attempt", attempt),
			),
		)
		req = req.WithContext(httpCtx)
		start := nowFn()
		resp, reqErr := client.Do(req)
		if reqErr != nil && errors.Is(ctx.Err(), context.Canceled) {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			httpSpan.SetAttributes(attribute.String("webhook.result", "canceled"))
			httpSpan.End()
			// Worker 停机主动取消时由 job.Runner 原样重入队（ConsumeAttempt=false），
			// 不写失败投递记录、也不累计连续失败触发误熔断。
			return ctx.Err()
		}
		durationMs := int(max(nowFn().Sub(start).Milliseconds(), 0))
		m.duration.WithLabelValues(string(p.Event)).Observe(float64(durationMs) / 1000.0)

		outcome := classifyOutcome(resp, reqErr)
		_, recStatus := resolveDeliveryStatus(outcome, attempt, maxAttempts)
		if outcome.httpStatus != nil {
			logx.AddJobAttrs(ctx, slog.Int("http_status", *outcome.httpStatus))
			httpSpan.SetAttributes(attribute.Int("http.response.status_code", *outcome.httpStatus))
		}
		httpSpan.SetAttributes(attribute.String("webhook.result", string(recStatus)))
		if !outcome.succeeded {
			httpSpan.RecordError(outcome.err)
			httpSpan.SetStatus(codes.Error, outcome.err.Error())
		}
		httpSpan.End()

		return finalizeDeliveryOutcome(ctx, opts, logger, m, j, target, deliveryID, p.Event, attempt, maxAttempts, durationMs, isPing, failureThreshold, retryBase, retryMax, nowFn, outcome)
	})

	return func(ctx context.Context, j job.Job) error {
		if opts.Cipher == nil {
			return job.Permanent(errors.New("webhook cipher is not configured"))
		}
		return inner(ctx, j)
	}
}

func resolveDeliveryStatus(outcome deliveryOutcome, attempt, maxAttempts int) (bool, DeliveryStatus) {
	if outcome.succeeded {
		return false, StatusSuccess
	}
	terminalFailure := outcome.permanent || attempt >= maxAttempts
	if terminalFailure {
		return true, StatusFailed
	}
	return false, StatusRetry
}

func finalizeDeliveryOutcome(
	ctx context.Context,
	opts HandlerOptions,
	logger *slog.Logger,
	m *metrics,
	j job.Job,
	target DeliveryTarget,
	deliveryID string,
	event EventType,
	attempt int,
	maxAttempts int,
	durationMs int,
	isPing bool,
	failureThreshold int,
	retryBase time.Duration,
	retryMax time.Duration,
	nowFn func() time.Time,
	outcome deliveryOutcome,
) error {
	terminalFailure, recStatus := resolveDeliveryStatus(outcome, attempt, maxAttempts)

	// 如果恰在 worker 关闭取消 context 时收到瞬断，不覆盖正常状态落库超时（用 WithoutCancel 保留 trace 但独立短超时）。
	recordBaseCtx := audit.EnsureMeta(context.WithoutCancel(ctx), audit.SystemMeta(fmt.Sprintf("job:%d", j.ID)))
	recordCtx, cancelRecord := context.WithTimeout(recordBaseCtx, 5*time.Second)
	defer cancelRecord()

	autoDisabled, recErr := opts.Store.RecordWebhookDelivery(recordCtx, RecordDeliveryParams{
		TenantID:               target.TenantID,
		WebhookID:              target.ID,
		JobID:                  j.ID,
		DeliveryID:             deliveryID,
		Event:                  event,
		Attempt:                attempt,
		Status:                 recStatus,
		HTTPStatus:             outcome.httpStatus,
		DurationMs:             durationMs,
		ErrorMessage:           sanitizeAndTruncate(outcome.errMsg, MaxErrorBytes),
		ResponseSnippet:        sanitizeAndTruncate(outcome.snippet, MaxSnippetBytes),
		TerminalFailure:        terminalFailure,
		IsPing:                 isPing,
		MaxConsecutiveFailures: failureThreshold,
	})
	if recErr != nil {
		// 投递记录落库失败只记日志，仍须继续执行指标计数与 Permanent / RetryAfter 分类，
		// 避免把 3xx/4xx 误打回默认重试，或丢失 5xx 的 Webhook 专用退避节拍。
		logger.ErrorContext(ctx, "record webhook delivery", "webhook_id", target.ID, "err", recErr)
	} else if autoDisabled {
		m.autoDisabled.Inc()
		logx.AddJobAttrs(ctx, slog.Bool("auto_disabled", true))
		logger.WarnContext(ctx, "webhook auto-disabled after consecutive failures",
			"webhook_id", target.ID, "threshold", failureThreshold)
	}

	if recErr == nil && (outcome.succeeded || terminalFailure) {
		publishWebhookEvent(recordBaseCtx, opts.Events, logger, target, deliveryID, event, outcome, autoDisabled, failureThreshold)
	}

	if outcome.succeeded {
		m.deliveries.WithLabelValues(string(event), "success").Inc()
		return nil
	}
	if terminalFailure {
		m.deliveries.WithLabelValues(string(event), "failed").Inc()
		if outcome.permanent {
			return job.Permanent(outcome.err)
		}
		return outcome.err
	}
	m.deliveries.WithLabelValues(string(event), "retry").Inc()
	delay := job.Backoff(attempt, retryBase, retryMax)
	if outcome.retryAfterRaw != "" {
		if parsedDelay, ok := parseRetryAfterHeader(outcome.retryAfterRaw, nowFn(), retryBase, retryMax); ok {
			delay = parsedDelay
		}
	}
	return job.RetryAfter(delay, outcome.err)
}

func publishWebhookEvent(
	ctx context.Context,
	pub events.Publisher,
	logger *slog.Logger,
	target DeliveryTarget,
	deliveryID string,
	event EventType,
	outcome deliveryOutcome,
	autoDisabled bool,
	failureThreshold int,
) {
	if pub == nil || target.TenantID <= 0 {
		return
	}
	data := map[string]any{
		"webhook_id":  target.ID,
		"delivery_id": deliveryID,
		"event":       string(event),
	}
	if outcome.httpStatus != nil {
		data["http_status"] = *outcome.httpStatus
	}

	var (
		evType  events.EventType
		summary string
	)
	switch {
	case outcome.succeeded:
		evType = events.EventWebhookDeliverySucceeded
		summary = fmt.Sprintf("Webhook #%d 投递 %s 成功", target.ID, event)
	case autoDisabled:
		evType = events.EventWebhookAutoDisabled
		data["threshold"] = failureThreshold
		summary = fmt.Sprintf("Webhook #%d 连续失败达到 %d 次已自动停用", target.ID, failureThreshold)
	default:
		evType = events.EventWebhookDeliveryFailed
		summary = fmt.Sprintf("Webhook #%d 投递 %s 失败", target.ID, event)
	}

	events.PublishBestEffort(ctx, pub, logger, events.Event{
		Type:         evType,
		TenantID:     target.TenantID,
		ResourceType: events.ResourceWebhook,
		ResourceID:   strconv.FormatInt(target.ID, 10),
		Summary:      summary,
		Data:         data,
	})
}

type deliveryOutcome struct {
	succeeded     bool
	permanent     bool
	httpStatus    *int
	snippet       string
	errMsg        string
	err           error
	retryAfterRaw string
}

func classifyOutcome(resp *http.Response, reqErr error) deliveryOutcome {
	if reqErr != nil {
		permanent := errors.Is(reqErr, safehttp.ErrBlockedAddress) ||
			errors.Is(reqErr, safehttp.ErrBlockedPort) ||
			errors.Is(reqErr, safehttp.ErrInvalidScheme) ||
			errors.Is(reqErr, safehttp.ErrInvalidURL)
		return deliveryOutcome{
			permanent: permanent,
			errMsg:    sanitizeDeliveryError(reqErr),
			err:       reqErr,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	rawSnippet, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxResponseReadBytes))
	snippet := string(rawSnippet)
	if readErr != nil && snippet == "" {
		snippet = "(read response body failed)"
	}
	code := resp.StatusCode
	if code < 100 || code > 599 {
		err := fmt.Errorf("webhook endpoint returned non-standard HTTP status %d", code)
		return deliveryOutcome{
			permanent:  false,
			httpStatus: nil,
			snippet:    snippet,
			errMsg:     err.Error(),
			err:        err,
		}
	}
	statusPtr := &code

	if code >= 200 && code < 300 {
		return deliveryOutcome{
			succeeded:  true,
			httpStatus: statusPtr,
			snippet:    snippet,
		}
	}

	err := fmt.Errorf("webhook endpoint returned HTTP %d", code)
	if code >= 300 && code < 400 {
		err = fmt.Errorf("webhook endpoint returned redirect HTTP %d (redirects are disabled)", code)
		return deliveryOutcome{
			permanent:  true,
			httpStatus: statusPtr,
			snippet:    snippet,
			errMsg:     err.Error(),
			err:        err,
		}
	}
	if code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests {
		return deliveryOutcome{
			permanent:  true,
			httpStatus: statusPtr,
			snippet:    snippet,
			errMsg:     err.Error(),
			err:        err,
		}
	}
	var retryAfterRaw string
	if code == http.StatusTooManyRequests {
		retryAfterRaw = resp.Header.Get("Retry-After")
	}
	return deliveryOutcome{
		permanent:     false,
		httpStatus:    statusPtr,
		snippet:       snippet,
		errMsg:        err.Error(),
		err:           err,
		retryAfterRaw: retryAfterRaw,
	}
}

func parseRetryAfterHeader(raw string, now time.Time, minDelay, maxDelay time.Duration) (time.Duration, bool) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs < 0 {
			return 0, false
		}
		if secs > math.MaxInt64/int64(time.Second) {
			return maxDelay, true
		}
		d := time.Duration(secs) * time.Second
		if d < minDelay {
			return minDelay, true
		}
		if d > maxDelay {
			return maxDelay, true
		}
		return d, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < minDelay {
			return minDelay, true
		}
		if d > maxDelay {
			return maxDelay, true
		}
		return d, true
	}
	return 0, false
}

// sanitizeDeliveryError 对写给租户查看的投递错误信息脱敏，避免把内网 DNS 解析 IP、私有网段或本地拓扑暴露为探测信号。
func sanitizeDeliveryError(err error) string {
	switch {
	case errors.Is(err, safehttp.ErrBlockedAddress):
		return "target address is blocked by egress policy"
	case errors.Is(err, safehttp.ErrBlockedPort):
		return "target port is not allowed by egress policy"
	case errors.Is(err, safehttp.ErrInvalidScheme):
		return "target URL scheme is not allowed"
	case errors.Is(err, safehttp.ErrInvalidURL):
		return "target URL is invalid"
	case errors.Is(err, safehttp.ErrTooManyRedirects):
		return "redirects are not allowed"
	case errors.Is(err, context.DeadlineExceeded):
		return "request timed out"
	case errors.Is(err, context.Canceled):
		return "request canceled"
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "failed to resolve target host"
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		if opErr.Timeout() {
			return "connection to target host timed out"
		}
		return "failed to connect to target host"
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return "TLS handshake failed with target host"
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return "TLS handshake failed with target host"
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return "TLS handshake failed with target host"
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return "TLS handshake failed with target host"
	}
	return "failed to deliver webhook request"
}

func sanitizeAndTruncate(s string, maxBytes int) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "")
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
