package billing_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// zoneChangeRig is a tenant in Asia/Kolkata billing a 10000 monthly fee in
// advance on the 1st, with the month [Jan 1, Feb 1) IST billed and paid; the
// tenant then moves to UTC. Read in UTC that month is [Dec 31 18:30, Jan 31
// 18:30): its start is off anchor 1.
type zoneChangeRig struct {
	t        *testing.T
	ctx      context.Context
	db       *postgres.DB
	tenantID string
	invoices *invoice.PostgresStore
	subs     *subscription.PostgresStore
	clk      *clock.Fake
	engine   *billing.Engine
	sub      domain.Subscription
}

var (
	zcIST, _ = time.LoadLocation("Asia/Kolkata")
	zcStart  = time.Date(2027, 1, 1, 0, 0, 0, 0, zcIST)
	zcEnd    = time.Date(2027, 2, 1, 0, 0, 0, 0, zcIST) // Jan 31 18:30 UTC
)

func newZoneChangeRig(t *testing.T) *zoneChangeRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	r := &zoneChangeRig{t: t, ctx: postgres.WithLivemode(context.Background(), false), db: db,
		invoices: invoice.NewPostgresStore(db), subs: subscription.NewPostgresStore(db), clk: clock.NewFake(zcStart.Add(time.Hour))}
	r.tenantID = testutil.CreateTestTenant(t, db, "Zone Change Seam")
	r.setZone("Asia/Kolkata")
	plan, err := pricing.NewPostgresStore(db).CreatePlan(r.ctx, r.tenantID, domain.Plan{
		Code: "adv", Name: "Advance", Currency: "USD", BillingInterval: domain.BillingMonthly, Status: domain.PlanActive,
		BaseAmountCents: 10000, BaseBillTiming: domain.BillInAdvance,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	r.engine = newRealEngine(db, r.clk)

	cust, err := customer.NewPostgresStore(db).Create(r.ctx, r.tenantID, domain.Customer{ExternalID: "cus_zc", DisplayName: "ZC"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	r.sub, err = r.subs.Create(r.ctx, r.tenantID, domain.Subscription{
		Code: "sub-zc", DisplayName: "ZC", CustomerID: cust.ID,
		Items:  []domain.SubscriptionItem{{PlanID: plan.ID, Quantity: 1}},
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeAnniversary,
		StartedAt: &zcStart, CurrentBillingPeriodStart: &zcStart, CurrentBillingPeriodEnd: &zcEnd,
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, r.ctx, db, r.tenantID, r.sub.ID, zcStart, zcEnd, zcEnd, 1)
	r.sub, err = r.subs.Get(r.ctx, r.tenantID, r.sub.ID)
	if err != nil {
		t.Fatalf("read sub: %v", err)
	}
	inv, err := r.engine.BillOnCreate(r.ctx, r.sub)
	if err != nil {
		t.Fatalf("BillOnCreate: %v", err)
	}
	if inv.TotalAmountCents != 10000 {
		t.Fatalf("the month's invoice = %d, want the whole fee, 10000", inv.TotalAmountCents)
	}
	r.pay(inv.ID, zcStart)
	r.setZone("UTC")
	return r
}

func (r *zoneChangeRig) setZone(tz string) {
	r.t.Helper()
	if _, err := tenant.NewSettingsStore(r.db).Update(r.ctx, r.tenantID, func(ts *domain.TenantSettings) error {
		ts.Timezone = tz
		return nil
	}); err != nil {
		r.t.Fatalf("set the zone to %s: %v", tz, err)
	}
}

func (r *zoneChangeRig) pay(invID string, at time.Time) {
	r.t.Helper()
	if _, err := r.invoices.MarkPaid(r.ctx, r.tenantID, invID, "pi_"+invID, at); err != nil {
		r.t.Fatalf("pay %s: %v", invID, err)
	}
}

// The close at the end of the month rolls, in UTC, from IST's Feb 1 boundary
// (Jan 31 18:30 UTC) to Feb 1 18:30 on anchor 1: a 1-day seam. Its renewal
// bills one day of a month from Jan 31, 1/28 (357; before, 1/31 by AddDate,
// 323).
func TestClose_TheSeamAfterAZoneChange_RenewsOneDayOf28(t *testing.T) {
	r := newZoneChangeRig(t)
	r.clk.Set(zcEnd.Add(time.Hour))
	if _, fails := r.engine.RunCycleForTenant(r.ctx, r.tenantID, 50); len(fails) > 0 {
		t.Fatalf("close: %v", fails)
	}
	invs, _, err := r.invoices.List(r.ctx, invoice.ListFilter{TenantID: r.tenantID, CustomerID: r.sub.CustomerID})
	if err != nil {
		t.Fatalf("list invoices: %v", err)
	}
	var renewal domain.Invoice
	for _, inv := range invs {
		if inv.BillingPeriodStart.Equal(zcEnd) {
			renewal = inv
		}
	}
	if renewal.ID == "" {
		t.Fatalf("no invoice for the seam from %v", zcEnd.UTC())
	}
	lines, err := r.invoices.ListLineItems(r.ctx, r.tenantID, renewal.ID)
	if err != nil {
		t.Fatalf("list lines: %v", err)
	}
	var base int64
	for _, li := range lines {
		if li.LineType == domain.LineTypeBaseFee {
			base += li.AmountCents
		}
	}
	if base != 357 {
		t.Errorf("the seam's renewal base = %d, want 357 (10000 × 1/28)", base)
	}
}
