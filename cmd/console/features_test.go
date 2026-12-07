package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"ori/internal/platform/config"
	"ori/internal/platform/safehttp"
)

func TestLoadAdminCLIStoreFeatures(t *testing.T) {
	// 无关的坏 WEBHOOK_SECRET_KEY 不应阻塞 key/tenant/member 命令。
	t.Setenv(config.EnvConfigPath, "")
	t.Setenv("WEBHOOK_SECRET_KEY", "bad-hex")
	t.Setenv("REDIS_URL", "redis://localhost:6379/0")

	got, err := loadAdminCLIStoreFeatures("")
	if err != nil {
		t.Fatalf("loadAdminCLIStoreFeatures without smtp: %v", err)
	}
	if got != (StoreFeatures{}) {
		t.Fatalf("StoreFeatures = %+v, want all false", got)
	}

	halfSMTP := writeTempYAML(t, "smtp:\n  host: smtp.example.com\n")
	if _, err := loadAdminCLIStoreFeatures(halfSMTP); err == nil || !strings.Contains(err.Error(), "smtp.from") {
		t.Fatalf("err = %v, want smtp.from required error", err)
	}

	fullSMTP := writeTempYAML(t, "smtp:\n  host: smtp.example.com\n  from: noreply@example.com\n")
	got, err = loadAdminCLIStoreFeatures(fullSMTP)
	if err != nil {
		t.Fatalf("loadAdminCLIStoreFeatures with smtp: %v", err)
	}
	if got != (StoreFeatures{Email: true}) {
		t.Fatalf("StoreFeatures = %+v, want Email=true only", got)
	}
}

func TestLoadLinkCLIStoreFeatures(t *testing.T) {
	t.Setenv(config.EnvConfigPath, "")
	t.Setenv("WEBHOOK_SECRET_KEY", "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")

	got, err := loadLinkCLIStoreFeatures()
	if err != nil {
		t.Fatalf("loadLinkCLIStoreFeatures: %v", err)
	}
	if got != (StoreFeatures{Webhooks: true}) {
		t.Fatalf("StoreFeatures = %+v, want Webhooks=true", got)
	}

	enabled, disabled := (StoreFeatures{RiskScan: true, Webhooks: true, Email: true}).enabledDisabled(true)
	if !slices.Equal(enabled, []string{"cache", "risk_scan", "webhooks", "email"}) {
		t.Fatalf("enabled = %v", enabled)
	}
	if !slices.Equal(disabled, []string{"analytics"}) {
		t.Fatalf("disabled = %v", disabled)
	}

	enabled, disabled = (StoreFeatures{Analytics: true}).consoleEnabledDisabled(false, true)
	if !slices.Equal(enabled, []string{"analytics", "web"}) {
		t.Fatalf("console enabled = %v", enabled)
	}
	if !slices.Equal(disabled, []string{"cache", "risk_scan", "webhooks", "email", "events"}) {
		t.Fatalf("console disabled = %v", disabled)
	}

	enabled, disabled = (StoreFeatures{Analytics: true}).consoleEnabledDisabled(true, false)
	if !slices.Equal(enabled, []string{"cache", "analytics", "events"}) {
		t.Fatalf("console enabled with redis = %v", enabled)
	}
	if !slices.Equal(disabled, []string{"risk_scan", "webhooks", "email", "web"}) {
		t.Fatalf("console disabled with redis = %v", disabled)
	}

	t.Setenv("WEBHOOK_SECRET_KEY", "bad-hex")
	if _, err := loadLinkCLIStoreFeatures(); err == nil {
		t.Fatal("expected error for invalid WEBHOOK_SECRET_KEY")
	}
}

func TestNewTitleFetcherRespectsOutboundAllowedPorts(t *testing.T) {
	// 默认 webmeta 允许 80/443；收紧 OutboundAllowedPorts 仅放行 443 后，80 端口必须在发包前被 ErrBlockedPort 拦截。
	fetcher := newTitleFetcher(ConsoleConfig{
		OutboundAllowedPorts: []int{443},
	}, nil)

	_, err := fetcher.FetchTitle(context.Background(), "http://example.com/")
	if !errors.Is(err, safehttp.ErrBlockedPort) {
		t.Fatalf("FetchTitle(http://example.com/) with AllowedPorts=[443] err = %v, want safehttp.ErrBlockedPort", err)
	}
}
