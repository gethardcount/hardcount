package subscription

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestMeterOverlapGuard is the real-Postgres proof of the double-billing
// guard. Usage aggregation is customer+meter scoped with NO subscription
// filter (engine.AggregateForBillingPeriod), so two live subscriptions
// of one customer whose plans share a meter would each rate the same usage
// — the customer is invoiced twice for every token. Migration 0026 dropped
// the one-live-sub-per-customer index deferring enforcement to "application
// policy" that never existed until this guard.
//
// Only a real DB proves the conflict scan: it joins the meters of the
// customer's other live subscriptions' plans, which the in-memory fake stubs
// out.
func TestMeterOverlapGuard(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Meter Overlap Guard")

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_meter_guard", DisplayName: "Meter Guard",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	pricingStore := pricing.NewPostgresStore(db)
	newPlan := func(code string, meterIDs []string) domain.Plan {
		return createPlanPricing(t, db, ctx, tenantID, domain.Plan{
			Code: code, Name: code, Currency: "USD",
			BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears,
			BaseAmountCents: 1000, Status: domain.PlanActive,
		}, meterIDs...)
	}
	const meterTokens = "mtr_guard_tokens"
	const meterSeats = "mtr_guard_seats"
	planTokA := newPlan("guard-tok-a", []string{meterTokens})
	planTokB := newPlan("guard-tok-b", []string{meterTokens})
	planSeats := newPlan("guard-seats", []string{meterSeats})
	planFlat := newPlan("guard-flat", nil)

	svc := NewService(NewPostgresStore(db), nil)
	svc.SetPlanReader(pricingStore)
	svc.SetPlanMeterReader(pricingStore)

	create := func(code, planID string) (domain.Subscription, error) {
		return svc.Create(ctx, tenantID, CreateInput{
			Code: code, DisplayName: code, CustomerID: cust.ID,
			PlanID: planID, BillingTime: domain.BillingTimeAnniversary,
		})
	}
	wantConflict := func(err error, wantSub string) {
		t.Helper()
		var de *errs.DomainError
		if !errors.As(err, &de) || de.Kind != errs.ErrInvalidState {
			t.Fatalf("want InvalidState conflict, got: %v", err)
		}
		if !strings.Contains(de.Message, meterTokens) {
			t.Fatalf("conflict message must name the meter: %q", de.Message)
		}
		if wantSub != "" && !strings.Contains(de.Message, wantSub) {
			t.Fatalf("conflict message must name sub %q: %q", wantSub, de.Message)
		}
	}

	// A live sub billing the tokens meter.
	subA, err := create("guard-sub-a", planTokA.ID)
	if err != nil {
		t.Fatalf("create subA: %v", err)
	}

	// Cross-sub create block: a second live sub on the same meter (via a
	// DIFFERENT plan) is the double-billing shape — every token would be
	// rated once per sub.
	if _, err := create("guard-sub-b", planTokB.ID); err == nil {
		t.Fatal("second live sub on the same meter must be rejected")
	} else {
		wantConflict(err, "guard-sub-a")
	}

	// Disjoint meters stay allowed — the guard scopes to the money
	// invariant, not to one-sub-per-customer.
	if _, err := create("guard-sub-c", planSeats.ID); err != nil {
		t.Fatalf("disjoint-meter sub must be allowed: %v", err)
	}

	// Meterless plans pass the guard (base-fee-only add-on).
	if _, err := create("guard-sub-flat", planFlat.ID); err != nil {
		t.Fatalf("meterless sub must be allowed: %v", err)
	}

	// Canceling frees the meter: after subA terminates, the meter is
	// billable by a new sub again.
	if _, err := svc.Cancel(ctx, tenantID, subA.ID); err != nil {
		t.Fatalf("cancel subA: %v", err)
	}
	if _, err := create("guard-sub-d", planTokB.ID); err != nil {
		t.Fatalf("meter must be free after cancel: %v", err)
	}
}
