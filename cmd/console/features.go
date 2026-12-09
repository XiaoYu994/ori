package main

import (
	"database/sql"
	"os"
	"strings"

	"ori/internal/analytics"
	"ori/internal/demo"
	"ori/internal/identity/identitypg"
	"ori/internal/identity/invitejob"
	"ori/internal/link/domainjob"
	"ori/internal/link/linkpg"
	"ori/internal/pgtx"
	"ori/internal/platform/config"
	"ori/internal/risk"
	"ori/internal/webhook"
)

/*
StoreFeatures 汇总 console serve、console worker 与运维 CLI 共用的存储级外围特性开关。
三类入口共用 newConfiguredPostgresStore 构造 linkpg.Store，确保无论通过 HTTP、后台风控
还是 CLI（link ban/unban、member invite）写库，挂载的事务钩子完全一致。
*/
type StoreFeatures struct {
	Analytics        bool // features.analytics / FEATURE_ANALYTICS
	RiskScan         bool // features.risk_scan / FEATURE_RISK_SCAN
	Webhooks         bool // WEBHOOK_SECRET_KEY 非空
	SkipDemoWebhooks bool // DEMO_MODE / DEMO_RESET_INTERVAL 启用时跳过内置演示组织的 Webhook 扇出
	Email            bool // smtp.host 非空
}

type featureStatus struct {
	name string
	on   bool
}

func partitionFeatures(items []featureStatus) (enabled, disabled []string) {
	for _, item := range items {
		if item.on {
			enabled = append(enabled, item.name)
		} else {
			disabled = append(disabled, item.name)
		}
	}
	return enabled, disabled
}

func (f StoreFeatures) enabledDisabled(cacheEnabled bool) (enabled, disabled []string) {
	return partitionFeatures([]featureStatus{
		{"cache", cacheEnabled},
		{"analytics", f.Analytics},
		{"risk_scan", f.RiskScan},
		{"webhooks", f.Webhooks},
		{"email", f.Email},
	})
}

func (f StoreFeatures) consoleEnabledDisabled(cacheEnabled, webEnabled bool) (enabled, disabled []string) {
	return partitionFeatures([]featureStatus{
		{"cache", cacheEnabled},
		{"analytics", f.Analytics},
		{"risk_scan", f.RiskScan},
		{"webhooks", f.Webhooks},
		{"email", f.Email},
		{"events", cacheEnabled},
		{"web", webEnabled},
	})
}

/*
loadEmailEnabled 与 worker 保持一致的 SMTP 启用口径：
smtp.host 为空表示关闭异步发信；非空时通过 SMTPConfig.Validate() 校验全部发信参数，避免 serve 入队而 worker 启动失败。
*/
func loadEmailEnabled(file *config.File) (bool, error) {
	smtpCfg, err := loadSMTPFromFile(file)
	if err != nil {
		return false, err
	}
	if err := smtpCfg.Validate(); err != nil {
		return false, err
	}
	return smtpCfg.Enabled(), nil
}

// loadAdminCLIStoreFeatures 只加载 key/tenant/member 运维命令实际可能触发的钩子（仅 member invite 涉及 Email），
// 避免无关的 WEBHOOK_SECRET_KEY 或 REDIS_URL 影响 key/tenant 命令执行。
func loadAdminCLIStoreFeatures(configPath string) (StoreFeatures, error) {
	file, err := config.LoadFile(config.ResolvePath(configPath))
	if err != nil {
		return StoreFeatures{}, err
	}
	emailEnabled, err := loadEmailEnabled(file)
	if err != nil {
		return StoreFeatures{}, err
	}
	return StoreFeatures{
		Email: emailEnabled,
	}, nil
}

// loadLinkCLIStoreFeatures 加载 link ban/unban 命令实际可能触发的 Webhook 钩子。
func loadLinkCLIStoreFeatures() (StoreFeatures, error) {
	webhookKey := strings.TrimSpace(os.Getenv("WEBHOOK_SECRET_KEY"))
	if webhookKey != "" {
		if _, err := webhook.ParseMasterKeyHex(webhookKey); err != nil {
			return StoreFeatures{}, err
		}
	}
	return StoreFeatures{
		Webhooks: webhookKey != "",
	}, nil
}

func newConfiguredPostgresStore(db *sql.DB, f StoreFeatures) *linkpg.Store {
	hooks := []pgtx.TxHook{domainjob.VerifyHook()}
	if f.RiskScan {
		hooks = append(hooks, risk.ScanHook())
	}
	if f.Webhooks {
		var whOpts []webhook.FanoutOption
		if f.SkipDemoWebhooks {
			whOpts = append(whOpts, webhook.WithExcludedTenantExternalIDs(demo.TeamOrgExternalID, demo.PersonalOrgExternalID))
		}
		hooks = append(hooks, webhook.FanoutHook(whOpts...))
	}
	if f.Analytics {
		hooks = append(hooks, analytics.PurgeHook())
	}
	return linkpg.NewStore(db,
		linkpg.WithAnalytics(f.Analytics),
		linkpg.WithTxHooks(hooks...),
	)
}

func newConfiguredIdentityStore(db *sql.DB, f StoreFeatures, cache linkpg.LinkCacheInvalidator, extraOpts ...identitypg.Option) *identitypg.Store {
	hooks := []pgtx.TxHook{
		linkpg.TenantDeleteHook(cache),
		webhook.TenantDeleteHook(),
	}
	if f.Email {
		hooks = append(hooks, invitejob.InvitationEmailHook())
	}
	opts := make([]identitypg.Option, 0, 1+len(extraOpts))
	opts = append(opts, identitypg.WithTxHooks(hooks...))
	opts = append(opts, extraOpts...)
	return identitypg.NewStore(db, opts...)
}
