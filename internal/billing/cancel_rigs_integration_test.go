package billing_test

import (
	"context"
	"database/sql"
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
	"github.com/gethardcount/hardcount/internal/dunning"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/leader"
	"github.com/gethardcount/hardcount/internal/platform/leader/leadertest"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/subscription/subscriptiontest"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
	"github.com/gethardcount/hardcount/internal/webhook"
)

// The rigs the cancel tests share, on real Postgres, wired as
// internal/api/router.go wires them:
//   - usageCancelRig: a subscription in its 2026-06 period, whose May invoice is
//     paid, with usage in June;
//   - dunningRig: a subscription whose last period's invoice is unpaid, with
//     a retry run on it.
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
		Code: code, Name: "Pro", Currency: "USD", BillingInterval: domain.BillingMonthly,
		Prices: []pricing.PriceInput{{MeterID: meter.ID, PriceShape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(1)}}},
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
	subSvc     *subscription.Service
	charger    *invoiceCharger
	noPM       *testNoPMNotifier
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
	noPM := &testNoPMNotifier{}
	e := billing.NewEngine(
		&subStoreAdapter{subStore}, &usageStoreAdapter{usageStore},
		&pricingStoreAdapter{pricingStore}, &invoiceStoreAdapter{invStore},
		creditSvc, settings, payments, charger, clock.NewFake(rigPeriodStart.Add(time.Hour)),
	)
	e.SetIntervalReader(subStore)
	e.SetTaxProviderResolver(tax.NewResolver(nil))
	e.SetNoPaymentMethodNotifier(noPM)
	e.SetDunningStarter(testDunningStarter{})
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(&testInvoiceEmailer{})
	e.SetDunningResolver(&testDunningResolver{})

	lastStart, periodStart := rigLastPeriodStart, rigPeriodStart
	sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-cancel", DisplayName: "Cancel", CustomerID: cust.ID,
		PlanID: plan.ID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &lastStart,
		CurrentBillingPeriodStart: &lastStart, CurrentBillingPeriodEnd: &periodStart,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, lastStart, periodStart, periodStart, 0)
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
	if _, err := invStore.MarkPaid(ctx, tenantID, last.ID, "pi_last_paid", periodStart.Add(time.Hour)); err != nil {
		t.Fatalf("pay the May invoice: %v", err)
	}
	ingest(o.usageUnits, periodStart.AddDate(0, 0, 2))

	subSvc := subscription.NewService(subStore, clock.NewFake(rigCancelAt))
	subSvc.SetBiller(e)
	invSvc := invoice.NewService(invStore, clock.Real(), settings)
	invSvc.SetTaxRetrier(e)
	return &usageCancelRig{
		ctx: ctx, db: db, tenantID: tenantID, customerID: cust.ID, subID: sub.ID, lastPaidID: last.ID,
		invStore: invStore, invSvc: invSvc, credit: creditSvc, cn: cnSvc,
		engine: e, subSvc: subSvc, charger: charger, noPM: noPM, cancelAt: rigCancelAt,
	}
}

// cancel is the operator's or API's immediate cancel at cancelAt, unchecked,
// bound to that instant as the API binds a request's.
func (r *usageCancelRig) cancel() (domain.Subscription, error) {
	return r.subSvc.Cancel(clock.WithEffectiveNow(r.ctx, r.cancelAt), r.tenantID, r.subID)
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

func (r *usageCancelRig) noPMNotified(invoiceID string) []int64 {
	var out []int64
	for _, inv := range r.noPM.got {
		if inv.ID == invoiceID {
			out = append(out, inv.AmountDueCents)
		}
	}
	return out
}

// A mid-period cancel bills the usage so far on a final invoice and collects
// it in full: with a card, one charge of 3000c; with none, one no-card email
// for 3000c.
//
// Mutation seam: in subscription.Service.cancelOnce, drop the
// collectFinalInvoice call → no charge and no email.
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
			charges, notified := r.charger.charges(final.ID), r.noPMNotified(final.ID)
			if card {
				if len(charges) != 1 || charges[0] != usageCents {
					t.Errorf("card on file: final invoice charges = %v, want one charge of %dc", charges, usageCents)
				}
			} else {
				if len(charges) != 0 {
					t.Errorf("no card: final invoice charges = %v, want none", charges)
				}
				if len(notified) != 1 || notified[0] != usageCents {
					t.Errorf("no card: no-card email for the final invoice = %v, want one, for %dc", notified, usageCents)
				}
			}
		})
	}
}

// dunningRig is a subscription whose period began an hour ago and whose last
// period's invoice (4900c) is unpaid, with a dunning run on it. The engine,
// the subscription service, the invoice service and dunning are wired as
// internal/api/router.go wires them; only Stripe is a recording fake (the
// collection stopper).
type dunningRig struct {
	t        *testing.T
	ctx      context.Context
	db       *postgres.DB
	tenantID string
	sub      domain.Subscription
	unpaid   domain.Invoice
	subStore *subscription.PostgresStore
	subSvc   *subscription.Service
	invStore *invoice.PostgresStore
	invSvc   *invoice.Service
	dstore   *dunning.PostgresStore
	dsvc     *dunning.Service
	stopper  *recordingCollectionStopper
	engine   *billing.Engine
	// pricing is the engine's plan reader. A test sets its onGetPlan to act
	// while the engine reads a plan, as a cancel does while it prices.
	pricing *hookedPricing
}

// hookedPricing is a pricing adapter that runs onGetPlan, when set, before
// each plan read.
type hookedPricing struct {
	*pricingStoreAdapter
	onGetPlan func()
}

func (p *hookedPricing) GetPlan(ctx context.Context, tenantID, id string) (domain.Plan, error) {
	if p.onGetPlan != nil {
		p.onGetPlan()
	}
	return p.pricingStoreAdapter.GetPlan(ctx, tenantID, id)
}

// recordingCollectionStopper is the Stripe leg of a void (expire the Checkout
// session, cancel the PaymentIntent), recorded.
type recordingCollectionStopper struct{ stopped []string }

func (r *recordingCollectionStopper) StopCollection(_ context.Context, _ string, inv domain.Invoice) {
	r.stopped = append(r.stopped, inv.ID)
}

// ExpireCheckoutSessions is a write-off's leg.
func (*recordingCollectionStopper) ExpireCheckoutSessions(context.Context, string, domain.Invoice) {}

func newDunningRig(t *testing.T, name string, policy domain.DunningPolicy) *dunningRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := leadertest.Token(t, testutil.AdminPool(t), postgres.WithLivemode(context.Background(), false), leader.RoleDunning)
	r := &dunningRig{t: t, ctx: ctx, db: db, tenantID: testutil.CreateTestTenant(t, db, name)}

	pricingStore := pricing.NewPostgresStore(db)
	usageStore := usage.NewPostgresStore(db)
	r.subStore = subscription.NewPostgresStore(db)
	r.invStore = invoice.NewPostgresStore(db)
	settings := tenant.NewSettingsStore(db)
	creditSvc := credit.NewService(credit.NewPostgresStore(db))

	cust, err := customer.NewPostgresStore(db).Create(ctx, r.tenantID, domain.Customer{
		ExternalID: "cus_dunning", DisplayName: "Dunning", Email: "ap@dunning.test",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	plan, meter := meteredPlan(t, ctx, pricing.NewService(pricingStore), r.tenantID, "pro-usage")
	// The period began an hour ago.
	periodStart := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	lastStart := periodStart.AddDate(0, -1, 0)

	// Dunning first: the invoice service's void resolves its runs.
	r.dstore = dunning.NewPostgresStore(db)
	r.dstore.SetOutboxEnqueuer(webhook.NewOutboxStore(db))
	r.dsvc = dunning.NewService(r.dstore, nil, clock.Real())

	// One invoice service, as router.go has: the write-off, and every void's
	// post-commit legs.
	r.stopper = &recordingCollectionStopper{}
	invSvc := invoice.NewService(r.invStore, clock.Real(), settings)
	invSvc.SetCollectionStopper(r.stopper)
	invSvc.SetDunningResolver(r.dsvc)
	r.invSvc = invSvc

	r.pricing = &hookedPricing{pricingStoreAdapter: &pricingStoreAdapter{pricingStore}}
	e := billing.NewEngine(
		&subStoreAdapter{r.subStore}, &usageStoreAdapter{usageStore},
		r.pricing, &invoiceStoreAdapter{r.invStore},
		creditSvc, settings, testPaymentSetupsNoPM{}, testChargerSentinel{}, clock.NewFake(periodStart.Add(time.Minute)),
	)
	r.engine = e
	e.SetIntervalReader(r.subStore)
	e.SetTaxProviderResolver(tax.NewResolver(nil))
	e.SetNoPaymentMethodNotifier(&testNoPMNotifier{})
	e.SetDunningStarter(testDunningStarter{})
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(&testInvoiceEmailer{})
	e.SetDunningResolver(&testDunningResolver{})

	r.sub, err = r.subStore.Create(ctx, r.tenantID, domain.Subscription{
		Code: "sub-dunning", DisplayName: "Dunning", CustomerID: cust.ID,
		PlanID: plan.ID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt: &lastStart, CurrentBillingPeriodStart: &lastStart, CurrentBillingPeriodEnd: &periodStart,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, r.tenantID, r.sub.ID, lastStart, periodStart, periodStart, 0)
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

	movers := finalActionMovers{svc: r.subSvc}
	r.dsvc.SetInvoiceGetter(r.invStore)
	r.dsvc.SetSubscriptionCanceler(movers)
	r.dsvc.SetSubscriptionStateReader(movers)
	r.dsvc.SetInvoiceUncollectibleMarker(finalActionWriteOff{svc: invSvc})
	r.dsvc.SetChargeHoldClaimer(r.invStore)
	_, err = r.dsvc.PutPolicy(ctx, r.tenantID, policy)
	if err != nil {
		t.Fatalf("upsert policy: %v", err)
	}
	r.insertRun(policy.Retries())
	return r
}

// insertRun writes the unpaid invoice's active dunning run. With attempts at
// the policy's maximum it is due now, so the next tick exhausts it; with
// fewer its next retry is 72 hours away, so no tick touches it before then.
func (r *dunningRig) insertRun(attempts int) {
	r.t.Helper()
	now := time.Now().UTC()
	attempt, next := 1, now.Add(72*time.Hour)
	if attempts <= 1 {
		next = now.Add(-10 * time.Minute)
	}
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(r.ctx, `SELECT set_config('app.livemode', 'off', true)`); err != nil {
		r.t.Fatalf("pin livemode GUC: %v", err)
	}
	if _, err := tx.ExecContext(r.ctx, `
		INSERT INTO invoice_dunning_runs (id, tenant_id, invoice_id, customer_id, state, reason,
			attempt_count, last_attempt_at, next_action_at, paused, created_at, updated_at, livemode)
		VALUES ($1, $2, $3, $4, 'active', 'payment_failed', $5, $6, $7, false, $8, $8, false)`,
		r.runID(), r.tenantID, r.unpaid.ID, r.sub.CustomerID, attempt, now.Add(-30*time.Minute), next, now.Add(-time.Hour)); err != nil {
		r.t.Fatalf("insert run: %v", err)
	}
	if err := tx.Commit(); err != nil {
		r.t.Fatalf("commit run: %v", err)
	}
}

func (r *dunningRig) runID() string { return "run_" + r.unpaid.ID }

// invoice reads one of the rig's invoices.
func (r *dunningRig) invoice(id string) domain.Invoice {
	r.t.Helper()
	inv, err := r.invStore.Get(r.ctx, r.tenantID, id)
	if err != nil {
		r.t.Fatalf("read invoice %s: %v", id, err)
	}
	return inv
}

// makeRunDueNow moves the run's next action to a minute ago, so the next tick
// takes it.
func (r *dunningRig) makeRunDueNow() {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(r.ctx, `UPDATE invoice_dunning_runs SET next_action_at = $1 WHERE id = $2`,
		time.Now().UTC().Add(-time.Minute), r.runID()); err != nil {
		r.t.Fatalf("make the run due: %v", err)
	}
	if err := tx.Commit(); err != nil {
		r.t.Fatalf("commit: %v", err)
	}
}

// finalActionMovers is dunning's view of the subscription service, as the
// adapters in internal/api/adapters.go give it.
type finalActionMovers struct{ svc *subscription.Service }

func (m finalActionMovers) Cancel(ctx context.Context, tenantID, id string) error {
	_, err := m.svc.Cancel(subscription.WithCancelOrigin(ctx, "dunning"), tenantID, id)
	return err
}

func (m finalActionMovers) IsCanceled(ctx context.Context, tenantID, id string) (bool, error) {
	sub, err := m.svc.Get(ctx, tenantID, id)
	if err != nil {
		return false, err
	}
	return sub.Status == domain.SubscriptionCanceled, nil
}

// finalActionWriteOff bridges invoice.Service to dunning's write-off port, the
// same call internal/api/adapters.go makes: then runs in the write-off's
// transaction.
type finalActionWriteOff struct{ svc *invoice.Service }

func (w finalActionWriteOff) MarkUncollectible(ctx context.Context, tenantID, id string, then func(*sql.Tx) error) error {
	_, err := w.svc.MarkUncollectibleThen(ctx, tenantID, id, then)
	return err
}
