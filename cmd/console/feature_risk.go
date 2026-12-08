package main

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"ori/internal/link"
	"ori/internal/platform/events"
	"ori/internal/platform/job"
	"ori/internal/platform/safehttp"
	"ori/internal/risk"
)

/*
riskWorkerModule 自包含异步 URL 风控所需的分层责任链（L0 本地规则、可选 L1 Safe Browsing、
L2 防 SSRF 安全抓取与 HTML 净文本提取、可选 L3 LLM 语义研判）、带规则指纹的结果缓存与任务注册。
features.risk_scan=false 时仅注册 link.risk_scan 的 disabledSkipHandler。
*/
type riskWorkerModule struct {
	enabled         bool
	banner          risk.LinkBanner
	redisClient     *redis.Client
	events          events.Publisher
	registry        *prometheus.Registry
	fetchTimeout    time.Duration
	allowedPorts    []int
	allowTestHosts  []string
	allowedHosts    []string
	blockedHosts    map[string]link.BanReason
	blockedKeywords map[string]link.BanReason
	hostRateLimit   int
	feeds           RiskFeedsConfig
	gsb             RiskGSBConfig
	llm             RiskLLMConfig
	logger          *slog.Logger
}

func (m riskWorkerModule) Name() string { return "risk_scan" }

func (m riskWorkerModule) RegisterWorker(r WorkerRegistrar) error {
	if !m.enabled {
		if m.logger != nil {
			m.logger.Info("risk scan worker disabled: features.risk_scan=false")
		}
		r.HandleDisabled(job.KindLinkRiskScan, m.Name())
		return nil
	}
	if m.banner == nil {
		return errors.New("risk scan banner is nil")
	}

	metrics := risk.NewMetrics(m.registry)

	var feedStore *risk.FeedStore
	if m.feeds.Enabled() {
		var err error
		feedStore, err = risk.NewFeedStore(risk.FeedStoreOptions{
			Sources:    m.feeds.Sources,
			Timeout:    m.feeds.Timeout,
			MaxEntries: m.feeds.MaxEntries,
			Logger:     m.logger,
		})
		if err != nil {
			return fmt.Errorf("init risk feed store: %w", err)
		}
		refreshInterval := m.feeds.RefreshInterval
		if refreshInterval <= 0 {
			refreshInterval = risk.DefaultFeedRefreshInterval
		}
		r.Periodic(job.PeriodicTask{
			Name:       "risk.feeds.refresh",
			Interval:   refreshInterval,
			RunOnStart: true,
			Run:        feedStore.Refresh,
		})
	}

	var gsbClient *risk.GSBClient
	if m.gsb.Enabled() {
		var err error
		gsbClient, err = risk.NewGSBClient(risk.GSBOptions{
			APIKey:  m.gsb.APIKey,
			BaseURL: m.gsb.BaseURL,
			Timeout: m.gsb.Timeout,
		})
		if err != nil {
			return fmt.Errorf("init risk gsb client: %w", err)
		}
	}

	var llmJudge *risk.LLMJudge
	if m.llm.Enabled() {
		var err error
		llmJudge, err = risk.NewLLMJudge(risk.LLMOptions{
			BaseURL:       m.llm.BaseURL,
			APIKey:        m.llm.APIKey,
			Model:         m.llm.Model,
			Mode:          m.llm.Mode,
			MinConfidence: m.llm.MinConfidence,
			Timeout:       m.llm.Timeout,
			MaxPerMin:     m.llm.MaxPerMin,
			Logger:        m.logger,
		})
		if err != nil {
			return fmt.Errorf("init risk llm judge: %w", err)
		}
	}

	var verdictCache *risk.VerdictCache
	if m.redisClient != nil {
		versionInput := risk.RuleVersionInput{
			AllowedHosts:    m.allowedHosts,
			BlockedHosts:    m.blockedHosts,
			BlockedKeywords: m.blockedKeywords,
			FeedSources:     feedStore.FingerprintEntries(),
			GSBEnabled:      gsbClient != nil,
		}
		if llmJudge != nil {
			versionInput.LLMModel = llmJudge.ModelDescriptor().Model
			versionInput.LLMMode = m.llm.Mode
			versionInput.LLMMinConfidence = m.llm.MinConfidence
			versionInput.PromptVersion = llmJudge.PolicyVersion()
		}
		verdictCache = risk.NewVerdictCache(m.redisClient, m.registry, risk.VerdictCacheOptions{
			RuleVersion: risk.ComputeRuleVersion(versionInput),
			Logger:      m.logger,
		})
	}

	httpClient := risk.NewSafeHTTPClient(safehttp.ClientOptions{
		Timeout:          m.fetchTimeout,
		AllowedPorts:     m.allowedPorts,
		AllowedHostPorts: m.allowTestHosts,
	})
	rules := risk.NewRuleScanner(risk.RuleScannerOptions{
		HTTPClient:      httpClient,
		AllowedHosts:    m.allowedHosts,
		BlockedHosts:    m.blockedHosts,
		BlockedKeywords: m.blockedKeywords,
		Limiter:         safehttp.NewHostLimiter(m.hostRateLimit),
	})
	pipeline, err := risk.NewPipeline(risk.PipelineOptions{
		Rules:   rules,
		Feeds:   feedStore,
		GSB:     gsbClient,
		LLM:     llmJudge,
		Metrics: metrics,
		Logger:  m.logger,
	})
	if err != nil {
		return fmt.Errorf("init risk pipeline: %w", err)
	}

	if m.logger != nil {
		m.logger.Info("risk scan pipeline configured",
			"feeds_enabled", feedStore != nil,
			"feeds_count", len(m.feeds.Sources),
			"gsb_enabled", gsbClient != nil,
			"llm_enabled", llmJudge != nil,
			"llm_model", m.llm.Model,
			"llm_mode", m.llm.Mode,
		)
	}

	handler := risk.NewHandler(risk.HandlerOptions{
		Scanner: pipeline,
		Banner:  m.banner,
		Cache:   verdictCache,
		Events:  m.events,
		Metrics: metrics,
		Logger:  m.logger,
	})
	r.Handle(job.KindLinkRiskScan, handler)
	return nil
}
