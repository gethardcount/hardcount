package subscription

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// onePlanRig is the subscription service on real Postgres, with one customer
// and plans that have no meters.
type onePlanRig struct {
	t        *testing.T
	db       *postgres.DB
	ctx      context.Context
	tenantID string
	custID   string
	store    *PostgresStore
	svc      *Service
}

func newOnePlanRig(t *testing.T, name string) *onePlanRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)
	r := &onePlanRig{t: t, db: db, ctx: ctx, tenantID: tenantID, store: NewPostgresStore(db)}
	r.custID = r.customer("cus_one_plan")
	r.svc = NewService(r.store, nil)
	r.svc.SetPlanReader(pricing.NewPostgresStore(db))
	r.svc.SetPlanMeterReader(pricing.NewPostgresStore(db))
	return r
}

func (r *onePlanRig) customer(externalID string) string {
	r.t.Helper()
	c, err := customer.NewPostgresStore(r.db).Create(r.ctx, r.tenantID, domain.Customer{ExternalID: externalID, DisplayName: externalID})
	if err != nil {
		r.t.Fatalf("create customer: %v", err)
	}
	return c.ID
}

func (r *onePlanRig) plan(code string, meters ...string) string {
	r.t.Helper()
	return createPlanPricing(r.t, r.db, r.ctx, r.tenantID, domain.Plan{
		Code: code, Name: code, Currency: "USD", BillingInterval: domain.BillingMonthly,
		BaseBillTiming: domain.BillInArrears, BaseAmountCents: 1000, Status: domain.PlanActive,
	}, meters...).ID
}

func (r *onePlanRig) create(custID, code, planID string) (domain.Subscription, error) {
	return r.svc.Create(r.ctx, r.tenantID, CreateInput{
		Code: code, DisplayName: code, CustomerID: custID, PlanID: planID, BillingTime: domain.BillingTimeAnniversary,
	})
}

func (r *onePlanRig) mustCreate(custID, code, planID string) domain.Subscription {
	r.t.Helper()
	sub, err := r.create(custID, code, planID)
	if err != nil {
		r.t.Fatalf("create %s: %v", code, err)
	}
	return sub
}

func (r *onePlanRig) schedule(sub domain.Subscription, planID string) error {
	_, err := r.svc.SchedulePlanChange(r.ctx, r.tenantID, sub.ID, PlanChangeInput{PlanID: planID})
	return err
}

// wantAlreadyOnPlan checks err is the refusal and names the other
// subscription's code.
func wantAlreadyOnPlan(t *testing.T, what string, err error, otherCode string) {
	t.Helper()
	if !errors.Is(err, errs.ErrInvalidState) || errs.Code(err) != "already_on_plan" || errs.Field(err) != "plan_id" || !strings.Contains(fmt.Sprint(err), otherCode) {
		t.Errorf("%s: %v, want already_on_plan naming %s", what, err, otherCode)
	}
}

// A customer has at most one active subscription on a plan. A second is
// refused when it is created and when a plan change onto the plan is
// scheduled, whether the other subscription is on the plan or is scheduled to
// move to it.
func TestOneSubscriptionPerPlan(t *testing.T) {
	r := newOnePlanRig(t, "One Subscription Per Plan")
	fee, other, next := r.plan("fee"), r.plan("other"), r.plan("next")

	first := r.mustCreate(r.custID, "sub-first", fee)
	_, err := r.create(r.custID, "sub-second", fee)
	wantAlreadyOnPlan(t, "a second create on the plan", err, "sub-first")

	onOther := r.mustCreate(r.custID, "sub-other", other)
	wantAlreadyOnPlan(t, "a change onto the plan another subscription is on", r.schedule(onOther, fee), "sub-first")

	if err := r.schedule(onOther, next); err != nil {
		t.Fatalf("schedule a change onto a free plan: %v", err)
	}
	_, err = r.create(r.custID, "sub-third", next)
	wantAlreadyOnPlan(t, "a create on the plan another subscription moves to", err, "sub-other")
	wantAlreadyOnPlan(t, "a change onto the plan another subscription moves to", r.schedule(first, next), "sub-other")
	_, err = r.create(r.custID, "sub-fourth", other)
	wantAlreadyOnPlan(t, "a create on the plan another subscription leaves later", err, "sub-other")

	// A plan with meters answers the same code, not the meter's.
	metered := r.plan("metered", "mtr_one_plan")
	r.mustCreate(r.custID, "sub-metered", metered)
	_, err = r.create(r.custID, "sub-metered-second", metered)
	wantAlreadyOnPlan(t, "a second create on a plan with meters", err, "sub-metered")

	// Scheduling the same change again is not a second subscription.
	if err := r.schedule(onOther, next); err != nil {
		t.Errorf("schedule the same change again: %v", err)
	}
	// Another customer may be on the plan.
	r.mustCreate(r.customer("cus_one_plan_other"), "sub-other-customer", fee)
	// A canceled subscription frees the plan, whatever its code ends in.
	if _, err := r.svc.Cancel(r.ctx, r.tenantID, first.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	r.mustCreate(r.custID, "sub-first-2", fee)
	_, err = r.create(r.custID, "sub-fifth", fee)
	wantAlreadyOnPlan(t, "a create beside a subscription whose code ends in -2", err, "sub-first-2")
}

// Two writers that put one customer on a plan at once: the second waits for
// the customer's lock, then is refused.
func TestOneSubscriptionPerPlan_TwoAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second func(r *onePlanRig, onOther domain.Subscription, plan string) error
	}{
		{"two creates", func(r *onePlanRig, _ domain.Subscription, plan string) error {
			_, err := r.create(r.custID, "sub-late", plan)
			return err
		}},
		{"a create beside a scheduled change", func(r *onePlanRig, onOther domain.Subscription, plan string) error {
			return r.schedule(onOther, plan)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOnePlanRig(t, "One Plan At Once "+tc.name)
			plan := r.plan("fee")
			onOther := r.mustCreate(r.custID, "sub-other", r.plan("other"))
			done := make(chan error, 1)
			now := time.Now().UTC()
			end := now.AddDate(0, 1, 0)
			_, err := r.store.CreateWithBill(r.ctx, r.tenantID, domain.Subscription{
				Code: "sub-early", DisplayName: "early", CustomerID: r.custID, PlanID: plan,
				Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeAnniversary, StartedAt: &now,
				CurrentBillingPeriodStart: &now, CurrentBillingPeriodEnd: &end, NextBillingAt: &end, BillingAnchorDay: now.Day(),
			}, func(*sql.Tx, domain.Subscription) error {
				// The first create holds the customer's lock here.
				go func() { done <- tc.second(r, onOther, plan) }()
				return r.waitForAdvisoryLock()
			})
			if err != nil {
				t.Fatalf("the first create: %v", err)
			}
			wantAlreadyOnPlan(t, "the second writer", <-done, "sub-early")
		})
	}
}

// waitForAdvisoryLock returns once a statement waits for the customer-rules
// lock, and fails after 10 seconds.
func (r *onePlanRig) waitForAdvisoryLock() error {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var n int
		if err := r.db.Pool.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%pg_advisory_xact_lock%'`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
	}
	return errors.New("no statement waited for the customer-rules lock")
}
