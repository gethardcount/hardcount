package tenant_test

import (
	"context"
	"testing"

	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestSettingsStore_GetSynthesizesDefaultsOnMiss covers the
// data-layer fix for orphan tenants without settings rows. Get
// must return Hardcount defaults (no ErrNotFound) so the engine
// path never sees the missing-row case.
func TestSettingsStore_GetSynthesizesDefaultsOnMiss(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := tenant.NewSettingsStore(db)
	tenantID := testutil.CreateTestTenant(t, db, "Settings Defaults Tenant")

	// Note: CreateTestTenant doesn't seed tenant_settings — bootstrap
	// path does that, but the test fixture intentionally leaves it
	// empty so we can exercise the synthesize-defaults branch.

	got, err := store.Get(postgres.WithLivemode(context.Background(), false), tenantID)
	if err != nil {
		t.Fatalf("Get on missing settings should synthesize defaults, got error: %v", err)
	}
	want := tenant.DefaultSettings(tenantID)
	if got.TenantID != want.TenantID ||
		got.DefaultCurrency != want.DefaultCurrency ||
		got.Timezone != want.Timezone ||
		got.InvoicePrefix != want.InvoicePrefix ||
		got.NetPaymentTerms != want.NetPaymentTerms ||
		got.TaxProvider != want.TaxProvider {
		t.Errorf("synthesized defaults mismatch:\n  got  %+v\n  want %+v", got, want)
	}
}
