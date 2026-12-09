package webhook

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"ori/internal/platform/events"
	"ori/internal/platform/job"
	"ori/internal/platform/safehttp"
)

func TestSecretCipherRoundTripAndAAD(t *testing.T) {
	key, err := ParseMasterKeyHex(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("ParseMasterKeyHex: %v", err)
	}
	cipher, err := NewSecretCipher(key)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}

	plain, prefix, err := GenerateSecret()
	if err != nil {
		t.Fatalf("GenerateSecret: %v", err)
	}
	if !strings.HasPrefix(plain, SecretTokenPrefix) || len(plain) != 70 || prefix != plain[:12] {
		t.Fatalf("secret = (%q, %q), unexpected shape", plain, prefix)
	}

	ct, err := cipher.Encrypt(7, plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	got, err := cipher.Decrypt(7, ct)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if got != plain {
		t.Fatalf("Decrypt = %q, want %q", got, plain)
	}

	// 跨租户 AAD 替换必须失败。
	if _, err := cipher.Decrypt(8, ct); !errors.Is(err, ErrDecryptSecret) {
		t.Fatalf("Decrypt wrong tenant = %v, want ErrDecryptSecret", err)
	}
	// 篡改密文与错误版本必须失败。
	tampered := append([]byte(nil), ct...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := cipher.Decrypt(7, tampered); !errors.Is(err, ErrDecryptSecret) {
		t.Fatalf("Decrypt tampered = %v, want ErrDecryptSecret", err)
	}
	badVer := append([]byte(nil), ct...)
	badVer[0] = 0x02
	if _, err := cipher.Decrypt(7, badVer); !errors.Is(err, ErrDecryptSecret) {
		t.Fatalf("Decrypt bad version = %v, want ErrDecryptSecret", err)
	}
}

func TestSignAndVerifySignature(t *testing.T) {
	secret := SecretTokenPrefix + strings.Repeat("12", 32)
	now := time.Unix(1700000000, 0).UTC()
	payload := []byte(`{"id":"evt_1","event":"link.created"}`)

	header := Sign(secret, now, payload)
	if err := VerifySignature(secret, header, payload, now.Add(time.Minute), DefaultReplayTolerance); err != nil {
		t.Fatalf("VerifySignature valid failed: %v", err)
	}
	if err := VerifySignature(secret, header, []byte(`{"id":"evt_2"}`), now, DefaultReplayTolerance); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("tampered payload = %v, want ErrInvalidSignature", err)
	}
	if err := VerifySignature(secret, header, payload, now.Add(10*time.Minute), DefaultReplayTolerance); !errors.Is(err, ErrSignatureExpired) {
		t.Fatalf("expired = %v, want ErrSignatureExpired", err)
	}
	if err := VerifySignature("wrong", header, payload, now, DefaultReplayTolerance); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("wrong secret = %v, want ErrInvalidSignature", err)
	}
}

func TestNormalizeEventsAndDescription(t *testing.T) {
	norm, err := NormalizeSubscribableEvents([]EventType{EventLinkBanned, EventLinkRestored, EventLinkCreated, EventLinkBanned})
	if err != nil {
		t.Fatalf("NormalizeSubscribableEvents: %v", err)
	}
	if len(norm) != 3 || norm[0] != EventLinkCreated || norm[1] != EventLinkRestored || norm[2] != EventLinkBanned {
		t.Fatalf("normalized = %v, want [link.created link.restored link.banned]", norm)
	}
	if !EventLinkRestored.Valid() || !EventLinkRestored.Subscribable() {
		t.Fatal("EventLinkRestored should be valid and subscribable")
	}

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	createdJSON, _ := json.Marshal(linkCreatedWebhookData{
		LinkID:    1,
		Code:      "AbCd1234",
		URL:       "https://example.com",
		Title:     "Example",
		TagIDs:    []int64{2, 5},
		CreatedAt: now,
	})
	if !strings.Contains(string(createdJSON), `"tag_ids":[2,5]`) {
		t.Fatalf("linkCreatedWebhookData = %s, want tag_ids", string(createdJSON))
	}
	restoredJSON, _ := json.Marshal(linkRestoredWebhookData{
		LinkID:     1,
		Code:       "AbCd1234",
		URL:        "https://example.com",
		Title:      "Example",
		TagIDs:     []int64{2, 5},
		RestoredAt: now,
	})
	for _, want := range []string{`"link_id":1`, `"code":"AbCd1234"`, `"tag_ids":[2,5]`, `"restored_at":`} {
		if !strings.Contains(string(restoredJSON), want) {
			t.Fatalf("linkRestoredWebhookData = %s, missing %s", string(restoredJSON), want)
		}
	}
	if _, err := NormalizeSubscribableEvents([]EventType{EventPing}); !errors.Is(err, ErrInvalidEvents) {
		t.Fatalf("ping subscribable err = %v, want ErrInvalidEvents", err)
	}
	if _, err := NormalizeSubscribableEvents(nil); !errors.Is(err, ErrInvalidEvents) {
		t.Fatalf("empty events err = %v, want ErrInvalidEvents", err)
	}
	if _, err := NormalizeDescription("bad\ndesc"); !errors.Is(err, ErrInvalidDescription) {
		t.Fatalf("control desc err = %v, want ErrInvalidDescription", err)
	}
}

type fakeDeliveryStore struct {
	target       DeliveryTarget
	getErr       error
	recordErr    error
	recorded     []RecordDeliveryParams
	autoDisabled bool
}

func (f *fakeDeliveryStore) GetWebhookForDelivery(_ context.Context, _ int64) (DeliveryTarget, error) {
	if f.getErr != nil {
		return DeliveryTarget{}, f.getErr
	}
	return f.target, nil
}

func (f *fakeDeliveryStore) RecordWebhookDelivery(_ context.Context, p RecordDeliveryParams) (bool, error) {
	f.recorded = append(f.recorded, p)
	if f.recordErr != nil {
		return false, f.recordErr
	}
	return f.autoDisabled, nil
}

func TestHandlerBehaviorMatrix(t *testing.T) {
	key, _ := ParseMasterKeyHex(strings.Repeat("cd", 32))
	secretCipher, _ := NewSecretCipher(key)
	secretPlain, _, _ := GenerateSecret()
	ct, _ := secretCipher.Encrypt(9, secretPlain)

	t.Run("returns permanent error without querying store when cipher is nil", func(t *testing.T) {
		store := &fakeDeliveryStore{}
		h := NewHandler(HandlerOptions{Store: store})
		err := h(context.Background(), job.Job{ID: 1, Attempts: 1, MaxAttempts: 6, Payload: []byte(`{}`)})
		if !job.IsPermanent(err) {
			t.Fatalf("err = %v, want job.Permanent", err)
		}
		if _, deferred := job.DeferDelay(err); deferred {
			t.Fatalf("err = %v must not be job.Defer", err)
		}
		if len(store.recorded) != 0 {
			t.Fatalf("recorded deliveries = %d, want 0", len(store.recorded))
		}
	})

	t.Run("skips deleted or disabled non-ping webhook", func(t *testing.T) {
		h := NewHandler(HandlerOptions{
			Store:  &fakeDeliveryStore{getErr: ErrNotFound},
			Cipher: secretCipher,
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 1, EventID: "evt_1", Event: EventLinkCreated, Data: json.RawMessage(`{}`)})
		if err := h(context.Background(), job.Job{ID: 1, Payload: payload}); !job.IsSkipped(err) {
			t.Fatalf("deleted err = %v, want job.Skip", err)
		}

		disabledStore := &fakeDeliveryStore{target: DeliveryTarget{ID: 1, TenantID: 9, URL: "https://example.com/hook", Enabled: false, SecretCiphertext: ct}}
		h2 := NewHandler(HandlerOptions{Store: disabledStore, Cipher: secretCipher})
		if err := h2(context.Background(), job.Job{ID: 2, Payload: payload}); !job.IsSkipped(err) {
			t.Fatalf("disabled err = %v, want job.Skip", err)
		}
	})

	t.Run("signs envelope and verifies delivery headers across ping even when disabled", func(t *testing.T) {
		var gotSig, gotEvent, gotDelivery string
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotSig = r.Header.Get(HeaderSignature)
			gotEvent = r.Header.Get(HeaderEvent)
			gotDelivery = r.Header.Get(HeaderDelivery)
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("accepted"))
		}))
		defer srv.Close()

		store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: false, SecretCiphertext: ct}}
		h := NewHandler(HandlerOptions{
			Store:      store,
			HTTPClient: safehttp.NewClient(safehttp.ClientOptions{Timeout: time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
			Cipher:     secretCipher,
			Registry:   prometheus.NewRegistry(),
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_ping", Event: EventPing, OccurredAt: time.Now().UTC(), Data: json.RawMessage(`{"ping":true}`)})
		if err := h(context.Background(), job.Job{ID: 88, Attempts: 1, MaxAttempts: 1, Payload: payload}); err != nil {
			t.Fatalf("ping handler err = %v", err)
		}
		if gotEvent != string(EventPing) || gotDelivery != "dlv_88" {
			t.Fatalf("headers = (%q, %q)", gotEvent, gotDelivery)
		}
		if err := VerifySignature(secretPlain, gotSig, gotBody, time.Now().UTC(), DefaultReplayTolerance); err != nil {
			t.Fatalf("VerifySignature failed: %v", err)
		}
		if len(store.recorded) != 1 || !store.recorded[0].IsPing || store.recorded[0].Status != StatusSuccess {
			t.Fatalf("recorded = %+v", store.recorded)
		}
	})

	t.Run("classifies 302 permanent, 404 permanent, 500 retry, and final attempt terminal failure", func(t *testing.T) {
		var nextStatus int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if nextStatus == http.StatusFound {
				w.Header().Set("Location", "https://other.example.com")
			}
			w.WriteHeader(nextStatus)
			_, _ = w.Write([]byte("resp"))
		}))
		defer srv.Close()

		store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
		h := NewHandler(HandlerOptions{
			Store:          store,
			HTTPClient:     safehttp.NewClient(safehttp.ClientOptions{Timeout: time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
			Cipher:         secretCipher,
			RetryBaseDelay: 10 * time.Second,
			RetryMaxDelay:  10 * time.Minute,
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_2", Event: EventLinkCreated, OccurredAt: time.Now().UTC(), Data: json.RawMessage(`{"code":"abc"}`)})

		nextStatus = http.StatusFound
		err302 := h(context.Background(), job.Job{ID: 10, Attempts: 1, MaxAttempts: 6, Payload: payload})
		if !job.IsPermanent(err302) {
			t.Fatalf("302 err = %v, want Permanent", err302)
		}

		nextStatus = http.StatusNotFound
		err404 := h(context.Background(), job.Job{ID: 11, Attempts: 1, MaxAttempts: 6, Payload: payload})
		if !job.IsPermanent(err404) {
			t.Fatalf("404 err = %v, want Permanent", err404)
		}

		nextStatus = http.StatusInternalServerError
		err500Retry := h(context.Background(), job.Job{ID: 12, Attempts: 1, MaxAttempts: 6, Payload: payload})
		if delay, ok := job.RetryAfterDelay(err500Retry); !ok || delay < 8*time.Second || delay > 10*time.Second {
			t.Fatalf("500 attempt 1 = (%v, delay=%v, ok=%v), want RetryAfter in [8s,10s]", err500Retry, delay, ok)
		}
		if got := store.recorded[len(store.recorded)-1]; got.Status != StatusRetry || got.TerminalFailure {
			t.Fatalf("500 attempt 1 record = %+v, want retry non-terminal", got)
		}

		err500Final := h(context.Background(), job.Job{ID: 13, Attempts: 6, MaxAttempts: 6, Payload: payload})
		if err500Final == nil || job.IsPermanent(err500Final) {
			t.Fatalf("500 final attempt = %v, want non-permanent error for Runner exhaustion", err500Final)
		}
		if got := store.recorded[len(store.recorded)-1]; got.Status != StatusFailed || !got.TerminalFailure {
			t.Fatalf("500 final record = %+v, want failed terminal", got)
		}
	})

	t.Run("pre-canceled ctx skips downstream store, limiter, HTTP call and delivery record", func(t *testing.T) {
		httpCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpCalls++
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
		h := NewHandler(HandlerOptions{
			Store:      store,
			HTTPClient: safehttp.NewClient(safehttp.ClientOptions{Timeout: time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
			Limiter:    safehttp.NewHostLimiter(1),
			Cipher:     secretCipher,
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_cancel_1", Event: EventLinkCreated, OccurredAt: time.Now().UTC(), Data: json.RawMessage(`{"code":"abc"}`)})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := h(ctx, job.Job{ID: 14, Attempts: 6, MaxAttempts: 6, Payload: payload})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if httpCalls != 0 {
			t.Fatalf("httpCalls = %d, want 0", httpCalls)
		}
		if len(store.recorded) != 0 {
			t.Fatalf("recorded = %d, want 0", len(store.recorded))
		}
	})

	t.Run("in-flight ctx cancellation returns context.Canceled without recording terminal failure", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		// LIFO：先 close(release) 放行仍在等待的 handler，再 srv.Close() 避免测试收尾阻塞。
		defer srv.Close()
		defer close(release)

		store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
		h := NewHandler(HandlerOptions{
			Store:      store,
			HTTPClient: safehttp.NewClient(safehttp.ClientOptions{Timeout: 5 * time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
			Cipher:     secretCipher,
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_cancel_2", Event: EventLinkCreated, OccurredAt: time.Now().UTC(), Data: json.RawMessage(`{"code":"abc"}`)})

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()

		err := h(ctx, job.Job{ID: 15, Attempts: 6, MaxAttempts: 6, Payload: payload})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(store.recorded) != 0 {
			t.Fatalf("recorded = %+v, want 0 records on shutdown cancel", store.recorded)
		}
	})

	t.Run("preserves Permanent and RetryAfter semantics when RecordWebhookDelivery fails", func(t *testing.T) {
		var nextStatus int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(nextStatus)
		}))
		defer srv.Close()

		store := &fakeDeliveryStore{
			target:    DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct},
			recordErr: errors.New("db hiccup"),
		}
		h := NewHandler(HandlerOptions{
			Store:          store,
			HTTPClient:     safehttp.NewClient(safehttp.ClientOptions{Timeout: time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
			Cipher:         secretCipher,
			RetryBaseDelay: 10 * time.Second,
			RetryMaxDelay:  10 * time.Minute,
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_rec_err", Event: EventLinkCreated, OccurredAt: time.Now().UTC(), Data: json.RawMessage(`{"code":"abc"}`)})

		nextStatus = http.StatusNotFound
		if err := h(context.Background(), job.Job{ID: 16, Attempts: 1, MaxAttempts: 6, Payload: payload}); !job.IsPermanent(err) {
			t.Fatalf("404 with recordErr = %v, want Permanent", err)
		}

		nextStatus = http.StatusInternalServerError
		err500 := h(context.Background(), job.Job{ID: 17, Attempts: 1, MaxAttempts: 6, Payload: payload})
		if delay, ok := job.RetryAfterDelay(err500); !ok || delay < 8*time.Second || delay > 10*time.Second {
			t.Fatalf("500 with recordErr = (%v, delay=%v, ok=%v), want RetryAfter in [8s,10s]", err500, delay, ok)
		}
	})
}

func TestWebhookTracingDoesNotLeakTraceparentHeader(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = tp.Shutdown(t.Context())
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	})

	key, _ := ParseMasterKeyHex(strings.Repeat("cd", 32))
	secretCipher, _ := NewSecretCipher(key)
	secretPlain, _, _ := GenerateSecret()
	ct, _ := secretCipher.Encrypt(9, secretPlain)

	var gotTraceparent string
	var statusToReturn int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparent = r.Header.Get("traceparent")
		w.WriteHeader(statusToReturn)
	}))
	defer srv.Close()

	store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
	h := NewHandler(HandlerOptions{
		Store:      store,
		HTTPClient: safehttp.NewClient(safehttp.ClientOptions{Timeout: time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
		Cipher:     secretCipher,
	})
	payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_trace", Event: EventLinkCreated, OccurredAt: time.Now().UTC(), Data: json.RawMessage(`{"code":"abc"}`)})

	ctx, root := otel.Tracer("test").Start(context.Background(), "job.process webhook.deliver")
	statusToReturn = http.StatusOK
	if err := h(ctx, job.Job{ID: 21, Attempts: 1, MaxAttempts: 6, Payload: payload}); err != nil {
		t.Fatalf("200 handler err = %v", err)
	}
	if gotTraceparent != "" {
		t.Errorf("outbound webhook request leaked traceparent header %q", gotTraceparent)
	}

	statusToReturn = http.StatusInternalServerError
	_ = h(ctx, job.Job{ID: 22, Attempts: 1, MaxAttempts: 6, Payload: payload})
	root.End()

	spans := exp.GetSpans()
	var sawOK, sawErr bool
	for _, sp := range spans {
		if sp.Name != "webhook.http_deliver" {
			continue
		}
		if sp.SpanKind != trace.SpanKindClient {
			t.Errorf("span kind = %v, want client", sp.SpanKind)
		}
		switch sp.Status.Code {
		case codes.Unset:
			sawOK = true
		case codes.Error:
			sawErr = true
		}
	}
	if !sawOK || !sawErr {
		t.Errorf("expected both Unset and Error webhook.http_deliver spans: ok=%v err=%v", sawOK, sawErr)
	}
}

type recordingWebhookEventPub struct {
	events []events.Event
	ctxErr []error
	err    error
}

func (p *recordingWebhookEventPub) Publish(ctx context.Context, ev events.Event) error {
	p.events = append(p.events, ev)
	p.ctxErr = append(p.ctxErr, ctx.Err())
	return p.err
}

func TestWebhookHandlerPublishesEventsByOutcome(t *testing.T) {
	key, _ := ParseMasterKeyHex(strings.Repeat("ef", 32))
	secretCipher, _ := NewSecretCipher(key)
	secretPlain, _, _ := GenerateSecret()
	ct, _ := secretCipher.Encrypt(9, secretPlain)

	var nextStatus int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(nextStatus)
		_, _ = w.Write([]byte("secret-body-must-not-leak"))
	}))
	defer srv.Close()

	baseOpts := safehttp.ClientOptions{
		Timeout:          time.Second,
		DisableRedirects: true,
		AllowedHostPorts: []string{srv.Listener.Addr().String()},
	}
	payload, _ := json.Marshal(DeliverPayload{
		WebhookID:  5,
		EventID:    "evt_wh_pub",
		Event:      EventLinkCreated,
		OccurredAt: time.Now().UTC(),
		Data:       json.RawMessage(`{"code":"abc"}`),
	})

	t.Run("2xx publishes succeeded and omits sensitive payload fields", func(t *testing.T) {
		pub := &recordingWebhookEventPub{}
		store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
		h := NewHandler(HandlerOptions{
			Store:      store,
			HTTPClient: safehttp.NewClient(baseOpts),
			Cipher:     secretCipher,
			Events:     pub,
		})
		nextStatus = http.StatusOK
		if err := h(context.Background(), job.Job{ID: 101, Attempts: 1, MaxAttempts: 6, Payload: payload}); err != nil {
			t.Fatalf("err = %v", err)
		}
		if len(pub.events) != 1 {
			t.Fatalf("events = %d, want 1", len(pub.events))
		}
		ev := pub.events[0]
		if ev.Type != events.EventWebhookDeliverySucceeded || ev.TenantID != 9 || ev.ResourceID != "5" {
			t.Fatalf("unexpected event: %+v", ev)
		}
		if ev.Data["delivery_id"] != "dlv_101" || ev.Data["http_status"] != http.StatusOK {
			t.Fatalf("unexpected data: %+v", ev.Data)
		}
		if _, hasSnippet := ev.Data["response_snippet"]; hasSnippet {
			t.Fatalf("event data must not include response_snippet: %v", ev.Data)
		}
	})

	t.Run("retry does not publish; terminal failure and auto disable publish respective types", func(t *testing.T) {
		pub := &recordingWebhookEventPub{}
		store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
		h := NewHandler(HandlerOptions{
			Store:                  store,
			HTTPClient:             safehttp.NewClient(baseOpts),
			Cipher:                 secretCipher,
			Events:                 pub,
			MaxConsecutiveFailures: 3,
		})

		// 中间重试不得推送事件，避免重试风暴。
		nextStatus = http.StatusInternalServerError
		if err := h(context.Background(), job.Job{ID: 102, Attempts: 1, MaxAttempts: 6, Payload: payload}); err == nil {
			t.Fatal("expected retry error on 500")
		}
		if len(pub.events) != 0 {
			t.Fatalf("retry published %d events, want 0", len(pub.events))
		}

		// 终态失败且未熔断 -> delivery.failed。
		if err := h(context.Background(), job.Job{ID: 103, Attempts: 6, MaxAttempts: 6, Payload: payload}); err == nil {
			t.Fatal("expected terminal error")
		}
		if len(pub.events) != 1 || pub.events[0].Type != events.EventWebhookDeliveryFailed {
			t.Fatalf("terminal failure events = %+v, want webhook.delivery.failed", pub.events)
		}

		// 终态失败且触发自动熔断 -> auto_disabled（附带 threshold）。
		pub.events = nil
		store.autoDisabled = true
		if err := h(context.Background(), job.Job{ID: 104, Attempts: 6, MaxAttempts: 6, Payload: payload}); err == nil {
			t.Fatal("expected terminal error")
		}
		if len(pub.events) != 1 || pub.events[0].Type != events.EventWebhookAutoDisabled || pub.events[0].Data["threshold"] != 3 {
			t.Fatalf("auto-disable events = %+v, want webhook.auto_disabled threshold=3", pub.events)
		}
	})

	t.Run("record error suppresses event publish and publish failure does not alter job outcome", func(t *testing.T) {
		pub := &recordingWebhookEventPub{}
		errStore := &fakeDeliveryStore{
			target:    DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct},
			recordErr: errors.New("pg error"),
		}
		hRecErr := NewHandler(HandlerOptions{
			Store:      errStore,
			HTTPClient: safehttp.NewClient(baseOpts),
			Cipher:     secretCipher,
			Events:     pub,
		})
		nextStatus = http.StatusOK
		if err := hRecErr(context.Background(), job.Job{ID: 105, Attempts: 1, MaxAttempts: 6, Payload: payload}); err != nil {
			t.Fatalf("err = %v", err)
		}
		if len(pub.events) != 0 {
			t.Fatalf("published %d events when RecordWebhookDelivery failed, want 0", len(pub.events))
		}

		// Redis Publish 失败不影响 2xx 投递成功返回。
		okStore := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
		hPubErr := NewHandler(HandlerOptions{
			Store:      okStore,
			HTTPClient: safehttp.NewClient(baseOpts),
			Cipher:     secretCipher,
			Events:     &recordingWebhookEventPub{err: errors.New("redis down")},
		})
		if err := hPubErr(context.Background(), job.Job{ID: 106, Attempts: 1, MaxAttempts: 6, Payload: payload}); err != nil {
			t.Fatalf("handler err when publish fails = %v, want nil", err)
		}
	})
}

func TestClassifyOutcomeSanitizesInternalNetworkErrors(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		permanent bool
		wantSub   string
		forbidSub string
	}{
		{
			name:      "blocked resolved private ip",
			err:       &url.Error{Op: "Post", URL: "https://internal.svc/hook", Err: fmt.Errorf("%w: internal.svc resolved to 10.0.0.5", safehttp.ErrBlockedAddress)},
			permanent: true,
			wantSub:   "blocked by egress policy",
			forbidSub: "10.0.0.5",
		},
		{
			name:      "internal dns server leaked",
			err:       &url.Error{Op: "Post", URL: "https://missing.internal/hook", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "missing.internal", Server: "10.96.0.10:53"}}},
			permanent: false,
			wantSub:   "resolve target host",
			forbidSub: "10.96.0.10",
		},
		{
			name:      "blocked port",
			err:       fmt.Errorf("%w: port 6379 is not allowed", safehttp.ErrBlockedPort),
			permanent: true,
			wantSub:   "target port is not allowed",
			forbidSub: "6379",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := classifyOutcome(nil, tt.err)
			if out.permanent != tt.permanent {
				t.Errorf("permanent = %v, want %v", out.permanent, tt.permanent)
			}
			if !strings.Contains(out.errMsg, tt.wantSub) {
				t.Errorf("errMsg = %q, want substring %q", out.errMsg, tt.wantSub)
			}
			if strings.Contains(out.errMsg, tt.forbidSub) {
				t.Errorf("errMsg = %q leaked forbidden internal detail %q", out.errMsg, tt.forbidSub)
			}
			if out.err == nil {
				t.Error("expected internal out.err to remain preserved for server tracing")
			}
		})
	}
}

func TestHandlerDecryptParseRetryAfterAndShutdownPublish(t *testing.T) {
	key, _ := ParseMasterKeyHex(strings.Repeat("11", 32))
	secretCipher, _ := NewSecretCipher(key)
	otherKey, _ := ParseMasterKeyHex(strings.Repeat("22", 32))
	otherCipher, _ := NewSecretCipher(otherKey)
	secretPlain, _, _ := GenerateSecret()
	ct, _ := secretCipher.Encrypt(9, secretPlain)

	t.Run("records sanitized failed delivery and publishes SSE on decrypt failure without HTTP call", func(t *testing.T) {
		httpCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httpCalls++
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		pub := &recordingWebhookEventPub{}
		store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
		h := NewHandler(HandlerOptions{
			Store:      store,
			HTTPClient: safehttp.NewClient(safehttp.ClientOptions{Timeout: time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
			Cipher:     otherCipher,
			Events:     pub,
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_dec_fail", Event: EventLinkRestored, OccurredAt: time.Now().UTC(), Data: json.RawMessage(`{"code":"abc"}`)})

		err := h(context.Background(), job.Job{ID: 301, Attempts: 1, MaxAttempts: 6, Payload: payload})
		if !job.IsPermanent(err) {
			t.Fatalf("decrypt fail err = %v, want job.Permanent", err)
		}
		if httpCalls != 0 {
			t.Fatalf("httpCalls = %d, want 0", httpCalls)
		}
		if len(store.recorded) != 1 {
			t.Fatalf("recorded = %d, want 1", len(store.recorded))
		}
		rec := store.recorded[0]
		if rec.Status != StatusFailed || !rec.TerminalFailure || rec.IsPing || rec.ErrorMessage != "failed to decrypt webhook signing secret" {
			t.Fatalf("recorded = %+v", rec)
		}
		if len(pub.events) != 1 || pub.events[0].Type != events.EventWebhookDeliveryFailed {
			t.Fatalf("published events = %+v, want webhook.delivery.failed", pub.events)
		}
	})

	t.Run("records sanitized failed delivery and publishes SSE on invalid URL without HTTP call", func(t *testing.T) {
		httpCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httpCalls++
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		pub := &recordingWebhookEventPub{}
		store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: "https://", Enabled: true, SecretCiphertext: ct}}
		h := NewHandler(HandlerOptions{
			Store:      store,
			HTTPClient: safehttp.NewClient(safehttp.ClientOptions{Timeout: time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
			Cipher:     secretCipher,
			Events:     pub,
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_url_fail", Event: EventPing, OccurredAt: time.Now().UTC(), Data: json.RawMessage(`{"ping":true}`)})

		err := h(context.Background(), job.Job{ID: 302, Attempts: 1, MaxAttempts: 1, Payload: payload})
		if !job.IsPermanent(err) {
			t.Fatalf("url parse fail err = %v, want job.Permanent", err)
		}
		if httpCalls != 0 {
			t.Fatalf("httpCalls = %d, want 0", httpCalls)
		}
		if len(store.recorded) != 1 || store.recorded[0].Status != StatusFailed || !store.recorded[0].TerminalFailure || !store.recorded[0].IsPing || store.recorded[0].ErrorMessage != "target URL is invalid" {
			t.Fatalf("recorded = %+v", store.recorded)
		}
		if len(pub.events) != 1 || pub.events[0].Type != events.EventWebhookDeliveryFailed {
			t.Fatalf("published events = %+v, want webhook.delivery.failed", pub.events)
		}
	})

	t.Run("429 honors Retry-After delta-seconds and HTTP-date clamped to [retryBase, retryMax]", func(t *testing.T) {
		fixedNow := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		var retryAfterHeader string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if retryAfterHeader != "" {
				w.Header().Set("Retry-After", retryAfterHeader)
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		store := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
		h := NewHandler(HandlerOptions{
			Store:          store,
			HTTPClient:     safehttp.NewClient(safehttp.ClientOptions{Timeout: time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
			Cipher:         secretCipher,
			RetryBaseDelay: 10 * time.Second,
			RetryMaxDelay:  2 * time.Minute,
			Now:            func() time.Time { return fixedNow },
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_429", Event: EventLinkCreated, OccurredAt: fixedNow, Data: json.RawMessage(`{}`)})

		cases := []struct {
			name    string
			header  string
			minWant time.Duration
			maxWant time.Duration
		}{
			{name: "in-range delta seconds", header: "45", minWant: 45 * time.Second, maxWant: 45 * time.Second},
			{name: "below retryBase clamped up", header: "2", minWant: 10 * time.Second, maxWant: 10 * time.Second},
			{name: "above retryMax clamped down", header: "999999", minWant: 2 * time.Minute, maxWant: 2 * time.Minute},
			{name: "HTTP-date inside range", header: fixedNow.Add(75 * time.Second).Format(http.TimeFormat), minWant: 75 * time.Second, maxWant: 75 * time.Second},
			{name: "past HTTP-date clamped up", header: fixedNow.Add(-30 * time.Second).Format(http.TimeFormat), minWant: 10 * time.Second, maxWant: 10 * time.Second},
			{name: "missing header falls back to Backoff", header: "", minWant: 8 * time.Second, maxWant: 10 * time.Second},
			{name: "invalid header falls back to Backoff", header: "not-a-delay", minWant: 8 * time.Second, maxWant: 10 * time.Second},
		}
		for i, tc := range cases {
			retryAfterHeader = tc.header
			err := h(context.Background(), job.Job{ID: int64(310 + i), Attempts: 1, MaxAttempts: 6, Payload: payload})
			delay, ok := job.RetryAfterDelay(err)
			if !ok || delay < tc.minWant || delay > tc.maxWant {
				t.Errorf("%s: RetryAfterDelay = (%v, %v), want [%v, %v] (err=%v)", tc.name, delay, ok, tc.minWant, tc.maxWant, err)
			}
		}
	})

	t.Run("publishWebhookEvent receives non-canceled ctx when request ctx is canceled after HTTP response", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		pub := &recordingWebhookEventPub{}
		baseStore := &fakeDeliveryStore{target: DeliveryTarget{ID: 5, TenantID: 9, URL: srv.URL, Enabled: true, SecretCiphertext: ct}}
		store := &cancelingDeliveryStore{
			fakeDeliveryStore: baseStore,
			onRecord:          cancel,
		}
		h := NewHandler(HandlerOptions{
			Store:      store,
			HTTPClient: safehttp.NewClient(safehttp.ClientOptions{Timeout: time.Second, DisableRedirects: true, AllowedHostPorts: []string{srv.Listener.Addr().String()}}),
			Cipher:     secretCipher,
			Events:     pub,
		})
		payload, _ := json.Marshal(DeliverPayload{WebhookID: 5, EventID: "evt_shutdown_pub", Event: EventLinkCreated, OccurredAt: time.Now().UTC(), Data: json.RawMessage(`{}`)})

		if err := h(ctx, job.Job{ID: 320, Attempts: 1, MaxAttempts: 6, Payload: payload}); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if len(pub.events) != 1 || len(pub.ctxErr) != 1 || pub.ctxErr[0] != nil {
			t.Fatalf("pub = (events=%d, ctxErr=%v), want 1 event with nil ctx.Err()", len(pub.events), pub.ctxErr)
		}
	})
}

type cancelingDeliveryStore struct {
	*fakeDeliveryStore
	onRecord func()
}

func (s *cancelingDeliveryStore) RecordWebhookDelivery(ctx context.Context, p RecordDeliveryParams) (bool, error) {
	if s.onRecord != nil {
		s.onRecord()
	}
	return s.fakeDeliveryStore.RecordWebhookDelivery(ctx, p)
}

func TestClassifyOutcomeNonStandardHTTPStatusAndVerifySignatureOverflow(t *testing.T) {
	for _, code := range []int{0, 99, 600, 999} {
		resp := &http.Response{
			StatusCode: code,
			Body:       io.NopCloser(strings.NewReader("weird")),
			Header:     http.Header{},
		}
		out := classifyOutcome(resp, nil)
		if out.succeeded || out.permanent || out.httpStatus != nil {
			t.Fatalf("classifyOutcome(%d) = %+v, want retryable failure with nil httpStatus", code, out)
		}
		if !strings.Contains(out.errMsg, "non-standard HTTP status") {
			t.Fatalf("classifyOutcome(%d) errMsg = %q, want non-standard HTTP status", code, out.errMsg)
		}
	}

	// 极端 int64 时间戳（含可触发 time.Duration MinInt64 溢出的大未来值）必须返回 ErrSignatureExpired，绝不绕过。
	const secret = "whsec_test_overflow"
	payload := []byte(`{"event":"link.created"}`)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for _, extremeTS := range []string{"9223372036854775807", "99999999999999", "-9223372036854775808"} {
		sig := hex.EncodeToString(computeHMAC(secret, extremeTS, payload))
		hdr := "t=" + extremeTS + ",v1=" + sig
		if err := VerifySignature(secret, hdr, payload, now, 5*time.Minute); !errors.Is(err, ErrSignatureExpired) {
			t.Fatalf("VerifySignature(t=%s) = %v, want ErrSignatureExpired", extremeTS, err)
		}
	}
}
