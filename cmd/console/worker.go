/*
worker 是 console 的后台任务模式：
作为纯组合根按垂直特性装配各 WorkerModule（核心清理、手机号 OTP 清理、异步风控、Webhook、
异步邀请邮件与点击统计维护），并按 WORKER_ADDR 可选暴露运维端口。
*/

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/analytics"
	"ori/internal/analytics/olap"
	"ori/internal/audit/auditpg"
	"ori/internal/bulkimport"
	"ori/internal/console/consolepg"
	"ori/internal/identity"
	"ori/internal/identity/identitypg"
	"ori/internal/link/domainjob"
	"ori/internal/link/linkmetrics"
	"ori/internal/platform/buildinfo"
	"ori/internal/platform/events"
	"ori/internal/platform/httpx"
	"ori/internal/platform/job"
	"ori/internal/platform/job/jobpg"
	"ori/internal/platform/logx"
	"ori/internal/platform/pgdb"
	"ori/internal/platform/redisdb"
	"ori/internal/platform/tracex"
	"ori/internal/risk"
	"ori/internal/webhook"
)

const (
	cleanupBatchLimit          = 500
	maxCleanupBatchesPerTick   = 40
	purgeStatsBatchLimit       = 500
	maxPurgeStatsBatchesPerRun = 20
	purgeStatsDeferDelay       = 100 * time.Millisecond
	partitionMonthsAhead       = 2
	workerStartupTimeout       = 10 * time.Second
)

// drainCleanupBatches 在单次周期 tick 内连续分批清理，直到返回不足 batchLimit 行或达到批数上限。
func drainCleanupBatches(ctx context.Context, batchLimit, maxBatches int, fn func(context.Context, int) (int64, error)) (int64, error) {
	var total int64
	for range maxBatches {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		n, err := fn(ctx, batchLimit)
		total += n
		if err != nil {
			return total, err
		}
		if n < int64(batchLimit) {
			break
		}
	}
	return total, nil
}

func runWorker(cliOpts workerCLIOptions) error {
	cfg, err := loadWorkerConfig(cliOpts.configPath)
	if err != nil {
		return err
	}
	info := buildinfo.Current()
	env := strings.TrimSpace(os.Getenv("ORI_ENV"))
	logger, levelVar := logx.New(os.Stdout, logx.Options{
		Format:  cfg.LogFormat,
		Level:   cfg.LogLevel,
		Service: "console-worker",
		Version: info.Version,
		Commit:  info.Commit,
		Env:     env,
	})
	slog.SetDefault(logger)
	redisdb.SetLogger(logger)
	logger.Info("starting console-worker",
		"build_time", info.BuildTime,
		"go_version", info.GoVersion,
	)

	initCtx, initCancel := context.WithTimeout(context.Background(), 5*time.Second)
	shutdownTracing, tracingEnabled, err := tracex.Init(initCtx, tracex.Options{
		ServiceName:    "console-worker",
		ServiceVersion: info.Version,
		Environment:    env,
		Endpoint:       cfg.Tracing.Endpoint,
		SampleRate:     cfg.Tracing.SampleRate,
		Logger:         logger,
	})
	initCancel()
	if err != nil {
		return fmt.Errorf("init tracing: %w", err)
	}
	defer func() {
		traceCtx, traceCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer traceCancel()
		if err := shutdownTracing(traceCtx); err != nil {
			logger.Error("shutdown tracing", "err", err)
		}
	}()
	if tracingEnabled {
		logger.Info("tracing enabled", "endpoint", logx.RedactURL(cfg.Tracing.Endpoint), "sample_rate", cfg.Tracing.SampleRate)
	} else {
		logger.Info("tracing disabled: tracing.endpoint / OTEL_EXPORTER_OTLP_ENDPOINT is not set")
	}

	poolCfg := cfg.Pool
	poolCfg.ApplicationName = "ori-worker"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	db, err := pgdb.Open(ctx, cfg.DatabaseURL, poolCfg)
	cancel()
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer func() { _ = db.Close() }()
	logger.Info("connected to postgres")

	registry := prometheus.NewRegistry()
	startupDegraded := registerWorkerStartupDegradedGauge(registry)
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewDBStatsCollector(db, "ori"),
		httpx.NewBuildInfoCollector("console-worker", info.Version, info.Commit, info.GoVersion),
		httpx.NewLogLevelCollector(levelVar),
	)

	storeFeatures := cfg.StoreFeatures()
	enabledFeatures, disabledFeatures := storeFeatures.enabledDisabled(cfg.RedisURL != "")
	if cfg.Features.Analytics && cfg.OLAP.KafkaEnabled() && cfg.OLAP.ClickHouseEnabled() {
		enabledFeatures = append(enabledFeatures, "analytics_olap")
	}
	logger.Info("worker features configured", "enabled_features", enabledFeatures, "disabled_features", disabledFeatures)

	pgStore := newConfiguredPostgresStore(db, storeFeatures)
	bulkImportStore := newConfiguredBulkImportStore(db, storeFeatures)
	identityStore := identitypg.NewStore(db)
	jobStore := jobpg.NewStore(db)
	auditStore := auditpg.NewStore(db)
	idemStore := consolepg.NewIdempotencyStore(db)
	analyticsStore := analytics.NewStore(db, analytics.WithEnabled(cfg.Features.Analytics))
	whStore := webhook.NewStore(db)
	metricsStore := linkmetrics.New(pgStore, registry)
	var banner risk.LinkBanner = metricsStore
	var domainCache domainjob.DomainCacheInvalidator
	cachedStore, rdb, closeRedis, err := openRedisCache(cfg.RedisURL, metricsStore, registry, cfg.CacheFetchTimeout, logger)
	if err != nil {
		return err
	}
	defer closeRedis()
	if cachedStore != nil {
		banner = cachedStore
		domainCache = cachedStore
	}
	var eventPublisher events.Publisher = events.NoopPublisher{}
	if rdb != nil {
		eventPublisher = events.NewRedisPublisher(rdb, registry)
	}

	var (
		olapConsumer *olap.Consumer
		olapPurge    func(ctx context.Context, tenantID, linkID int64) error
	)
	if cfg.Features.Analytics && cfg.OLAP.KafkaEnabled() && cfg.OLAP.ClickHouseEnabled() {
		chCtx, chCancel := context.WithTimeout(context.Background(), 5*time.Second)
		chConn, err := olap.Open(chCtx, cfg.OLAP.ClickHouseURL)
		chCancel()
		if err != nil {
			return fmt.Errorf("connect clickhouse for worker: %w", err)
		}
		defer func() { _ = chConn.Close() }()

		schemaCtx, schemaCancel := context.WithTimeout(context.Background(), workerStartupTimeout)
		err = olap.EnsureSchema(schemaCtx, chConn, cfg.StatsRetentionDays, cfg.HourlyStatsRetentionDays)
		schemaCancel()
		if err != nil {
			return fmt.Errorf("ensure clickhouse schema: %w", err)
		}

		kafkaCtx, kafkaCancel := context.WithTimeout(context.Background(), 5*time.Second)
		olapConsumer, err = olap.NewConsumer(kafkaCtx, chConn, olap.ConsumerOptions{
			Brokers:         cfg.OLAP.KafkaBrokers,
			Topic:           cfg.OLAP.KafkaTopic,
			Group:           cfg.OLAP.KafkaConsumerGroup,
			BatchSize:       cfg.OLAP.BatchSize,
			FlushInterval:   cfg.OLAP.FlushInterval,
			ShutdownTimeout: cfg.ShutdownTimeout,
			Logger:          logger,
			Registry:        registry,
		})
		kafkaCancel()
		if err != nil {
			return fmt.Errorf("init olap kafka consumer: %w", err)
		}
		/*
			LIFO 顺序位于 chConn.Close 之前，保证早期初始化失败退出时先关闭消费组再关 ClickHouse；
			正常路径下 olapConsumer.Run 内部已幂等 Close。
		*/
		defer olapConsumer.Close()
		olapPurge = func(ctx context.Context, tenantID, linkID int64) error {
			return olap.PurgeLink(ctx, chConn, tenantID, linkID)
		}
		logger.Info("analytics_olap_worker enabled",
			"brokers", cfg.OLAP.KafkaBrokers,
			"topic", cfg.OLAP.KafkaTopic,
			"group", cfg.OLAP.KafkaConsumerGroup,
			"clickhouse_url", logx.RedactURL(cfg.OLAP.ClickHouseURL),
			"batch_size", cfg.OLAP.BatchSize,
			"flush_interval", cfg.OLAP.FlushInterval,
		)
	}

	assembled, err := assembleWorkerModules(
		logger,
		coreWorkerModule{
			store:    pgStore,
			identity: identityStore,
			tenantPurgeSteps: []TenantPurgeStep{
				{Name: "identity", PurgeBatch: identityStore.PurgeTenantBatch},
				{Name: "webhooks", PurgeBatch: whStore.PurgeTenantBatch},
				{Name: "bulk_import", PurgeBatch: bulkImportStore.PurgeTenantBatch},
				{Name: "links", PurgeBatch: pgStore.PurgeTenantBatch},
				{Name: "idempotency", PurgeBatch: idemStore.PurgeTenantBatch},
			},
			jobs:                 jobStore,
			idempotency:          idemStore,
			audit:                auditStore,
			cleanupInterval:      cfg.CleanupInterval,
			sessionRetention:     cfg.RetentionShort,
			doneJobRetention:     cfg.RetentionShort,
			deadJobRetention:     cfg.RetentionLong,
			trashedLinkRetention: cfg.RetentionLong,
			invitationRetention:  cfg.RetentionLong,
			auditRetentionDays:   cfg.AuditRetentionDays,
		},
		otpWorkerModule{
			cleaner:         identityStore,
			cleanupInterval: cfg.CleanupInterval,
			retention:       identity.DefaultOTPRetention,
		},
		riskWorkerModule{
			enabled:         cfg.Features.RiskScan,
			banner:          banner,
			redisClient:     rdb,
			events:          eventPublisher,
			registry:        registry,
			fetchTimeout:    cfg.RiskFetchTimeout,
			allowedPorts:    cfg.OutboundAllowedPorts,
			allowTestHosts:  cliOpts.allowTestHosts,
			allowedHosts:    cfg.RiskAllowedHosts,
			blockedHosts:    cfg.RiskBlockedHosts,
			blockedKeywords: cfg.RiskBlockedKeywords,
			hostRateLimit:   cfg.RiskHostRateLimit,
			feeds:           cfg.RiskFeeds,
			gsb:             cfg.RiskGSB,
			llm:             cfg.RiskLLM,
			logger:          logger,
		},
		webhookWorkerModule{
			secretKey:              cfg.WebhookSecretKey,
			store:                  whStore,
			events:                 eventPublisher,
			timeout:                cfg.WebhookTimeout,
			allowedPorts:           cfg.OutboundAllowedPorts,
			allowTestHosts:         cliOpts.allowTestHosts,
			hostRateLimit:          cfg.WebhookHostRateLimit,
			retryBaseDelay:         cfg.WebhookRetryBaseDelay,
			retryMaxDelay:          cfg.WebhookRetryMaxDelay,
			maxConsecutiveFailures: cfg.WebhookMaxConsecutiveFailures,
			cleanupInterval:        cfg.CleanupInterval,
			retention:              cfg.RetentionShort,
			registry:               registry,
			logger:                 logger,
		},
		emailWorkerModule{
			smtp:             cfg.SMTP,
			store:            identityStore,
			consolePublicURL: cfg.ConsolePublicURL,
			logger:           logger,
		},
		analyticsWorkerModule{
			enabled:             cfg.Features.Analytics,
			store:               analyticsStore,
			olapPurge:           olapPurge,
			cleanupInterval:     cfg.CleanupInterval,
			retentionDays:       cfg.StatsRetentionDays,
			hourlyRetentionDays: cfg.HourlyStatsRetentionDays,
		},
		bulkImportWorkerModule{
			store:           bulkImportStore,
			events:          eventPublisher,
			cleanupInterval: cfg.CleanupInterval,
			staleTimeout:    bulkimport.DefaultStaleTimeout,
			retention:       cfg.RetentionLong,
			registry:        registry,
			logger:          logger,
		},
		demoWorkerModule{
			db:               db,
			rdb:              rdb,
			resetInterval:    cfg.DemoResetInterval,
			webhookSecretKey: cfg.WebhookSecretKey,
			logger:           logger,
		},
		domainVerifyWorkerModule{
			store:  pgStore,
			cache:  domainCache,
			events: eventPublisher,
			logger: logger,
		},
	)
	if err != nil {
		return fmt.Errorf("assemble worker modules: %w", err)
	}

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), workerStartupTimeout)
	runWorkerStartup(context.Background(), startupCtx, assembled, startupDegraded, logger)
	cancelStartup()

	runner := job.New(jobStore, assembled.handlers, logger, registry, job.Options{
		Concurrency:     cfg.Concurrency,
		MaxPerTenant:    cfg.MaxPerTenant,
		PollInterval:    cfg.PollInterval,
		LeaseDuration:   cfg.LeaseDuration,
		JobTimeout:      cfg.JobTimeout,
		ReapInterval:    cfg.ReapInterval,
		ShutdownTimeout: cfg.ShutdownTimeout,
		PeriodicTasks:   assembled.periodic,
	})

	var (
		opsSrv  *httpx.Server
		stopOps func(context.Context) error
	)
	if cfg.Addr != "" {
		opsSrv = httpx.New(logger, cfg.RequestTimeout, registry)
		opsSrv.SetReadiness(httpx.ReadyCheck{Name: "postgres", Ping: db.PingContext})
		_, stopOps, err = httpx.StartOpsServer(cfg.Addr, opsSrv.Handler(nil), logger)
		if err != nil {
			return err
		}
	}

	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// 收到第一次信号后立即恢复默认信号处理，同时将运维口 /readyz 翻为 503 摘流；
	// 保持 /healthz 与 /metrics 在 worker 排空窗口内持续存活，直到任务与 OLAP 全部收敛后再关闭运维端口。
	go func() {
		<-signalCtx.Done()
		stop()
		if opsSrv != nil {
			opsSrv.SetDraining()
		}
	}()

	if cfg.PprofAddr != "" {
		_, stopPprof, err := httpx.StartDebugServer(cfg.PprofAddr, logger, levelVar)
		if err != nil {
			if stopOps != nil {
				opsCtx, opsCancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = stopOps(opsCtx)
				opsCancel()
			}
			return err
		}
		defer stopPprof()
	}

	runCtx, cancelRun := context.WithCancel(signalCtx)
	defer cancelRun()

	var (
		olapErrCh chan error
		olapDone  bool
	)
	if olapConsumer != nil {
		olapErrCh = make(chan error, 1)
		olapDone = true
		go func() {
			err := olapConsumer.Run(runCtx)
			if err != nil {
				cancelRun()
			}
			olapErrCh <- err
		}()
	}

	runErr := runner.Run(runCtx)
	cancelRun()
	stop()
	if opsSrv != nil {
		opsSrv.SetDraining()
	}

	var olapErr error
	if olapDone {
		olapErr = <-olapErrCh
	}
	var opsErr error
	if stopOps != nil {
		opsCtx, opsCancel := context.WithTimeout(context.Background(), 5*time.Second)
		opsErr = stopOps(opsCtx)
		opsCancel()
	}
	return errors.Join(runErr, olapErr, opsErr)
}

func registerWorkerStartupDegradedGauge(registry prometheus.Registerer) prometheus.Gauge {
	g := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "ori_worker_startup_degraded",
		Help: "1 if worker startup hooks failed and worker started in degraded mode, 0 otherwise.",
	})
	g.Set(0)
	if registry != nil {
		registry.MustRegister(g)
	}
	return g
}

func runWorkerStartup(parentCtx, startupCtx context.Context, assembled assembledWorker, degraded prometheus.Gauge, logger *slog.Logger) {
	startupErr := assembled.runStartup(startupCtx)
	if startupErr == nil {
		if degraded != nil {
			degraded.Set(0)
		}
		return
	}
	if parentCtx.Err() != nil {
		return
	}
	if degraded != nil {
		degraded.Set(1)
	}
	if logger != nil {
		logger.Error("worker startup hooks failed; continuing in degraded mode", "err", startupErr)
	}
}
