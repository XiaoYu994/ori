package logx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/trace"
)

func TestContextHandlerExtractsAndPreservesFields(t *testing.T) {
	var buf bytes.Buffer
	logger, _ := New(&buf, Options{
		Format:  FormatJSON,
		Level:   slog.LevelInfo,
		Service: "console",
		Version: "v1.2.3",
		Commit:  "abc123def456",
		Env:     "prod",
	})

	// 无字段的普通 context 不输出空属性。
	logger.InfoContext(context.Background(), "plain")
	plain := decodeSingleJSON(t, buf.Bytes())
	for _, key := range []string{"request_id", "client_request_id", "tenant_id", "actor", "job_id", "job_kind", "trace_id", "span_id", "trace_sampled"} {
		if _, ok := plain[key]; ok {
			t.Errorf("unexpected %s in plain log: %+v", key, plain)
		}
	}
	if plain["service"] != "console" || plain["version"] != "v1.2.3" ||
		plain["commit"] != "abc123def456" || plain["env"] != "prod" {
		t.Errorf("process metadata mismatch: %+v", plain)
	}
	if ts, _ := plain["time"].(string); !strings.HasSuffix(ts, "Z") {
		t.Errorf("json time = %q, want UTC suffix Z", ts)
	}

	// nil context 也不应 panic 或写入关联字段。
	buf.Reset()
	//nolint:staticcheck // SA1012: 显式测试传入 nil context 时的防崩溃行为
	logger.InfoContext(nil, "nil-ctx")
	nilEntry := decodeSingleJSON(t, buf.Bytes())
	if _, ok := nilEntry["trace_id"]; ok {
		t.Errorf("unexpected trace_id for nil ctx: %+v", nilEntry)
	}

	buf.Reset()
	traceID, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	spanID, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	ctx = WithRequestID(ctx, "req-42")
	ctx = WithClientRequestID(ctx, "gw-77")
	ctx = WithTenantID(ctx, 7)
	ctx = WithActor(ctx, "user", 19)
	ctx = WithJob(ctx, 99, "link.risk_scan", 7)

	// With 必须继续保留 contextHandler 且保持字段在顶层。
	sub := logger.With("component", "risk")
	sub.InfoContext(ctx, "done")

	entry := decodeSingleJSON(t, buf.Bytes())
	if entry["request_id"] != "req-42" {
		t.Errorf("request_id = %v, want req-42", entry["request_id"])
	}
	if entry["client_request_id"] != "gw-77" {
		t.Errorf("client_request_id = %v, want gw-77", entry["client_request_id"])
	}
	if entry["tenant_id"] != float64(7) {
		t.Errorf("tenant_id = %v, want 7", entry["tenant_id"])
	}
	if entry["actor"] != "user:19" {
		t.Errorf("actor = %v, want user:19", entry["actor"])
	}
	if entry["job_id"] != float64(99) {
		t.Errorf("job_id = %v, want 99", entry["job_id"])
	}
	if entry["job_kind"] != "link.risk_scan" {
		t.Errorf("job_kind = %v, want link.risk_scan", entry["job_kind"])
	}
	if entry["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Errorf("trace_id = %v, want 4bf92f3577b34da6a3ce929d0e0e4736", entry["trace_id"])
	}
	if entry["span_id"] != "00f067aa0ba902b7" {
		t.Errorf("span_id = %v, want 00f067aa0ba902b7", entry["span_id"])
	}
	if entry["trace_sampled"] != true {
		t.Errorf("trace_sampled = %v, want true", entry["trace_sampled"])
	}
	if entry["component"] != "risk" {
		t.Errorf("component = %v, want risk", entry["component"])
	}

	// 未采样但有效的 SpanContext 应明确写出 trace_sampled=false。
	buf.Reset()
	unsampledSC := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  spanID,
	})
	unsampledCtx := trace.ContextWithSpanContext(context.Background(), unsampledSC)
	logger.InfoContext(unsampledCtx, "unsampled")
	unsampledEntry := decodeSingleJSON(t, buf.Bytes())
	if unsampledEntry["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" || unsampledEntry["trace_sampled"] != false {
		t.Errorf("unsampled entry = %+v, want trace_sampled=false", unsampledEntry)
	}

	// WithGroup 之后，context 关联字段仍保持在顶层，只有业务记录属性落入子组内。
	buf.Reset()
	sub.WithGroup("meta").InfoContext(ctx, "grouped", "ok", true)
	grouped := decodeSingleJSON(t, buf.Bytes())
	if grouped["request_id"] != "req-42" || grouped["tenant_id"] != float64(7) ||
		grouped["actor"] != "user:19" || grouped["job_id"] != float64(99) ||
		grouped["job_kind"] != "link.risk_scan" ||
		grouped["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" || grouped["span_id"] != "00f067aa0ba902b7" ||
		grouped["trace_sampled"] != true ||
		grouped["service"] != "console" || grouped["component"] != "risk" {
		t.Errorf("top-level fields missing after WithGroup: %+v", grouped)
	}
	meta, _ := grouped["meta"].(map[string]any)
	if meta["ok"] != true {
		t.Errorf("meta = %+v, want ok=true", meta)
	}
	for _, topKey := range []string{"request_id", "actor", "trace_id", "trace_sampled"} {
		if _, leaked := meta[topKey]; leaked {
			t.Errorf("%s should stay at top level, not inside meta: %+v", topKey, meta)
		}
	}
}

func TestContextHandlerDeduplicatesExistingAttrs(t *testing.T) {
	var buf bytes.Buffer
	logger, _ := New(&buf, Options{Format: FormatJSON, Level: slog.LevelInfo})

	traceID, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	spanID, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	ctx = WithRequestID(ctx, "req-ctx")
	ctx = WithTenantID(ctx, 7)
	ctx = WithActor(ctx, "api_key", 12)
	ctx = WithJob(ctx, 88, "webhook.deliver", 7)

	// 调用方显式传入同名键时，不得重复写出 JSON 键。
	logger.With("request_id", "req-with").InfoContext(ctx, "dedup",
		"tenant_id", int64(7),
		"actor", "api_key:12",
		"job_id", int64(88),
		"job_kind", "webhook.deliver",
		"trace_id", traceID.String(),
		"span_id", spanID.String(),
		"trace_sampled", true,
	)

	raw := buf.String()
	for _, key := range []string{"request_id", "tenant_id", "actor", "job_id", "job_kind", "trace_id", "span_id", "trace_sampled"} {
		needle := fmt.Sprintf(`"%s":`, key)
		if count := strings.Count(raw, needle); count != 1 {
			t.Errorf("key %s appeared %d times in %s", key, count, raw)
		}
	}
}

func TestJSONTimestampNormalizedToUTC(t *testing.T) {
	var buf bytes.Buffer
	logger, _ := New(&buf, Options{Format: FormatJSON, Level: slog.LevelInfo})
	cst := time.FixedZone("CST", 8*3600)
	rec := slog.NewRecord(time.Date(2026, 5, 1, 18, 30, 0, 0, cst), slog.LevelInfo, "utc-check", 0)
	if err := logger.Handler().Handle(context.Background(), rec); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	entry := decodeSingleJSON(t, buf.Bytes())
	if got := entry["time"]; got != "2026-05-01T10:30:00Z" {
		t.Errorf("time = %v, want 2026-05-01T10:30:00Z", got)
	}
}

func TestWrapContextIsIdempotent(t *testing.T) {
	var buf bytes.Buffer
	logger, _ := New(&buf, Options{Format: FormatJSON, Level: slog.LevelInfo})
	rewrapped := slog.New(WrapContext(logger.Handler()))

	ctx := WithRequestID(context.Background(), "req-once")
	ctx = WithTenantID(ctx, 12)
	rewrapped.InfoContext(ctx, "check")

	raw := buf.String()
	if count := strings.Count(raw, `"request_id"`); count != 1 {
		t.Errorf("request_id appeared %d times in %s", count, raw)
	}
	if count := strings.Count(raw, `"tenant_id"`); count != 1 {
		t.Errorf("tenant_id appeared %d times in %s", count, raw)
	}
}

func TestNewFormatsAndDynamicLevel(t *testing.T) {
	var buf bytes.Buffer
	logger, levelVar := New(&buf, Options{Format: FormatText, Level: slog.LevelInfo, Service: "redirector"})

	logger.Debug("hidden")
	if buf.Len() != 0 {
		t.Fatalf("debug log emitted at info level: %s", buf.String())
	}

	levelVar.Set(slog.LevelDebug)
	logger.Debug("visible", "code", "AbC123xy", "err", errors.New("boom"))
	out := buf.String()
	if !strings.Contains(out, "DBG") || !strings.Contains(out, "visible") ||
		!strings.Contains(out, "service=redirector") || !strings.Contains(out, "code=AbC123xy") ||
		!strings.Contains(out, "err=boom") {
		t.Errorf("tint text log = %q", out)
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("non-tty buffer log should not contain ANSI escape codes: %q", out)
	}
}

func TestShouldDisableColor(t *testing.T) {
	var buf bytes.Buffer
	if !shouldDisableColor(&buf) {
		t.Error("bytes.Buffer should disable color")
	}

	f, err := os.CreateTemp(t.TempDir(), "log-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	defer func() { _ = f.Close() }()
	if !shouldDisableColor(f) {
		t.Error("regular file should disable color")
	}

	t.Setenv("NO_COLOR", "1")
	if !shouldDisableColor(os.Stdout) {
		t.Error("NO_COLOR=1 should disable color")
	}
}

func TestNewFallback(t *testing.T) {
	t.Run("honors valid json and debug env", func(t *testing.T) {
		t.Setenv("LOG_FORMAT", "json")
		t.Setenv("LOG_LEVEL", "debug")

		var buf bytes.Buffer
		logger := NewFallback(&buf, "console-cli")
		logger.Debug("probe")

		entry := decodeSingleJSON(t, buf.Bytes())
		if entry["level"] != "DEBUG" || entry["service"] != "console-cli" || entry["msg"] != "probe" {
			t.Errorf("entry = %+v", entry)
		}
	})

	t.Run("falls back gracefully on invalid env", func(t *testing.T) {
		t.Setenv("LOG_FORMAT", "yaml")
		t.Setenv("LOG_LEVEL", "verbose")

		var buf bytes.Buffer
		logger := NewFallback(&buf, "redirector")
		logger.Debug("filtered")
		if buf.Len() != 0 {
			t.Fatalf("unexpected debug output: %s", buf.String())
		}
		logger.Info("fatal")
		out := buf.String()
		if !strings.Contains(out, "INF") || !strings.Contains(out, "fatal") || !strings.Contains(out, "service=redirector") {
			t.Errorf("fallback log = %q", out)
		}
	})
}

func TestReplaceAttrRedaction(t *testing.T) {
	var buf bytes.Buffer
	logger, _ := New(&buf, Options{Format: FormatJSON, Level: slog.LevelInfo})

	logger.Info("startup",
		"database_url", "postgres://ori:pg-secret@db:5432/ori?sslmode=disable",
		"redis_url", "redis://:redis-secret@redis:6379/0",
		"webhook_url", "https://hooks.example.com/in?token=hook-tok&env=prod",
		"authorization", "Bearer orik_topsecret",
		"client_secret", "oidc-secret",
		"smtp_password", "mail-pass",
		"db_passwd", "passwd-val",
		"x-api-key", "raw-header-key",
		"set-cookie", "ori_session=oris_sess123",
		"private_key", "pem-material",
		"csrf_token", "csrf-val",
		"visitor_salt", "salt-val",
		"ori_session", "oris_raw",
		"key", "ori:link:AbC123xy",
		"api_keys_count", 3,
		"token_ttl", 5*time.Minute,
		"csrf_mode", "strict",
		"token_enabled", true,
		"secure_cookies", true,
		"api_key_id", int64(42),
		"err", errors.New("dial postgres://ori:pg-err-pass@db:5432/ori failed with Bearer secret-bearer and orik_abc123 oris_def456 orii_ghi789 whsec_jkl012 redis://:rpass@redis:6379/0"),
	)

	raw := buf.String()
	for _, secret := range []string{
		"pg-secret", "redis-secret", "hook-tok", "orik_topsecret", "oidc-secret",
		"mail-pass", "passwd-val", "raw-header-key", "oris_sess123", "pem-material",
		"csrf-val", "salt-val", "oris_raw",
		"pg-err-pass", "secret-bearer", "orik_abc123", "oris_def456", "orii_ghi789", "whsec_jkl012", "rpass",
	} {
		if strings.Contains(raw, secret) {
			t.Errorf("log leaked secret %q: %s", secret, raw)
		}
	}
	entry := decodeSingleJSON(t, buf.Bytes())
	for _, secretKey := range []string{
		"authorization", "client_secret", "smtp_password", "db_passwd",
		"x-api-key", "set-cookie", "private_key", "csrf_token", "visitor_salt", "ori_session",
	} {
		if entry[secretKey] != Redacted {
			t.Errorf("%s = %v, want %q", secretKey, entry[secretKey], Redacted)
		}
	}
	if entry["key"] != "ori:link:AbC123xy" {
		t.Errorf("cache key was unexpectedly redacted: %v", entry["key"])
	}
	if entry["api_keys_count"] != float64(3) || entry["csrf_mode"] != "strict" ||
		entry["token_enabled"] != true || entry["secure_cookies"] != true || entry["api_key_id"] != float64(42) {
		t.Errorf("safe metadata keys were unexpectedly redacted: %+v", entry)
	}
	dbURL, _ := entry["database_url"].(string)
	if !strings.Contains(dbURL, "sslmode=disable") {
		t.Errorf("database_url lost safe query param: %q", dbURL)
	}
	whURL, _ := entry["webhook_url"].(string)
	if !strings.Contains(whURL, "env=prod") || !strings.Contains(whURL, "token=REDACTED") {
		t.Errorf("webhook_url = %q, want redacted token and preserved env=prod", whURL)
	}
	errStr, _ := entry["err"].(string)
	if !strings.Contains(errStr, "Bearer "+Redacted) || !strings.Contains(errStr, "postgres://ori:xxxxx@db:5432/ori") ||
		!strings.Contains(errStr, "redis://:xxxxx@redis:6379/0") {
		t.Errorf("err value redaction unexpected: %q", errStr)
	}
}

func TestRedactTextInTintModePreservesErrorFormatting(t *testing.T) {
	var buf bytes.Buffer
	logger, _ := New(&buf, Options{Format: FormatText, Level: slog.LevelInfo})
	logger.Error("boom", "err", errors.New("bad token orik_secret999"))
	out := buf.String()
	if strings.Contains(out, "secret999") {
		t.Fatalf("tint log leaked token: %q", out)
	}
	if !strings.Contains(out, Redacted) {
		t.Fatalf("tint log missing redacted placeholder: %q", out)
	}
}

func TestReplaceAttrScrubsArbitraryErrorAndStringSecretsWithZeroAllocHotpath(t *testing.T) {
	var buf bytes.Buffer
	logger, _ := New(&buf, Options{Format: FormatJSON, Level: slog.LevelInfo})

	logger.Warn("audit",
		"cause", errors.New("dial redis://:causepass@redis:6379/0 failed with oris_cause123"),
		"rollback_err", errors.New("upstream rejected Bearer cause-bearer-tok"),
		"raw_api_msg", "rejected orik_plain123 and oris_plain456 and orii_plain789 and whsec_plain012",
		"raw_auth_msg", "header was bEaReR mixed-case-jwt",
		"cache", "l1_hit",
		"err_code", "LINK_NOT_FOUND",
		"route", "GET /r/{code}",
	)

	raw := buf.String()
	for _, secret := range []string{
		"causepass", "oris_cause123", "cause-bearer-tok",
		"orik_plain123", "oris_plain456", "orii_plain789", "whsec_plain012", "mixed-case-jwt",
	} {
		if strings.Contains(raw, secret) {
			t.Errorf("log leaked secret %q: %s", secret, raw)
		}
	}

	entry := decodeSingleJSON(t, buf.Bytes())
	if cause, _ := entry["cause"].(string); !strings.Contains(cause, "redis://:xxxxx@redis:6379/0") || !strings.Contains(cause, Redacted) {
		t.Errorf("cause = %q, want redacted url and token", cause)
	}
	if rb, _ := entry["rollback_err"].(string); !strings.Contains(rb, "Bearer "+Redacted) {
		t.Errorf("rollback_err = %q, want redacted Bearer", rb)
	}
	if rawAuth, _ := entry["raw_auth_msg"].(string); rawAuth != "header was Bearer "+Redacted {
		t.Errorf("raw_auth_msg = %q, want redacted Bearer", rawAuth)
	}
	if entry["cache"] != "l1_hit" || entry["err_code"] != "LINK_NOT_FOUND" || entry["route"] != "GET /r/{code}" {
		t.Errorf("hotpath normal strings altered: %+v", entry)
	}

	// 热路径常见字符串属性必须零堆分配，不触发 strings.ToLower 或正则替换。
	hotAttrs := []slog.Attr{
		slog.String("cache", "l1_hit"),
		slog.String("err_code", "LINK_NOT_FOUND"),
		slog.String("route", "GET /r/{code}"),
		slog.String("action", "link.redirect"),
		slog.String("detail", "bearer_without_space"),
	}
	for _, attr := range hotAttrs {
		allocs := testing.AllocsPerRun(100, func() {
			got := replaceAttr(nil, attr)
			if got.Value.String() != attr.Value.String() {
				t.Fatalf("replaceAttr mutated hotpath attr %v -> %v", attr, got)
			}
		})
		if allocs != 0 {
			t.Errorf("replaceAttr(%s=%q) allocs = %v, want 0", attr.Key, attr.Value.String(), allocs)
		}
	}
}

func TestRedactURLAndURLHost(t *testing.T) {
	if got := RedactSecret(""); got != "" {
		t.Errorf("RedactSecret empty = %q, want empty", got)
	}
	if got := RedactSecret("abc"); got != Redacted {
		t.Errorf("RedactSecret = %q, want %q", got, Redacted)
	}

	if got := URLHost("https://user:pass@Docs.Example.com:8443/a/b?token=secret"); got != "docs.example.com" {
		t.Errorf("URLHost = %q, want docs.example.com", got)
	}
	if got := URLHost("://bad"); got != "" {
		t.Errorf("URLHost invalid = %q, want empty", got)
	}

	tests := []struct {
		name      string
		raw       string
		wantEmpty bool
		forbidden []string
		required  []string
	}{
		{name: "empty", raw: "", wantEmpty: true},
		{
			name:      "postgres dsn",
			raw:       "postgres://user:supersecret@db:5432/ori?sslmode=disable",
			forbidden: []string{"supersecret"},
			required:  []string{"postgres://", "db:5432/ori", "sslmode=disable"},
		},
		{
			name:      "redis password only",
			raw:       "rediss://:redispass@redis:6380/1",
			forbidden: []string{"redispass"},
			required:  []string{"rediss://", "redis:6380/1"},
		},
		{
			name:      "sensitive query param",
			raw:       "https://example.com/cb?token=secret-tok&ok=1",
			forbidden: []string{"secret-tok"},
			required:  []string{"ok=1", "token=REDACTED"},
		},
		{
			name:      "malformed url",
			raw:       "://bad:secret@",
			forbidden: []string{"secret"},
			required:  []string{Redacted},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RedactURL(tt.raw)
			if tt.wantEmpty {
				if got != "" {
					t.Fatalf("RedactURL(%q) = %q, want empty", tt.raw, got)
				}
				return
			}
			for _, f := range tt.forbidden {
				if strings.Contains(got, f) {
					t.Errorf("RedactURL(%q) = %q leaked %q", tt.raw, got, f)
				}
			}
			for _, r := range tt.required {
				if !strings.Contains(got, r) {
					t.Errorf("RedactURL(%q) = %q missing %q", tt.raw, got, r)
				}
			}
		})
	}
}

func TestRequestEventLifecycleAndConcurrency(t *testing.T) {
	// 未挂载时各 setter 均为空操作，Snapshot 返回零值。
	bg := context.Background()
	SetTenantID(bg, 5)
	SetActor(bg, 1, "user", 2)
	SetCacheResult(bg, "hit")
	SetOp(bg, "create link")
	SetAction(bg, "link.create")
	SetResource(bg, "link", "AbC123xy")
	SetErrorCode(bg, "INVALID_REQUEST")
	SetErrorCause(bg, errors.New("bad"))
	MarkPanicLogged(bg)
	MarkExpectedClientError(bg)
	SetRateLimited(bg, 3)
	AddAttrs(bg, slog.String("dest_host", "example.com"))
	if RequestEventFrom(bg).ExpectedClientError() {
		t.Fatal("nil RequestEvent ExpectedClientError = true, want false")
	}
	snap0 := RequestEventFrom(bg).Snapshot()
	if snap0.TenantID != 0 || snap0.Action != "" || snap0.Resource != "" || snap0.ErrorCode != "" ||
		snap0.ErrorCause != nil || snap0.PanicLogged || len(snap0.Attrs) != 0 {
		t.Fatalf("nil snapshot = %+v, want zero", snap0)
	}

	ctx, ev := WithRequestEvent(bg)
	cause := errors.New("quota exceeded")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			SetActor(ctx, 7, "api_key", 10)
			SetCacheResult(ctx, "hit")
			SetOp(ctx, "create link")
			SetAction(ctx, "link.create")
			SetResource(ctx, "link", "AbC123xy")
			SetErrorCode(ctx, "LINK_QUOTA_EXCEEDED")
			SetErrorCause(ctx, cause)
			MarkExpectedClientError(ctx)
			SetRateLimited(ctx, 2)
			AddAttrs(ctx, slog.String("dest_host", "example.com"), slog.Int("rows", 5))
			_ = ev.Snapshot()
		})
	}
	wg.Wait()

	// 同名键原地覆写且最多保留 maxRequestEventAttrs 个扩展属性。
	AddAttrs(ctx, slog.Int("rows", 9))
	for i := range 20 {
		AddAttrs(ctx, slog.Int(fmt.Sprintf("k%d", i), i))
	}

	snap := ev.Snapshot()
	if snap.TenantID != 7 || snap.ActorKind != "api_key" || snap.ActorID != 10 ||
		snap.Cache != "hit" || snap.Op != "create link" || snap.Action != "link.create" ||
		snap.Resource != "link:AbC123xy" || snap.ErrorCode != "LINK_QUOTA_EXCEEDED" ||
		!errors.Is(snap.ErrorCause, cause) || !snap.RateLimited || snap.RetryAfter != 2 {
		t.Errorf("snapshot = %+v", snap)
	}
	if !ev.ExpectedClientError() {
		t.Error("ExpectedClientError = false, want true")
	}
	if len(snap.Attrs) != maxRequestEventAttrs {
		t.Fatalf("len(snap.Attrs) = %d, want %d", len(snap.Attrs), maxRequestEventAttrs)
	}
	if snap.Attrs[0].Key != "dest_host" || snap.Attrs[0].Value.String() != "example.com" ||
		snap.Attrs[1].Key != "rows" || snap.Attrs[1].Value.Int64() != 9 {
		t.Errorf("snap.Attrs[:2] = %+v, want dest_host=example.com rows=9", snap.Attrs[:2])
	}
}

func TestJobEventLifecycleAndConcurrency(t *testing.T) {
	AddJobAttrs(context.Background(), slog.String("code", "AbC123xy"))
	if attrs := JobEventFrom(context.Background()).Attrs(); attrs != nil {
		t.Fatalf("unmounted JobEvent attrs = %+v, want nil", attrs)
	}

	ctx, ev := WithJobEvent(context.Background())
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			AddJobAttrs(ctx, slog.String("code", "AbC123xy"), slog.Int("processed_rows", 100))
			_ = ev.Attrs()
		})
	}
	wg.Wait()

	AddJobAttrs(ctx, slog.Int("processed_rows", 200))
	attrs := ev.Attrs()
	if len(attrs) != 2 || attrs[1].Key != "processed_rows" || attrs[1].Value.Int64() != 200 {
		t.Fatalf("job attrs = %+v", attrs)
	}
}

func TestThrottlerDeterministic(t *testing.T) {
	var nilThrottle *Throttler
	if allow, sup := nilThrottle.Allow(); !allow || sup != 0 {
		t.Fatalf("nil throttler = (%v, %d), want (true, 0)", allow, sup)
	}

	synctest.Test(t, func(t *testing.T) {
		th := NewThrottler(10 * time.Second)
		if allow, sup := th.Allow(); !allow || sup != 0 {
			t.Fatalf("first Allow = (%v, %d), want (true, 0)", allow, sup)
		}
		for range 5 {
			if allow, sup := th.Allow(); allow || sup != 0 {
				t.Fatalf("within interval Allow = (%v, %d), want (false, 0)", allow, sup)
			}
		}

		time.Sleep(9 * time.Second)
		if allow, sup := th.Allow(); allow || sup != 0 {
			t.Fatalf("at 9s Allow = (%v, %d), want (false, 0)", allow, sup)
		}

		time.Sleep(1 * time.Second)
		if allow, sup := th.Allow(); !allow || sup != 6 {
			t.Fatalf("at 10s Allow = (%v, %d), want (true, 6)", allow, sup)
		}

		// 放行后抑制计数清零。
		time.Sleep(10 * time.Second)
		if allow, sup := th.Allow(); !allow || sup != 0 {
			t.Fatalf("at 20s Allow = (%v, %d), want (true, 0)", allow, sup)
		}
	})
}

func decodeSingleJSON(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &entry); err != nil {
		t.Fatalf("decode json log: %v\n%s", err, data)
	}
	return entry
}

func TestURLHostFastPathEquivalence(t *testing.T) {
	ref := func(raw string) string {
		if raw == "" {
			return ""
		}
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		return strings.ToLower(u.Hostname())
	}
	cases := []string{
		"",
		"https://example.com/landing?utm_source=ori",
		"https://Example.COM:8443/path?secret=1#top",
		"http://user:pass@Sub.Example.org:80/a",
		"https://[::1]:8443/ipv6",
		"https://example.com/%zz",
		"https://example.com/\x00bad",
		"https://example.com:notport/a",
		"https://example.com:/emptyport",
		"https://host^bad.com/a",
		"https://user{bad}@example.com/a",
		`https://user"bad@example.com/a`,
		"ftp://Files.Example.com/pub",
		"mailto:test@example.com",
		"://bad-url",
	}
	for _, raw := range cases {
		if got, want := URLHost(raw), ref(raw); got != want {
			t.Errorf("URLHost(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestRedactTextScrubsKeyQueryParam(t *testing.T) {
	raw := `Post "https://safebrowsing.googleapis.com/v4/threatMatches:find?key=AIzaSySecret12345&alt=json": context deadline exceeded`
	got := RedactText(raw)
	if strings.Contains(got, "AIzaSySecret12345") {
		t.Fatalf("RedactText leaked ?key= parameter: %s", got)
	}
	if !strings.Contains(got, "key=REDACTED&alt=json") {
		t.Fatalf("RedactText = %q, want key=REDACTED&alt=json", got)
	}
}
