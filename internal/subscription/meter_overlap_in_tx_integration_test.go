package subscription

import (
	"errors"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/pricing"
)

// The service's meter-overlap check (rejectMeterOverlap) reads the plans'
// meters before the write's transaction. A price for a new meter can commit
// in between: on a plan no one has used it runs no overlap check, and on a
// used plan its check cannot see the subscription that is not written yet.
// So the create checks again on its transaction, after its foreign-key check
// holds the plan FOR KEY SHARE. A price write holds its plan FOR UPDATE, so
// one that commits first is seen by that check, and one that comes later
// waits for the subscription and then refuses the meter (409 meter_overlap).
//
// The test plays the interleaving: the service's check has passed, then the
// price commits, then the store write runs.
//
// Mutation: drop the store's check, and the create commits a second live
// subscription that prices the meter.
func TestStore_MeterOverlapCheckedOnTheWritesTransaction(t *testing.T) {
	r := newLockOrderRig(t)
	at := clock.WithEffectiveNow(r.ctx, lockOrderPS)

	meterID := "mtr_overlap_in_tx"
	planA := createPlanPricing(t, r.db, r.ctx, r.tenantID, domain.Plan{
		Code: "overlap-a", Name: "overlap-a", Currency: "USD",
		BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears,
		BaseAmountCents: 1000, Status: domain.PlanActive,
	}, meterID)
	planP := createPlanPricing(t, r.db, r.ctx, r.tenantID, domain.Plan{
		Code: "overlap-p", Name: "overlap-p", Currency: "USD",
		BillingInterval: domain.BillingMonthly, BaseBillTiming: domain.BillInArrears,
		BaseAmountCents: 1000, Status: domain.PlanActive,
	})
	r.sub(t, "overlap-on-a", domain.SubscriptionActive, planA)

	// The service's check has passed for the create below: plan P priced no
	// meter. Now P prices the customer's meter. P is never-used, so the add
	// runs no overlap check.
	if _, err := r.pricing.AddPrice(r.ctx, r.tenantID, planP.ID, pricing.PriceInput{
		MeterID:    meterID,
		PriceShape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(1)},
	}); err != nil {
		t.Fatalf("add price on plan P: %v", err)
	}

	_, err := r.store.Create(at, r.tenantID, domain.Subscription{
		Code: "overlap-on-p", DisplayName: "overlap-on-p", CustomerID: r.custID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &lockOrderPS,
		CurrentBillingPeriodStart: &lockOrderPS, CurrentBillingPeriodEnd: &lockOrderPE, NextBillingAt: &lockOrderPE,
		PlanID: planP.ID,
	})
	if !errors.Is(err, errs.ErrInvalidState) {
		t.Fatalf("create = %v, want an invalid-state refusal: plan P bills a meter the customer already has", err)
	}

	var live int
	if err := r.admin.QueryRowContext(r.ctx, `
		SELECT count(*) FROM subscriptions WHERE customer_id = $1 AND plan_id = $2`,
		r.custID, planP.ID).Scan(&live); err != nil {
		t.Fatalf("count subscriptions on plan P: %v", err)
	}
	if live != 0 {
		t.Errorf("%d subscriptions of the customer on plan P, want 0", live)
	}
}
