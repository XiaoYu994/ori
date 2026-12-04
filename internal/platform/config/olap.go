package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"ori/internal/platform/logx"
)

const (
	// DefaultOLAPKafkaTopic 是点击事件发往 Kafka 的默认主题名。
	DefaultOLAPKafkaTopic = "ori.clicks.v1"
	// DefaultOLAPKafkaConsumerGroup 是后台写 ClickHouse 消费组的默认名称。
	DefaultOLAPKafkaConsumerGroup = "ori-analytics-clickhouse"
	// DefaultOLAPBatchSize 是单次 ClickHouse 列式批量写入的默认条数，避免高频小批触发 Too many parts。
	DefaultOLAPBatchSize = 5000
	// DefaultOLAPFlushInterval 是低流量下的默认攒批刷盘周期。
	DefaultOLAPFlushInterval = 2 * time.Second
)

/*
OLAPConfig 承载可选 Kafka + ClickHouse OLAP 点击分析扩展管线配置。
全部通过环境变量读取，不侵入 config.yaml，保证默认单 PostgreSQL 模式零配置、零破坏。
*/
type OLAPConfig struct {
	KafkaBrokers       []string      // KAFKA_BROKERS，逗号分隔；为空时关闭 Kafka 路径
	KafkaTopic         string        // KAFKA_CLICKS_TOPIC，默认 ori.clicks.v1
	KafkaConsumerGroup string        // KAFKA_CONSUMER_GROUP，默认 ori-analytics-clickhouse
	ClickHouseURL      string        // CLICKHOUSE_URL，支持 clickhouse://...；为空时关闭 ClickHouse 路径
	BatchSize          int           // OLAP_BATCH_SIZE，默认 5000，必须 > 0
	FlushInterval      time.Duration // OLAP_FLUSH_INTERVAL，默认 2s，必须 > 0
}

// DefaultOLAPConfig 返回 OLAP 配置的默认值（Kafka 与 ClickHouse 均默认关闭）。
func DefaultOLAPConfig() OLAPConfig {
	return OLAPConfig{
		KafkaTopic:         DefaultOLAPKafkaTopic,
		KafkaConsumerGroup: DefaultOLAPKafkaConsumerGroup,
		BatchSize:          DefaultOLAPBatchSize,
		FlushInterval:      DefaultOLAPFlushInterval,
	}
}

// KafkaEnabled 报告是否配置了至少一个 Kafka Broker 地址。
func (c OLAPConfig) KafkaEnabled() bool {
	return len(c.KafkaBrokers) > 0
}

// ClickHouseEnabled 报告是否配置了 ClickHouse 连接串。
func (c OLAPConfig) ClickHouseEnabled() bool {
	return c.ClickHouseURL != ""
}

// LogValue 对 ClickHouseURL 使用 logx.RedactURL 脱敏，防止日志或配置转储泄漏密码。
func (c OLAPConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Any("kafka_brokers", c.KafkaBrokers),
		slog.String("kafka_topic", c.KafkaTopic),
		slog.String("kafka_consumer_group", c.KafkaConsumerGroup),
		slog.String("clickhouse_url", logx.RedactURL(c.ClickHouseURL)),
		slog.Int("batch_size", c.BatchSize),
		slog.Duration("flush_interval", c.FlushInterval),
	)
}

// String 实现 fmt.Stringer，防止 %+v/%v 意外打印出 ClickHouse 连接串密码。
func (c OLAPConfig) String() string {
	return c.LogValue().String()
}

// LoadOLAPConfig 从环境变量加载并校验可选的 Kafka + ClickHouse OLAP 分析配置。
func LoadOLAPConfig() (OLAPConfig, error) {
	cfg := DefaultOLAPConfig()

	if rawBrokers := strings.TrimSpace(os.Getenv("KAFKA_BROKERS")); rawBrokers != "" {
		brokers, err := parseKafkaBrokers(rawBrokers)
		if err != nil {
			return OLAPConfig{}, err
		}
		cfg.KafkaBrokers = brokers
	}

	if topic := strings.TrimSpace(os.Getenv("KAFKA_CLICKS_TOPIC")); topic != "" {
		cfg.KafkaTopic = topic
	}
	if group := strings.TrimSpace(os.Getenv("KAFKA_CONSUMER_GROUP")); group != "" {
		cfg.KafkaConsumerGroup = group
	}
	cfg.ClickHouseURL = strings.TrimSpace(os.Getenv("CLICKHOUSE_URL"))

	if rawBatch := strings.TrimSpace(os.Getenv("OLAP_BATCH_SIZE")); rawBatch != "" {
		n, err := strconv.Atoi(rawBatch)
		if err != nil {
			return OLAPConfig{}, fmt.Errorf("OLAP_BATCH_SIZE: %w", err)
		}
		cfg.BatchSize = n
	}

	if rawInterval := strings.TrimSpace(os.Getenv("OLAP_FLUSH_INTERVAL")); rawInterval != "" {
		d, err := time.ParseDuration(rawInterval)
		if err != nil {
			return OLAPConfig{}, fmt.Errorf("OLAP_FLUSH_INTERVAL: %w", err)
		}
		cfg.FlushInterval = d
	}

	if err := validateOLAP(cfg); err != nil {
		return OLAPConfig{}, err
	}
	return cfg, nil
}

func parseKafkaBrokers(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	brokers := make([]string, 0, len(parts))
	for _, p := range parts {
		addr := strings.TrimSpace(p)
		if addr == "" {
			return nil, errors.New("KAFKA_BROKERS must not contain empty broker entries")
		}
		brokers = append(brokers, addr)
	}
	if len(brokers) == 0 {
		return nil, errors.New("KAFKA_BROKERS must contain at least one broker")
	}
	return brokers, nil
}

func validateOLAP(cfg OLAPConfig) error {
	if cfg.ClickHouseURL != "" {
		if err := validateClickHouseURL(cfg.ClickHouseURL); err != nil {
			return err
		}
	}
	if cfg.BatchSize <= 0 {
		return errors.New("OLAP_BATCH_SIZE must be positive")
	}
	if cfg.FlushInterval <= 0 {
		return errors.New("OLAP_FLUSH_INTERVAL must be positive")
	}
	return nil
}

func validateClickHouseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("CLICKHOUSE_URL must be a valid URL with host, got %q", logx.RedactURL(raw))
	}
	switch strings.ToLower(u.Scheme) {
	case "clickhouse", "tcp", "http", "https":
		return nil
	default:
		return fmt.Errorf("CLICKHOUSE_URL scheme must be clickhouse, tcp, http, or https, got %q", u.Scheme)
	}
}
