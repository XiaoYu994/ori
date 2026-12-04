package main

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	"ori/internal/analytics/click"
	"ori/internal/link"
	"ori/internal/link/linkcache"
	"ori/internal/platform/config"
	"ori/internal/platform/logx"
)

const (
	defaultRedirectorAddr         = ":8080"
	defaultAccessLogSampleRate    = 1.0
	defaultAccessLogSlowThreshold = 200 * time.Millisecond
)

// RedirectorConfig 是公开跳转进程（cmd/redirector）的完整启动配置。
type RedirectorConfig struct {
	config.BaseConfig

	Features config.FeatureFlags
	/*
		VisitorSalt 是按天访客哈希的 HMAC 密钥（仅 Env：VISITOR_SALT）。
		analytics 开启时启动必填；为空时不记访客会导致 UV 一直是 0，与其静默降级不如启动失败；
		关闭点击统计时允许留空。盐不能提交到仓库，生产从密钥管理注入。
	*/
	VisitorSalt string
	// Proxy 控制可信反向代理头解析策略。
	Proxy config.ProxyConfig
	// PublicHosts 是平台默认对外短链域名列表（如 ["s.example.com"]）；仅走 /r/{code}。
	PublicHosts []string
	/*
		PprofAddr 是剖析端点的监听地址，为空时不开（默认）。
		只接受回环地址：剖析数据里有堆内容，端点没有鉴权。
	*/
	PprofAddr string
	// CacheMissConcurrency 是跳转读路径普通缓存未命中的进程内回源并发上限。
	CacheMissConcurrency int
	// AccessLogSampleRate 是 redirector 正常 INFO 访问日志的采样率（[0, 1]，默认 1 全量；5xx 与慢请求全保）。
	AccessLogSampleRate float64
	// AccessLogSlowThreshold 是判定慢请求并升为 Warn 全量保留的耗时门槛（默认 200ms）。
	AccessLogSlowThreshold time.Duration
	// GeoIP 控制可选国家码头部提取与离线 MMDB 解析。
	GeoIP GeoIPConfig
	// LocalCache 控制进程内 L1 近端缓存与跨副本 Pub/Sub 失效同步（仅 REDIS_URL 非空时生效）。
	LocalCache LocalCacheConfig
	// Clicks 控制异步点击采集器的有界缓冲容量与聚合刷库策略。
	Clicks ClicksConfig
	// OLAP 控制可选的 Kafka 点击输出管线（全部通过环境变量读取，留空保持单 PG 默认模式）。
	OLAP config.OLAPConfig
}

// LocalCacheConfig 配置公开跳转进程内有界 L1 缓存与安全 TTL 上限。
type LocalCacheConfig struct {
	Enabled     bool
	MaxEntries  int
	PositiveTTL time.Duration
	NegativeTTL time.Duration
}

// LogValue 输出 L1 缓存配置摘要。
func (c LocalCacheConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("enabled", c.Enabled),
		slog.Int("max_entries", c.MaxEntries),
		slog.Duration("positive_ttl", c.PositiveTTL),
		slog.Duration("negative_ttl", c.NegativeTTL),
	)
}

// ClicksConfig 配置异步点击采集与批量聚合刷库参数。
type ClicksConfig struct {
	Buffer        int
	BatchSize     int
	Shards        int
	FlushInterval time.Duration
	AsyncCommit   bool
}

// LogValue 输出点击采集配置摘要。
func (c ClicksConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int("buffer", c.Buffer),
		slog.Int("batch_size", c.BatchSize),
		slog.Int("shards", c.Shards),
		slog.Duration("flush_interval", c.FlushInterval),
		slog.Bool("async_commit", c.AsyncCommit),
	)
}

// GeoIPConfig 配置跳转端零网络 I/O 国家/地区解析策略。
type GeoIPConfig struct {
	CountryHeader string
	MMDBPath      string
}

// LogValue 输出脱敏后的 GeoIP 配置摘要。
func (g GeoIPConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("country_header", g.CountryHeader),
		slog.String("mmdb_path", g.MMDBPath),
	)
}

type redirectorSection struct {
	Addr                   string                   `yaml:"addr"`
	OpsAddr                string                   `yaml:"ops_addr"`
	PublicHosts            []string                 `yaml:"public_hosts"`
	PprofAddr              string                   `yaml:"pprof_addr"`
	CacheMissConcurrency   *int                     `yaml:"cache_miss_concurrency"`
	AccessLogSampleRate    *float64                 `yaml:"access_log_sample_rate"`
	AccessLogSlowThreshold *config.Duration         `yaml:"access_log_slow_threshold"`
	GeoIP                  redirectorGeoIPYAML      `yaml:"geoip"`
	LocalCache             redirectorLocalCacheYAML `yaml:"local_cache"`
	Clicks                 redirectorClicksYAML     `yaml:"clicks"`
}

type redirectorGeoIPYAML struct {
	CountryHeader string `yaml:"country_header"`
	MMDBPath      string `yaml:"mmdb_path"`
}

type redirectorLocalCacheYAML struct {
	Enabled     *bool            `yaml:"enabled"`
	MaxEntries  *int             `yaml:"max_entries"`
	PositiveTTL *config.Duration `yaml:"positive_ttl"`
	NegativeTTL *config.Duration `yaml:"negative_ttl"`
}

type redirectorClicksYAML struct {
	Buffer        *int             `yaml:"buffer"`
	BatchSize     *int             `yaml:"batch_size"`
	Shards        *int             `yaml:"shards"`
	FlushInterval *config.Duration `yaml:"flush_interval"`
	AsyncCommit   *bool            `yaml:"async_commit"`
}

// LogValue 掩码 VisitorSalt 与基础连接串。
func (cfg RedirectorConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Any("base", cfg.BaseConfig.LogValue()),
		slog.Any("features", cfg.Features.LogValue()),
		slog.String("visitor_salt", logx.RedactSecret(cfg.VisitorSalt)),
		slog.Any("proxy", cfg.Proxy.LogValue()),
		slog.Any("public_hosts", cfg.PublicHosts),
		slog.String("pprof_addr", cfg.PprofAddr),
		slog.Int("cache_miss_concurrency", cfg.CacheMissConcurrency),
		slog.Float64("access_log_sample_rate", cfg.AccessLogSampleRate),
		slog.Duration("access_log_slow_threshold", cfg.AccessLogSlowThreshold),
		slog.Any("geoip", cfg.GeoIP.LogValue()),
		slog.Any("local_cache", cfg.LocalCache.LogValue()),
		slog.Any("clicks", cfg.Clicks.LogValue()),
		slog.Any("olap", cfg.OLAP.LogValue()),
	)
}

// String 实现 fmt.Stringer，防止 %+v/%v 意外打印出访客盐或连接串密码。
func (cfg RedirectorConfig) String() string {
	return cfg.LogValue().String()
}

/*
loadRedirectorConfig 加载并校验跳转进程配置：
按 代码默认 < 可选共享 YAML < 环境变量 合并；
只解码公共节与 redirector 节，不引入 console/worker/smtp/outbound 依赖，保持公开跳转进程边界纯净。
*/
func loadRedirectorConfig(configPath string) (RedirectorConfig, error) {
	file, err := config.LoadFile(config.ResolvePath(configPath))
	if err != nil {
		return RedirectorConfig{}, err
	}

	var sec redirectorSection
	if err := config.DecodeSection(file.Redirector, &sec); err != nil {
		return RedirectorConfig{}, fmt.Errorf("redirector: %w", err)
	}

	addr := defaultRedirectorAddr
	if v := strings.TrimSpace(sec.Addr); v != "" {
		addr = v
	}
	opsAddr := strings.TrimSpace(sec.OpsAddr)
	addr = config.EnvString("ADDR", addr)
	opsAddr = config.EnvString("OPS_ADDR", opsAddr)

	base, err := config.LoadBaseConfig(file, config.BaseConfigDefaults{
		Addr:              addr,
		OpsAddr:           opsAddr,
		CacheFetchTimeout: linkcache.DefaultFetchTimeout,
	})
	if err != nil {
		return RedirectorConfig{}, err
	}

	features, err := config.LoadFeatureFlags(file)
	if err != nil {
		return RedirectorConfig{}, err
	}
	proxy, err := config.LoadProxyConfig(file)
	if err != nil {
		return RedirectorConfig{}, err
	}
	olapCfg, err := config.LoadOLAPConfig()
	if err != nil {
		return RedirectorConfig{}, err
	}

	rawPublicHosts := sec.PublicHosts
	envPublicHosts := strings.TrimSpace(os.Getenv("PUBLIC_HOSTS"))
	if envPublicHosts != "" {
		var entries []string
		for part := range strings.SplitSeq(envPublicHosts, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				entries = append(entries, part)
			}
		}
		if len(entries) == 0 {
			return RedirectorConfig{}, errors.New("PUBLIC_HOSTS must contain at least one valid domain")
		}
		rawPublicHosts = entries
	}
	publicHosts, err := parsePublicHosts(rawPublicHosts)
	if err != nil {
		source := "redirector.public_hosts"
		if envPublicHosts != "" {
			source = "PUBLIC_HOSTS"
		}
		return RedirectorConfig{}, fmt.Errorf("%s: %w", source, err)
	}

	cfg := RedirectorConfig{
		BaseConfig:             base,
		Features:               features,
		VisitorSalt:            os.Getenv("VISITOR_SALT"),
		Proxy:                  proxy,
		PublicHosts:            publicHosts,
		PprofAddr:              strings.TrimSpace(sec.PprofAddr),
		CacheMissConcurrency:   linkcache.DefaultMissConcurrency,
		AccessLogSampleRate:    defaultAccessLogSampleRate,
		AccessLogSlowThreshold: defaultAccessLogSlowThreshold,
		GeoIP: GeoIPConfig{
			CountryHeader: strings.TrimSpace(sec.GeoIP.CountryHeader),
			MMDBPath:      strings.TrimSpace(sec.GeoIP.MMDBPath),
		},
		LocalCache: LocalCacheConfig{
			Enabled:     true,
			MaxEntries:  linkcache.DefaultLocalCacheMaxEntries,
			PositiveTTL: linkcache.DefaultLocalCachePositiveTTL,
			NegativeTTL: linkcache.DefaultLocalCacheNegativeTTL,
		},
		Clicks: ClicksConfig{
			Buffer:        click.DefaultBuffer,
			BatchSize:     click.DefaultBatchSize,
			Shards:        click.DefaultShards,
			FlushInterval: click.DefaultFlushInterval,
			AsyncCommit:   click.DefaultAsyncCommit,
		},
		OLAP: olapCfg,
	}
	if cfg.GeoIP.CountryHeader != "" {
		cfg.GeoIP.CountryHeader = http.CanonicalHeaderKey(cfg.GeoIP.CountryHeader)
	}
	if sec.CacheMissConcurrency != nil {
		cfg.CacheMissConcurrency = *sec.CacheMissConcurrency
	}
	if sec.AccessLogSampleRate != nil {
		cfg.AccessLogSampleRate = *sec.AccessLogSampleRate
	}
	if sec.AccessLogSlowThreshold != nil {
		cfg.AccessLogSlowThreshold = sec.AccessLogSlowThreshold.Std()
	}
	if sec.LocalCache.Enabled != nil {
		cfg.LocalCache.Enabled = *sec.LocalCache.Enabled
	}
	if sec.LocalCache.MaxEntries != nil {
		cfg.LocalCache.MaxEntries = *sec.LocalCache.MaxEntries
	}
	if sec.LocalCache.PositiveTTL != nil {
		cfg.LocalCache.PositiveTTL = sec.LocalCache.PositiveTTL.Std()
	}
	if sec.LocalCache.NegativeTTL != nil {
		cfg.LocalCache.NegativeTTL = sec.LocalCache.NegativeTTL.Std()
	}
	if sec.Clicks.Buffer != nil {
		cfg.Clicks.Buffer = *sec.Clicks.Buffer
	}
	if sec.Clicks.BatchSize != nil {
		cfg.Clicks.BatchSize = *sec.Clicks.BatchSize
	}
	if sec.Clicks.Shards != nil {
		cfg.Clicks.Shards = *sec.Clicks.Shards
	}
	if sec.Clicks.FlushInterval != nil {
		cfg.Clicks.FlushInterval = sec.Clicks.FlushInterval.Std()
	}
	if sec.Clicks.AsyncCommit != nil {
		cfg.Clicks.AsyncCommit = *sec.Clicks.AsyncCommit
	}

	if cfg.OpsAddr != "" && cfg.OpsAddr == cfg.Addr {
		return RedirectorConfig{}, errors.New("redirector.ops_addr must differ from addr")
	}
	if cfg.Features.Analytics && cfg.VisitorSalt == "" {
		return RedirectorConfig{}, errors.New("VISITOR_SALT is required when analytics is enabled")
	}
	if cfg.PprofAddr != "" && !config.IsLoopbackAddr(cfg.PprofAddr) {
		return RedirectorConfig{}, errors.New("redirector.pprof_addr must be a loopback address such as 127.0.0.1:6060")
	}
	if cfg.PprofAddr != "" && (cfg.PprofAddr == cfg.Addr || cfg.PprofAddr == cfg.OpsAddr) {
		return RedirectorConfig{}, errors.New("redirector.pprof_addr must differ from addr and ops_addr")
	}
	if cfg.CacheMissConcurrency <= 0 {
		return RedirectorConfig{}, errors.New("redirector.cache_miss_concurrency must be positive")
	}
	if math.IsNaN(cfg.AccessLogSampleRate) || math.IsInf(cfg.AccessLogSampleRate, 0) || cfg.AccessLogSampleRate < 0 || cfg.AccessLogSampleRate > 1 {
		return RedirectorConfig{}, errors.New("redirector.access_log_sample_rate must be between 0 and 1")
	}
	if cfg.AccessLogSlowThreshold <= 0 {
		return RedirectorConfig{}, errors.New("redirector.access_log_slow_threshold must be positive")
	}
	if cfg.GeoIP.CountryHeader != "" {
		if !httpguts.ValidHeaderFieldName(cfg.GeoIP.CountryHeader) {
			return RedirectorConfig{}, errors.New("redirector.geoip.country_header must be a valid HTTP header name")
		}
		if !cfg.Proxy.TrustHeaders {
			return RedirectorConfig{}, errors.New("redirector.geoip.country_header requires trusted_proxies to be configured")
		}
	}
	if cfg.LocalCache.MaxEntries <= 0 {
		return RedirectorConfig{}, errors.New("redirector.local_cache.max_entries must be positive")
	}
	if cfg.LocalCache.PositiveTTL <= 0 {
		return RedirectorConfig{}, errors.New("redirector.local_cache.positive_ttl must be positive")
	}
	if cfg.LocalCache.NegativeTTL <= 0 {
		return RedirectorConfig{}, errors.New("redirector.local_cache.negative_ttl must be positive")
	}
	if cfg.Clicks.Buffer <= 0 {
		return RedirectorConfig{}, errors.New("redirector.clicks.buffer must be positive")
	}
	if cfg.Clicks.BatchSize <= 0 {
		return RedirectorConfig{}, errors.New("redirector.clicks.batch_size must be positive")
	}
	if cfg.Clicks.Shards <= 0 || cfg.Clicks.Shards > 64 {
		return RedirectorConfig{}, errors.New("redirector.clicks.shards must be between 1 and 64")
	}
	if cfg.Clicks.FlushInterval <= 0 {
		return RedirectorConfig{}, errors.New("redirector.clicks.flush_interval must be positive")
	}
	return cfg, nil
}

func parsePublicHosts(entries []string) ([]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(entries))
	out := make([]string, 0, len(entries))
	for _, raw := range entries {
		norm, err := link.NormalizeHost(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
}
