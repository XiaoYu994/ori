package olap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"

	"ori/internal/analytics/click"
	"ori/internal/analytics/clickkafka"
	"ori/internal/link"
	"ori/internal/platform/logx"
)

const (
	defaultConsumerBatchSize        = 5000
	defaultConsumerFlushInterval    = 2 * time.Second
	defaultConsumerRetryBaseDelay   = 200 * time.Millisecond
	defaultConsumerRetryMaxDelay    = 5 * time.Second
	defaultConsumerShutdownTimeout  = 10 * time.Second
	defaultConsumerErrorLogInterval = 10 * time.Second
	maxClickDimensionValueBytes     = 255

	ingestedMetricName      = "ori_olap_ingested_clicks_total"
	flushDurationMetricName = "ori_olap_flush_duration_seconds"

	ingestResultSuccess   = "success"
	ingestResultError     = "error"
	ingestResultMalformed = "malformed"

	insertClicksSQL = `INSERT INTO ori_clicks (
    tenant_id, link_id, ts, day, is_bot,
    referrer, device, os, browser, country, trigger,
    visitor_hash, has_visitor
)`
)

type consumerKafkaClient interface {
	PollRecords(ctx context.Context, maxPollRecords int) kgo.Fetches
	CommitUncommittedOffsets(ctx context.Context) error
	Ping(ctx context.Context) error
	Close()
}

type clickBatchWriter interface {
	WriteClicks(ctx context.Context, clicks []click.Click) error
}

type chClickWriter struct {
	conn driver.Conn
	now  func() time.Time
}

func (w chClickWriter) WriteClicks(ctx context.Context, clicks []click.Click) error {
	if len(clicks) == 0 {
		return nil
	}
	batch, err := w.conn.PrepareBatch(ctx, insertClicksSQL)
	if err != nil {
		return fmt.Errorf("olap: prepare click batch: %w", err)
	}
	defer func() { _ = batch.Close() }()

	nowUTC := time.Now().UTC()
	if w.now != nil {
		nowUTC = w.now().UTC()
	}
	maxFutureAt := nowUTC.Add(5 * time.Minute)

	for _, c := range clicks {
		if c.TenantID <= 0 || c.LinkID <= 0 {
			continue
		}
		at := c.At.UTC()
		if at.IsZero() || at.After(maxFutureAt) {
			at = nowUTC
		}
		day := link.DayStart(at)

		var (
			isBot       uint8
			referrer    string
			device      string
			osName      string
			browser     string
			country     string
			trigger     string
			visitorHash []byte
			hasVisitor  uint8
		)
		if c.IsBot {
			isBot = 1
			device = click.DeviceBot
		} else {
			referrer = sanitizeDimValue(c.Referrer)
			device = sanitizeDimValue(c.Device)
			osName = sanitizeDimValue(c.OS)
			browser = sanitizeDimValue(c.Browser)
			country = sanitizeDimValue(c.Country)
			trigger = sanitizeDimValue(c.Trigger)
			if len(c.VisitorHash) == click.VisitorHashBytes {
				visitorHash = c.VisitorHash
				hasVisitor = 1
			}
		}

		if err := batch.Append(
			c.TenantID,
			c.LinkID,
			at,
			day,
			isBot,
			referrer,
			device,
			osName,
			browser,
			country,
			trigger,
			visitorHash,
			hasVisitor,
		); err != nil {
			return fmt.Errorf("olap: append click batch: %w", err)
		}
	}

	if batch.Rows() == 0 {
		return nil
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("olap: send click batch: %w", err)
	}
	return nil
}

func sanitizeDimValue(v string) string {
	if v == "" || len(v) > maxClickDimensionValueBytes || !utf8.ValidString(v) {
		return ""
	}
	return v
}

// ConsumerOptions 配置 Kafka -> ClickHouse 攒批消费者。
type ConsumerOptions struct {
	Brokers         []string
	Topic           string
	Group           string
	BatchSize       int
	FlushInterval   time.Duration
	RetryBaseDelay  time.Duration
	RetryMaxDelay   time.Duration
	ShutdownTimeout time.Duration
	Logger          *slog.Logger
	Registry        prometheus.Registerer
}

/*
Consumer 以消费组模式订阅 Kafka 点击主题，按 BatchSize 或 FlushInterval 攒批后单次列式写入 ClickHouse，
确认落盘后才显式提交偏移量（At-Least-Once）。

单条畸形 JSON 会记日志并计入 malformed 指标后跳过，防止毒丸消息卡死整个分区；
ClickHouse 写入失败时按指数退避重试且绝不提交位点，停机时先排空已拉取缓冲再关闭 Kafka 客户端。
*/
type Consumer struct {
	client               consumerKafkaClient
	writer               clickBatchWriter
	batchSize            int
	flushInterval        time.Duration
	retryBaseDelay       time.Duration
	retryMaxDelay        time.Duration
	shutdownTimeout      time.Duration
	logger               *slog.Logger
	fetchErrThrottle     *logx.Throttler
	writeErrThrottle     *logx.Throttler
	malformedErrThrottle *logx.Throttler
	commitErrThrottle    *logx.Throttler
	ingested             *prometheus.CounterVec
	flushDuration        prometheus.Histogram
	closeOnce            sync.Once
}

// NewConsumer 构造 Kafka -> ClickHouse 消费者并在启动期 Ping Kafka Broker（fail-fast）。
func NewConsumer(ctx context.Context, conn driver.Conn, opts ConsumerOptions) (*Consumer, error) {
	if conn == nil {
		return nil, errors.New("olap: clickhouse conn is nil")
	}
	if len(opts.Brokers) == 0 {
		return nil, errors.New("olap: kafka brokers must not be empty")
	}
	if opts.Topic == "" {
		return nil, errors.New("olap: kafka topic must not be empty")
	}
	if opts.Group == "" {
		return nil, errors.New("olap: kafka consumer group must not be empty")
	}

	cl, err := kgo.NewClient(
		kgo.SeedBrokers(opts.Brokers...),
		kgo.ConsumerGroup(opts.Group),
		kgo.ConsumeTopics(opts.Topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.AllowAutoTopicCreation(),
		kgo.DisableAutoCommit(),
	)
	if err != nil {
		return nil, fmt.Errorf("olap: init kafka consumer: %w", err)
	}
	if err := cl.Ping(ctx); err != nil {
		cl.Close()
		return nil, fmt.Errorf("olap: ping kafka broker: %w", err)
	}
	return newConsumerWithDeps(cl, chClickWriter{conn: conn}, opts), nil
}

func newConsumerWithDeps(client consumerKafkaClient, writer clickBatchWriter, opts ConsumerOptions) *Consumer {
	if opts.BatchSize <= 0 {
		opts.BatchSize = defaultConsumerBatchSize
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = defaultConsumerFlushInterval
	}
	if opts.RetryBaseDelay <= 0 {
		opts.RetryBaseDelay = defaultConsumerRetryBaseDelay
	}
	if opts.RetryMaxDelay < opts.RetryBaseDelay {
		opts.RetryMaxDelay = max(defaultConsumerRetryMaxDelay, opts.RetryBaseDelay)
	}
	if opts.ShutdownTimeout <= 0 {
		opts.ShutdownTimeout = defaultConsumerShutdownTimeout
	}

	ingested := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: ingestedMetricName,
		Help: "Click events ingested by the OLAP ClickHouse consumer, by result.",
	}, []string{"result"})
	ingested.WithLabelValues(ingestResultSuccess)
	ingested.WithLabelValues(ingestResultError)
	ingested.WithLabelValues(ingestResultMalformed)

	flushDuration := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    flushDurationMetricName,
		Help:    "Duration of ClickHouse click batch flushes in seconds.",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	})
	if opts.Registry != nil {
		opts.Registry.MustRegister(ingested, flushDuration)
	}

	return &Consumer{
		client:               client,
		writer:               writer,
		batchSize:            opts.BatchSize,
		flushInterval:        opts.FlushInterval,
		retryBaseDelay:       opts.RetryBaseDelay,
		retryMaxDelay:        opts.RetryMaxDelay,
		shutdownTimeout:      opts.ShutdownTimeout,
		logger:               opts.Logger,
		fetchErrThrottle:     logx.NewThrottler(defaultConsumerErrorLogInterval),
		writeErrThrottle:     logx.NewThrottler(defaultConsumerErrorLogInterval),
		malformedErrThrottle: logx.NewThrottler(defaultConsumerErrorLogInterval),
		commitErrThrottle:    logx.NewThrottler(defaultConsumerErrorLogInterval),
		ingested:             ingested,
		flushDuration:        flushDuration,
	}
}

// Close 关闭底层 Kafka 消费组客户端（幂等安全）。
func (c *Consumer) Close() {
	c.closeOnce.Do(func() {
		c.client.Close()
	})
}

// Run 持续拉取 Kafka 消息、攒批写入 ClickHouse 并提交位点，直到 ctx 取消并排空已拉取缓冲。
func (c *Consumer) Run(ctx context.Context) error {
	defer c.Close()

	buf := make([]click.Click, 0, c.batchSize)
	var (
		uncommitted   int
		polledInBatch int
		flushDeadline time.Time
	)

	drainAndFlush := func() error {
		if len(buf) == 0 && uncommitted == 0 {
			return nil
		}
		drainCtx, cancel := context.WithTimeout(context.Background(), c.shutdownTimeout)
		defer cancel()
		written, committed, err := c.flushAndCommit(drainCtx, buf)
		if written {
			clear(buf)
			buf = buf[:0]
			polledInBatch = 0
		}
		if committed {
			clear(buf)
			buf = buf[:0]
			polledInBatch = 0
			uncommitted = 0
			flushDeadline = time.Time{}
		}
		return err
	}

	/*
		flushCurrent 提交当前批次：
		1. 若 ClickHouse 已写盘成功但随后因 ctx 取消导致位点提交中断，立刻清空 buf，
		   确保 drainAndFlush 只补提交偏移量而绝不重复写入 ClickHouse；
		2. 若仅位点提交瞬时失败（committed=false），清空已落盘的 buf 避免重复写，
		   同时保留 uncommitted > 0 并将 flushDeadline 推后一个刷盘窗口，由下一窗口或停机排空补提交位点且不空转。
	*/
	flushCurrent := func() (stopped bool, err error) {
		written, committed, flushErr := c.flushAndCommit(ctx, buf)
		if written {
			clear(buf)
			buf = buf[:0]
		}
		if flushErr != nil {
			if ctx.Err() != nil {
				if drainErr := drainAndFlush(); drainErr != nil && c.logger != nil {
					c.logger.Error("olap consumer drain flush failed", "err", drainErr, "buffered_clicks", len(buf))
				}
				return true, nil
			}
			return false, flushErr
		}
		polledInBatch = 0
		if committed {
			clear(buf)
			buf = buf[:0]
			uncommitted = 0
			flushDeadline = time.Time{}
		} else {
			flushDeadline = time.Now().Add(c.flushInterval)
		}
		return false, nil
	}

	for {
		if ctx.Err() != nil {
			if err := drainAndFlush(); err != nil && c.logger != nil {
				c.logger.Error("olap consumer drain flush failed", "err", err, "buffered_clicks", len(buf))
			}
			return nil
		}

		// 已到刷盘窗口时先刷盘，避免低流量积压。
		if (len(buf) > 0 || uncommitted > 0) && !flushDeadline.IsZero() && !time.Now().Before(flushDeadline) {
			stopped, err := flushCurrent()
			if err != nil {
				return err
			}
			if stopped {
				return nil
			}
			continue
		}

		remaining := max(1, c.batchSize-len(buf))
		pollCtx := ctx
		var pollCancel context.CancelFunc
		if len(buf) > 0 || uncommitted > 0 {
			wait := time.Until(flushDeadline)
			if wait <= 0 {
				continue
			}
			pollCtx, pollCancel = context.WithTimeout(ctx, wait)
		}

		fetches := c.client.PollRecords(pollCtx, remaining)
		if pollCancel != nil {
			pollCancel()
		}

		if fetches.IsClientClosed() {
			if err := drainAndFlush(); err != nil && c.logger != nil {
				c.logger.Error("olap consumer drain flush on close failed", "err", err)
			}
			return nil
		}

		hadNonTimeoutErr := false
		fetches.EachError(func(topic string, partition int32, err error) {
			if errors.Is(err, context.DeadlineExceeded) || (errors.Is(err, context.Canceled) && ctx.Err() != nil) {
				return
			}
			hadNonTimeoutErr = true
			if c.logger != nil {
				if allowed, suppressed := c.fetchErrThrottle.Allow(); allowed {
					attrs := []any{"topic", topic, "partition", partition, "err", err}
					if suppressed > 0 {
						attrs = append(attrs, "suppressed", suppressed)
					}
					c.logger.WarnContext(ctx, "olap kafka fetch error", attrs...)
				}
			}
		})

		fetches.EachRecord(func(rec *kgo.Record) {
			if flushDeadline.IsZero() {
				flushDeadline = time.Now().Add(c.flushInterval)
			}
			uncommitted++
			polledInBatch++
			ev, err := clickkafka.DecodeClick(rec.Value)
			if err != nil {
				c.ingested.WithLabelValues(ingestResultMalformed).Inc()
				if c.logger != nil {
					if allowed, suppressed := c.malformedErrThrottle.Allow(); allowed {
						attrs := []any{
							"topic", rec.Topic,
							"partition", rec.Partition,
							"offset", rec.Offset,
							"err", err,
						}
						if suppressed > 0 {
							attrs = append(attrs, "suppressed", suppressed)
						}
						c.logger.WarnContext(ctx, "skip malformed click event", attrs...)
					}
				}
				return
			}
			buf = append(buf, ev)
		})

		if len(buf) >= c.batchSize || polledInBatch >= c.batchSize || ((len(buf) > 0 || uncommitted > 0) && !flushDeadline.IsZero() && !time.Now().Before(flushDeadline)) {
			stopped, err := flushCurrent()
			if err != nil {
				return err
			}
			if stopped {
				return nil
			}
			continue
		}

		if hadNonTimeoutErr && fetches.NumRecords() == 0 {
			if !sleepWithContext(ctx, c.retryBaseDelay) {
				if err := drainAndFlush(); err != nil && c.logger != nil {
					c.logger.Error("olap consumer drain flush failed", "err", err)
				}
				return nil
			}
		}
	}
}

/*
flushAndCommit 先将合法点击批量写入 ClickHouse（失败指数退避重试，绝不提前提交位点），
写入成功后才提交当前未提交偏移量；返回的 written 指示本次 clicks 是否已落盘，committed 指示
偏移量提交是否成功，供调用方在瞬时提交失败或停机排空时只补提交位点而不重复写盘。

单次已发出的 WriteClicks 与 CommitUncommittedOffsets 使用 context.WithoutCancel 搭配 shutdownTimeout 上限，
防止优雅停机信号恰好打在 ClickHouse batch.Send() 已发出数据、尚未收到 EndOfStream ACK 的窗口内，
导致客户端提前断开误判失败并在排空阶段通过新连接重复写入同一批次。
*/
func (c *Consumer) flushAndCommit(ctx context.Context, clicks []click.Click) (written, committed bool, err error) {
	if len(clicks) > 0 {
		delay := c.retryBaseDelay
		for attempt := 1; ; attempt++ {
			if err := ctx.Err(); err != nil {
				return false, false, err
			}
			start := time.Now()
			writeCtx, cancelWrite := attemptContext(ctx, c.shutdownTimeout)
			err := c.writer.WriteClicks(writeCtx, clicks)
			cancelWrite()
			if err == nil {
				c.flushDuration.Observe(time.Since(start).Seconds())
				c.ingested.WithLabelValues(ingestResultSuccess).Add(float64(len(clicks)))
				written = true
				break
			}
			c.ingested.WithLabelValues(ingestResultError).Add(float64(len(clicks)))
			if c.logger != nil {
				if allowed, suppressed := c.writeErrThrottle.Allow(); allowed {
					attrs := []any{
						"attempt", attempt,
						"batch_size", len(clicks),
						"retry_in", delay,
						"err", err,
					}
					if suppressed > 0 {
						attrs = append(attrs, "suppressed", suppressed)
					}
					c.logger.ErrorContext(ctx, "olap clickhouse batch write failed; retrying without committing offsets", attrs...)
				}
			}
			if !sleepWithContext(ctx, delay) {
				return false, false, ctx.Err()
			}
			delay = min(delay*2, c.retryMaxDelay)
		}
	}

	commitCtx, cancelCommit := attemptContext(ctx, c.shutdownTimeout)
	err = c.client.CommitUncommittedOffsets(commitCtx)
	cancelCommit()
	if err != nil {
		if ctx.Err() != nil {
			return written, false, ctx.Err()
		}
		// 写入 ClickHouse 已成功，仅提交位点失败：保留 uncommitted 交由下一窗口或停机排空重试提交，不阻塞主循环。
		if c.logger != nil {
			if allowed, suppressed := c.commitErrThrottle.Allow(); allowed {
				attrs := []any{"err", err}
				if suppressed > 0 {
					attrs = append(attrs, "suppressed", suppressed)
				}
				c.logger.WarnContext(ctx, "olap commit kafka offsets failed after clickhouse write", attrs...)
			}
		}
		return written, false, nil
	}
	return written, true, nil
}

/*
attemptContext 剥离外部停机取消信号、保留已有截止时间（或绑定 maxDur 上限），
保证已发出的单次 ClickHouse 写盘或位点提交能完成 ACK 而不超过停机总预算。
*/
func attemptContext(ctx context.Context, maxDur time.Duration) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(ctx)
	deadline := time.Now().Add(maxDur)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	return context.WithDeadline(base, deadline)
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
