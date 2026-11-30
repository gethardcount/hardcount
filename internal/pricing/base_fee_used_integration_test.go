package pricing_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/testutil"
)

type baseFeeRig struct {
	t        *testing.T
	db       *postgres.DB
	ctx      context.Context
	tenantID string
	custID   string
	svc      *pricing.Service
	subs     *subscription.PostgresStore
}

func newBaseFeeRig(t *testing.T, name string) *baseFeeRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	c, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{ExternalID: "cus_base_fee", DisplayName: "Base Fee"})
	if err != nil {
		t.Fatalf("customer: %v", err)
	}
	return &baseFeeRig{t: t, db: db, ctx: ctx, tenantID: tenantID, custID: c.ID,
		svc: pricing.NewService(pricing.NewPostgresStore(db)), subs: subscription.NewPostgresStore(db)}
}

func (r *baseFeeRig) plan(code string) string {
	r.t.Helper()
	p, _, err := r.svc.CreatePlan(r.ctx, r.tenantID, pricing.CreatePlanInput{
		Code: code, Name: code, Currency: "USD", BillingInterval: domain.BillingMonthly,
		BaseAmountCents: 1000, BaseBillTiming: domain.BillInArrears,
	})
	if err != nil {
		r.t.Fatalf("plan: %v", err)
	}
	return p.ID
}

func (r *baseFeeRig) editFee(planID string) error {
	fee := int64(9000)
	_, err := r.svc.UpdatePlan(r.ctx, r.tenantID, planID, pricing.UpdatePlanInput{BaseAmountCents: &fee})
	return err
}

func (r *baseFeeRig) newSub(planID string) domain.Subscription {
	now := time.Now().UTC()
	end := now.AddDate(0, 1, 0)
	return domain.Subscription{
		Code: "sub-base-fee", DisplayName: "Base Fee", CustomerID: r.custID, PlanID: planID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeAnniversary, StartedAt: &now,
		CurrentBillingPeriodStart: &now, CurrentBillingPeriodEnd: &end, NextBillingAt: &end, BillingAnchorDay: now.Day(),
	}
}

func wantFeeFixed(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, errs.ErrValidation) || errs.Field(err) != "base_amount_cents" {
		t.Errorf("%s: %v, want the base fee refused", what, err)
	}
}

// The base fee of a plan that is only some subscription's scheduled plan is
// fixed. It can change again once the scheduled change is canceled.
func TestUpdatePlan_BaseFee_FixedOnAScheduledPlan(t *testing.T) {
	r := newBaseFeeRig(t, "Base Fee Scheduled")
	current, next := r.plan("current"), r.plan("next")
	sub, err := r.subs.Create(r.ctx, r.tenantID, r.newSub(current))
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := r.subs.WithTenantTx(r.ctx, r.tenantID, func(tx *sql.Tx) error {
		_, err := r.subs.SetPendingPlanTx(r.ctx, tx, r.tenantID, sub.ID, next, *sub.CurrentBillingPeriodEnd)
		return err
	}); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	wantFeeFixed(t, "a scheduled plan", r.editFee(next))
	if _, err := r.subs.ClearPendingPlan(r.ctx, r.tenantID, sub.ID); err != nil {
		t.Fatalf("cancel the change: %v", err)
	}
	if err := r.editFee(next); err != nil {
		t.Errorf("a plan no subscription uses any more: %v", err)
	}
}

// A base fee edit that runs beside the create of the plan's first
// subscription waits for it, then is refused.
func TestUpdatePlan_BaseFee_WaitsForACreate(t *testing.T) {
	r := newBaseFeeRig(t, "Base Fee Race")
	planID := r.plan("first")
	done := make(chan error, 1)
	_, err := r.subs.CreateWithBill(r.ctx, r.tenantID, r.newSub(planID), func(*sql.Tx, domain.Subscription) error {
		// The create holds the plan FOR KEY SHARE here.
		go func() { done <- r.editFee(planID) }()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			var n int
			if err := r.db.Pool.QueryRow(`SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%FROM plans WHERE id = $1 FOR UPDATE'`).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return nil
			}
		}
		return errors.New("the edit never waited for the plan")
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	select {
	case err := <-done:
		wantFeeFixed(t, "an edit beside a create", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the edit did not answer after the create committed")
	}
}
