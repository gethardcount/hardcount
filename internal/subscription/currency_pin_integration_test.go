package subscription

import (
	"context"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestCurrencyPin is the real-Postgres proof of the ADR-100 customer
// currency pin. The engine relabels rule-computed cents under one invoice
// currency without conversion, so a create must keep the customer's billing
// in ONE currency: a plan in another currency than the billing profile's is
// refused, and one in the same currency passes.
func TestCurrencyPin(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Currency Pin")

	custStore := customer.NewPostgresStore(db)
	cust, err := custStore.Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_currency_pin", DisplayName: "Currency Pin",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	pricingStore := pricing.NewPostgresStore(db)
	newPlan := func(code, currency, meterID string) domain.Plan {
		return createPlanPricing(t, db, ctx, tenantID, domain.Plan{
			Code: code, Name: code, Currency: currency,
			Status: domain.PlanActive,
		}, meterID)
	}
	usdA := newPlan("pin-usd-a", "USD", "mtr_pin_a")
	eurC := newPlan("pin-eur-c", "EUR", "mtr_pin_c")

	svc := NewService(NewPostgresStore(db), nil)
	svc.SetPlanReader(pricingStore)
	svc.SetProfileReader(custStore)

	create := func(code, planID string) (domain.Subscription, error) {
		return svc.Create(ctx, tenantID, CreateInput{
			Code: code, DisplayName: code, CustomerID: cust.ID,
			PlanID: planID,
		})
	}
	wantRefusal := func(err error, needle, scenario string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: want currency refusal, got nil", scenario)
		}
		if !strings.Contains(err.Error(), needle) {
			t.Fatalf("%s: refusal should mention %q, got: %v", scenario, needle, err)
		}
	}

	// Ordering bypass closed: profile EUR set FIRST (store-level, simulating
	// any pre-guard write), then a USD-plan sub refuses.
	if _, err := custStore.UpsertBillingProfile(ctx, tenantID, domain.CustomerBillingProfile{
		CustomerID: cust.ID, Currency: "EUR", ProfileStatus: domain.BillingProfileIncomplete,
	}); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	_, err = create("pin-usd-vs-profile", usdA.ID)
	wantRefusal(err, "billing profile", "profile-first ordering")

	// Coherent twin: EUR plan under the EUR profile passes.
	if _, err := create("pin-eur-ok", eurC.ID); err != nil {
		t.Fatalf("EUR sub under EUR profile must pass: %v", err)
	}
}
