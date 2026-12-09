package clickkafka

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/twmb/franz-go/pkg/kgo"

	"ori/internal/analytics/click"
)

func TestEncodeDecodeClickRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 20, 30, 456_000_000, time.UTC)
	vh := []byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}

	t.Run("human click with 16B visitor hash", func(t *testing.T) {
		in := click.Click{
			TenantID:    7,
			LinkID:      42,
			At:          at,
			IsBot:       false,
			Referrer:    "news.ycombinator.com",
			Device:      click.DeviceMobile,
			OS:          click.OSIOS,
			Browser:     click.BrowserSafari,
			Country:     "CN",
			Trigger:     click.TriggerQR,
			VisitorHash: vh,
		}
		raw, err := EncodeClick(in)
		if err != nil {
			t.Fatalf("EncodeClick: %v", err)
		}
		got, err := DecodeClick(raw)
		if err != nil {
			t.Fatalf("DecodeClick: %v", err)
		}
		if got.TenantID != in.TenantID || got.LinkID != in.LinkID || !got.At.Equal(in.At) ||
			got.IsBot != in.IsBot || got.Referrer != in.Referrer || got.Device != in.Device ||
			got.OS != in.OS || got.Browser != in.Browser || got.Country != in.Country ||
			got.Trigger != in.Trigger || !bytes.Equal(got.VisitorHash, in.VisitorHash) {
			t.Fatalf("round trip mismatch:\ngot  = %+v\nwant = %+v", got, in)
		}
	})

	t.Run("human click without visitor hash", func(t *testing.T) {
		in := click.Click{
			TenantID: 3,
			LinkID:   99,
			At:       at,
			Referrer: click.ReferrerDirect,
			Device:   click.DeviceDesktop,
			OS:       click.OSLinux,
			Browser:  click.BrowserFirefox,
			Country:  click.CountryUnknown,
			Trigger:  click.TriggerClick,
		}
		raw, err := EncodeClick(in)
		if err != nil {
			t.Fatalf("EncodeClick: %v", err)
		}
		got, err := DecodeClick(raw)
		if err != nil {
			t.Fatalf("DecodeClick: %v", err)
		}
		if got.VisitorHash != nil {
			t.Fatalf("VisitorHash = %x, want nil", got.VisitorHash)
		}
	})

	t.Run("bot click strips human dims and visitor hash", func(t *testing.T) {
		in := click.Click{
			TenantID:    7,
			LinkID:      42,
			At:          at,
			IsBot:       true,
			Referrer:    "should-be-dropped.example",
			Device:      click.DeviceBot,
			OS:          click.OSLinux,
			Browser:     click.BrowserChrome,
			Country:     "US",
			Trigger:     click.TriggerClick,
			VisitorHash: vh,
		}
		raw, err := EncodeClick(in)
		if err != nil {
			t.Fatalf("EncodeClick: %v", err)
		}
		got, err := DecodeClick(raw)
		if err != nil {
			t.Fatalf("DecodeClick: %v", err)
		}
		if !got.IsBot || got.Device != click.DeviceBot {
			t.Fatalf("bot flags = (%v, %q), want (true, bot)", got.IsBot, got.Device)
		}
		if got.Referrer != "" || got.OS != "" || got.Browser != "" || got.Country != "" || got.Trigger != "" || got.VisitorHash != nil {
			t.Fatalf("bot click should not retain human fields: %+v", got)
		}
	})
}

func TestEncodeAndDecodeClickValidation(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	encodeCases := []struct {
		name string
		in   click.Click
	}{
		{name: "zero tenant", in: click.Click{LinkID: 1, At: at}},
		{name: "zero link", in: click.Click{TenantID: 1, At: at}},
		{name: "short visitor hash", in: click.Click{TenantID: 1, LinkID: 2, At: at, VisitorHash: []byte{1, 2, 3}}},
	}
	for _, tc := range encodeCases {
		t.Run("encode/"+tc.name, func(t *testing.T) {
			if _, err := EncodeClick(tc.in); err == nil {
				t.Fatalf("EncodeClick(%+v) succeeded, want error", tc.in)
			}
		})
	}

	decodeCases := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ""},
		{name: "malformed json", raw: "{bad"},
		{name: "missing tenant_id", raw: `{"link_id":1,"at_unix_ms":1700000000000}`},
		{name: "missing link_id", raw: `{"tenant_id":1,"at_unix_ms":1700000000000}`},
		{name: "missing at_unix_ms", raw: `{"tenant_id":1,"link_id":2}`},
		{name: "bad hex visitor_hash", raw: `{"tenant_id":1,"link_id":2,"at_unix_ms":1700000000000,"visitor_hash_hex":"zzzz"}`},
		{name: "wrong length visitor_hash", raw: `{"tenant_id":1,"link_id":2,"at_unix_ms":1700000000000,"visitor_hash_hex":"00112233"}`},
	}
	for _, tc := range decodeCases {
		t.Run("decode/"+tc.name, func(t *testing.T) {
			if _, err := DecodeClick([]byte(tc.raw)); err == nil {
				t.Fatalf("DecodeClick(%q) succeeded, want error", tc.raw)
			}
		})
	}
}

type fakeKafkaClient struct {
	produceCalls int
	records      []*kgo.Record
	produceErrAt map[int]error
	pingErr      error
	closeCalls   int
}

func (f *fakeKafkaClient) ProduceSync(_ context.Context, rs ...*kgo.Record) kgo.ProduceResults {
	f.produceCalls++
	f.records = append(f.records, rs...)
	res := make(kgo.ProduceResults, len(rs))
	for i, r := range rs {
		res[i] = kgo.ProduceResult{
			Record: r,
			Err:    f.produceErrAt[i],
		}
	}
	return res
}

func (f *fakeKafkaClient) Ping(context.Context) error { return f.pingErr }
func (f *fakeKafkaClient) Close()                     { f.closeCalls++ }

func TestProducerRecordClicksBehaviorAndSideEffects(t *testing.T) {
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	t.Run("empty batch makes zero calls", func(t *testing.T) {
		cl := &fakeKafkaClient{}
		reg := prometheus.NewRegistry()
		p := newProducerWithClient(cl, "ori.clicks.v1", nil, reg)
		if err := p.RecordClicks(context.Background(), nil); err != nil {
			t.Fatalf("RecordClicks(nil): %v", err)
		}
		if cl.produceCalls != 0 {
			t.Fatalf("produceCalls = %d, want 0", cl.produceCalls)
		}
	})

	t.Run("canceled context makes zero calls and increments error metric", func(t *testing.T) {
		cl := &fakeKafkaClient{}
		reg := prometheus.NewRegistry()
		p := newProducerWithClient(cl, "ori.clicks.v1", nil, reg)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := p.RecordClicks(ctx, []click.Click{{TenantID: 1, LinkID: 10, At: at}})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if cl.produceCalls != 0 {
			t.Fatalf("produceCalls = %d, want 0", cl.produceCalls)
		}
		if got := testutil.ToFloat64(p.produced.WithLabelValues(resultError)); got != 1 {
			t.Fatalf("produced{error} = %v, want 1", got)
		}
	})

	t.Run("produces keyed records and updates metrics", func(t *testing.T) {
		cl := &fakeKafkaClient{}
		reg := prometheus.NewRegistry()
		p := newProducerWithClient(cl, "ori.clicks.v1", nil, reg)
		defer p.Close()

		batch := []click.Click{
			{TenantID: 1, LinkID: 101, At: at, Device: click.DeviceDesktop, Country: "US", Trigger: click.TriggerClick},
			{TenantID: 2, LinkID: 202, At: at, IsBot: true, Device: click.DeviceBot},
		}
		if err := p.RecordClicks(context.Background(), batch); err != nil {
			t.Fatalf("RecordClicks: %v", err)
		}
		if cl.produceCalls != 1 || len(cl.records) != 2 {
			t.Fatalf("calls=%d records=%d, want 1/2", cl.produceCalls, len(cl.records))
		}
		if cl.records[0].Topic != "ori.clicks.v1" || string(cl.records[0].Key) != "101" {
			t.Errorf("record[0] topic/key = (%q, %q), want (ori.clicks.v1, 101)", cl.records[0].Topic, cl.records[0].Key)
		}
		if string(cl.records[1].Key) != "202" {
			t.Errorf("record[1] key = %q, want 202", cl.records[1].Key)
		}
		decoded, err := DecodeClick(cl.records[1].Value)
		if err != nil || !decoded.IsBot || decoded.TenantID != 2 || decoded.LinkID != 202 {
			t.Errorf("decoded record[1] = (%+v, %v)", decoded, err)
		}
		if got := testutil.ToFloat64(p.produced.WithLabelValues(resultSuccess)); got != 2 {
			t.Errorf("produced{success} = %v, want 2", got)
		}
		// 幂等 Close 仅关闭底层客户端一次。
		p.Close()
		p.Close()
		if cl.closeCalls != 1 {
			t.Errorf("closeCalls = %d, want 1", cl.closeCalls)
		}
	})

	t.Run("propagates broker error and records partial success/error metrics", func(t *testing.T) {
		wantErr := errors.New("broker unavailable")
		cl := &fakeKafkaClient{produceErrAt: map[int]error{1: wantErr}}
		reg := prometheus.NewRegistry()
		p := newProducerWithClient(cl, "ori.clicks.v1", nil, reg)

		batch := []click.Click{
			{TenantID: 1, LinkID: 10, At: at},
			{TenantID: 1, LinkID: 11, At: at},
		}
		err := p.RecordClicks(context.Background(), batch)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want wrapping %v", err, wantErr)
		}
		if got := testutil.ToFloat64(p.produced.WithLabelValues(resultSuccess)); got != 1 {
			t.Errorf("produced{success} = %v, want 1", got)
		}
		if got := testutil.ToFloat64(p.produced.WithLabelValues(resultError)); got != 1 {
			t.Errorf("produced{error} = %v, want 1", got)
		}
	})

	t.Run("invalid click rejects before produce", func(t *testing.T) {
		cl := &fakeKafkaClient{}
		p := newProducerWithClient(cl, "ori.clicks.v1", nil, nil)
		err := p.RecordClicks(context.Background(), []click.Click{{TenantID: 0, LinkID: 10, At: at}})
		if err == nil || !strings.Contains(err.Error(), "tenant_id") {
			t.Fatalf("err = %v, want tenant_id error", err)
		}
		if cl.produceCalls != 0 {
			t.Fatalf("produceCalls = %d, want 0", cl.produceCalls)
		}
	})
}

func TestProducerHonorsContextDeadlineWithoutIdempotentDeadlock(t *testing.T) {
	// 启动只 accept 不应答的黑洞 TCP 监听器，模拟 Kafka Broker 网络黑洞或停机挂死场景。
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen blackhole: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				buf := make([]byte, 256)
				for {
					if _, rErr := conn.Read(buf); rErr != nil {
						return
					}
				}
			}(c)
		}
	}()

	cl, err := kgo.NewClient(producerClientOpts(ProducerOptions{
		Brokers:         []string{ln.Addr().String()},
		Topic:           "ori.clicks.v1",
		DeliveryTimeout: time.Second,
	})...)
	if err != nil {
		t.Fatalf("kgo.NewClient: %v", err)
	}
	p := newProducerWithClient(cl, "ori.clicks.v1", nil, prometheus.NewRegistry())
	defer p.Close()

	// 即使 Producer.Close() 尚未调用（对应 redirector 停机时 rec.Close 早于 producer.Close），
	// RecordClicks 也必须在 ctx 超时内及时返回，绝不能因默认幂等写忽略 ctx 取消而永久死锁。
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = p.RecordClicks(ctx, []click.Click{{TenantID: 1, LinkID: 42, At: time.Now().UTC()}})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from blackhole broker, got nil")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("RecordClicks took %v (want prompt ctx cancellation < 2s): %v", elapsed, err)
	}
}
