package billing_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"
	"github.com/gethardcount/hardcount/internal/usage"
	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestFirstPeriod_CreatedMidDay_BillsFromTheDaysStart_E2E: ADR-012 snaps the
// first period start BACKWARD to the creation day's midnight, and the create
// opens the subscription's billing interval at that period start, not at the
// raw creation instant. The close then bills usage from midnight: a call at
// 00:00, before the create, is on the first invoice (found live, FLOW I1
// invoice NIM-000247).
//
// Unlike TestFullBillingCycle_E2E (which backdates the period to a fixed
// past date, so the creation instant falls outside it), this test derives
// the period from the actual creation day's snap — never hardcode dates here:
// a test that stamps a wall-clock instant into a hardcoded period passes only
// while real-now is inside that period.
func TestFirstPeriod_CreatedMidDay_BillsFromTheDaysStart_E2E(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := leadertest.Token(t, testutil.AdminPool(t), postgres.WithLivemode(context.Background(), false), leader.RoleBilling, leader.RoleDunning)

	customerStore := customer.NewPostgresStore(db)
	subStore := subscription.NewPostgresStore(db)
	invoiceStore := invoice.NewPostgresStore(db)

	tenantID := testutil.CreateTestTenant(t, db, "First Period Corp")

	cust, err := customerStore.Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_first_period", DisplayName: "First Period Customer",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	plan, meter := billedPlan(t, ctx, db, tenantID, "first-period")

	// The ADR-012 first period for a sub created RIGHT NOW (default org
	// TZ = UTC): day-snapped start, one anniversary month forward —
	// exactly what firstPeriodFromStart stamps on a create that starts now.
	periodStart := domain.BeginningOfDayIn(time.Now().UTC(), time.UTC)
	anchorDay := domain.AnchorDayFor(periodStart, domain.BillingTimeAnniversary, domain.BillingMonthly, time.UTC)
	periodEnd := domain.NextBillingPeriodEnd(periodStart, domain.BillingTimeAnniversary, domain.BillingMonthly, time.UTC, anchorDay)

	sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-first-period", DisplayName: "First Period",
		CustomerID: cust.ID,
		PlanID:     plan.ID,
		Status:     domain.SubscriptionActive, BillingTime: domain.BillingTimeAnniversary,
		CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: &periodEnd,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, periodStart, periodEnd, periodEnd, anchorDay)
	if _, err := usage.NewPostgresStore(db).Ingest(ctx, tenantID, domain.UsageEvent{
		CustomerID: cust.ID, MeterID: meter.ID, Quantity: decimal.NewFromInt(2900), Timestamp: periodStart,
	}); err != nil {
		t.Fatalf("usage at midnight: %v", err)
	}

	// The interval opens at the period start, though the subscription was
	// created later that day.
	intervals, err := subStore.ListPlanIntervals(ctx, tenantID, sub.ID)
	if err != nil {
		t.Fatalf("list plan intervals: %v", err)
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
		t.Fatalf("expected 1 usage line item, got %d", len(items))
	}
	li := items[0]
	// The interval opens at the period start, so the midnight call is billed.
	if li.LineType != domain.LineTypeUsage || li.AmountCents != 2900 {
		t.Errorf("line: %s %dc, want usage 2900c (the call at midnight, per ADR-012)", li.LineType, li.AmountCents)
	}
	if li.BillingPeriodStart == nil || !li.BillingPeriodStart.Equal(periodStart) {
		t.Errorf("usage line period start: got %v, want %v (the invoice period, not the creation instant)", li.BillingPeriodStart, periodStart)
	}
}
