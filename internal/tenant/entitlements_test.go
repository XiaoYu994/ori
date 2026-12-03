package tenant

import "testing"

func TestDefaultEntitlements(t *testing.T) {
	got := DefaultEntitlements()
	viaTenant := (Tenant{ID: 1}).Entitlements()
	if got != viaTenant {
		t.Fatalf("Tenant.Entitlements() = %+v, want %+v", viaTenant, got)
	}
	if got.MonthlyLinkQuota != DefaultMonthlyLinkQuota || got.MonthlyLinkQuota <= 0 {
		t.Errorf("MonthlyLinkQuota = %d, want %d", got.MonthlyLinkQuota, DefaultMonthlyLinkQuota)
	}
	if got.MaxDomains != DefaultMaxDomains || got.MaxDomains <= 0 {
		t.Errorf("MaxDomains = %d, want %d", got.MaxDomains, DefaultMaxDomains)
	}
	if got.MaxTags != DefaultMaxTags || got.MaxTags <= 0 {
		t.Errorf("MaxTags = %d, want %d", got.MaxTags, DefaultMaxTags)
	}
	if got.MaxWebhooks != DefaultMaxWebhooks || got.MaxWebhooks <= 0 {
		t.Errorf("MaxWebhooks = %d, want %d", got.MaxWebhooks, DefaultMaxWebhooks)
	}
	if got.MaxActiveImports != DefaultMaxActiveImports || got.MaxActiveImports <= 0 {
		t.Errorf("MaxActiveImports = %d, want %d", got.MaxActiveImports, DefaultMaxActiveImports)
	}
	if got.MaxImportRows != DefaultMaxImportRows || got.MaxImportRows <= 0 {
		t.Errorf("MaxImportRows = %d, want %d", got.MaxImportRows, DefaultMaxImportRows)
	}
}
