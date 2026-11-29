package billing_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/platform/walk"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// subStoreAdapter wraps subscription.PostgresStore to implement billing.SubscriptionReader
type subStoreAdapter struct {
	store *subscription.PostgresStore
}

func (a *subStoreAdapter) GetDueBilling(ctx context.Context, now, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error) {
	return a.store.GetDueBilling(ctx, now, dueBy, exclude, limit)
}

func (a *subStoreAdapter) GetDueBillingForTenant(ctx context.Context, tenantID string, now, dueBy time.Time, exclude []string, limit int) ([]domain.Subscription, error) {
	return a.store.GetDueBillingForTenant(ctx, tenantID, now, dueBy, exclude, limit)
}

func (a *subStoreAdapter) Get(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return a.store.Get(ctx, tenantID, id)
}

func (a *subStoreAdapter) RecordBillingFailure(ctx context.Context, tenantID, id string, f subscription.BillingFailureWrite) (bool, error) {
	return a.store.RecordBillingFailure(ctx, tenantID, id, f)
}

func (a *subStoreAdapter) WithTenantTx(ctx context.Context, tenantID string, fn func(tx *sql.Tx) error) error {
	return a.store.WithTenantTx(ctx, tenantID, fn)
}

func (a *subStoreAdapter) ClosePeriodTx(ctx context.Context, tx *sql.Tx, tenantID, id string, expected subscription.PeriodSnapshot, start, end, next time.Time) error {
	return a.store.ClosePeriodTx(ctx, tx, tenantID, id, expected, start, end, next)
}

func (a *subStoreAdapter) ApplyDuePendingItemPlansAtomic(ctx context.Context, tenantID, id string, now, appliedAt time.Time) (subscription.AppliedPlanChanges, error) {
	return a.store.ApplyDuePendingItemPlansAtomic(ctx, tenantID, id, now, appliedAt)
}

func (a *subStoreAdapter) EnqueueEventTx(ctx context.Context, tx *sql.Tx, tenantID, id, eventType string, extra map[string]any) error {
	return a.store.EnqueueEventTx(ctx, tx, tenantID, id, eventType, extra)
}

func (a *subStoreAdapter) FireScheduledCancellationTx(ctx context.Context, tx *sql.Tx, tenantID, id string, expected subscription.PeriodSnapshot, at time.Time) (domain.Subscription, error) {
	return a.store.FireScheduledCancellationTx(ctx, tx, tenantID, id, expected, at)
}

func (a *subStoreAdapter) ClearPauseCollection(ctx context.Context, tenantID, id string) (domain.Subscription, error) {
	return a.store.ClearPauseCollection(ctx, tenantID, id, nil)
}

func (a *subStoreAdapter) ListWithThresholds(ctx context.Context, livemode bool, afterID string, limit int) ([]domain.Subscription, error) {
	return a.store.ListWithThresholds(ctx, livemode, afterID, limit)
}

// pricingStoreAdapter wraps pricing.PostgresStore to implement billing.PricingReader
type pricingStoreAdapter struct {
	store *pricing.PostgresStore
}

func (a *pricingStoreAdapter) GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error) {
	return a.store.GetPlan(ctx, tenantID, id)
}

func (a *pricingStoreAdapter) GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error) {
	return a.store.GetMeter(ctx, tenantID, id)
}

func (a *pricingStoreAdapter) PlanPricesAt(ctx context.Context, tenantID, planID string, at time.Time) ([]domain.PlanPrice, error) {
	return a.store.PlanPricesAt(ctx, tenantID, planID, at)
}

func (a *pricingStoreAdapter) GetOverrideAt(ctx context.Context, tenantID, customerID, priceID string, at time.Time) (domain.CustomerPriceOverride, error) {
	return a.store.GetOverrideAt(ctx, tenantID, customerID, priceID, at)
}

// usageStoreAdapter wraps usage.PostgresStore to implement billing.UsageAggregator
type usageStoreAdapter struct {
	store *usage.PostgresStore
}

func (a *usageStoreAdapter) AggregateForBillingPeriodByAgg(ctx context.Context, tenantID, customerID string, meters map[string]string, from, to time.Time) (map[string]decimal.Decimal, error) {
	return a.store.AggregateForBillingPeriodByAgg(ctx, tenantID, customerID, meters, from, to)
}

func (a *usageStoreAdapter) AggregateClaims(ctx context.Context, tenantID, customerID, meterID, aggregation string, claims []domain.UsageClaim, from, to time.Time) ([]domain.ClaimedUsage, error) {
	return a.store.AggregateClaims(ctx, tenantID, customerID, meterID, aggregation, claims, from, to)
}

// invoiceStoreAdapter wraps invoice.PostgresStore to implement billing.InvoiceWriter
type invoiceStoreAdapter struct {
	store *invoice.PostgresStore
}

func (a *invoiceStoreAdapter) GetInvoice(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	return a.store.Get(ctx, tenantID, id)
}

func (a *invoiceStoreAdapter) MarkPaid(ctx context.Context, tenantID, id string, stripePaymentIntentID string, paidAt time.Time) (domain.Invoice, error) {
	return a.store.MarkPaid(ctx, tenantID, id, stripePaymentIntentID, paidAt)
}

func (a *invoiceStoreAdapter) CreateInvoiceWithLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error) {
	return a.store.CreateWithLineItemsTx(ctx, tx, tenantID, inv, items)
}

func (a *invoiceStoreAdapter) SetNoPMNotifiedAt(ctx context.Context, tenantID, id string, at time.Time) error {
	return a.store.SetNoPMNotifiedAt(ctx, tenantID, id, at)
}

func (a *invoiceStoreAdapter) SetInvoiceEmailedAt(ctx context.Context, tenantID, id string, at time.Time) error {
	return a.store.SetInvoiceEmailedAt(ctx, tenantID, id, at)
}

func (a *invoiceStoreAdapter) SetAutoChargePending(ctx context.Context, tenantID, id string, pending bool) error {
	return a.store.SetAutoChargePending(ctx, tenantID, id, pending)
}

func (a *invoiceStoreAdapter) ChargeClaimStateOf(ctx context.Context, tenantID, id string) (domain.ChargeClaimState, error) {
	return a.store.ChargeClaimStateOf(ctx, tenantID, id)
}

func (a *invoiceStoreAdapter) ClaimAutoCharge(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	return a.store.ClaimAutoCharge(ctx, tenantID, id)
}

func (a *invoiceStoreAdapter) ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error {
	return a.store.ReleaseChargeHold(ctx, tenantID, id, hold)
}

func (a *invoiceStoreAdapter) ListAutoChargePending(ctx context.Context, after walk.Key, limit int) ([]domain.Invoice, error) {
	return a.store.ListAutoChargePending(ctx, after, limit)
}

func (a *invoiceStoreAdapter) ListFailedWithoutDunningRun(ctx context.Context, olderThan time.Time, limit int) ([]domain.Invoice, error) {
	return a.store.ListFailedWithoutDunningRun(ctx, olderThan, limit)
}

func (a *invoiceStoreAdapter) SetTaxTransaction(ctx context.Context, tenantID, id string, taxTransactionID string) error {
	return a.store.SetTaxTransaction(ctx, tenantID, id, taxTransactionID)
}

func (a *invoiceStoreAdapter) ListLineItems(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error) {
	return a.store.ListLineItems(ctx, tenantID, invoiceID)
}

func (a *invoiceStoreAdapter) UpdateTaxAtomic(ctx context.Context, tenantID, invoiceID string, update domain.InvoiceTaxRetryUpdate, lineItems []domain.InvoiceLineItem,
	then func(ctx context.Context, tx *sql.Tx, taxed domain.Invoice) error,
) (domain.Invoice, error) {
	return a.store.UpdateTaxAtomic(ctx, tenantID, invoiceID, update, lineItems, then)
}

func (a *invoiceStoreAdapter) RecordTaxRetryAttempt(ctx context.Context, tenantID, invoiceID string, nextRetryAt *time.Time) error {
	return a.store.RecordTaxRetryAttempt(ctx, tenantID, invoiceID, nextRetryAt)
}

func (a *invoiceStoreAdapter) GetLatestThresholdInvoiceForCycle(ctx context.Context, tenantID, subscriptionID string, periodStart, periodEnd time.Time) (domain.Invoice, error) {
	return a.store.GetLatestThresholdInvoiceForCycle(ctx, tenantID, subscriptionID, periodStart, periodEnd)
}

func (a *invoiceStoreAdapter) GetLatestThresholdInvoiceForCycleTx(ctx context.Context, tx *sql.Tx, tenantID, subscriptionID string, periodStart, periodEnd time.Time) (domain.Invoice, error) {
	return a.store.GetLatestThresholdInvoiceForCycleTx(ctx, tx, tenantID, subscriptionID, periodStart, periodEnd)
}

func (a *invoiceStoreAdapter) GetThresholdInvoiceForCycleAnyStatus(ctx context.Context, tenantID, subscriptionID string, periodStart, periodEnd time.Time) (domain.Invoice, error) {
	return a.store.GetThresholdInvoiceForCycleAnyStatus(ctx, tenantID, subscriptionID, periodStart, periodEnd)
}

// TestFullBillingCycle_E2E tests the complete flow against real Postgres:
// tenant → customer → meter → plan with prices → subscription → usage → billing engine → invoice
func TestFullBillingCycle_E2E(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := leadertest.Token(t, testutil.AdminPool(t), postgres.WithLivemode(context.Background(), false), leader.RoleBilling, leader.RoleDunning)

	// Stores
	customerStore := customer.NewPostgresStore(db)
	pricingStore := pricing.NewPostgresStore(db)
	subStore := subscription.NewPostgresStore(db)
	usageStore := usage.NewPostgresStore(db)
	invoiceStore := invoice.NewPostgresStore(db)

	// 1. Create tenant
	tenantID := testutil.CreateTestTenant(t, db, "Billing Test Corp")

	// 2. Create customer
	cust, err := customerStore.Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_billing_test", DisplayName: "Test Customer",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	// 3. Create meters
	apiMeter, err := pricingStore.CreateMeter(ctx, tenantID, domain.Meter{
		EventName: "api_calls", Name: "API Calls", Unit: "calls", Aggregation: "sum",
	})
	if err != nil {
		t.Fatalf("create api meter: %v", err)
	}
	storageMeter, err := pricingStore.CreateMeter(ctx, tenantID, domain.Meter{
		EventName: "storage_gb", Name: "Storage", Unit: "GB", Aggregation: "sum",
	})
	if err != nil {
		t.Fatalf("create storage meter: %v", err)
	}

	// 4. Create the plan with its prices: API calls graduated, $0.10 per
	// call up to 1000 then $0.05; storage $25 per GB.
	plan, _ := createPlanWithPrices(t, db, ctx, tenantID, domain.Plan{
		Code: "pro", Name: "Pro Plan", Currency: "USD",
		BillingInterval: domain.BillingMonthly, Status: domain.PlanActive,
		BaseAmountCents: 4900, BaseBillTiming: domain.BillInArrears, // $49 base
	},
		priceOn{meterID: apiMeter.ID, shape: domain.PriceShape{Mode: domain.PricingGraduated, Tiers: []domain.RatingTier{
			{UpTo: new(int64(1000)), UnitAmountCents: decimal.NewFromInt(10)},
			{UpTo: nil, UnitAmountCents: decimal.NewFromInt(5)},
		}}},
		catchAll(storageMeter.ID, "2500"),
	)

	// 6. Create subscription with billing period set
	periodStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	nextBilling := periodEnd

	sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-e2e-001", DisplayName: "Pro Monthly",
		CustomerID: cust.ID,
		Items:      []domain.SubscriptionItem{{PlanID: plan.ID, Quantity: 1}},
		Status:     domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &periodStart,
		CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: bivPE(periodStart),
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}

	// Set billing period
	subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, periodStart, periodEnd, nextBilling, 0)

	// 7. Ingest usage events
	for i := 0; i < 5; i++ {
		ts := periodStart.Add(time.Duration(i) * 24 * time.Hour)
		_, err := usageStore.Ingest(ctx, tenantID, domain.UsageEvent{
			CustomerID: cust.ID, MeterID: apiMeter.ID,
			Quantity: decimal.NewFromInt(300), Timestamp: ts,
		})
		if err != nil {
			t.Fatalf("ingest api usage %d: %v", i, err)
		}
	}
	// Total API calls: 5 * 300 = 1500

	_, err = usageStore.Ingest(ctx, tenantID, domain.UsageEvent{
		CustomerID: cust.ID, MeterID: storageMeter.ID,
		Quantity: decimal.NewFromInt(50), Timestamp: periodStart.Add(48 * time.Hour),
	})
	if err != nil {
		t.Fatalf("ingest storage usage: %v", err)
	}
	// Total storage: 50 GB

	// 8. Run billing engine with a real settings store (exercises the
	// UPSERT path in NextInvoiceNumber for a tenant with no prior settings row).
	// Pin the engine clock just past period_end so only one period
	// is due — the post-ADR-028 per-sub period loop would otherwise
	// catch up multiple cycles using wall-clock time and the test's
	// 2026-03/04 fixture period.
	fakeClk := clock.NewFake(periodEnd.Add(time.Nanosecond))
	engine := newRealEngine(db, fakeClk)

	count, errs := engine.RunCycle(ctx, 50, nil)
	if len(errs) > 0 {
		t.Fatalf("billing cycle errors: %v", errs)
	}
	if count != 1 {
		t.Fatalf("expected 1 invoice, got %d", count)
	}

	// 9. Verify invoice
	invoices, total, err := invoiceStore.List(ctx, invoice.ListFilter{TenantID: tenantID})
	if err != nil {
		t.Fatalf("list invoices: %v", err)
	}
	if total != 1 {
		t.Fatalf("expected 1 invoice, got %d", total)
	}

	inv := invoices[0]
	if inv.CustomerID != cust.ID {
		t.Errorf("customer_id: got %q, want %q", inv.CustomerID, cust.ID)
	}
	if inv.SubscriptionID != sub.ID {
		t.Errorf("subscription_id: got %q, want %q", inv.SubscriptionID, sub.ID)
	}
	if inv.Status != domain.InvoiceFinalized {
		t.Errorf("status: got %q, want finalized", inv.Status)
	}

	// Expected totals:
	// Base fee: $49.00 = 4900 cents
	// API: graduated — 1000 × $0.10 + 500 × $0.05 = 12500 cents = $125.00
	// Storage: flat $25/unit × 50 GB = 125000 cents = $1250.00
	// Total: 4900 + 12500 + 125000 = 142400 cents = $1424.00
	expectedTotal := int64(4900 + 12500 + 125000)
	if inv.TotalAmountCents != expectedTotal {
		t.Errorf("total: got %d cents ($%.2f), want %d cents ($%.2f)",
			inv.TotalAmountCents, float64(inv.TotalAmountCents)/100,
			expectedTotal, float64(expectedTotal)/100)
	}

	// 10. Verify line items
	items, err := invoiceStore.ListLineItems(ctx, tenantID, inv.ID)
	if err != nil {
		t.Fatalf("list line items: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 line items (base + 2 usage), got %d", len(items))
	}

	for _, item := range items {
		switch item.LineType {
		case domain.LineTypeBaseFee:
			if item.AmountCents != 4900 {
				t.Errorf("base fee: got %d, want 4900", item.AmountCents)
			}
		case domain.LineTypeUsage:
			if item.MeterID == apiMeter.ID {
				if item.Quantity != 1500 {
					t.Errorf("API quantity: got %d, want 1500", item.Quantity)
				}
				if item.AmountCents != 12500 {
					t.Errorf("API amount: got %d, want 12500", item.AmountCents)
				}
			}
			if item.MeterID == storageMeter.ID {
				if item.AmountCents != 125000 {
					t.Errorf("storage amount: got %d, want 125000", item.AmountCents)
				}
			}
		}
	}

	// 11. Verify billing cycle advanced
	updatedSub, err := subStore.Get(ctx, tenantID, sub.ID)
	if err != nil {
		t.Fatalf("get updated sub: %v", err)
	}
	if updatedSub.CurrentBillingPeriodStart == nil || updatedSub.CurrentBillingPeriodStart.Month() != time.April {
		t.Errorf("next period should start April, got %v", updatedSub.CurrentBillingPeriodStart)
	}
	if updatedSub.CurrentBillingPeriodEnd == nil || updatedSub.CurrentBillingPeriodEnd.Month() != time.May {
		t.Errorf("next period should end May, got %v", updatedSub.CurrentBillingPeriodEnd)
	}

	t.Logf("E2E billing cycle passed: Invoice %s, Total: $%.2f (%d line items)",
		inv.InvoiceNumber, float64(inv.TotalAmountCents)/100, len(items))
}

// TestBillTiming_InAdvance_E2E exercises ADR-031 slices 2 and 4:
//   - slice 2: BillOnCreate emits a subscription_create invoice for an
//     in_advance plan, covering the upcoming period's base only.
//   - slice 4: the cycle-close invoice for an in_advance plan bills
//     the NEXT period's base (line.billing_period = next period),
//     not the just-elapsed one — closes the double-bill window.
//
// Single fixture, two asserts. Existing TestFullBillingCycle_E2E
// remains the in_arrears regression — this test is the in_advance
// counterpart.
func TestBillTiming_InAdvance_E2E(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := leadertest.Token(t, testutil.AdminPool(t), postgres.WithLivemode(context.Background(), false), leader.RoleBilling, leader.RoleDunning)

	customerStore := customer.NewPostgresStore(db)
	pricingStore := pricing.NewPostgresStore(db)
	subStore := subscription.NewPostgresStore(db)
	invoiceStore := invoice.NewPostgresStore(db)

	tenantID := testutil.CreateTestTenant(t, db, "In-Advance Test Corp")

	cust, err := customerStore.Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_advance_test", DisplayName: "Advance Customer",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	// in_advance plan, no meters — keeps the assert surface small.
	plan, err := pricingStore.CreatePlan(ctx, tenantID, domain.Plan{
		Code: "pro-advance", Name: "Pro Advance",
		Currency: "USD", BillingInterval: domain.BillingMonthly,
		Status: domain.PlanActive, BaseAmountCents: 4900,
		BaseBillTiming: domain.BillInAdvance,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}

	// Sub covering exactly one full month (no proration noise).
	periodStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-advance-001", DisplayName: "Pro Advance Monthly",
		CustomerID: cust.ID,
		Items:      []domain.SubscriptionItem{{PlanID: plan.ID, Quantity: 1}},
		Status:     domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &periodStart,
		CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: bivPE(periodStart),
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, periodStart, periodEnd, periodEnd, 0)
	sub.CurrentBillingPeriodStart = &periodStart
	sub.CurrentBillingPeriodEnd = &periodEnd

	fakeClk := clock.NewFake(periodStart.Add(time.Hour))
	engine := newRealEngine(db, fakeClk)

	// --- Slice 2: BillOnCreate emits day-1 invoice ---
	dayOneInv, err := engine.BillOnCreate(ctx, sub)
	if err != nil {
		t.Fatalf("BillOnCreate: %v", err)
	}
	if dayOneInv.ID == "" {
		t.Fatal("BillOnCreate returned empty invoice for in_advance plan")
	}
	if dayOneInv.BillingReason != domain.BillingReasonSubscriptionCreate {
		t.Errorf("day-1 billing_reason: got %q, want subscription_create", dayOneInv.BillingReason)
	}
	if dayOneInv.TotalAmountCents != 4900 {
		t.Errorf("day-1 total: got %d, want 4900", dayOneInv.TotalAmountCents)
	}
	dayOneItems, err := invoiceStore.ListLineItems(ctx, tenantID, dayOneInv.ID)
	if err != nil {
		t.Fatalf("list day-1 line items: %v", err)
	}
	if len(dayOneItems) != 1 {
		t.Fatalf("day-1 line items: got %d, want 1 (base only)", len(dayOneItems))
	}
	if dayOneItems[0].LineType != domain.LineTypeBaseFee {
		t.Errorf("day-1 line type: got %q, want base_fee", dayOneItems[0].LineType)
	}
	// Day-1 line period == current period (sub create covers period 1).
	if dayOneItems[0].BillingPeriodStart == nil || !dayOneItems[0].BillingPeriodStart.Equal(periodStart) {
		t.Errorf("day-1 line period_start: got %v, want %v", dayOneItems[0].BillingPeriodStart, periodStart)
	}

	// Idempotency: re-calling BillOnCreate returns zero invoice (unique
	// constraint catches the replay).
	replay, err := engine.BillOnCreate(ctx, sub)
	if err != nil {
		t.Fatalf("BillOnCreate replay: %v", err)
	}
	if replay.ID != "" {
		t.Errorf("BillOnCreate replay produced an invoice: %s (idempotent skip expected)", replay.ID)
	}

	// --- Slice 4: cycle-close invoice's base covers NEXT period ---
	// Advance the engine's clock just past period_end so the cycle
	// path picks this sub up. The base line should describe period 2.
	fakeClk.Set(periodEnd.Add(time.Nanosecond))
	// RunCycle scans across all tenants in the shared test DB; we
	// can't assert on the global count. Filter by tenantID below.
	_, runErrs := engine.RunCycle(ctx, 50, nil)
	if len(runErrs) > 0 {
		t.Fatalf("RunCycle errors: %v", runErrs)
	}

	// Find the cycle invoice (not the day-1 invoice).
	invs, _, err := invoiceStore.List(ctx, invoice.ListFilter{TenantID: tenantID})
	if err != nil {
		t.Fatalf("list invoices: %v", err)
	}
	var cycleInv domain.Invoice
	for _, i := range invs {
		if i.BillingReason == domain.BillingReasonSubscriptionCycle {
			cycleInv = i
			break
		}
	}
	if cycleInv.ID == "" {
		t.Fatal("no subscription_cycle invoice produced")
	}
	cycleItems, err := invoiceStore.ListLineItems(ctx, tenantID, cycleInv.ID)
	if err != nil {
		t.Fatalf("list cycle line items: %v", err)
	}
	// Find the base line; assert its period is JULY (period 2), not JUNE (period 1).
	expectedNextStart := periodEnd                                 // 2026-07-01
	expectedNextEnd := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC) // 2026-08-01
	foundBase := false
	for _, li := range cycleItems {
		if li.LineType != domain.LineTypeBaseFee {
			continue
		}
		foundBase = true
		if li.BillingPeriodStart == nil || !li.BillingPeriodStart.Equal(expectedNextStart) {
			t.Errorf("cycle base line period_start: got %v, want %v (next period)", li.BillingPeriodStart, expectedNextStart)
		}
		if li.BillingPeriodEnd == nil || !li.BillingPeriodEnd.Equal(expectedNextEnd) {
			t.Errorf("cycle base line period_end: got %v, want %v (next period)", li.BillingPeriodEnd, expectedNextEnd)
		}
		if li.AmountCents != 4900 {
			t.Errorf("cycle base amount: got %d, want 4900 (full upcoming period, no proration)", li.AmountCents)
		}
	}
	if !foundBase {
		t.Error("cycle invoice had no base_fee line")
	}

	t.Logf("in_advance E2E passed — day-1 inv: $%.2f, cycle base period: %v",
		float64(dayOneInv.TotalAmountCents)/100,
		expectedNextStart.Format("2006-01-02"))
}
