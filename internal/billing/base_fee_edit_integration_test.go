package billing_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
)

// The close of a period applies a scheduled plan change and then fails, so
// the ended period is not billed yet and no subscription is on its plan. That
// plan's base fee stays fixed, and the close that runs next bills the fee the
// period was sold at.
func TestUpdatePlan_BaseFee_FixedWhileAnEndedPeriodIsUnbilled(t *testing.T) {
	f := newMeteredFixture(t, "Base Fee Unbilled Period")
	base, stop := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 60*time.Second)
	defer stop()
	// The period is sold at 1000, over one calendar month from its start: the
	// fixture's 30 days are less than a full cycle in a 31-day month, and the
	// fee would be prorated. A month from any start is that month's length,
	// so the fee is 1000 on every date.
	tx, err := f.db.BeginTx(base, postgres.TxTenant, f.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(base, `UPDATE plans SET base_amount_cents = 1000 WHERE id = $1`, f.planID); err != nil {
		t.Fatal(err)
	}
	f.cycleEnd = f.cycleStart.AddDate(0, 1, 0)
	if _, err := tx.ExecContext(base, `UPDATE subscriptions SET current_billing_period_end = $1, next_billing_at = $1 WHERE id = $2`, f.cycleEnd, f.subID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	next, _, err := f.pricingSvc.CreatePlan(base, f.tenantID, pricing.CreatePlanInput{
		Code: "pln_next", Name: "Next Plan", Currency: "USD", BillingInterval: domain.BillingMonthly,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	if _, err := f.subSvc.SchedulePlanChange(base, f.tenantID, f.subID, subscription.PlanChangeInput{PlanID: next.ID}); err != nil {
		t.Fatalf("schedule the plan change: %v", err)
	}
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	f.subAdapter.afterApply = cancel
	closeAt := clock.WithEffectiveNow(ctx, f.cycleEnd.Add(time.Hour))
	f.engine.RunCycleForTenant(closeAt, f.tenantID, 50)
	if invs := f.listInvoices(t, base); len(invs) != 0 {
		t.Fatalf("%d invoices after the failed close, want 0", len(invs))
	}

	fee := int64(5000)
	_, editErr := f.pricingSvc.UpdatePlan(base, f.tenantID, f.planID, pricing.UpdatePlanInput{BaseAmountCents: &fee})
	f.subAdapter.afterApply = nil
	f.engine.RunCycleForTenant(clock.WithEffectiveNow(base, f.cycleEnd.Add(2*time.Hour)), f.tenantID, 50)
	invs := f.listInvoices(t, base)
	if !errors.Is(editErr, errs.ErrValidation) || errs.Field(editErr) != "base_amount_cents" {
		t.Errorf("edit the base fee: %v, want it refused", editErr)
	}
	if len(invs) != 1 || invs[0].SubtotalCents != 1000 {
		t.Errorf("%d invoices %+v; want one for 1000, the fee the period was sold at", len(invs), invs)
	}
}
