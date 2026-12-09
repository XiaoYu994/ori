/*
serve 是 console 的 HTTP 模式：提供可选的 OIDC / GitHub OAuth 2.0 / 手机号 OTP 登录、短链增删改查、统计，
并按 CONSOLE_OPS_ADDR / console.ops_addr 决定 /healthz、/readyz 和 /metrics 是独立监听还是同端口挂载。
创建、修改、删除后维护 Redis 缓存，公开跳转在 redirector 进程里读同一份缓存。
密钥、租户和成员命令仍然走 admin.go 的路径，不加载 Redis。
*/
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"ori/internal/analytics"
	"ori/internal/analytics/olap"
	"ori/internal/audit/auditapi"
	"ori/internal/audit/auditpg"
	"ori/internal/bulkimport"
	"ori/internal/console"
	"ori/internal/console/consolepg"
	"ori/internal/demo"
	"ori/internal/identity"
	"ori/internal/identity/identityapi"
	"ori/internal/identity/identitypg"
	"ori/internal/identity/oauth"
	"ori/internal/link"
	"ori/internal/link/linkapi"
	"ori/internal/link/linkmetrics"
	"ori/internal/link/linkpg"
	"ori/internal/mcpserver/mcpapi"
	"ori/internal/platform/buildinfo"
	"ori/internal/platform/events"
	"ori/internal/platform/httpx"
	"ori/internal/platform/logx"
	"ori/internal/platform/pgdb"
	"ori/internal/platform/ratelimit/redisrl"
	"ori/internal/platform/redisdb"
	"ori/internal/platform/tracex"
	"ori/internal/platform/webmeta"
	"ori/internal/sse"
	"ori/internal/webhook"
)

func runServe(cliOpts serveCLIOptions) error {
	cfg, err := loadConsoleConfig(cliOpts.configPath)
	if err != nil {
		return err
	}
	info := buildinfo.Current()
	env := strings.TrimSpace(os.Getenv("ORI_ENV"))
	logger, levelVar := logx.New(os.Stdout, logx.Options{
		Format:  cfg.LogFormat,
		Level:   cfg.LogLevel,
		Service: "console",
		Version: info.Version,
		Commit:  info.Commit,
		Env:     env,
	})
	slog.SetDefault(logger)
	redisdb.SetLogger(logger)
	logger.Info("starting console",
		"build_time", info.BuildTime,
		"go_version", info.GoVersion,
	)

	initCtx, initCancel := context.WithTimeout(context.Background(), 5*time.Second)
	shutdownTracing, tracingEnabled, err := tracex.Init(initCtx, tracex.Options{
		ServiceName:    "console",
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
	poolCfg.ApplicationName = "ori-console"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	db, err := pgdb.Open(ctx, cfg.DatabaseURL, poolCfg)
	cancel()
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer func() { _ = db.Close() }()
	logger.Info("connected to postgres")

	if cfg.Demo.Enabled {
		seedCtx, cancelSeed := context.WithTimeout(context.Background(), 15*time.Second)
		seedRes, seedErr := demo.Seed(seedCtx, db, demo.SeedOptions{
			Reset:            false,
			WebhookSecretKey: cfg.WebhookSecretKey,
		})
		cancelSeed()
		if seedErr != nil {
			return fmt.Errorf("auto-seed demo data: %w", seedErr)
		}
		logger.Info("demo data ready", "already_seeded", seedRes.AlreadySeeded, "links", seedRes.LinksSeeded)
	}

	// 每个进程各自建 Registry，/metrics 只反映这个进程的指标。
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewDBStatsCollector(db, "ori"),
		httpx.NewBuildInfoCollector("console", info.Version, info.Commit, info.GoVersion),
		httpx.NewLogLevelCollector(levelVar),
	)

	storeFeatures := cfg.StoreFeatures()

	/*
		配置 REDIS_URL 时创建必须走 linkcache.Store：成功后写穿正缓存，盖掉 redirector 可能已经写入的负缓存。
		REDIS_URL 为空时跳过缓存层直接经 linkmetrics 访问 PostgreSQL。
		console 不跳转，不启动 ClickRecorder。
	*/
	pgStore := newConfiguredPostgresStore(db, storeFeatures)
	bulkImportStore := newConfiguredBulkImportStore(db, storeFeatures)
	analyticsStore := analytics.NewStore(db, analytics.WithEnabled(cfg.Features.Analytics))
	auditStore := auditpg.NewStore(db)
	idemStore := consolepg.NewIdempotencyStore(db)
	metricsStore := linkmetrics.New(pgStore, registry)
	var store linkapi.LinkStore = metricsStore
	cachedStore, rdb, closeRedis, err := openRedisCache(cfg.RedisURL, metricsStore, registry, cfg.CacheFetchTimeout, logger)
	if err != nil {
		return err
	}
	defer closeRedis()
	var tenantDeleteCache linkpg.LinkCacheInvalidator
	if cachedStore != nil {
		store = cachedStore
		tenantDeleteCache = cachedStore
	}
	inviteOnly := cfg.RegistrationMode == identity.RegistrationModeInviteOnly
	identityStore := newConfiguredIdentityStore(db, storeFeatures, tenantDeleteCache, identitypg.WithInviteOnlyRegistration(inviteOnly))
	consoleHost := extractNormalizedURLHost(cfg.PublicURL)
	publicBaseHost := extractNormalizedURLHost(cfg.PublicBaseURL)
	var demoSandbox *console.DemoSandboxPolicy
	if cfg.Demo.Enabled {
		sandboxHosts := cfg.Demo.AllowedTargetHosts
		if len(sandboxHosts) == 0 {
			sandboxHosts = demo.DefaultSandboxTargetHosts()
		}
		if consoleHost != "" && consoleHost != publicBaseHost {
			sandboxHosts = append(append([]string(nil), sandboxHosts...), consoleHost)
		}
		demoSandbox = console.NewDemoSandboxPolicy(console.DemoSandboxOptions{
			OrgExternalIDs:     []string{demo.TeamOrgExternalID, demo.PersonalOrgExternalID},
			UserEmails:         demo.AllDemoEmails(),
			AllowedTargetHosts: sandboxHosts,
		})
	}
	var otpLoginGuard identityapi.OTPLoginGuard
	if inviteOnly {
		otpLoginGuard = identityStore
	}
	var rlRedis redisrl.Scripter
	var eventSub events.Subscriber
	if rdb != nil {
		rlRedis = rdb
		broker := events.NewRedisBroker(rdb, events.RedisBrokerOptions{
			Logger:   logger,
			Registry: registry,
		})
		// LIFO：声明在 defer closeRedis() 之后，确保停机时先停止 Redis Pub/Sub 监听再关闭 Redis 客户端。
		defer func() {
			if err := broker.Close(); err != nil {
				logger.Error("close event broker", "err", err)
			}
		}()
		eventSub = broker
	}

	authMethods, err := initAuthMethods(cfg, identityStore, otpLoginGuard, demoSandbox, cliOpts.allowTestHosts, logger)
	if err != nil {
		return err
	}

	var (
		sessions       console.SessionStore
		identityBinder console.IdentityBinder
		modules        []console.Module
	)
	titleFetcher := newTitleFetcher(cfg, cliOpts.allowTestHosts)
	if m := linkapi.NewLinksModule(store, linkapi.WithTitleFetcher(titleFetcher), linkapi.WithLinkDemoSandbox(demoSandbox)); m != nil {
		modules = append(modules, m)
	}
	var domainOpts []linkapi.DomainsOption
	if cachedStore != nil {
		domainOpts = append(domainOpts, linkapi.WithDomainCacheInvalidator(cachedStore))
	}
	if demoSandbox != nil {
		domainOpts = append(domainOpts, linkapi.WithDomainDemoSandbox(demoSandbox))
	}
	var reservedHosts []string
	if consoleHost != "" {
		reservedHosts = append(reservedHosts, consoleHost)
	}
	if publicBaseHost != "" {
		reservedHosts = append(reservedHosts, publicBaseHost)
	}
	if len(reservedHosts) > 0 {
		domainOpts = append(domainOpts, linkapi.WithReservedDomainHosts(reservedHosts...))
	}
	cnameTarget := publicBaseHost
	if !link.IsCustomDomainHost(cnameTarget) {
		cnameTarget = ""
	}
	if cnameTarget == "" && link.IsCustomDomainHost(consoleHost) {
		cnameTarget = consoleHost
	}
	if cnameTarget != "" {
		domainOpts = append(domainOpts, linkapi.WithDomainCNAMETarget(cnameTarget))
	}
	if m := linkapi.NewDomainsModule(pgStore, domainOpts...); m != nil {
		modules = append(modules, m)
	}
	var (
		statsReader     analytics.StatsReader    = analyticsStore
		overviewBackend analytics.OverviewReader = analyticsStore
	)
	if cfg.Features.Analytics && cfg.OLAP.ClickHouseEnabled() {
		chCtx, chCancel := context.WithTimeout(context.Background(), 5*time.Second)
		chConn, err := olap.Open(chCtx, cfg.OLAP.ClickHouseURL)
		chCancel()
		if err != nil {
			return fmt.Errorf("connect clickhouse for analytics: %w", err)
		}
		defer func() { _ = chConn.Close() }()

		/*
			ClickHouse 建表与自定义留存 TTL（StatsRetentionDays / HourlyStatsRetentionDays）由 console worker 独占维护；
			console serve 保持只读查询，避免先于 worker 启动时用默认 90d/30d TTL 竞态建表覆盖自定义配置。
		*/
		olapReader := olap.NewReader(db, chConn, olap.WithEnabled(cfg.Features.Analytics))
		statsReader = olapReader
		overviewBackend = olapReader
		logger.Info("analytics_olap_clickhouse enabled", "clickhouse_url", logx.RedactURL(cfg.OLAP.ClickHouseURL))
	}
	if m := analyticsConsoleModule(cfg.Features.Analytics, statsReader); m != nil {
		modules = append(modules, m)
	}
	overviewReader := overviewBackend
	if cfg.Features.Analytics {
		overviewReader = analytics.NewCachedOverviewReader(overviewBackend, rdb, registry, analytics.OverviewCacheOptions{
			FetchTimeout: cfg.RequestTimeout,
			Logger:       logger,
		})
	}
	if m := overviewConsoleModule(cfg.Features.Analytics, overviewReader); m != nil {
		modules = append(modules, m)
	}
	if m := linkapi.NewTagsModule(pgStore); m != nil {
		modules = append(modules, m)
	}
	if m := bulkimport.NewConsoleModule(bulkImportStore, bulkimport.WithDemoSandbox(demoSandbox)); m != nil {
		modules = append(modules, m)
	}
	/*
		以下均为仅限浏览器会话用户（ActorUser）调用的账号与组织自助治理模块（详见 docs/domains/auth-tenancy.md）：
		API Key 的 scope 白名单仅含 links/stats，且各 handler 均做 ActorUser 纵深防御。
		未配置任何用户登录方式时无法产生会话，不挂载这些模块以保持最小暴露面。
	*/
	if len(authMethods) > 0 {
		sessions = identityStore
		identityBinder = identityStore
		var orgOpts []identityapi.OrgsOption
		if inviteOnly {
			orgOpts = append(orgOpts, identityapi.WithOrgSelfCreateDisabled(true))
		}
		if cfg.Demo.Enabled {
			orgOpts = append(orgOpts,
				identityapi.WithProtectedOrgExternalIDs(demo.TeamOrgExternalID, demo.PersonalOrgExternalID),
				identityapi.WithOrgDemoSandbox(demoSandbox),
			)
		}
		modules = append(modules,
			identityapi.NewAccountModule(identityStore, identityStore, identityapi.WithAccountDemoSandbox(demoSandbox)),
			identityapi.NewOrgsModule(identityStore, identityStore, orgOpts...),
			identityapi.NewMembersModule(identityStore, identityapi.WithMembersDemoSandbox(demoSandbox)),
			identityapi.NewInvitationsModule(identityStore, identityStore, identityapi.WithInvitationDemoSandbox(demoSandbox)),
			identityapi.NewAPIKeysModule(identityStore),
			auditapi.NewModule(auditStore),
		)
	}
	whStore := webhook.NewStore(db)
	whModule, err := initWebhooksConsoleModule(cfg, cliOpts.allowTestHosts, whStore, sessions != nil, demoSandbox, logger)
	if err != nil {
		return err
	}
	if whModule != nil {
		modules = append(modules, whModule)
	}
	if m := sse.NewConsoleModule(eventSub, sse.Options{Registry: registry}); m != nil {
		modules = append(modules, m)
	}
	if m := mcpapi.NewConsoleModule(mcpapi.Options{Version: info.Version}); m != nil {
		modules = append(modules, m)
	}
	if cfg.WebDistDir != "" {
		info, err := os.Stat(cfg.WebDistDir)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("console.web_dist_dir %q must be an existing directory", cfg.WebDistDir)
		}
		logger.Info("serving web console static files", "dir", cfg.WebDistDir)
	}

	enabledFeatures, disabledFeatures := storeFeatures.consoleEnabledDisabled(cfg.RedisURL != "", cfg.WebDistDir != "")
	if cfg.Features.Analytics && cfg.OLAP.ClickHouseEnabled() {
		enabledFeatures = append(enabledFeatures, "analytics_olap_clickhouse")
	}
	enabledAuthMethods := make([]string, 0, len(authMethods))
	for _, m := range authMethods {
		enabledAuthMethods = append(enabledAuthMethods, m.Descriptor().ID)
	}
	logger.Info("console features configured",
		"enabled_features", enabledFeatures,
		"disabled_features", disabledFeatures,
		"enabled_auth_methods", enabledAuthMethods,
	)

	// 鉴权、会话和成员管理都直接用 identityStore，缓存不参与身份与成员校验。
	srv := console.New(logger, cfg.RequestTimeout, registry, console.Options{
		Keys:                   identityStore,
		Authorizer:             identity.NewMapAuthorizer(),
		Sessions:               sessions,
		IdentityBinder:         identityBinder,
		AuthMethods:            authMethods,
		Modules:                modules,
		Idempotency:            idemStore,
		RiskScanEnabled:        cfg.Features.RiskScan,
		EmailEnabled:           cfg.EmailEnabled,
		WebDistDir:             cfg.WebDistDir,
		PublicBaseURL:          cfg.PublicBaseURL,
		RegistrationMode:       cfg.RegistrationMode,
		DemoSandbox:            demoSandbox,
		TrustProxyHeaders:      cfg.Proxy.TrustHeaders,
		TrustedProxyCIDRs:      cfg.Proxy.TrustedCIDRs,
		IPRateLimit:            cfg.IPRateLimit,
		IPRateBurst:            cfg.IPRateBurst,
		RateLimitRedis:         rlRedis,
		AccessLogSlowThreshold: cfg.AccessLogSlowThreshold,
	})
	logger.Info("console rate limiter initialized", "mode", srv.RateLimitMode())
	/*
		管理进程的 /readyz 只探 PostgreSQL：每个管理请求都要查库鉴权，库不通就一个也处理不了。
		Redis 不探：写缓存失败只记日志，管理请求照常成功（缓存写失败 fail-open）。
	*/
	srv.SetReadiness(httpx.ReadyCheck{Name: "postgres", Ping: db.PingContext})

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

	return httpx.ListenAndServe(handler, logger, httpx.ServeConfig{
		Addr:            cfg.Addr,
		RequestTimeout:  cfg.RequestTimeout,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
		OnShutdown:      srv.SetDraining,
	})
}

func newTitleFetcher(cfg ConsoleConfig, allowTestHosts []string) *webmeta.Fetcher {
	return webmeta.NewFetcher(webmeta.Options{
		AllowedPorts:     cfg.OutboundAllowedPorts,
		AllowedHostPorts: allowTestHosts,
		MaxTitleBytes:    link.MaxTitleBytes,
	})
}

func extractNormalizedURLHost(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	return link.NormalizeRequestHost(u.Host)
}

/*
initAuthMethods 按配置初始化已启用的登录方式插件（OIDC / GitHub / 邮箱 OTP / 手机号 OTP）。
*/
func initAuthMethods(
	cfg ConsoleConfig,
	otpStore identityapi.OTPStore,
	loginGuard identityapi.OTPLoginGuard,
	demoSandbox *console.DemoSandboxPolicy,
	allowTestHosts []string,
	logger *slog.Logger,
) ([]console.AuthMethod, error) {
	var methods []console.AuthMethod
	if cfg.OIDC.Enabled() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		provider, err := oauth.NewOIDCProvider(ctx, oauth.OIDCConfig{
			Issuer:       cfg.OIDC.Issuer,
			ClientID:     cfg.OIDC.ClientID,
			ClientSecret: cfg.OIDC.ClientSecret,
			RedirectURL:  cfg.OIDC.RedirectURL,
		})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("init oidc provider: %w", err)
		}
		m, err := identityapi.NewOAuthAuthMethod("oidc", provider, identityapi.WithOAuthDemoSandbox(demoSandbox))
		if err != nil {
			return nil, fmt.Errorf("init oidc auth method: %w", err)
		}
		methods = append(methods, m)
		logger.Info("initialized oidc auth method", "issuer", cfg.OIDC.Issuer)
	}
	if cfg.GitHub.Enabled() {
		provider, err := oauth.NewGitHubProvider(oauth.GitHubConfig{
			ClientID:     cfg.GitHub.ClientID,
			ClientSecret: cfg.GitHub.ClientSecret,
			RedirectURL:  cfg.GitHub.RedirectURL,
		})
		if err != nil {
			return nil, fmt.Errorf("init github provider: %w", err)
		}
		m, err := identityapi.NewOAuthAuthMethod("github", provider, identityapi.WithOAuthDemoSandbox(demoSandbox))
		if err != nil {
			return nil, fmt.Errorf("init github auth method: %w", err)
		}
		methods = append(methods, m)
		logger.Info("initialized github auth method")
	}
	emailMethod, err := initEmailOTPAuthMethod(cfg.EmailOTP, cfg.SMTP, otpStore, loginGuard, demoSandbox, logger)
	if err != nil {
		return nil, err
	}
	if emailMethod != nil {
		methods = append(methods, emailMethod)
	}
	phoneMethod, err := initPhoneOTPAuthMethod(cfg.PhoneOTP, otpStore, loginGuard, demoSandbox, allowTestHosts, logger)
	if err != nil {
		return nil, err
	}
	if phoneMethod != nil {
		methods = append(methods, phoneMethod)
	}
	if cfg.Demo.Enabled {
		logger.Warn("DEMO_MODE IS ENABLED: passwordless demo login endpoint (/api/v1/auth/demo/login) is active; do not use in untrusted environments")
		rawPersonas := demo.LoginPersonas()
		personas := make([]identityapi.DemoPersona, 0, len(rawPersonas))
		for _, p := range rawPersonas {
			personas = append(personas, identityapi.DemoPersona{
				Role:        p.Role,
				Subject:     p.Subject,
				Email:       p.Email,
				Name:        p.Name,
				Description: p.Description,
			})
		}
		demoMethod, err := identityapi.NewDemoAuthMethod("demo", identityapi.DemoOptions{
			Personas:      personas,
			SecureCookies: strings.HasPrefix(strings.ToLower(cfg.PublicURL), "https://"),
		})
		if err != nil {
			return nil, fmt.Errorf("init demo auth method: %w", err)
		}
		methods = append(methods, demoMethod)
	}
	return methods, nil
}
