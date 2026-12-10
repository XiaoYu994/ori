package sse

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/console"
	"ori/internal/identity"
	"ori/internal/platform/events"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
	"ori/internal/tenant"
)

const sseTestAPIKey = "orik_00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

type sseAllowKey struct{}

func (sseAllowKey) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	if token == sseTestAPIKey {
		return identity.Principal{
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   1,
			Scopes:    identity.AllAPIKeyScopes(),
		}, nil
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}

func sseAuthorize(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+sseTestAPIKey)
}

func sseTestRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector())
	return reg
}

type sseStubSessionAuth struct {
	fn func(ctx context.Context, token string, orgID int64) (identity.Principal, error)
}

func (s *sseStubSessionAuth) AuthenticateSessionForOrg(ctx context.Context, token string, orgID int64) (identity.Principal, error) {
	if s.fn != nil {
		return s.fn(ctx, token, orgID)
	}
	return identity.Principal{}, identity.ErrUnauthenticated
}

type sseCapabilitiesResponse struct {
	Features struct {
		Events bool `json:"events"`
	} `json:"features"`
}

type sseFrame struct {
	ID      string
	Event   string
	Data    string
	Comment string
	Retry   string
}

func readNextSSEFrame(r *bufio.Reader) (sseFrame, error) {
	var frame sseFrame
	var dataLines []string

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return sseFrame{}, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if frame.Comment != "" || frame.Event != "" || len(dataLines) > 0 || frame.ID != "" || frame.Retry != "" {
				frame.Data = strings.Join(dataLines, "\n")
				return frame, nil
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, ":"):
			frame.Comment = strings.TrimSpace(strings.TrimPrefix(line, ":"))
		case strings.HasPrefix(line, "id:"):
			frame.ID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "event:"):
			frame.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		case strings.HasPrefix(line, "retry:"):
			frame.Retry = strings.TrimSpace(strings.TrimPrefix(line, "retry:"))
		}
	}
}

func readNextSSEFrameWithTimeout(t *testing.T, r *bufio.Reader, timeout time.Duration) sseFrame {
	t.Helper()
	type result struct {
		frame sseFrame
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := readNextSSEFrame(r)
		ch <- result{frame: f, err: err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("read SSE frame: %v", res.err)
		}
		return res.frame
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for SSE frame after %s", timeout)
		return sseFrame{}
	}
}

type sseTestKeyAuthenticator map[string]identity.Principal

func (m sseTestKeyAuthenticator) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	p, ok := m[token]
	if !ok {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return p, nil
}

type failingSubscriber struct {
	err error
}

func (f failingSubscriber) Subscribe(context.Context, int64) (events.Subscription, error) {
	return nil, f.err
}

type blockingSubscriber struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingSubscriber) Subscribe(ctx context.Context, _ int64) (events.Subscription, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func newSSETestServer(t *testing.T, sub events.Subscriber, evOpts Options, sessions console.SessionStore, keys console.APIKeyAuthenticator, reqTimeout time.Duration) (*console.Server, *prometheus.Registry) {
	t.Helper()
	reg := sseTestRegistry()
	evOpts.Registry = reg
	var modules []console.Module
	if m := NewConsoleModule(sub, evOpts); m != nil {
		modules = append(modules, m)
	}
	srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), reqTimeout, reg, console.Options{
		Keys:       keys,
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   sessions,
		Modules:    modules,
	})
	return srv, reg
}

func TestEventsCapabilitiesAndDisabled404(t *testing.T) {
	disabledSrv, _ := newSSETestServer(t, nil, Options{}, nil, sseAllowKey{}, 2*time.Second)
	disabledH := disabledSrv.Routes()

	capRec := httptest.NewRecorder()
	disabledH.ServeHTTP(capRec, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if capRec.Code != http.StatusOK {
		t.Fatalf("GET /capabilities = %d, want 200", capRec.Code)
	}
	var caps sseCapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if caps.Features.Events {
		t.Fatalf("expected features.events=false when events module is not mounted: %+v", caps.Features)
	}

	evReq := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	sseAuthorize(evReq)
	evRec := httptest.NewRecorder()
	disabledH.ServeHTTP(evRec, evReq)
	if evRec.Code != http.StatusNotFound {
		t.Fatalf("GET /events without module = %d, want 404", evRec.Code)
	}

	broker := events.NewMemoryBroker()
	defer func() { _ = broker.Close() }()
	enabledSrv, _ := newSSETestServer(t, broker, Options{}, nil, sseAllowKey{}, 2*time.Second)
	capRec2 := httptest.NewRecorder()
	enabledSrv.Routes().ServeHTTP(capRec2, httptest.NewRequest(http.MethodGet, "/api/v1/capabilities", nil))
	if err := json.Unmarshal(capRec2.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode enabled capabilities: %v", err)
	}
	if !caps.Features.Events {
		t.Fatalf("expected features.events=true when events module is mounted: %+v", caps.Features)
	}
}

func TestEventsStreamAuthTenantIsolationRBACAndLastEventID(t *testing.T) {
	broker := events.NewMemoryBroker()
	defer func() { _ = broker.Close() }()

	readKey := "orik_" + strings.Repeat("11", 32)
	writeOnlyKey := "orik_" + strings.Repeat("22", 32)
	keys := sseTestKeyAuthenticator{
		readKey: {
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   101,
			Scopes:    []identity.Perm{identity.PermLinksRead},
		},
		writeOnlyKey: {
			Tenant:    tenant.Tenant{ID: 1},
			ActorKind: identity.ActorAPIKey,
			ActorID:   102,
			Scopes:    []identity.Perm{identity.PermLinksWrite},
		},
	}

	adminToken := "oris_" + strings.Repeat("aa", 32)
	memberToken := "oris_" + strings.Repeat("bb", 32)
	otherOrgToken := "oris_" + strings.Repeat("cc", 32)
	sessions := &stubSessionStoreWithRoles{
		principals: map[string]identity.Principal{
			adminToken + ":1": {
				Tenant:    tenant.Tenant{ID: 1},
				ActorKind: identity.ActorUser,
				ActorID:   10,
				Role:      identity.RoleAdmin,
			},
			memberToken + ":1": {
				Tenant:    tenant.Tenant{ID: 1},
				ActorKind: identity.ActorUser,
				ActorID:   11,
				Role:      identity.RoleMember,
			},
			otherOrgToken + ":2": {
				Tenant:    tenant.Tenant{ID: 2},
				ActorKind: identity.ActorUser,
				ActorID:   12,
				Role:      identity.RoleOwner,
			},
		},
	}

	srv, _ := newSSETestServer(t, broker, Options{
		HeartbeatInterval: 10 * time.Second,
	}, sessions, keys, 2*time.Second)

	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	// 1. 仅 links:write 作用域的 API Key 被拒绝 403。
	denyReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/events", nil)
	denyReq.Header.Set("Authorization", "Bearer "+writeOnlyKey)
	denyResp, err := ts.Client().Do(denyReq)
	if err != nil {
		t.Fatalf("deny request: %v", err)
	}
	_ = denyResp.Body.Close()
	if denyResp.StatusCode != http.StatusForbidden {
		t.Fatalf("write-only API key status = %d, want 403", denyResp.StatusCode)
	}

	// 2. 分别用 admin（带 Last-Event-ID）、member、links:read API Key、租户 2 owner 建立流连接。
	openStream := func(setup func(*http.Request)) (*http.Response, *bufio.Reader) {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/events", nil)
		setup(req)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("open SSE stream: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			t.Fatalf("SSE status = %d, body=%s", resp.StatusCode, body)
		}
		if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
			t.Fatalf("X-Accel-Buffering = %q, want no", got)
		}
		if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
			t.Fatalf("Content-Type = %q, want text/event-stream", got)
		}
		return resp, bufio.NewReader(resp.Body)
	}

	adminResp, adminR := openStream(func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: adminToken})
		r.Header.Set("X-Org-ID", "1")
		r.Header.Set("Last-Event-ID", "1700-abc")
	})
	defer func() { _ = adminResp.Body.Close() }()

	memberResp, memberR := openStream(func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: memberToken})
		r.Header.Set("X-Org-ID", "1")
	})
	defer func() { _ = memberResp.Body.Close() }()

	keyResp, keyR := openStream(func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+readKey)
	})
	defer func() { _ = keyResp.Body.Close() }()

	otherResp, otherR := openStream(func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: otherOrgToken})
		r.Header.Set("X-Org-ID", "2")
	})
	defer func() { _ = otherResp.Body.Close() }()

	// 验证首帧 handshake 与带 Last-Event-ID 时触发的 resync。
	if f := readNextSSEFrameWithTimeout(t, adminR, time.Second); f.Comment != "connected" || f.Retry != "3000" {
		t.Fatalf("admin handshake frame = %+v", f)
	}
	if f := readNextSSEFrameWithTimeout(t, adminR, time.Second); f.Event != "resync" {
		t.Fatalf("admin second frame = %+v, want resync", f)
	}
	if f := readNextSSEFrameWithTimeout(t, memberR, time.Second); f.Comment != "connected" {
		t.Fatalf("member handshake frame = %+v", f)
	}
	if f := readNextSSEFrameWithTimeout(t, keyR, time.Second); f.Comment != "connected" {
		t.Fatalf("api key handshake frame = %+v", f)
	}
	if f := readNextSSEFrameWithTimeout(t, otherR, time.Second); f.Comment != "connected" {
		t.Fatalf("other org handshake frame = %+v", f)
	}

	// 3. 发布 Webhook 事件：只有租户 1 的 admin 应收到；member、API Key、租户 2 均不得收到！
	if err := broker.Publish(context.Background(), events.Event{
		ID:           "evt-wh-1",
		Type:         events.EventWebhookAutoDisabled,
		TenantID:     1,
		ResourceType: events.ResourceWebhook,
		ResourceID:   "77",
		Summary:      "webhook auto-disabled",
		Data:         map[string]any{"webhook_id": 77},
	}); err != nil {
		t.Fatalf("Publish webhook event: %v", err)
	}

	f := readNextSSEFrameWithTimeout(t, adminR, time.Second)
	if f.Event != string(events.EventWebhookAutoDisabled) || f.ID != "evt-wh-1" {
		t.Fatalf("admin got %+v, want webhook.auto_disabled", f)
	}

	// 4. 再发布一条 link.risk_scan.banned：admin、member、links:read API Key 应收到（从而证明先前 webhook 事件已被跳过），租户 2 依然收不到。
	if err := broker.Publish(context.Background(), events.Event{
		ID:           "evt-risk-1",
		Type:         events.EventLinkRiskBanned,
		TenantID:     1,
		ResourceType: events.ResourceLink,
		ResourceID:   "bad01",
		Summary:      "link banned",
		Data:         map[string]any{"code": "bad01", "ban_reason": "phishing"},
	}); err != nil {
		t.Fatalf("Publish risk event: %v", err)
	}

	for name, r := range map[string]*bufio.Reader{"admin": adminR, "member": memberR, "apikey": keyR} {
		got := readNextSSEFrameWithTimeout(t, r, time.Second)
		if got.Event != string(events.EventLinkRiskBanned) || got.ID != "evt-risk-1" {
			t.Fatalf("%s next frame = %+v, want evt-risk-1 (member/apikey must never receive webhook events)", name, got)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(got.Data), &payload); err != nil {
			t.Fatalf("unmarshal %s SSE data: %v", name, err)
		}
		if _, hasTenant := payload["tenant_id"]; hasTenant {
			t.Fatalf("SSE payload must not serialize tenant_id: %v", payload)
		}
	}

	// 发布域名校验完成事件：admin、member、links:read API Key 应收到。
	if err := broker.Publish(context.Background(), events.Event{
		ID:           "evt-dom-1",
		Type:         events.EventDomainVerified,
		TenantID:     1,
		ResourceType: events.ResourceDomain,
		ResourceID:   "5",
		Summary:      "domain verified: go.acme.com",
		Data:         map[string]any{"host": "go.acme.com", "status": "verified"},
	}); err != nil {
		t.Fatalf("Publish domain event: %v", err)
	}
	for name, r := range map[string]*bufio.Reader{"admin": adminR, "member": memberR, "apikey": keyR} {
		got := readNextSSEFrameWithTimeout(t, r, time.Second)
		if got.Event != string(events.EventDomainVerified) || got.ID != "evt-dom-1" {
			t.Fatalf("%s domain frame = %+v, want evt-dom-1", name, got)
		}
	}

	// 租户 2 不应收到任何租户 1 的事件。
	otherCh := make(chan sseFrame, 1)
	go func() {
		if frame, err := readNextSSEFrame(otherR); err == nil {
			otherCh <- frame
		}
	}()
	select {
	case unexpected := <-otherCh:
		t.Fatalf("tenant 2 received tenant 1 event: %+v", unexpected)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestEventsConcurrencyLimitTimeoutAndBrokerError(t *testing.T) {
	broker := events.NewMemoryBroker()
	defer func() { _ = broker.Close() }()

	srv, reg := newSSETestServer(t, broker, Options{
		HeartbeatInterval:  5 * time.Second,
		MaxConnsPerSubject: 2,
	}, nil, sseAllowKey{}, 2*time.Second)

	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	dial := func() *http.Response {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/events", nil)
		sseAuthorize(req)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /events: %v", err)
		}
		return resp
	}

	r1 := dial()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("conn 1 status = %d, want 200", r1.StatusCode)
	}
	r2 := dial()
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("conn 2 status = %d, want 200", r2.StatusCode)
	}

	// 第 3 条同主体并发流触发 429 + Retry-After。
	r3 := dial()
	_ = r3.Body.Close()
	if r3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("conn 3 status = %d, want 429", r3.StatusCode)
	}
	if r3.Header.Get("Retry-After") == "" {
		t.Fatal("429 response missing Retry-After")
	}
	// 验证 metrics 已立即记录 rejected_limit = 1。
	if got := collectSSECounter(t, reg, "ori_sse_connections_total", "result", "rejected_limit"); got != 1 {
		t.Fatalf("ori_sse_connections_total{result=rejected_limit} = %v, want 1", got)
	}

	// 关闭第 1 条后稍等片刻释放槽位，新连接应恢复 200。
	_ = r1.Body.Close()
	deadline := time.Now().Add(time.Second)
	for {
		r4 := dial()
		if r4.StatusCode == http.StatusOK {
			_ = r4.Body.Close()
			break
		}
		_ = r4.Body.Close()
		if time.Now().After(deadline) {
			t.Fatalf("slot not freed after closing first SSE stream; status=%d", r4.StatusCode)
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = r2.Body.Close()

	// 鉴权握手超时测试（证明虽豁免全局 5s timeout，但鉴权慢查仍受 requestTimeout 保护并返回 504）。
	slowAuth := &sseStubSessionAuth{
		fn: func(ctx context.Context, _ string, _ int64) (identity.Principal, error) {
			<-ctx.Done()
			return identity.Principal{}, ctx.Err()
		},
	}
	slowAuthSrv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), 25*time.Millisecond, sseTestRegistry(), console.Options{
		Authorizer: identity.NewMapAuthorizer(),
		Sessions:   &combinedSessionStore{sseStubSessionAuth: slowAuth},
		Modules:    []console.Module{NewConsoleModule(broker, Options{})},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	req.AddCookie(&http.Cookie{Name: console.SessionCookieName, Value: "oris_" + strings.Repeat("aa", 32)})
	req.Header.Set("X-Org-ID", "1")
	slowAuthSrv.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("slow auth status = %d, want 504", rec.Code)
	}

	// Broker 订阅失败返回 503 + Retry-After。
	downSrv, _ := newSSETestServer(t, failingSubscriber{err: errors.New("redis down")}, Options{}, nil, sseAllowKey{}, time.Second)
	downReq := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	sseAuthorize(downReq)
	downRec := httptest.NewRecorder()
	downSrv.Routes().ServeHTTP(downRec, downReq)
	if downRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("down broker status = %d, want 503", downRec.Code)
	}
	if downRec.Header().Get("Retry-After") == "" {
		t.Fatal("503 response missing Retry-After")
	}

	// 客户端在 Subscribe 完成前主动取消连接时，不记入已建流后的 closed_client 或 rejected_broker。
	blockSub := &blockingSubscriber{started: make(chan struct{})}
	blockSrv, blockReg := newSSETestServer(t, blockSub, Options{
		SubscribeTimeout: 5 * time.Second,
	}, nil, sseAllowKey{}, time.Second)
	preCtx, preCancel := context.WithCancel(context.Background())
	preReq := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil).WithContext(preCtx)
	sseAuthorize(preReq)
	preDone := make(chan struct{})
	go func() {
		defer close(preDone)
		blockSrv.Routes().ServeHTTP(httptest.NewRecorder(), preReq)
	}()
	<-blockSub.started
	preCancel()
	select {
	case <-preDone:
	case <-time.After(time.Second):
		t.Fatal("handler did not exit after pre-connect cancel")
	}
	if got := collectSSECounter(t, blockReg, "ori_sse_connections_total", "result", "closed_client"); got != 0 {
		t.Fatalf("pre-connect cancel recorded closed_client = %v, want 0", got)
	}
	if got := collectSSECounter(t, blockReg, "ori_sse_connections_total", "result", "rejected_broker"); got != 0 {
		t.Fatalf("pre-connect cancel recorded rejected_broker = %v, want 0", got)
	}
	if got := collectSSEGauge(t, blockReg, "ori_sse_active_connections"); got != 0 {
		t.Fatalf("pre-connect cancel left active_connections = %v, want 0", got)
	}
}

func TestCanReceiveEventFailClosed(t *testing.T) {
	authz := identity.NewMapAuthorizer()
	admin := identity.Principal{ActorKind: identity.ActorUser, ActorID: 1, Role: identity.RoleAdmin}
	member := identity.Principal{ActorKind: identity.ActorUser, ActorID: 2, Role: identity.RoleMember}
	viewer := identity.Principal{ActorKind: identity.ActorUser, ActorID: 3, Role: identity.RoleViewer}
	apiKey := identity.Principal{
		ActorKind: identity.ActorAPIKey,
		ActorID:   4,
		Scopes:    []identity.Perm{identity.PermLinksRead, identity.PermWebhooksRead},
	}

	for _, et := range events.AllEventTypes() {
		if !canReceiveEvent(authz, admin, et) {
			t.Errorf("admin should receive all known events, denied %q", et)
		}
	}

	for _, et := range []events.EventType{
		events.EventLinkRiskBanned,
		events.EventLinkRiskPassed,
		events.EventLinkBulkImportProgress,
		events.EventLinkBulkImportCompleted,
		events.EventLinkBulkImportFailed,
	} {
		for name, p := range map[string]identity.Principal{"member": member, "viewer": viewer, "apikey": apiKey} {
			if !canReceiveEvent(authz, p, et) {
				t.Errorf("%s should receive link/import event %q", name, et)
			}
		}
	}

	for _, et := range []events.EventType{
		events.EventWebhookDeliverySucceeded,
		events.EventWebhookDeliveryFailed,
		events.EventWebhookAutoDisabled,
	} {
		for name, p := range map[string]identity.Principal{"member": member, "viewer": viewer, "apikey": apiKey} {
			if canReceiveEvent(authz, p, et) {
				t.Errorf("%s must NOT receive webhook event %q", name, et)
			}
		}
	}

	// 未知事件类型必须 fail-closed 拒绝，即便是 owner 也不能默认放行。
	owner := identity.Principal{ActorKind: identity.ActorUser, ActorID: 5, Role: identity.RoleOwner}
	if canReceiveEvent(authz, owner, events.EventType("billing.invoice.paid")) {
		t.Fatal("unknown event type must fail closed even for owner")
	}
}

func TestEventsHeartbeatLifetimeSlowConsumerAndWriteTimeout(t *testing.T) {
	t.Run("heartbeat and max lifetime", func(t *testing.T) {
		broker := events.NewMemoryBroker()
		defer func() { _ = broker.Close() }()

		srv, reg := newSSETestServer(t, broker, Options{
			HeartbeatInterval: 20 * time.Millisecond,
			MaxLifetime:       85 * time.Millisecond,
		}, nil, sseAllowKey{}, time.Second)

		ts := httptest.NewServer(srv.Routes())
		defer ts.Close()

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/events", nil)
		sseAuthorize(req)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /events: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		r := bufio.NewReader(resp.Body)
		if f := readNextSSEFrameWithTimeout(t, r, time.Second); f.Comment != "connected" {
			t.Fatalf("first frame = %+v, want connected", f)
		}
		if f := readNextSSEFrameWithTimeout(t, r, time.Second); f.Comment != "ping" {
			t.Fatalf("heartbeat frame = %+v, want ping", f)
		}
		// 等待达到 MaxLifetime 后流自动结束 EOF。
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if _, err := readNextSSEFrame(r); err != nil {
				break
			}
		}
		if got := collectSSECounter(t, reg, "ori_sse_connections_total", "result", "closed_lifetime"); got != 1 {
			t.Fatalf("closed_lifetime = %v, want 1", got)
		}
	})

	t.Run("slow consumer eviction disconnects and records metric", func(t *testing.T) {
		sub := newTestControlledSub()
		reg := sseTestRegistry()
		mod := NewConsoleModule(sub, Options{
			HeartbeatInterval: 5 * time.Second,
			MaxLifetime:       5 * time.Second,
			WriteTimeout:      time.Second,
			Registry:          reg,
		})
		srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, reg, console.Options{
			Keys:       sseAllowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules:    []console.Module{mod},
		})

		w := newBlockingSSEWriter()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
		sseAuthorize(req)
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.Routes().ServeHTTP(w, req)
		}()

		<-w.wroteCh
		sub.evictSlowConsumer()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("handler did not exit on slow consumer eviction")
		}
		if got := collectSSECounter(t, reg, "ori_sse_connections_total", "result", "closed_slow_consumer"); got != 1 {
			t.Fatalf("closed_slow_consumer = %v, want 1", got)
		}
	})

	t.Run("write deadline timeout disconnects slow writer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			broker := events.NewMemoryBroker()
			defer func() { _ = broker.Close() }()

			reg := sseTestRegistry()
			mod := NewConsoleModule(broker, Options{
				HeartbeatInterval: 5 * time.Second,
				MaxLifetime:       5 * time.Second,
				WriteTimeout:      50 * time.Millisecond,
				Registry:          reg,
			})
			srv := console.New(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, reg, console.Options{
				Keys:       sseAllowKey{},
				Authorizer: identity.NewMapAuthorizer(),
				Modules:    []console.Module{mod},
			})

			w := newBlockingSSEWriter()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil).WithContext(ctx)
			sseAuthorize(req)

			done := make(chan struct{})
			go func() {
				defer close(done)
				srv.Routes().ServeHTTP(w, req)
			}()

			<-w.wroteCh
			w.blockNextWrite.Store(true)

			if err := broker.Publish(context.Background(), events.Event{
				Type:         events.EventLinkRiskPassed,
				TenantID:     1,
				ResourceType: events.ResourceLink,
				ResourceID:   "sloww",
				Summary:      "ok",
			}); err != nil {
				t.Fatalf("Publish: %v", err)
			}

			synctest.Wait()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("handler did not disconnect slow-write consumer")
			}
			if got := collectSSECounter(t, reg, "ori_sse_connections_total", "result", "closed_write_timeout"); got != 1 {
				t.Fatalf("closed_write_timeout = %v, want 1", got)
			}
		})
	})

	t.Run("subscribe failure emits single canonical ERROR log and 429 records retry_after", func(t *testing.T) {
		var buf bytes.Buffer
		logger, _ := logx.New(&buf, logx.Options{Format: logx.FormatJSON, Level: slog.LevelInfo, Service: "console"})
		reg := sseTestRegistry()
		mod := NewConsoleModule(failingEventSub{err: errors.New("redis pubsub down")}, Options{Registry: reg})
		srv := console.New(logger, time.Second, reg, console.Options{
			Keys:       sseAllowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules:    []console.Module{mod},
		})

		req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
		sseAuthorize(req)
		rec := httptest.NewRecorder()
		srv.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
		}
		lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
		if len(lines) != 1 {
			t.Fatalf("subscribe failure log lines = %d, want 1 (no double logging):\n%s", len(lines), buf.String())
		}
		var entry map[string]any
		if err := json.Unmarshal(lines[0], &entry); err != nil {
			t.Fatalf("decode log: %v", err)
		}
		if entry["level"] != "ERROR" || entry["msg"] != "request" ||
			entry["op"] != "subscribe tenant events" ||
			entry["err_code"] != console.CodeServiceOverloaded ||
			entry["err"] != "redis pubsub down" {
			t.Fatalf("unexpected subscribe failure canonical log: %+v", entry)
		}

		// 429 并发连接超限时宽访问日志须写入 retry_after。
		buf.Reset()
		sub := newTestControlledSub()
		regLimit := sseTestRegistry()
		modLimit := NewConsoleModule(sub, Options{MaxConnsPerSubject: 1, Registry: regLimit})
		srvLimit := console.New(logger, time.Second, regLimit, console.Options{
			Keys:       sseAllowKey{},
			Authorizer: identity.NewMapAuthorizer(),
			Modules:    []console.Module{modLimit},
		})
		w1 := newBlockingSSEWriter()
		ctx1, cancel1 := context.WithCancel(context.Background())
		req1 := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil).WithContext(ctx1)
		sseAuthorize(req1)
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			srvLimit.Routes().ServeHTTP(w1, req1)
		}()
		<-w1.wroteCh

		req2 := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
		sseAuthorize(req2)
		rec2 := httptest.NewRecorder()
		srvLimit.Routes().ServeHTTP(rec2, req2)
		cancel1()
		<-done1

		if rec2.Code != http.StatusTooManyRequests {
			t.Fatalf("second stream status = %d, want 429", rec2.Code)
		}
		var found429 bool
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var e map[string]any
			if err := json.Unmarshal(line, &e); err != nil {
				t.Fatalf("decode log: %v", err)
			}
			if status, _ := e["status"].(float64); int(status) == http.StatusTooManyRequests {
				found429 = true
				if ra, _ := e["retry_after"].(float64); int(ra) != sseRetryAfterSeconds {
					t.Fatalf("429 access log retry_after = %v, want %d (%+v)", e["retry_after"], sseRetryAfterSeconds, e)
				}
			}
		}
		if !found429 {
			t.Fatalf("missing 429 access log:\n%s", buf.String())
		}
	})
}

func TestEventsGracefulShutdownDoesNotHangServe(t *testing.T) {
	broker := events.NewMemoryBroker()
	defer func() { _ = broker.Close() }()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, reg := newSSETestServer(t, broker, Options{
		HeartbeatInterval: 20 * time.Millisecond,
		WriteTimeout:      500 * time.Millisecond,
	}, nil, sseAllowKey{}, 60*time.Millisecond)
	srv.SetReadiness()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- httpx.Serve(ctx, ln, srv.Routes(), logger, httpx.ServeConfig{
			RequestTimeout:  60 * time.Millisecond,
			DrainDelay:      40 * time.Millisecond,
			ShutdownTimeout: 2 * time.Second,
			OnShutdown:      srv.SetDraining,
		})
	}()

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	baseURL := "http://" + ln.Addr().String()

	openTCPStream := func() (*http.Response, *bufio.Reader) {
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/events", nil)
		sseAuthorize(req)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream status = %d, want 200", resp.StatusCode)
		}
		r := bufio.NewReader(resp.Body)
		if f := readNextSSEFrameWithTimeout(t, r, time.Second); f.Comment != "connected" {
			t.Fatalf("handshake = %+v", f)
		}
		return resp, r
	}

	resp1, r1 := openTCPStream()
	defer func() { _ = resp1.Body.Close() }()
	resp2, r2 := openTCPStream()
	defer func() { _ = resp2.Body.Close() }()

	// 等到超过 RequestTimeout（60ms）后仍应持续收到心跳并能收真实事件，证明已豁免短超时且 SetWriteDeadline 正确清理。
	time.Sleep(80 * time.Millisecond)
	if err := broker.Publish(context.Background(), events.Event{
		Type:         events.EventLinkRiskBanned,
		TenantID:     1,
		ResourceType: events.ResourceLink,
		ResourceID:   "live1",
		Summary:      "banned",
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	for _, r := range []*bufio.Reader{r1, r2} {
		deadline := time.Now().Add(time.Second)
		for {
			f := readNextSSEFrameWithTimeout(t, r, time.Second)
			if f.Event == string(events.EventLinkRiskBanned) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("did not receive real event after RequestTimeout elapsed")
			}
		}
	}

	// 触发进程优雅停机：两条活跃 SSE 流不得卡死 Shutdown，摘流期内新连接应返回 503。
	cancel()

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("httpx.Serve shutdown error: %v", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("httpx.Serve hung during shutdown with active SSE connections")
	}

	// 连接全部断开后 activeConnections 应回落到 0，且关闭原因为 closed_shutdown。
	if got := collectSSEGauge(t, reg, "ori_sse_active_connections"); got != 0 {
		t.Fatalf("ori_sse_active_connections after shutdown = %v, want 0", got)
	}
	if got := collectSSECounter(t, reg, "ori_sse_connections_total", "result", "closed_shutdown"); got != 2 {
		t.Fatalf("closed_shutdown count = %v, want 2", got)
	}

	// SetDraining 后对 handler 直接发起的新连接必须被拒绝 503。
	drainReq := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	sseAuthorize(drainReq)
	drainRec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(drainRec, drainReq)
	if drainRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("new SSE connection while draining = %d, want 503", drainRec.Code)
	}
}

type stubSessionStoreWithRoles struct {
	principals map[string]identity.Principal
}

func (s *stubSessionStoreWithRoles) AuthenticateSessionForOrg(_ context.Context, token string, orgID int64) (identity.Principal, error) {
	key := fmt.Sprintf("%s:%d", token, orgID)
	p, ok := s.principals[key]
	if !ok {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return p, nil
}
func (*stubSessionStoreWithRoles) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}
func (*stubSessionStoreWithRoles) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{}, identity.ErrUnauthenticated
}
func (*stubSessionStoreWithRoles) RevokeSession(context.Context, string) error { return nil }

type combinedSessionStore struct {
	*sseStubSessionAuth
}

func (*combinedSessionStore) CreateSessionForIdentity(context.Context, identity.ExternalIdentity, time.Duration) (identity.IssuedSession, error) {
	return identity.IssuedSession{}, nil
}
func (*combinedSessionStore) GetSessionInfo(context.Context, string) (identity.SessionInfo, error) {
	return identity.SessionInfo{}, identity.ErrUnauthenticated
}
func (*combinedSessionStore) RevokeSession(context.Context, string) error { return nil }

type blockingSSEWriter struct {
	header         http.Header
	status         int
	blockNextWrite atomic.Bool
	deadlineMu     sync.Mutex
	deadline       time.Time
	wroteCh        chan struct{}
	once           sync.Once
}

func newBlockingSSEWriter() *blockingSSEWriter {
	return &blockingSSEWriter{
		header:  make(http.Header),
		wroteCh: make(chan struct{}),
	}
}

func (w *blockingSSEWriter) Header() http.Header { return w.header }

func (w *blockingSSEWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *blockingSSEWriter) SetWriteDeadline(t time.Time) error {
	w.deadlineMu.Lock()
	w.deadline = t
	w.deadlineMu.Unlock()
	return nil
}

func (w *blockingSSEWriter) Write(p []byte) (int, error) {
	if w.blockNextWrite.Load() {
		w.deadlineMu.Lock()
		d := w.deadline
		w.deadlineMu.Unlock()
		if !d.IsZero() {
			time.Sleep(time.Until(d) + 5*time.Millisecond)
			return 0, os.ErrDeadlineExceeded
		}
	}
	w.once.Do(func() { close(w.wroteCh) })
	return len(p), nil
}

func (w *blockingSSEWriter) Flush() {}

type failingEventSub struct {
	err error
}

func (s failingEventSub) Subscribe(context.Context, int64) (events.Subscription, error) {
	return nil, s.err
}

type controlledSub struct {
	ch     chan events.Event
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	reason string
}

func newTestControlledSub() *controlledSub {
	return &controlledSub{
		ch:   make(chan events.Event, 1),
		done: make(chan struct{}),
	}
}

func (s *controlledSub) Subscribe(context.Context, int64) (events.Subscription, error) {
	return s, nil
}
func (s *controlledSub) Events() <-chan events.Event { return s.ch }
func (s *controlledSub) Done() <-chan struct{}       { return s.done }
func (s *controlledSub) CloseReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}
func (s *controlledSub) evictSlowConsumer() {
	s.once.Do(func() {
		s.mu.Lock()
		s.reason = events.ReasonSlowConsumer
		s.mu.Unlock()
		close(s.done)
	})
}
func (s *controlledSub) Close() {
	s.once.Do(func() {
		s.mu.Lock()
		s.reason = events.ReasonClosed
		s.mu.Unlock()
		close(s.done)
	})
}

func collectSSECounter(t *testing.T, reg *prometheus.Registry, metricName, labelName, labelVal string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != metricName {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == labelName && lp.GetValue() == labelVal {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func collectSSEGauge(t *testing.T, reg *prometheus.Registry, metricName string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != metricName {
			continue
		}
		if len(mf.GetMetric()) > 0 {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	return 0
}
