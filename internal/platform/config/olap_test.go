package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func clearOLAPEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"KAFKA_BROKERS",
		"KAFKA_CLICKS_TOPIC",
		"KAFKA_CONSUMER_GROUP",
		"CLICKHOUSE_URL",
		"OLAP_BATCH_SIZE",
		"OLAP_FLUSH_INTERVAL",
	} {
		t.Setenv(key, "")
	}
}

func TestLoadOLAPConfig(t *testing.T) {
	tests := []struct {
		name           string
		env            map[string]string
		want           OLAPConfig
		wantKafkaOn    bool
		wantCHOn       bool
		wantErrContain string
	}{
		{
			name:        "all empty defaults disabled",
			want:        DefaultOLAPConfig(),
			wantKafkaOn: false,
			wantCHOn:    false,
		},
		{
			name: "whitespace only brokers treated as disabled",
			env: map[string]string{
				"KAFKA_BROKERS":  "   ",
				"CLICKHOUSE_URL": "   ",
			},
			want:        DefaultOLAPConfig(),
			wantKafkaOn: false,
			wantCHOn:    false,
		},
		{
			name: "full custom values trimmed",
			env: map[string]string{
				"KAFKA_BROKERS":        " 127.0.0.1:19092 , kafka-2:9092 ",
				"KAFKA_CLICKS_TOPIC":   " custom.clicks.v2 ",
				"KAFKA_CONSUMER_GROUP": " custom-group ",
				"CLICKHOUSE_URL":       " clickhouse://ori:secret@127.0.0.1:19000/ori_olap?dial_timeout=5s ",
				"OLAP_BATCH_SIZE":      "2500",
				"OLAP_FLUSH_INTERVAL":  "750ms",
			},
			want: OLAPConfig{
				KafkaBrokers:       []string{"127.0.0.1:19092", "kafka-2:9092"},
				KafkaTopic:         "custom.clicks.v2",
				KafkaConsumerGroup: "custom-group",
				ClickHouseURL:      "clickhouse://ori:secret@127.0.0.1:19000/ori_olap?dial_timeout=5s",
				BatchSize:          2500,
				FlushInterval:      750 * time.Millisecond,
			},
			wantKafkaOn: true,
			wantCHOn:    true,
		},
		{
			name: "clickhouse http scheme supported",
			env: map[string]string{
				"CLICKHOUSE_URL": "http://127.0.0.1:18123/ori_olap",
			},
			want: OLAPConfig{
				KafkaTopic:         DefaultOLAPKafkaTopic,
				KafkaConsumerGroup: DefaultOLAPKafkaConsumerGroup,
				ClickHouseURL:      "http://127.0.0.1:18123/ori_olap",
				BatchSize:          DefaultOLAPBatchSize,
				FlushInterval:      DefaultOLAPFlushInterval,
			},
			wantKafkaOn: false,
			wantCHOn:    true,
		},
		{
			name: "empty broker entry rejected",
			env: map[string]string{
				"KAFKA_BROKERS": "127.0.0.1:19092, ,kafka-2:9092",
			},
			wantErrContain: "KAFKA_BROKERS",
		},
		{
			name: "trailing comma broker rejected",
			env: map[string]string{
				"KAFKA_BROKERS": "127.0.0.1:19092,",
			},
			wantErrContain: "KAFKA_BROKERS",
		},
		{
			name: "lone comma broker rejected",
			env: map[string]string{
				"KAFKA_BROKERS": ",",
			},
			wantErrContain: "KAFKA_BROKERS",
		},
		{
			name: "invalid clickhouse scheme",
			env: map[string]string{
				"CLICKHOUSE_URL": "postgres://127.0.0.1:5432/ori",
			},
			wantErrContain: "CLICKHOUSE_URL scheme",
		},
		{
			name: "clickhouse url missing host",
			env: map[string]string{
				"CLICKHOUSE_URL": "clickhouse:///ori_olap",
			},
			wantErrContain: "CLICKHOUSE_URL",
		},
		{
			name: "non-numeric batch size",
			env: map[string]string{
				"OLAP_BATCH_SIZE": "abc",
			},
			wantErrContain: "OLAP_BATCH_SIZE",
		},
		{
			name: "zero batch size",
			env: map[string]string{
				"OLAP_BATCH_SIZE": "0",
			},
			wantErrContain: "OLAP_BATCH_SIZE must be positive",
		},
		{
			name: "negative batch size",
			env: map[string]string{
				"OLAP_BATCH_SIZE": "-10",
			},
			wantErrContain: "OLAP_BATCH_SIZE must be positive",
		},
		{
			name: "invalid flush interval",
			env: map[string]string{
				"OLAP_FLUSH_INTERVAL": "not-a-duration",
			},
			wantErrContain: "OLAP_FLUSH_INTERVAL",
		},
		{
			name: "zero flush interval",
			env: map[string]string{
				"OLAP_FLUSH_INTERVAL": "0s",
			},
			wantErrContain: "OLAP_FLUSH_INTERVAL must be positive",
		},
		{
			name: "negative flush interval",
			env: map[string]string{
				"OLAP_FLUSH_INTERVAL": "-1s",
			},
			wantErrContain: "OLAP_FLUSH_INTERVAL must be positive",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearOLAPEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			got, err := LoadOLAPConfig()
			if tc.wantErrContain != "" {
				if err == nil {
					t.Fatalf("LoadOLAPConfig() error = nil, want containing %q", tc.wantErrContain)
				}
				if !strings.Contains(err.Error(), tc.wantErrContain) {
					t.Fatalf("LoadOLAPConfig() error = %q, want containing %q", err.Error(), tc.wantErrContain)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadOLAPConfig() unexpected error: %v", err)
			}
			if !slices.Equal(got.KafkaBrokers, tc.want.KafkaBrokers) ||
				got.KafkaTopic != tc.want.KafkaTopic ||
				got.KafkaConsumerGroup != tc.want.KafkaConsumerGroup ||
				got.ClickHouseURL != tc.want.ClickHouseURL ||
				got.BatchSize != tc.want.BatchSize ||
				got.FlushInterval != tc.want.FlushInterval {
				t.Fatalf("LoadOLAPConfig() = %#v, want %#v", got, tc.want)
			}
			if got.KafkaEnabled() != tc.wantKafkaOn {
				t.Errorf("KafkaEnabled() = %v, want %v", got.KafkaEnabled(), tc.wantKafkaOn)
			}
			if got.ClickHouseEnabled() != tc.wantCHOn {
				t.Errorf("ClickHouseEnabled() = %v, want %v", got.ClickHouseEnabled(), tc.wantCHOn)
			}
		})
	}
}

func TestOLAPConfigRedactsClickHouseCredentials(t *testing.T) {
	cfg := OLAPConfig{
		KafkaBrokers:       []string{"127.0.0.1:19092"},
		KafkaTopic:         DefaultOLAPKafkaTopic,
		KafkaConsumerGroup: DefaultOLAPKafkaConsumerGroup,
		ClickHouseURL:      "clickhouse://olap_user:super-secret-pass@127.0.0.1:19000/ori_olap?password=query-secret&compress=lz4",
		BatchSize:          DefaultOLAPBatchSize,
		FlushInterval:      DefaultOLAPFlushInterval,
	}
	s := cfg.String()
	if strings.Contains(s, "super-secret-pass") {
		t.Fatalf("String() leaked clickhouse userinfo password: %s", s)
	}
	if strings.Contains(s, "query-secret") {
		t.Fatalf("String() leaked clickhouse query password: %s", s)
	}
	if !strings.Contains(s, "olap_user:xxxxx@127.0.0.1:19000/ori_olap") {
		t.Fatalf("String() should preserve redacted host/db info, got: %s", s)
	}
}
