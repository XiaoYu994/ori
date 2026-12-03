package main

import (
	"testing"

	"ori/internal/bulkimport"
	"ori/internal/link"
	"ori/internal/tenant"
	"ori/internal/webhook"
)

func TestDefaultEntitlementsAlignedWithDomainConstants(t *testing.T) {
	got := tenant.DefaultEntitlements()
	viaTenant := (tenant.Tenant{ID: 1}).Entitlements()
	if got != viaTenant {
		t.Fatalf("Tenant.Entitlements() = %+v, want %+v", viaTenant, got)
	}
	if got.MonthlyLinkQuota != tenant.DefaultMonthlyLinkQuota {
		t.Errorf("MonthlyLinkQuota = %d, want %d", got.MonthlyLinkQuota, tenant.DefaultMonthlyLinkQuota)
	}
	if tenant.DefaultMonthlyLinkQuota != 1000 {
		t.Errorf("DefaultMonthlyLinkQuota = %d, want 1000", tenant.DefaultMonthlyLinkQuota)
	}
	if got.MaxDomains != link.DefaultMaxDomainsPerTenant {
		t.Errorf("MaxDomains = %d, want %d", got.MaxDomains, link.DefaultMaxDomainsPerTenant)
	}
	if got.MaxTags != link.MaxTagsPerTenant {
		t.Errorf("MaxTags = %d, want %d", got.MaxTags, link.MaxTagsPerTenant)
	}
	if got.MaxWebhooks != webhook.MaxPerTenant {
		t.Errorf("MaxWebhooks = %d, want %d", got.MaxWebhooks, webhook.MaxPerTenant)
	}
	if got.MaxActiveImports != bulkimport.MaxActiveJobsPerTenant {
		t.Errorf("MaxActiveImports = %d, want %d", got.MaxActiveImports, bulkimport.MaxActiveJobsPerTenant)
	}
	if got.MaxImportRows != bulkimport.MaxImportRows {
		t.Errorf("MaxImportRows = %d, want %d", got.MaxImportRows, bulkimport.MaxImportRows)
	}
}
