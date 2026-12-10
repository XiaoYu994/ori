package olap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/twmb/franz-go/pkg/kgo"

	"ori/internal/analytics"
	"ori/internal/analytics/click"
	"ori/internal/analytics/clickkafka"
	"ori/internal/identity"
	"ori/internal/link"
)

func TestBuildOverviewDailyZeroFillLagAndMA7(t *testing.T) {
	today := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	from := today.AddDate(0, 0, -6)      // 2026-11-22
	prevEnd := today.AddDate(0, 0, -7)   // 2026-11-21
	prevDay3 := today.AddDate(0, 0, -10) // 2026-11-18
	prevFrom := from.AddDate(0, 0, -7)   // 2026-11-15

	raw := map[string]dailyBucket{
		link.DayKey(prevDay3): {clicks: 2, botClicks: 0, visitors: 2},
		link.DayKey(prevEnd):  {clicks: 5, botClicks: 1, visitors: 1},
		link.DayKey(from):     {clicks: 1, botClicks: 0, visitors: 1},
		link.DayKey(today):    {clicks: 15, botClicks: 2, visitors: 2},
	}

	daily, totals := buildOverviewDaily(7, prevFrom, raw)
	if len(daily) != 7 {
		t.Fatalf("len(daily) = %d, want 7", len(daily))
	}
	if totals.clicks != 16 || totals.botClicks != 2 || totals.prevClicks != 7 || totals.prevBotClicks != 1 ||
		totals.visitors != 3 || totals.prevVisitors != 3 {
		t.Fatalf("totals = %+v, want clicks=16/2 prev=7/1 uv=3/3", totals)
	}

	day0 := daily[0]
	if !day0.Day.Equal(from) || day0.Clicks != 1 || day0.Visitors != 1 || day0.MA7Clicks != 1.14 || day0.MA7HumanClicks != 1.0 {
		t.Errorf("day0 = %+v, want clicks=1 visitors=1 ma7=1.14 ma7_human=1.0", day0)
	}
	day6 := daily[6]
	if !day6.Day.Equal(today) || day6.Clicks != 15 || day6.BotClicks != 2 || day6.Visitors != 2 ||
		!day6.PreviousDay.Equal(prevEnd) || day6.PreviousClicks != 5 || day6.PreviousBotClicks != 1 || day6.PreviousVisitors != 1 {
		t.Errorf("day6 = %+v, want clicks=15/2/2 vs prev 5/1/1", day6)
	}
	if day6.MA7Clicks != 2.29 || day6.MA7HumanClicks != 2.0 {
		t.Errorf("day6 MA7 = (%v, %v), want (2.29, 2.0)", day6.MA7Clicks, day6.MA7HumanClicks)
	}
}

func TestBuildOverviewDimensionsTotalsAndTruncation(t *testing.T) {
	var rows []chDimensionRow
	for i := 1; i <= 12; i++ {
		rows = append(rows, chDimensionRow{
			dimension:  click.DimensionReferrer,
			value:      fmt.Sprintf("ref-%02d.example", i),
			clicks:     int64(20 - i),
			prevClicks: 1,
		})
	}
	// 上期有点击但当期为 0 的高基数维度不应出现在 Referrers，但固定维度 Device 需保留以便展示环比。
	rows = append(rows,
		chDimensionRow{dimension: click.DimensionReferrer, value: "zero-cur.example", clicks: 0, prevClicks: 5},
		chDimensionRow{dimension: click.DimensionDevice, value: click.DeviceDesktop, clicks: 10, prevClicks: 4},
		chDimensionRow{dimension: click.DimensionDevice, value: click.DeviceTablet, clicks: 0, prevClicks: 3},
		chDimensionRow{dimension: click.DimensionDevice, value: click.DeviceBot, clicks: 2, prevClicks: 1},
	)

	dims := buildOverviewDimensions(rows, analytics.OverviewTopDimensionsLimit)
	// 19+18+...+8 = 162
	if dims.ReferrersTotal != 162 {
		t.Errorf("ReferrersTotal = %d, want 162", dims.ReferrersTotal)
	}
	if len(dims.Referrers) != analytics.OverviewTopDimensionsLimit {
		t.Fatalf("len(Referrers) = %d, want %d", len(dims.Referrers), analytics.OverviewTopDimensionsLimit)
	}
	if dims.Referrers[0].Value != "ref-01.example" || dims.Referrers[0].Clicks != 19 {
		t.Errorf("Referrers[0] = %+v, want ref-01.example/19", dims.Referrers[0])
	}
	if dims.DevicesTotal != 12 {
		t.Errorf("DevicesTotal = %d, want 12", dims.DevicesTotal)
	}
	if len(dims.Devices) != 3 {
		t.Errorf("len(Devices) = %d, want 3 (preserving previous-only tablet)", len(dims.Devices))
	}
}

func TestBuildOverviewTagsAndUntagged(t *testing.T) {
	tags := []tagBaseRow{
		{id: 1, name: "Promo", color: link.TagColorPeach, linkCount: 2, activeLinkCount: 1},
		{id: 2, name: "Social", color: link.TagColorMint, linkCount: 1, activeLinkCount: 1},
		{id: 3, name: "Unused", color: link.TagColorSlate, linkCount: 0, activeLinkCount: 0},
	}
	untagged := tagBaseRow{linkCount: 3, activeLinkCount: 1}
	period := map[int64]linkPeriodClicks{
		10: {clicks: 14, botClicks: 2, prevClicks: 5, prevBotClicks: 1},
		20: {clicks: 2, botClicks: 0, prevClicks: 2, prevBotClicks: 0},
		// 99 为已软删短链，不会出现在 activeLinkTags 中，其点击绝不计入标签或未打标统计。
		99: {clicks: 500, botClicks: 0, prevClicks: 100, prevBotClicks: 0},
	}
	activeLinkTags := []linkTagPair{
		{linkID: 10, tagID: 1},
		{linkID: 10, tagID: 2},
		{linkID: 20, tagID: 0},
	}

	gotTags, gotUntagged := buildOverviewTags(tags, untagged, activeLinkTags, period, analytics.OverviewTopTagsLimit)
	if len(gotTags) != 3 {
		t.Fatalf("len(gotTags) = %d, want 3", len(gotTags))
	}
	if gotTags[0].Rank != 1 || gotTags[0].ID != 1 || gotTags[0].Clicks != 14 || gotTags[0].PreviousClicks != 5 {
		t.Errorf("gotTags[0] = %+v", gotTags[0])
	}
	if gotTags[1].Rank != 2 || gotTags[1].ID != 2 || gotTags[1].Clicks != 14 {
		t.Errorf("gotTags[1] = %+v", gotTags[1])
	}
	if gotTags[2].Rank != 3 || gotTags[2].ID != 3 || gotTags[2].Clicks != 0 || gotTags[2].ClicksChangePct != nil {
		t.Errorf("gotTags[2] = %+v", gotTags[2])
	}
	if gotUntagged.LinkCount != 3 || gotUntagged.ActiveLinkCount != 1 || gotUntagged.Clicks != 2 || gotUntagged.PreviousClicks != 2 {
		t.Errorf("gotUntagged = %+v", gotUntagged)
	}
	if gotUntagged.ClicksChangePct == nil || *gotUntagged.ClicksChangePct != 0.0 {
		t.Errorf("gotUntagged.ClicksChangePct = %v, want 0.0", gotUntagged.ClicksChangePct)
	}
}

type fakeConsumerKafka struct {
	mu              sync.Mutex
	batches         []kgo.Fetches
	batchCh         chan kgo.Fetches
	pollIdx         int
	commitCalls     int
	commitSuccesses int
	commitFailCount int
	commitFailErr   error
	closeCalls      int
	onExhausted     func()
}

func (f *fakeConsumerKafka) PollRecords(ctx context.Context, _ int) kgo.Fetches {
	if f.batchCh != nil {
		select {
		case out := <-f.batchCh:
			return out
		case <-ctx.Done():
			return kgo.NewErrFetch(ctx.Err())
		}
	}
	f.mu.Lock()
	if f.pollIdx < len(f.batches) {
		out := f.batches[f.pollIdx]
		f.pollIdx++
		f.mu.Unlock()
		return out
	}
	cb := f.onExhausted
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	<-ctx.Done()
	return kgo.NewErrFetch(ctx.Err())
}

func (f *fakeConsumerKafka) CommitUncommittedOffsets(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commitCalls++
	if f.commitFailCount > 0 {
		f.commitFailCount--
		if f.commitFailErr != nil {
			return f.commitFailErr
		}
		return errors.New("mock commit error")
	}
	f.commitSuccesses++
	return nil
}

func (f *fakeConsumerKafka) Ping(context.Context) error { return nil }

func (f *fakeConsumerKafka) Close() {
	f.mu.Lock()
	f.closeCalls++
	f.mu.Unlock()
}

func (f *fakeConsumerKafka) commits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.commitCalls
}

func (f *fakeConsumerKafka) successfulCommits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.commitSuccesses
}

func makeFetch(records ...*kgo.Record) kgo.Fetches {
	return kgo.Fetches{
		{
			Topics: []kgo.FetchTopic{
				{
					Topic: "ori.clicks.v1",
					Partitions: []kgo.FetchPartition{
						{
							Partition: 0,
							Records:   records,
						},
					},
				},
			},
		},
	}
}

type fakeClickWriter struct {
	mu           sync.Mutex
	failCount    int
	failErr      error
	writeCalls   int
	written      [][]click.Click
	onWriteStart func()
}

func (w *fakeClickWriter) WriteClicks(ctx context.Context, clicks []click.Click) error {
	w.mu.Lock()
	w.writeCalls++
	startCB := w.onWriteStart
	w.mu.Unlock()
	if startCB != nil {
		startCB()
		// 模拟收到停机信号后仍在等待 ClickHouse 服务端返回 ACK：若 writeCtx 被意外取消则立即报错触发重发。
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failCount > 0 {
		w.failCount--
		return w.failErr
	}
	cp := make([]click.Click, len(clicks))
	copy(cp, clicks)
	w.written = append(w.written, cp)
	return nil
}

func mustEncodeRecord(t *testing.T, offset int64, c click.Click) *kgo.Record {
	t.Helper()
	b, err := clickkafka.EncodeClick(c)
	if err != nil {
		t.Fatalf("EncodeClick: %v", err)
	}
	return &kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: offset, Value: b}
}

func TestConsumerBatchingPoisonPillAndRetrySemantics(t *testing.T) {
	at := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("batches valid records skips poison pill and commits after write", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		r1 := mustEncodeRecord(t, 1, click.Click{TenantID: 1, LinkID: 10, At: at, Device: click.DeviceDesktop})
		bad := &kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 2, Value: []byte("{corrupt")}
		r2 := mustEncodeRecord(t, 3, click.Click{TenantID: 1, LinkID: 11, At: at, IsBot: true, Device: click.DeviceBot})

		kf := &fakeConsumerKafka{
			batches:     []kgo.Fetches{makeFetch(r1, bad, r2)},
			onExhausted: cancel,
		}
		wr := &fakeClickWriter{}
		reg := prometheus.NewRegistry()
		c := newConsumerWithDeps(kf, wr, ConsumerOptions{
			BatchSize:       2,
			FlushInterval:   5 * time.Second,
			RetryBaseDelay:  time.Millisecond,
			ShutdownTimeout: time.Second,
			Logger:          discardLogger,
			Registry:        reg,
		})

		if err := c.Run(ctx); err != nil {
			t.Fatalf("Consumer.Run: %v", err)
		}
		if wr.writeCalls != 1 || len(wr.written) != 1 || len(wr.written[0]) != 2 {
			t.Fatalf("writer calls=%d batches=%v, want 1 batch of 2 clicks", wr.writeCalls, wr.written)
		}
		if kf.commits() != 1 {
			t.Fatalf("commitCalls = %d, want 1", kf.commits())
		}
		if got := testutil.ToFloat64(c.ingested.WithLabelValues(ingestResultSuccess)); got != 2 {
			t.Errorf("ingested{success} = %v, want 2", got)
		}
		if got := testutil.ToFloat64(c.ingested.WithLabelValues(ingestResultMalformed)); got != 1 {
			t.Errorf("ingested{malformed} = %v, want 1", got)
		}
	})

	t.Run("all-malformed batch commits offset without calling ClickHouse writer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		bad1 := &kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 1, Value: []byte("not-json")}
		bad2 := &kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 2, Value: []byte(`{"tenant_id":0}`)}

		kf := &fakeConsumerKafka{
			batches:     []kgo.Fetches{makeFetch(bad1, bad2)},
			onExhausted: cancel,
		}
		wr := &fakeClickWriter{}
		c := newConsumerWithDeps(kf, wr, ConsumerOptions{
			BatchSize:       2,
			FlushInterval:   time.Second,
			RetryBaseDelay:  time.Millisecond,
			ShutdownTimeout: time.Second,
			Logger:          discardLogger,
		})

		if err := c.Run(ctx); err != nil {
			t.Fatalf("Consumer.Run: %v", err)
		}
		if wr.writeCalls != 0 {
			t.Fatalf("writeCalls = %d, want 0 for all-malformed batch", wr.writeCalls)
		}
		if kf.commits() != 1 {
			t.Fatalf("commitCalls = %d, want 1 so poison pills do not loop", kf.commits())
		}
		if got := testutil.ToFloat64(c.ingested.WithLabelValues(ingestResultMalformed)); got != 2 {
			t.Errorf("ingested{malformed} = %v, want 2", got)
		}
	})

	t.Run("write failure retries with backoff and commits only after recovery", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		r1 := mustEncodeRecord(t, 1, click.Click{TenantID: 1, LinkID: 10, At: at, Device: click.DeviceMobile})
		kf := &fakeConsumerKafka{
			batches:     []kgo.Fetches{makeFetch(r1)},
			onExhausted: cancel,
		}
		wr := &fakeClickWriter{
			failCount: 2,
			failErr:   errors.New("clickhouse temporary overload"),
		}
		c := newConsumerWithDeps(kf, wr, ConsumerOptions{
			BatchSize:       1,
			FlushInterval:   time.Second,
			RetryBaseDelay:  time.Millisecond,
			RetryMaxDelay:   5 * time.Millisecond,
			ShutdownTimeout: time.Second,
			Logger:          discardLogger,
		})

		if err := c.Run(ctx); err != nil {
			t.Fatalf("Consumer.Run: %v", err)
		}
		if wr.writeCalls != 3 {
			t.Fatalf("writeCalls = %d, want 3 (2 failures + 1 success)", wr.writeCalls)
		}
		if kf.commits() != 1 {
			t.Fatalf("commitCalls = %d, want 1", kf.commits())
		}
		if got := testutil.ToFloat64(c.ingested.WithLabelValues(ingestResultError)); got != 2 {
			t.Errorf("ingested{error} = %v, want 2", got)
		}
		if got := testutil.ToFloat64(c.ingested.WithLabelValues(ingestResultSuccess)); got != 1 {
			t.Errorf("ingested{success} = %v, want 1", got)
		}
	})

	t.Run("persistent write failure throttles error logs and never commits offsets on shutdown", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			r1 := mustEncodeRecord(t, 1, click.Click{TenantID: 1, LinkID: 10, At: at})
			kf := &fakeConsumerKafka{
				batches: []kgo.Fetches{makeFetch(r1)},
			}
			wr := &fakeClickWriter{
				failCount: 1000,
				failErr:   errors.New("clickhouse down"),
			}
			var logBuf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logBuf, nil))
			c := newConsumerWithDeps(kf, wr, ConsumerOptions{
				BatchSize:       1,
				FlushInterval:   time.Second,
				RetryBaseDelay:  time.Second,
				RetryMaxDelay:   2 * time.Second,
				ShutdownTimeout: 3 * time.Second,
				Logger:          log,
			})

			done := make(chan error, 1)
			go func() {
				done <- c.Run(ctx)
			}()

			// 跨越一个 10s 节流窗口以验证失败日志被抑制并在再次放行时携带 suppressed，再触发停机。
			time.Sleep(12 * time.Second)
			cancel()

			if err := <-done; err != nil {
				t.Fatalf("Consumer.Run: %v", err)
			}
			if kf.commits() != 0 {
				t.Fatalf("commitCalls = %d, want 0 when ClickHouse writes never succeeded", kf.commits())
			}
			if wr.writeCalls < 4 {
				t.Fatalf("writeCalls = %d, want >= 4 retries across backoff window", wr.writeCalls)
			}
			logs := logBuf.String()
			errLines := strings.Count(logs, "olap clickhouse batch write failed")
			if errLines < 2 || errLines >= wr.writeCalls {
				t.Fatalf("throttled error log count = %d for %d write attempts; want >= 2 and < %d\nlogs:\n%s",
					errLines, wr.writeCalls, wr.writeCalls, logs)
			}
			if !strings.Contains(logs, "suppressed=") {
				t.Fatalf("expected suppressed count in throttled logs, got:\n%s", logs)
			}
		})
	})

	t.Run("partial buffer drains on shutdown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		r1 := mustEncodeRecord(t, 1, click.Click{TenantID: 1, LinkID: 10, At: at})
		kf := &fakeConsumerKafka{
			batches:     []kgo.Fetches{makeFetch(r1)},
			onExhausted: cancel,
		}
		wr := &fakeClickWriter{}
		c := newConsumerWithDeps(kf, wr, ConsumerOptions{
			BatchSize:       100,
			FlushInterval:   time.Minute,
			RetryBaseDelay:  time.Millisecond,
			ShutdownTimeout: time.Second,
			Logger:          discardLogger,
		})

		if err := c.Run(ctx); err != nil {
			t.Fatalf("Consumer.Run: %v", err)
		}
		if wr.writeCalls != 1 || len(wr.written[0]) != 1 {
			t.Fatalf("drain write calls=%d batches=%v, want 1 batch of 1 click", wr.writeCalls, wr.written)
		}
		if kf.commits() != 1 {
			t.Fatalf("commitCalls = %d, want 1", kf.commits())
		}
	})

	t.Run("cancel mid-flight during ClickHouse write completes ACK and commits without duplicate write", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		r1 := mustEncodeRecord(t, 1, click.Click{TenantID: 1, LinkID: 10, At: at, Device: click.DeviceDesktop})
		r2 := mustEncodeRecord(t, 2, click.Click{TenantID: 1, LinkID: 11, At: at, Device: click.DeviceMobile})
		kf := &fakeConsumerKafka{
			batches: []kgo.Fetches{makeFetch(r1, r2)},
		}
		wr := &fakeClickWriter{
			onWriteStart: cancel,
		}
		c := newConsumerWithDeps(kf, wr, ConsumerOptions{
			BatchSize:       2,
			FlushInterval:   time.Second,
			RetryBaseDelay:  time.Millisecond,
			ShutdownTimeout: time.Second,
			Logger:          discardLogger,
		})

		if err := c.Run(ctx); err != nil {
			t.Fatalf("Consumer.Run: %v", err)
		}
		if wr.writeCalls != 1 {
			t.Fatalf("writeCalls = %d, want 1 (in-flight write must finish ACK without duplicate retry)", wr.writeCalls)
		}
		if kf.commits() != 1 {
			t.Fatalf("commitCalls = %d, want 1", kf.commits())
		}
		if got := testutil.ToFloat64(c.ingested.WithLabelValues(ingestResultSuccess)); got != 2 {
			t.Errorf("ingested{success} = %v, want 2", got)
		}
	})

	t.Run("transient commit failure retries on next flush tick without duplicate ClickHouse write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			r1 := mustEncodeRecord(t, 1, click.Click{TenantID: 1, LinkID: 10, At: at})
			r2 := mustEncodeRecord(t, 2, click.Click{TenantID: 1, LinkID: 11, At: at})
			kf := &fakeConsumerKafka{
				batches:         []kgo.Fetches{makeFetch(r1, r2)},
				commitFailCount: 1,
				commitFailErr:   errors.New("coordinator not available"),
			}
			wr := &fakeClickWriter{}
			c := newConsumerWithDeps(kf, wr, ConsumerOptions{
				BatchSize:       2,
				FlushInterval:   2 * time.Second,
				RetryBaseDelay:  100 * time.Millisecond,
				ShutdownTimeout: 5 * time.Second,
				Logger:          discardLogger,
			})

			done := make(chan error, 1)
			go func() {
				done <- c.Run(ctx)
			}()

			// 首轮写盘成功但提交位点失败：不应空转立即重刷，也不应清空 uncommitted。
			time.Sleep(500 * time.Millisecond)
			synctest.Wait()
			wr.mu.Lock()
			firstWrites := wr.writeCalls
			wr.mu.Unlock()
			if firstWrites != 1 || kf.commits() != 1 || kf.successfulCommits() != 0 {
				t.Fatalf("after failed commit: writes=%d commits=%d ok=%d, want 1/1/0",
					firstWrites, kf.commits(), kf.successfulCommits())
			}

			// 到达下一 FlushInterval 窗口：仅补提交偏移量，绝不重复写入 ClickHouse。
			time.Sleep(2 * time.Second)
			synctest.Wait()
			wr.mu.Lock()
			afterRetryWrites := wr.writeCalls
			wr.mu.Unlock()
			if afterRetryWrites != 1 || kf.commits() != 2 || kf.successfulCommits() != 1 {
				t.Fatalf("after retry tick: writes=%d commits=%d ok=%d, want 1/2/1",
					afterRetryWrites, kf.commits(), kf.successfulCommits())
			}

			// 补提交成功后 uncommitted 清零，后续空闲窗口不再多余提交。
			time.Sleep(5 * time.Second)
			synctest.Wait()
			if kf.commits() != 2 {
				t.Fatalf("unexpected extra commits while idle: got %d, want 2", kf.commits())
			}

			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Consumer.Run: %v", err)
			}
			if got := testutil.ToFloat64(c.ingested.WithLabelValues(ingestResultSuccess)); got != 2 {
				t.Errorf("ingested{success} = %v, want 2", got)
			}
		})
	})

	t.Run("transient commit failure retries commit in drainAndFlush on shutdown without duplicate write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			r1 := mustEncodeRecord(t, 1, click.Click{TenantID: 1, LinkID: 10, At: at})
			r2 := mustEncodeRecord(t, 2, click.Click{TenantID: 1, LinkID: 11, At: at})
			kf := &fakeConsumerKafka{
				batches:         []kgo.Fetches{makeFetch(r1, r2)},
				commitFailCount: 1,
				commitFailErr:   errors.New("transient broker rebalance"),
			}
			wr := &fakeClickWriter{}
			c := newConsumerWithDeps(kf, wr, ConsumerOptions{
				BatchSize:       2,
				FlushInterval:   time.Minute,
				RetryBaseDelay:  100 * time.Millisecond,
				ShutdownTimeout: 5 * time.Second,
				Logger:          discardLogger,
			})

			done := make(chan error, 1)
			go func() {
				done <- c.Run(ctx)
			}()

			synctest.Wait()
			if kf.commits() != 1 || kf.successfulCommits() != 0 {
				t.Fatalf("before shutdown: commits=%d ok=%d, want 1/0", kf.commits(), kf.successfulCommits())
			}

			// 在远早于 FlushInterval 时停机：drainAndFlush 必须识别 uncommitted > 0 补提交且不重写 ClickHouse。
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Consumer.Run: %v", err)
			}
			if wr.writeCalls != 1 {
				t.Fatalf("writeCalls = %d, want 1 (drain must not rewrite already-flushed clicks)", wr.writeCalls)
			}
			if kf.commits() != 2 || kf.successfulCommits() != 1 {
				t.Fatalf("after shutdown drain: commits=%d ok=%d, want 2/1", kf.commits(), kf.successfulCommits())
			}
		})
	})

	t.Run("malformed click warnings are throttled and report suppressed count", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			batchCh := make(chan kgo.Fetches, 2)
			kf := &fakeConsumerKafka{batchCh: batchCh}
			wr := &fakeClickWriter{}
			var logBuf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logBuf, nil))
			c := newConsumerWithDeps(kf, wr, ConsumerOptions{
				BatchSize:       10,
				FlushInterval:   time.Minute,
				RetryBaseDelay:  100 * time.Millisecond,
				ShutdownTimeout: 5 * time.Second,
				Logger:          log,
			})

			done := make(chan error, 1)
			go func() {
				done <- c.Run(ctx)
			}()

			batchCh <- makeFetch(
				&kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 1, Value: []byte("{bad1")},
				&kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 2, Value: []byte("{bad2")},
				&kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 3, Value: []byte("{bad3")},
				&kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 4, Value: []byte("{bad4")},
				&kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 5, Value: []byte("{bad5")},
			)
			synctest.Wait()

			// 跨过 10s 节流窗口后再推送 2 条畸形消息：第 6 条应放行并附带 suppressed=4，第 7 条被抑制。
			time.Sleep(defaultConsumerErrorLogInterval + time.Second)
			batchCh <- makeFetch(
				&kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 6, Value: []byte("{bad6")},
				&kgo.Record{Topic: "ori.clicks.v1", Partition: 0, Offset: 7, Value: []byte("{bad7")},
			)
			synctest.Wait()

			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Consumer.Run: %v", err)
			}
			if wr.writeCalls != 0 {
				t.Fatalf("writeCalls = %d, want 0 for malformed-only records", wr.writeCalls)
			}
			if got := testutil.ToFloat64(c.ingested.WithLabelValues(ingestResultMalformed)); got != 7 {
				t.Errorf("ingested{malformed} = %v, want 7", got)
			}
			logs := logBuf.String()
			if got := strings.Count(logs, "skip malformed click event"); got != 2 {
				t.Fatalf("malformed warning count = %d, want 2 (10s throttle):\n%s", got, logs)
			}
			if !strings.Contains(logs, "suppressed=4") {
				t.Fatalf("expected suppressed=4 in throttled malformed logs, got:\n%s", logs)
			}
		})
	})

	t.Run("commit offset failure warnings are throttled and report suppressed count", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			r1 := mustEncodeRecord(t, 1, click.Click{TenantID: 1, LinkID: 10, At: at})
			r2 := mustEncodeRecord(t, 2, click.Click{TenantID: 1, LinkID: 11, At: at})
			kf := &fakeConsumerKafka{
				batches:         []kgo.Fetches{makeFetch(r1, r2)},
				commitFailCount: 10,
				commitFailErr:   errors.New("coordinator unavailable"),
			}
			wr := &fakeClickWriter{}
			var logBuf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logBuf, nil))
			c := newConsumerWithDeps(kf, wr, ConsumerOptions{
				BatchSize:       2,
				FlushInterval:   2 * time.Second,
				RetryBaseDelay:  100 * time.Millisecond,
				ShutdownTimeout: 5 * time.Second,
				Logger:          log,
			})

			done := make(chan error, 1)
			go func() {
				done <- c.Run(ctx)
			}()

			// 首轮写盘提交失败（记第 1 条），随后每 2s 重试 5 次（跨过 10s 节流窗后应放行第 2 条并上报 suppressed）。
			for range 6 {
				time.Sleep(2 * time.Second)
				synctest.Wait()
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Consumer.Run: %v", err)
			}
			logs := logBuf.String()
			if got := strings.Count(logs, "olap commit kafka offsets failed after clickhouse write"); got != 2 {
				t.Fatalf("commit warn count = %d, want 2 (10s throttle):\n%s", got, logs)
			}
			if !strings.Contains(logs, "suppressed=") {
				t.Fatalf("expected suppressed count in throttled commit logs, got:\n%s", logs)
			}
		})
	})
}

func TestReaderValidationAndDisabledState(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	t.Run("disabled reader returns ErrAnalyticsDisabled", func(t *testing.T) {
		r := NewReader(nil, nil, WithEnabled(false))
		if _, err := r.Stats(ctx, 1, "AbC12345", analytics.StatsOptions{From: now, To: now}); !errors.Is(err, link.ErrAnalyticsDisabled) {
			t.Fatalf("Stats err = %v, want ErrAnalyticsDisabled", err)
		}
		if _, err := r.OrgOverview(ctx, 1, analytics.OrgOverviewOptions{Days: 7, Now: now}); !errors.Is(err, link.ErrAnalyticsDisabled) {
			t.Fatalf("OrgOverview err = %v, want ErrAnalyticsDisabled", err)
		}
	})

	t.Run("stats argument validation", func(t *testing.T) {
		r := NewReader(nil, nil)
		if _, err := r.Stats(ctx, 0, "AbC12345", analytics.StatsOptions{From: now, To: now}); !errors.Is(err, link.ErrNotFound) {
			t.Errorf("tenant 0 err = %v, want ErrNotFound", err)
		}
		negDomain := int64(-1)
		if _, err := r.Stats(ctx, 1, "AbC12345", analytics.StatsOptions{From: now, To: now, DomainID: &negDomain}); !errors.Is(err, link.ErrNotFound) {
			t.Errorf("negative domain err = %v, want ErrNotFound", err)
		}
		if _, err := r.Stats(ctx, 1, "AbC12345", analytics.StatsOptions{From: now, To: now, Granularity: "week"}); err == nil || !strings.Contains(err.Error(), "unknown granularity") {
			t.Errorf("bad granularity err = %v, want unknown granularity", err)
		}
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := r.Stats(canceledCtx, 1, "AbC12345", analytics.StatsOptions{From: now, To: now}); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled err = %v, want context.Canceled", err)
		}
	})

	t.Run("org overview argument validation", func(t *testing.T) {
		r := NewReader(nil, nil)
		if _, err := r.OrgOverview(ctx, 0, analytics.OrgOverviewOptions{Days: 7}); !errors.Is(err, identity.ErrOrgNotFound) {
			t.Errorf("tenant 0 err = %v, want ErrOrgNotFound", err)
		}
		if _, err := r.OrgOverview(ctx, 1, analytics.OrgOverviewOptions{Days: 14}); err == nil {
			t.Fatal("days=14 succeeded, want ValidationError")
		} else {
			var verr *link.ValidationError
			if !errors.As(err, &verr) || verr.Field != "days" {
				t.Errorf("days=14 err = %v, want *link.ValidationError{Field: days}", err)
			}
		}
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := r.OrgOverview(canceledCtx, 1, analytics.OrgOverviewOptions{Days: 7}); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled err = %v, want context.Canceled", err)
		}
	})
}

type fakeExecConn struct {
	driver.Conn
	queries []string
	args    [][]any
	errAt   int // 1-based; 0 means no error
}

func (f *fakeExecConn) Exec(_ context.Context, query string, args ...any) error {
	f.queries = append(f.queries, query)
	f.args = append(f.args, args)
	if f.errAt > 0 && len(f.queries) == f.errAt {
		return errors.New("mock exec error")
	}
	return nil
}

func TestEnsureSchemaAndPurgeLink(t *testing.T) {
	ctx := context.Background()

	t.Run("EnsureSchema executes all 7 idempotent DDL statements with default retentions", func(t *testing.T) {
		conn := &fakeExecConn{}
		if err := EnsureSchema(ctx, conn, 0, 0); err != nil {
			t.Fatalf("EnsureSchema: %v", err)
		}
		if len(conn.queries) != 7 {
			t.Fatalf("executed %d DDL statements, want 7", len(conn.queries))
		}
		if !strings.Contains(conn.queries[0], "INTERVAL 90 DAY") {
			t.Errorf("ori_clicks TTL missing default 90 DAY: %s", conn.queries[0])
		}
		if !strings.Contains(conn.queries[5], "INTERVAL 30 DAY") {
			t.Errorf("ori_link_hourly_agg TTL missing default 30 DAY: %s", conn.queries[5])
		}
	})

	t.Run("PurgeLink skips invalid inputs and canceled context without side effects", func(t *testing.T) {
		conn := &fakeExecConn{}
		if err := PurgeLink(ctx, nil, 7, 10); err != nil {
			t.Fatalf("PurgeLink(nil): %v", err)
		}
		if err := PurgeLink(ctx, conn, 0, 10); err != nil {
			t.Fatalf("PurgeLink(tenantID=0): %v", err)
		}
		if err := PurgeLink(ctx, conn, 7, 0); err != nil {
			t.Fatalf("PurgeLink(linkID=0): %v", err)
		}
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if err := PurgeLink(canceledCtx, conn, 7, 10); !errors.Is(err, context.Canceled) {
			t.Fatalf("PurgeLink(canceled) = %v, want context.Canceled", err)
		}
		if len(conn.queries) != 0 {
			t.Fatalf("exec queries = %d, want 0", len(conn.queries))
		}
	})

	t.Run("PurgeLink filters by tenant_id prefix and uses matching async delete settings", func(t *testing.T) {
		conn := &fakeExecConn{}
		if err := PurgeLink(ctx, conn, 7, 42); err != nil {
			t.Fatalf("PurgeLink(7, 42): %v", err)
		}
		if len(conn.queries) != 2 {
			t.Fatalf("exec queries = %d, want 2", len(conn.queries))
		}
		if !strings.Contains(conn.queries[0], "DELETE FROM ori_clicks") ||
			!strings.Contains(conn.queries[0], "WHERE tenant_id = ? AND link_id = ?") ||
			!strings.Contains(conn.queries[0], "lightweight_deletes_sync = 0") ||
			strings.Contains(conn.queries[0], "mutations_sync") {
			t.Errorf("query[0] = %q", conn.queries[0])
		}
		if len(conn.args[0]) != 2 || conn.args[0][0] != int64(7) || conn.args[0][1] != int64(42) {
			t.Errorf("args[0] = %v, want [7 42]", conn.args[0])
		}
		if !strings.Contains(conn.queries[1], "ALTER TABLE ori_link_hourly_agg DELETE") ||
			!strings.Contains(conn.queries[1], "WHERE tenant_id = ? AND link_id = ?") ||
			!strings.Contains(conn.queries[1], "mutations_sync = 0") {
			t.Errorf("query[1] = %q", conn.queries[1])
		}
		if len(conn.args[1]) != 2 || conn.args[1][0] != int64(7) || conn.args[1][1] != int64(42) {
			t.Errorf("args[1] = %v, want [7 42]", conn.args[1])
		}
	})
}
