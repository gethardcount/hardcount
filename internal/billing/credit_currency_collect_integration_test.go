package billing_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
	"github.com/shopspring/decimal"
)

// ccyPaymentSetups reports a card on file for every customer.
type ccyPaymentSetups struct{}

func (ccyPaymentSetups) ResolveForCharge(context.Context, string, string) (string, string, error) {
	return "cus_stripe_ccy", "pm_ccy", nil
}

// ccyCharger records the invoice each charge was sent for.
type ccyCharger struct{ got []domain.Invoice }

func (c *ccyCharger) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.got = append(c.got, inv)
	return inv, nil
}

// R2 (ADR-129): a customer billed in USD earns USD credit, then moves to EUR
// (billing profile EUR, a EUR subscription). The EUR invoice of the period's
// close is collected through the auto-charge path (processAutoCharge): no USD
// credit is applied, the card is charged the full EUR amount, and the USD
// balance stays.
func TestCollect_CreditInAnotherCurrencyIsNotApplied(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, "Collect Credit Currency")

	pricingStore := pricing.NewPostgresStore(db)
	subStore := subscription.NewPostgresStore(db)
	invoiceStore := invoice.NewPostgresStore(db)
	creditSvc := credit.NewService(credit.NewPostgresStore(db))
	customerStore := customer.NewPostgresStore(db)

	periodStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	cust, err := customerStore.Create(ctx, tenantID, domain.Customer{ExternalID: "cus_ccy_move", DisplayName: "Moved to EUR"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	if _, err := creditSvc.Grant(clock.WithEffectiveNow(ctx, periodStart), tenantID, credit.GrantInput{
		CustomerID: cust.ID, Currency: "USD", AmountCents: 5000, Description: "USD-era goodwill",
	}); err != nil {
		t.Fatalf("grant USD credit: %v", err)
	}
	if _, err := customerStore.UpsertBillingProfile(ctx, tenantID, domain.CustomerBillingProfile{
		CustomerID: cust.ID, Currency: "EUR", ProfileStatus: domain.BillingProfileIncomplete,
	}); err != nil {
		t.Fatalf("billing profile: %v", err)
	}
	pricingSvc := pricing.NewService(pricingStore)
	meter, err := pricingSvc.CreateMeter(ctx, tenantID, pricing.CreateMeterInput{EventName: "calls", Name: "Calls", Unit: "calls"})
	if err != nil {
		t.Fatalf("create meter: %v", err)
	}
	plan, _, err := pricingSvc.CreatePlan(ctx, tenantID, pricing.CreatePlanInput{
		Code: "pro-eur", Name: "Pro EUR", Currency: "EUR", BillingInterval: domain.BillingMonthly,
		Prices: []pricing.PriceInput{{MeterID: meter.ID, PriceShape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(1)}}},
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-ccy-eur", DisplayName: "EUR", CustomerID: cust.ID,
		PlanID: plan.ID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt: &periodStart, CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: bivPE(periodStart),
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, periodStart, periodEnd, periodEnd, 0)
	usageStore := usage.NewPostgresStore(db)
	if _, err := usage.NewService(usageStore).Ingest(ctx, tenantID, usage.IngestInput{
		CustomerID: cust.ID, MeterID: meter.ID, Quantity: decimal.NewFromInt(4900), Timestamp: ptrTime(periodStart.AddDate(0, 0, 2)),
	}); err != nil {
		t.Fatalf("ingest usage: %v", err)
	}

	charger := &ccyCharger{}
	e := billing.NewEngine(
		&subStoreAdapter{subStore}, &usageStoreAdapter{usageStore},
		&pricingStoreAdapter{pricingStore}, &invoiceStoreAdapter{invoiceStore},
		creditSvc, tenant.NewSettingsStore(db), ccyPaymentSetups{}, charger,
		clock.NewFake(periodEnd.Add(time.Hour)),
	)
	e.SetIntervalReader(subStore)
	e.SetTaxProviderResolver(tax.NewResolver(nil))
	e.SetNoPaymentMethodNotifier(&testNoPMNotifier{})
	e.SetDunningStarter(testDunningStarter{})
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(&testInvoiceEmailer{})
	e.SetDunningResolver(&testDunningResolver{})

	if n, err := e.BillDueNow(clock.WithEffectiveNow(ctx, periodEnd.Add(time.Hour)), tenantID, sub.ID); err != nil || n != 1 {
		t.Fatalf("close the period: %d invoices, %v; want 1", n, err)
	}
	invs, _, err := invoiceStore.List(ctx, invoice.ListFilter{TenantID: tenantID})
	if err != nil || len(invs) != 1 {
		t.Fatalf("list invoices: %d, %v; want 1", len(invs), err)
	}
	got := invs[0]
	if got.Currency != "EUR" {
		t.Fatalf("invoice currency %q, want EUR", got.Currency)
	}
	if got.CreditsAppliedCents != 0 || got.AmountDueCents != 4900 {
		t.Errorf("credits_applied %d, amount_due %d; want 0 and 4900 (USD credit never pays EUR)", got.CreditsAppliedCents, got.AmountDueCents)
	}
	if len(charger.got) != 1 || charger.got[0].AmountDueCents != 4900 {
		var amounts []int64
		for _, c := range charger.got {
			amounts = append(amounts, c.AmountDueCents)
		}
		t.Errorf("charges sent for %v, want one for the full 4900", amounts)
	}
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var usd int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount_cents), 0) FROM customer_credit_ledger WHERE customer_id = $1 AND currency = 'USD'`, cust.ID).Scan(&usd); err != nil {
		t.Fatalf("read USD balance: %v", err)
	}
	if usd != 5000 {
		t.Errorf("USD balance %d, want 5000", usd)
	}
}
