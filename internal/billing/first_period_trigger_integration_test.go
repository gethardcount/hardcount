package billing_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestFirstPeriod_CreatedMidDay_BillsFullBase_E2E: ADR-012 snaps the first
// period start BACKWARD to the creation day's midnight, and the create opens
// the item's billing interval at that period start, not at the raw creation
// instant. The close then bills a full base for the first period, not
// "prorated 30/31 days" (found live, FLOW I1 invoice NIM-000247).
//
// Unlike TestFullBillingCycle_E2E (which backdates the period to a fixed
// past date, so the creation instant falls outside it), this test derives
// the period from the actual creation day's snap — never hardcode dates here:
// a test that stamps a wall-clock instant into a hardcoded period passes only
// while real-now is inside that period.
func TestFirstPeriod_CreatedMidDay_BillsFullBase_E2E(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := leadertest.Token(t, testutil.AdminPool(t), postgres.WithLivemode(context.Background(), false), leader.RoleBilling, leader.RoleDunning)

	customerStore := customer.NewPostgresStore(db)
	pricingStore := pricing.NewPostgresStore(db)
	subStore := subscription.NewPostgresStore(db)
	invoiceStore := invoice.NewPostgresStore(db)

	tenantID := testutil.CreateTestTenant(t, db, "First Period Corp")

	cust, err := customerStore.Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_first_period", DisplayName: "First Period Customer",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	plan, err := pricingStore.CreatePlan(ctx, tenantID, domain.Plan{
		Code: "first-period", Name: "First Period Plan", Currency: "USD",
		BillingInterval: domain.BillingMonthly, Status: domain.PlanActive,
		BaseAmountCents: 2900,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}

	// The ADR-012 first period for a sub created RIGHT NOW (default org
	// TZ = UTC): day-snapped start, one anniversary month forward —
	// exactly what firstPeriodFromStart stamps on a create that starts now.
	periodStart := domain.BeginningOfDayIn(time.Now().UTC(), time.UTC)
	anchorDay := domain.AnchorDayFor(periodStart, domain.BillingTimeAnniversary, domain.BillingMonthly, time.UTC)
	periodEnd := domain.NextBillingPeriodEnd(periodStart, domain.BillingTimeAnniversary, domain.BillingMonthly, time.UTC, anchorDay)

	sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-first-period", DisplayName: "First Period",
		CustomerID: cust.ID,
		Items:      []domain.SubscriptionItem{{PlanID: plan.ID, Quantity: 1}},
		Status:     domain.SubscriptionActive, BillingTime: domain.BillingTimeAnniversary,
		CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: &periodEnd,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, periodStart, periodEnd, periodEnd, anchorDay)

	// The item's interval opens at the period start, though the item was
	// created later that day.
	intervals, err := subStore.ListItemIntervals(ctx, tenantID, sub.ID)
	if err != nil {
		t.Fatalf("list item intervals: %v", err)
	}
	if len(intervals) != 1 || !intervals[0].StartsAt.Equal(periodStart) {
		t.Fatalf("intervals = %+v, want one opening at the period start %v", intervals, periodStart)
	}

	fakeClk := clock.NewFake(periodEnd.Add(time.Nanosecond))
	engine := newRealEngine(db, fakeClk)

	count, errs := engine.RunCycle(ctx, 50, nil)
	if len(errs) > 0 {
		t.Fatalf("billing cycle errors: %v", errs)
	}
	if count != 1 {
		t.Fatalf("expected 1 invoice, got %d", count)
	}

	invoices, _, err := invoiceStore.List(ctx, invoice.ListFilter{TenantID: tenantID})
	if err != nil {
		t.Fatalf("list invoices: %v", err)
	}
	if len(invoices) != 1 {
		t.Fatalf("expected 1 invoice, got %d", len(invoices))
	}

	items, err := invoiceStore.ListLineItems(ctx, tenantID, invoices[0].ID)
	if err != nil {
		t.Fatalf("list line items: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 base line item, got %d", len(items))
	}
	li := items[0]
	// Full $29: the interval opens at the period start, so the first
	// period is one whole segment.
	if li.AmountCents != 2900 {
		t.Errorf("base fee: got %d, want 2900 (full first period per ADR-012)", li.AmountCents)
	}
	if strings.Contains(li.Description, "prorated") {
		t.Errorf("base line claims proration on a full first period: %q", li.Description)
	}
	if li.BillingPeriodStart == nil || !li.BillingPeriodStart.Equal(periodStart) {
		t.Errorf("base line period start: got %v, want %v (the invoice period, not the creation instant)", li.BillingPeriodStart, periodStart)
	}
}
