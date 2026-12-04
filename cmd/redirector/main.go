/*
Command redirector 是公开短链跳转进程。

只提供 GET /r/{code}，并按可选 OPS_ADDR / redirector.ops_addr 决定 /healthz、/readyz 和 /metrics 是独立监听还是同端口挂载。
读 Redis 缓存，未命中回源 PostgreSQL，成功的 GET 异步记录点击。设了 redirector.pprof_addr 时另起一个回环监听提供 /debug/pprof/。
管理 API 和 API Key 鉴权在 cmd/console，本进程完全不引入管理、身份鉴权、风控与任务依赖。
*/
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/analytics/click"
	"ori/internal/analytics/clickkafka"
	"ori/internal/link/linkcache"
	"ori/internal/link/linkmetrics"
	"ori/internal/link/redirect"
	"ori/internal/platform/buildinfo"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
	"ori/internal/platform/pgdb"
	"ori/internal/platform/redisdb"
	"ori/internal/platform/tracex"
	"ori/internal/redirector"
)

var errUsage = errors.New("usage")

func main() {
	configPath, showVersion, ok, err := parseRedirectorArgs(os.Args[1:], os.Stderr)
	if !ok {
		if err != nil {
			if !errors.Is(err, errUsage) {
				_, _ = fmt.Fprintf(os.Stderr, "redirector: %v\n", err)
			}
			os.Exit(2)
		}
		return
	}
	if showVersion {
		_, _ = fmt.Fprintf(os.Stdout, "redirector %s\n", buildinfo.Current())
		return
	}
	// 逻辑都放在 run 里并返回 error，这样 run 里的 defer 才会执行。
	if err := run(configPath); err != nil {
		logx.NewFallback(os.Stderr, "redirector").Error("fatal", "err", err)
		os.Exit(1)
	}
}

func parseRedirectorArgs(args []string, stderr io.Writer) (string, bool, bool, error) {
	fs := flag.NewFlagSet("redirector", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configFlag := fs.String("config", "", "YAML 配置文件路径（覆盖 ORI_CONFIG）")
	versionFlag := fs.Bool("version", false, "输出构建版本信息并退出")
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, "用法:\n  redirector [--config FILE] [--version]\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", false, false, nil
		}
		return "", false, false, errUsage
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return "", false, false, errUsage
	}
	if *versionFlag {
		return "", true, true, nil
	}
	return strings.TrimSpace(*configFlag), false, true, nil
}

func run(configPath string) error {
	cfg, err := loadRedirectorConfig(configPath)
	if err != nil {
		return err
	}
	info := buildinfo.Current()
	env := strings.TrimSpace(os.Getenv("ORI_ENV"))
	logger, levelVar := logx.New(os.Stdout, logx.Options{
		Format:  cfg.LogFormat,
		Level:   cfg.LogLevel,
		Service: "redirector",
		Version: info.Version,
		Commit:  info.Commit,
		Env:     env,
	})
	slog.SetDefault(logger)
	redisdb.SetLogger(logger)
	logger.Info("starting redirector",
		"build_time", info.BuildTime,
		"go_version", info.GoVersion,
	)

	initCtx, initCancel := context.WithTimeout(context.Background(), 5*time.Second)
	shutdownTracing, tracingEnabled, err := tracex.Init(initCtx, tracex.Options{
		ServiceName:    "redirector",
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
	poolCfg.ApplicationName = "ori-redirector"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	db, err := pgdb.Open(ctx, cfg.DatabaseURL, poolCfg)
	cancel()
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer func() { _ = db.Close() }()
	logger.Info("connected to postgres")

	/*
		自建 Registry：每个进程自己暴露 /metrics，redirector 和 console 各自抓取。
		自建 Registry 默认是空的，Go 运行时、进程和连接池指标要单独注册。
	*/
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewDBStatsCollector(db, "ori"),
		httpx.NewBuildInfoCollector("redirector", info.Version, info.Commit, info.GoVersion),
		httpx.NewLogLevelCollector(levelVar),
	)

	pgStore := redirect.NewStore(db, redirect.WithAsyncCommit(cfg.Clicks.AsyncCommit))
	var store redirector.LinkStore = linkmetrics.NewReader(pgStore, registry)
	if cfg.RedisURL != "" {
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		rdb, err := redisdb.Open(ctx, cfg.RedisURL)
		cancel()
		if err != nil {
			return fmt.Errorf("connect redis: %w", err)
		}
		defer func() { _ = rdb.Close() }()
		logger.Info("connected to redis")

		/*
			组合顺序：HTTP -> linkcache.Reader（L1 本地近端 + L2 Redis）-> linkmetrics.Reader -> redirect.Store。
			指标装饰器贴着数据库，缓存命中不会计入存储耗时。
			cacheReader.Close 注册在 rdb.Close 之后，LIFO 顺序确保先退出 Pub/Sub 订阅协程再关闭 Redis 连接池。
		*/
		cacheReader := linkcache.NewReader(store, rdb, registry, linkcache.Options{
			MissConcurrency: cfg.CacheMissConcurrency,
			FetchTimeout:    cfg.CacheFetchTimeout,
			Logger:          logger,
			LocalCache: linkcache.LocalCacheOptions{
				Enabled:     cfg.LocalCache.Enabled,
				MaxEntries:  cfg.LocalCache.MaxEntries,
				PositiveTTL: cfg.LocalCache.PositiveTTL,
				NegativeTTL: cfg.LocalCache.NegativeTTL,
			},
		})
		defer cacheReader.Close()
		store = cacheReader
	} else {
		logger.Info("redis cache disabled: REDIS_URL is not set")
	}

	/*
		点击写出直接用 pgStore，不经过缓存，也不算进存储耗时。
		这个 defer 注册在 db.Close 和 rdb.Close 之后，run 返回时会先执行：
		先把缓冲里的点击写完，再关 Redis 和数据库。
		analytics 关闭时完全不启动 ClickRecorder，传递未装箱 nil 接口给 redirector。
	*/
	var (
		clicks      redirector.ClickRecorder
		visitorSalt []byte
		geoLookup   redirector.CountryLookup
	)
	if cfg.Features.Analytics {
		if cfg.GeoIP.MMDBPath != "" {
			resolver, err := redirector.OpenCountryMMDB(cfg.GeoIP.MMDBPath)
			if err != nil {
				return err
			}
			defer func() { _ = resolver.Close() }()
			geoLookup = resolver
			logger.Info("geoip mmdb loaded", "path", cfg.GeoIP.MMDBPath)
		}
		var clickStore click.Store = pgStore
		if cfg.OLAP.KafkaEnabled() {
			kafkaCtx, kafkaCancel := context.WithTimeout(context.Background(), 5*time.Second)
			producer, err := clickkafka.NewProducer(kafkaCtx, clickkafka.ProducerOptions{
				Brokers:  cfg.OLAP.KafkaBrokers,
				Topic:    cfg.OLAP.KafkaTopic,
				Logger:   logger,
				Registry: registry,
			})
			kafkaCancel()
			if err != nil {
				return fmt.Errorf("connect kafka for analytics: %w", err)
			}
			// LIFO：声明在 rec.Close 之前，确保停机先排空点击内存缓冲写入 Kafka 再关闭连接。
			defer producer.Close()
			clickStore = producer
			logger.Info("analytics_olap_kafka enabled",
				"brokers", cfg.OLAP.KafkaBrokers,
				"topic", cfg.OLAP.KafkaTopic,
			)
		}
		rec := click.New(clickStore, logger, registry, click.Options{
			Buffer:    cfg.Clicks.Buffer,
			BatchSize: cfg.Clicks.BatchSize,
			Shards:    cfg.Clicks.Shards,
			Interval:  cfg.Clicks.FlushInterval,
		})
		clicks = rec
		visitorSalt = []byte(cfg.VisitorSalt)
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
			defer cancel()
			if err := rec.Close(closeCtx); err != nil {
				logger.Error("close click recorder", "err", err)
			}
		}()
	} else {
		logger.Info("click analytics disabled: features.analytics=false")
	}

	var enabledFeatures, disabledFeatures []string
	if cfg.RedisURL != "" {
		enabledFeatures = append(enabledFeatures, "cache")
		if cfg.LocalCache.Enabled {
			enabledFeatures = append(enabledFeatures, "local_cache")
		} else {
			disabledFeatures = append(disabledFeatures, "local_cache")
		}
	} else {
		disabledFeatures = append(disabledFeatures, "cache", "local_cache")
	}
	if cfg.Features.Analytics {
		enabledFeatures = append(enabledFeatures, "analytics")
		if cfg.OLAP.KafkaEnabled() {
			enabledFeatures = append(enabledFeatures, "analytics_olap_kafka")
		}
	} else {
		disabledFeatures = append(disabledFeatures, "analytics")
	}
	logger.Info("redirector features configured",
		"enabled_features", enabledFeatures,
		"disabled_features", disabledFeatures,
	)

	sampleRate := cfg.AccessLogSampleRate
	srv := redirector.New(logger, store, cfg.RequestTimeout, registry, redirector.Options{
		Clicks:                 clicks,
		VisitorSalt:            visitorSalt,
		TrustProxyHeaders:      cfg.Proxy.TrustHeaders,
		TrustedProxyCIDRs:      cfg.Proxy.TrustedCIDRs,
		DefaultHosts:           cfg.PublicHosts,
		AccessLogSampleRate:    &sampleRate,
		AccessLogSlowThreshold: cfg.AccessLogSlowThreshold,
		GeoCountryHeader:       cfg.GeoIP.CountryHeader,
		GeoLookup:              geoLookup,
	})
	/*
		跳转进程的 /readyz 不探 PostgreSQL 和 Redis，走到这里（两边都连上了）就算就绪。
		Redis 挂了要降级查库，数据库挂了缓存命中的链接还能跳。
		这两个依赖是所有副本共用的，探针一失败就是全部副本同时被摘流量，
		降级会变成全站不可用。依赖故障看指标和告警。
	*/
	srv.SetReadiness()

	if cfg.PprofAddr != "" {
		_, stopPprof, err := httpx.StartDebugServer(cfg.PprofAddr, logger, levelVar)
		if err != nil {
			return err
		}
		defer stopPprof()
	}

	handler := srv.Routes()
	if cfg.OpsAddr != "" {
		_, stopOps, err := httpx.StartOpsServer(cfg.OpsAddr, srv.OpsHandler(), logger)
		if err != nil {
			return err
		}
		defer func() {
			opsCtx, opsCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer opsCancel()
			if err := stopOps(opsCtx); err != nil {
				logger.Error("shutdown ops server", "err", err)
			}
		}()
		handler = srv.RoutesBusiness()
	}

	/*
		ListenAndServe 收到信号后先摘流等待再 Shutdown；返回后 defer 先关闭独立运维端口、
		再关停 pprof、排空点击缓冲，最后关闭 Redis 和数据库。
	*/
	return httpx.ListenAndServe(handler, logger, httpx.ServeConfig{
		Addr:            cfg.Addr,
		RequestTimeout:  cfg.RequestTimeout,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
		OnShutdown:      srv.SetDraining,
	})
}
