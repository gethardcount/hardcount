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
	"github.com/gethardcount/hardcount/internal/tenant"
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

func (a *subStoreAdapter) ClosePeriodTx(ctx context.Context, tx *sql.Tx, id string, expected subscription.PeriodSnapshot, start, end time.Time) error {
	return a.store.ClosePeriodTx(ctx, tx, id, expected, start, end)
}

// pricingStoreAdapter wraps pricing.PostgresStore to implement billing.PricingReader.
// onPricing, when set, runs at each LatestFromNow: once each time a period or a
// cancel's final invoice is priced, before its lines. The cancel tests use it
// to act while a cancel is priced.
type pricingStoreAdapter struct {
	store     *pricing.PostgresStore
	onPricing func(ctx context.Context)
}

func (a *pricingStoreAdapter) GetPlanTx(ctx context.Context, tx *sql.Tx, id string) (domain.Plan, error) {
	return a.store.GetPlanTx(ctx, tx, id)
}

func (a *pricingStoreAdapter) GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error) {
	return a.store.GetPlan(ctx, tenantID, id)
}

func (a *pricingStoreAdapter) GetMeter(ctx context.Context, tenantID, id string) (domain.Meter, error) {
	return a.store.GetMeter(ctx, tenantID, id)
}

func (a *pricingStoreAdapter) PlanPricesFrom(ctx context.Context, tenantID, planID string, pin, until time.Time) (domain.PricesFromPin, error) {
	return a.store.PlanPricesFrom(ctx, tenantID, planID, pin, until)
}

func (a *pricingStoreAdapter) LatestFromNow(ctx context.Context, tenantID, planID string, until time.Time) (time.Time, error) {
	if a.onPricing != nil {
		a.onPricing(ctx)
	}
	return a.store.LatestFromNow(ctx, tenantID, planID, until)
}

func (a *pricingStoreAdapter) LatestFromNowTx(ctx context.Context, tx *sql.Tx, planID string, until time.Time) (time.Time, error) {
	return a.store.LatestFromNowTx(ctx, tx, planID, until)
}

// usageStoreAdapter wraps usage.PostgresStore to implement billing.UsageAggregator
type usageStoreAdapter struct {
	store *usage.PostgresStore
}

func (a *usageStoreAdapter) AggregateForBillingPeriod(ctx context.Context, tenantID, customerID string, meterIDs []string, from, to time.Time) (map[string]decimal.Decimal, error) {
	return a.store.AggregateForBillingPeriod(ctx, tenantID, customerID, meterIDs, from, to)
}

func (a *usageStoreAdapter) AggregateClaims(ctx context.Context, tenantID, customerID, meterID string, claims []domain.UsageClaim, from, to time.Time) ([]domain.ClaimedUsage, error) {
	return a.store.AggregateClaims(ctx, tenantID, customerID, meterID, claims, from, to)
}

// invoiceStoreAdapter wraps invoice.PostgresStore to implement billing.InvoiceWriter
type invoiceStoreAdapter struct {
	store *invoice.PostgresStore
}

func (a *invoiceStoreAdapter) GetInvoice(ctx context.Context, tenantID, id string) (domain.Invoice, error) {
	return a.store.Get(ctx, tenantID, id)
}

func (a *invoiceStoreAdapter) SettleZeroDue(ctx context.Context, tenantID, id string, paidAt time.Time) (domain.Invoice, error) {
	return a.store.SettleZeroDue(ctx, tenantID, id, paidAt)
}

// creditCollector is the invoice service over store that collects from
// credits, as wire.go hands it to the engine.
func creditCollector(db *postgres.DB, store *invoice.PostgresStore, credits invoice.CreditApplier) *invoice.Service {
	svc := invoice.NewService(store, nil, tenant.NewSettingsStore(db))
	svc.SetCreditApplier(credits)
	return svc
}

func (a *invoiceStoreAdapter) CreateInvoiceWithLineItemsTx(ctx context.Context, tx *sql.Tx, tenantID string, inv domain.Invoice, items []domain.InvoiceLineItem) (domain.Invoice, error) {
	return a.store.CreateWithLineItemsTx(ctx, tx, tenantID, inv, items)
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

func (a *invoiceStoreAdapter) ClaimAutoCollect(ctx context.Context, tenantID, id string) (domain.ChargeHold, error) {
	return a.store.ClaimAutoCollect(ctx, tenantID, id)
}

func (a *invoiceStoreAdapter) ReleaseChargeHold(ctx context.Context, tenantID, id string, hold domain.ChargeHold) error {
	return a.store.ReleaseChargeHold(ctx, tenantID, id, hold)
}

func (a *invoiceStoreAdapter) ListAutoChargePending(ctx context.Context, after walk.Key, limit int) ([]domain.Invoice, error) {
	return a.store.ListAutoChargePending(ctx, after, limit)
}

func (a *invoiceStoreAdapter) SetTaxTransaction(ctx context.Context, tenantID, id, taxTransactionID string, lines []domain.TaxTransactionLine) error {
	return a.store.SetTaxTransaction(ctx, tenantID, id, taxTransactionID, lines)
}

func (a *invoiceStoreAdapter) ListLineItems(ctx context.Context, tenantID, invoiceID string) ([]domain.InvoiceLineItem, error) {
	return a.store.ListLineItems(ctx, tenantID, invoiceID)
}

func (a *invoiceStoreAdapter) UpdateTaxAtomic(ctx context.Context, tenantID, invoiceID string, update domain.InvoiceTaxUpdate, lineItems []domain.InvoiceLineItem) (domain.Invoice, error) {
	return a.store.UpdateTaxAtomic(ctx, tenantID, invoiceID, update, lineItems)
}

// TestFullBillingCycle_E2E tests the complete flow against real Postgres:
// tenant → customer → meter → plan with prices → subscription → usage → billing engine → invoice
func TestFullBillingCycle_E2E(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := leadertest.Token(t, testutil.AdminPool(t), postgres.WithLivemode(context.Background(), false), leader.RoleBilling)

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
		EventName: "api_calls", Name: "API Calls", Unit: "calls",
	})
	if err != nil {
		t.Fatalf("create api meter: %v", err)
	}
	storageMeter, err := pricingStore.CreateMeter(ctx, tenantID, domain.Meter{
		EventName: "storage_gb", Name: "Storage", Unit: "GB",
	})
	if err != nil {
		t.Fatalf("create storage meter: %v", err)
	}

	// 4. Create the plan with its prices: API calls $0.10 per call; storage
	// $25 per GB.
	plan, _ := createPlanWithPrices(t, db, ctx, tenantID, domain.Plan{
		Code: "pro", Name: "Pro Plan", Currency: "USD",
		Status: domain.PlanActive,
	},
		catchAll(apiMeter.ID, "10"),
		catchAll(storageMeter.ID, "2500"),
	)

	// 6. Create subscription with billing period set
	periodStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-e2e-001", DisplayName: "Pro Monthly",
		CustomerID:                cust.ID,
		PlanID:                    plan.ID,
		Status:                    domain.SubscriptionActive,
		StartedAt:                 &periodStart,
		CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: bivPE(periodStart),
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}

	// Set billing period
	subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, periodStart, periodEnd)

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
	// API: 1500 × $0.10 = 15000 cents = $150.00
	// Storage: $25/unit × 50 GB = 125000 cents = $1250.00
	// Total: 15000 + 125000 = 140000 cents = $1400.00
	expectedTotal := int64(15000 + 125000)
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
	if len(items) != 2 {
		t.Fatalf("expected 2 usage line items, got %d", len(items))
	}

	for _, item := range items {
		if item.LineType != domain.LineTypeUsage {
			t.Errorf("line type %q, want usage", item.LineType)
		}
		if item.MeterID == apiMeter.ID {
			if item.Quantity != 1500 {
				t.Errorf("API quantity: got %d, want 1500", item.Quantity)
			}
			if item.AmountCents != 15000 {
				t.Errorf("API amount: got %d, want 15000", item.AmountCents)
			}
		}
		if item.MeterID == storageMeter.ID {
			if item.AmountCents != 125000 {
				t.Errorf("storage amount: got %d, want 125000", item.AmountCents)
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
