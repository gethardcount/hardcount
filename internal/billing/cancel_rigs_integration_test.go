package billing_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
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
)

// The rigs the cancel tests share, on real Postgres, wired as
// internal/api/router.go wires them:
//   - usageCancelRig: a subscription in its 2026-06 period, whose May invoice is
//     paid, with usage in June;
//   - unpaidRig: a subscription whose last period's invoice is unpaid.
//
// Each plan prices one meter at 1c a unit, and each earlier period's invoice
// is made by the engine's own close of that period.

const lastPeriodCents = 4900 // the usage of the period before the current one

var (
	rigLastPeriodStart = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	rigPeriodStart     = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	rigPeriodEnd       = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	rigCancelAt        = time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)
)

// invoiceCharger records every charge, by invoice, with the amount asked.
type invoiceCharger struct {
	mu  sync.Mutex
	got map[string][]int64
}

func (c *invoiceCharger) ChargeInvoice(_ context.Context, _ string, inv domain.Invoice, _ domain.ChargeHold, _, _ string) (domain.Invoice, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.got == nil {
		c.got = map[string][]int64{}
	}
	c.got[inv.ID] = append(c.got[inv.ID], inv.AmountDueCents)
	return inv, nil
}

func (c *invoiceCharger) charges(invoiceID string) []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int64(nil), c.got[invoiceID]...)
}

func ptrTime(t time.Time) *time.Time { return &t }

// meteredPlan creates a monthly USD plan that prices a new meter at 1c a unit.
func meteredPlan(t *testing.T, ctx context.Context, svc *pricing.Service, tenantID, code string) (domain.Plan, domain.Meter) {
	t.Helper()
	meter, err := svc.CreateMeter(ctx, tenantID, pricing.CreateMeterInput{EventName: "calls", Name: "Calls", Unit: "calls"})
	if err != nil {
		t.Fatalf("create meter: %v", err)
	}
	plan, _, err := svc.CreatePlan(ctx, tenantID, pricing.CreatePlanInput{
		Code: code, Name: "Pro", Currency: "USD",
		Prices: []pricing.PriceInput{{MeterID: meter.ID, PriceShape: domain.PriceShape{UnitAmountCents: decimal.NewFromInt(1)}}},
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	return plan, meter
}

// closeLastPeriod closes the subscription's ended period through the engine
// at at, and returns the invoice the close made.
func closeLastPeriod(t *testing.T, ctx context.Context, e *billing.Engine, invStore *invoice.PostgresStore, tenantID, subID string, at time.Time) domain.Invoice {
	t.Helper()
	if _, err := e.BillDueNow(clock.WithEffectiveNow(ctx, at), tenantID, subID); err != nil {
		t.Fatalf("close the last period: %v", err)
	}
	invs, _, err := invStore.List(ctx, invoice.ListFilter{TenantID: tenantID})
	if err != nil {
		t.Fatalf("list invoices: %v", err)
	}
	if len(invs) != 1 || invs[0].BillingReason != domain.BillingReasonSubscriptionCycle || invs[0].SubtotalCents != lastPeriodCents {
		t.Fatalf("the last period's close made %d invoices (%+v), want one cycle invoice of %dc", len(invs), invs, lastPeriodCents)
	}
	return invs[0]
}

type usageCancelRig struct {
	ctx        context.Context
	db         *postgres.DB
	tenantID   string
	customerID string
	subID      string
	// lastPaidID is the May invoice, paid through PaymentIntent pi_last_paid.
	lastPaidID string
	invStore   *invoice.PostgresStore
	invSvc     *invoice.Service
	credit     *credit.Service
	cn         *creditnote.Service
	engine     *billing.Engine
	pricing    *pricingStoreAdapter
	subSvc     *subscription.Service
	charger    *invoiceCharger
	emailer    *testInvoiceEmailer
	cancelAt   time.Time
}

// cancelRigOpts shapes one rig.
type cancelRigOpts struct {
	card       bool  // a card on file
	usageUnits int64 // usage on 2026-06-03, at 1c a unit
	// taxRate, when set, is the tenant's manual tax rate, in percent.
	taxRate float64
}

// newUsageCancelRig seeds one tenant: the plan, an active subscription that began
// on 2026-05-01, May closed by the engine and its invoice paid, and the usage
// on 2026-06-03.
func newUsageCancelRig(t *testing.T, db *postgres.DB, name string, o cancelRigOpts) *usageCancelRig {
	t.Helper()
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)

	pricingStore := pricing.NewPostgresStore(db)
	subStore := subscription.NewPostgresStore(db)
	usageStore := usage.NewPostgresStore(db)
	invStore := invoice.NewPostgresStore(db)
	settings := tenant.NewSettingsStore(db)
	creditSvc := credit.NewService(credit.NewPostgresStore(db))
	cnSvc := creditnote.NewService(creditnote.NewPostgresStore(db), invStore, nil, &cnGrantAdapter{creditSvc})
	cnSvc.SetNumberGenerator(settings)
	if o.taxRate > 0 {
		if _, err := settings.Update(ctx, tenantID, func(ts *domain.TenantSettings) error {
			ts.TaxProvider, ts.TaxRate, ts.TaxName = "manual", o.taxRate, "Sales Tax"
			return nil
		}); err != nil {
			t.Fatalf("update settings: %v", err)
		}
	}

	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "cus_cancel", DisplayName: "Cancel", Email: "cancel@example.test",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	plan, meter := meteredPlan(t, ctx, pricing.NewService(pricingStore), tenantID, "pro-usage")

	var payments billing.PaymentReadiness = testPaymentSetupsNoPM{}
	if o.card {
		payments = testPaymentSetupsReady{}
	}
	charger := &invoiceCharger{}
	emailer := &testInvoiceEmailer{}
	prices := &pricingStoreAdapter{store: pricingStore}
	e := billing.NewEngine(
		&subStoreAdapter{subStore}, &usageStoreAdapter{usageStore},
		prices, &invoiceStoreAdapter{invStore},
		creditCollector(db, invStore, creditSvc), settings, payments, charger, clock.NewFake(rigPeriodStart.Add(time.Hour)),
	)
	e.SetCoverageReader(subStore)
	e.SetTaxProviderResolver(tax.NewResolver(nil))
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(emailer)

	lastStart, periodStart := rigLastPeriodStart, rigPeriodStart
	sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-cancel", DisplayName: "Cancel", CustomerID: cust.ID,
		PlanID:                    plan.ID,
		Status:                    domain.SubscriptionActive,
		StartedAt:                 &lastStart,
		CurrentBillingPeriodStart: &lastStart, CurrentBillingPeriodEnd: &periodStart,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, lastStart, periodStart)
	ingest := func(units int64, at time.Time) {
		t.Helper()
		if _, err := usage.NewService(usageStore).Ingest(ctx, tenantID, usage.IngestInput{
			CustomerID: cust.ID, MeterID: meter.ID, Quantity: decimal.NewFromInt(units), Timestamp: ptrTime(at),
		}); err != nil {
			t.Fatalf("ingest usage: %v", err)
		}
	}
	ingest(lastPeriodCents, lastStart.AddDate(0, 0, 2))
	last := closeLastPeriod(t, ctx, e, invStore, tenantID, sub.ID, periodStart.Add(time.Hour))
	if _, _, err := invStore.MarkPaidCardSettlementTransition(ctx, tenantID, last.ID, "pi_last_paid", periodStart.Add(time.Hour), 0, nil); err != nil {
		t.Fatalf("pay the May invoice: %v", err)
	}
	ingest(o.usageUnits, periodStart.AddDate(0, 0, 2))

	subSvc := subscription.NewService(subStore, clock.NewFake(rigCancelAt))
	subSvc.SetBiller(e)
	subSvc.SetCustomerReader(customer.NewPostgresStore(db))
	invSvc := invoice.NewService(invStore, clock.Real(), settings)
	invSvc.SetTaxComputer(e)
	return &usageCancelRig{
		ctx: ctx, db: db, tenantID: tenantID, customerID: cust.ID, subID: sub.ID, lastPaidID: last.ID,
		invStore: invStore, invSvc: invSvc, credit: creditSvc, cn: cnSvc,
		engine: e, pricing: prices, subSvc: subSvc, charger: charger, emailer: emailer, cancelAt: rigCancelAt,
	}
}

// cancel is the operator's or API's immediate cancel at cancelAt, unchecked,
// bound to that instant as the API binds a request's.
func (r *usageCancelRig) cancel() (domain.Subscription, error) {
	if _, err := r.subSvc.EndPlan(clock.WithEffectiveNow(r.ctx, r.cancelAt), r.tenantID, r.customerID); err != nil {
		return domain.Subscription{}, err
	}
	return subscription.NewPostgresStore(r.db).Get(r.ctx, r.tenantID, r.subID)
}

// cancelImmediately is cancel, checked.
func (r *usageCancelRig) cancelImmediately(t *testing.T) {
	t.Helper()
	canceled, err := r.cancel()
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if canceled.Status != domain.SubscriptionCanceled || canceled.CanceledAt == nil || !canceled.CanceledAt.Equal(r.cancelAt) {
		t.Fatalf("cancel: status=%s canceled_at=%v, want canceled at %v", canceled.Status, canceled.CanceledAt, r.cancelAt)
	}
}

func (r *usageCancelRig) finalInvoice(t *testing.T) domain.Invoice {
	t.Helper()
	invs, _, err := r.invStore.List(r.ctx, invoice.ListFilter{TenantID: r.tenantID})
	if err != nil {
		t.Fatalf("list invoices: %v", err)
	}
	var found []domain.Invoice
	for _, inv := range invs {
		if inv.BillingReason == domain.BillingReasonSubscriptionCancel {
			found = append(found, inv)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d final invoices, want 1", len(found))
	}
	return found[0]
}

func (r *usageCancelRig) emailed(invoiceID string) int {
	n := 0
	for _, id := range r.emailer.got {
		if id == invoiceID {
			n++
		}
	}
	return n
}

// A mid-period cancel bills the usage so far on a final invoice and collects
// it: a usage invoice is paid from credit only, so with a card on file or
// not, nothing is charged, the customer is emailed the invoice once, and it
// stays queued for their next credit.
//
// Mutation seam: in subscription.Service.cancelOnce, drop the
// collectFinalInvoice call → no email.
func TestCancel_FinalInvoiceBillsTheUsageAndIsCollected(t *testing.T) {
	const usageCents = 3000
	db := testutil.SetupTestDB(t)
	for _, card := range []bool{true, false} {
		t.Run(fmt.Sprintf("card=%v", card), func(t *testing.T) {
			r := newUsageCancelRig(t, db, fmt.Sprintf("cancel collects card=%v", card), cancelRigOpts{card: card, usageUnits: usageCents})
			r.cancelImmediately(t)

			final := r.finalInvoice(t)
			if final.TotalAmountCents != usageCents || final.CreditsAppliedCents != 0 || final.AmountDueCents != usageCents {
				t.Fatalf("final invoice total=%dc credits_applied=%dc amount_due=%dc, want %dc of usage owed in full",
					final.TotalAmountCents, final.CreditsAppliedCents, final.AmountDueCents, usageCents)
			}
			charges, emailed := r.charger.charges(final.ID), r.emailed(final.ID)
			if len(charges) != 0 || emailed != 1 || !final.AutoChargePending {
				t.Errorf("final invoice charges = %v, emailed %d times, queued %v; want none, once, queued", charges, emailed, final.AutoChargePending)
			}
		})
	}
}

// unpaidRig is a subscription whose period began an hour ago and whose last
// period's invoice (4900c) is unpaid. The engine and the subscription service
// are wired as internal/api/router.go wires them.
type unpaidRig struct {
	t        *testing.T
	ctx      context.Context
	db       *postgres.DB
	tenantID string
	sub      domain.Subscription
	unpaid   domain.Invoice
	subStore *subscription.PostgresStore
	subSvc   *subscription.Service
	invStore *invoice.PostgresStore
}

func newUnpaidRig(t *testing.T, name string) *unpaidRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := postgres.WithLivemode(context.Background(), false)
	r := &unpaidRig{t: t, ctx: ctx, db: db, tenantID: testutil.CreateTestTenant(t, db, name)}

	pricingStore := pricing.NewPostgresStore(db)
	usageStore := usage.NewPostgresStore(db)
	r.subStore = subscription.NewPostgresStore(db)
	r.invStore = invoice.NewPostgresStore(db)
	settings := tenant.NewSettingsStore(db)
	creditSvc := credit.NewService(credit.NewPostgresStore(db))

	cust, err := customer.NewPostgresStore(db).Create(ctx, r.tenantID, domain.Customer{
		ExternalID: "cus_unpaid", DisplayName: "Unpaid", Email: "ap@unpaid.test",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	plan, meter := meteredPlan(t, ctx, pricing.NewService(pricingStore), r.tenantID, "pro-usage")
	// The period began an hour ago.
	periodStart := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	lastStart := periodStart.AddDate(0, -1, 0)

	e := billing.NewEngine(
		&subStoreAdapter{r.subStore}, &usageStoreAdapter{usageStore},
		&pricingStoreAdapter{store: pricingStore}, &invoiceStoreAdapter{r.invStore},
		creditCollector(db, r.invStore, creditSvc), settings, testPaymentSetupsNoPM{}, testChargerSentinel{}, clock.NewFake(periodStart.Add(time.Minute)),
	)
	e.SetCoverageReader(r.subStore)
	e.SetTaxProviderResolver(tax.NewResolver(nil))
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(&testInvoiceEmailer{})

	r.sub, err = r.subStore.Create(ctx, r.tenantID, domain.Subscription{
		Code: "sub-unpaid", DisplayName: "Unpaid", CustomerID: cust.ID,
		PlanID:    plan.ID,
		Status:    domain.SubscriptionActive,
		StartedAt: &lastStart, CurrentBillingPeriodStart: &lastStart, CurrentBillingPeriodEnd: &periodStart,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, r.tenantID, r.sub.ID, lastStart, periodStart)
	if _, err := usage.NewService(usageStore).Ingest(ctx, r.tenantID, usage.IngestInput{
		CustomerID: cust.ID, MeterID: meter.ID, Quantity: decimal.NewFromInt(lastPeriodCents), Timestamp: ptrTime(lastStart.AddDate(0, 0, 2)),
	}); err != nil {
		t.Fatalf("ingest usage: %v", err)
	}
	r.unpaid = closeLastPeriod(t, ctx, e, r.invStore, r.tenantID, r.sub.ID, periodStart.Add(time.Minute))
	if r.unpaid.Status != domain.InvoiceFinalized || r.unpaid.PaymentStatus == domain.PaymentSucceeded {
		t.Fatalf("the last period's invoice is status=%s payment=%s, want finalized and unpaid", r.unpaid.Status, r.unpaid.PaymentStatus)
	}
	if r.sub, err = r.subStore.Get(ctx, r.tenantID, r.sub.ID); err != nil {
		t.Fatalf("re-read subscription: %v", err)
	}
	if !r.sub.CurrentBillingPeriodStart.Equal(periodStart) {
		t.Fatalf("the subscription's period starts %v, want %v: the close moved it on", r.sub.CurrentBillingPeriodStart, periodStart)
	}

	r.subSvc = subscription.NewService(r.subStore, clock.Real())
	r.subSvc.SetBiller(e)
	r.subSvc.SetPlanReader(pricingStore)
	r.subSvc.SetCustomerReader(customer.NewPostgresStore(db))
	return r
}

// invoice reads one of the rig's invoices.
func (r *unpaidRig) invoice(id string) domain.Invoice {
	r.t.Helper()
	inv, err := r.invStore.Get(r.ctx, r.tenantID, id)
	if err != nil {
		r.t.Fatalf("read invoice %s: %v", id, err)
	}
	return inv
}
