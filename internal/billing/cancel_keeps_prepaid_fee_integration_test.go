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

// A cancel keeps a fee billed in advance (R1), on real Postgres. A
// mid-period cancel of a subscription whose 4900c monthly base is billed in
// advance bills a final invoice for the usage so far and collects it; the
// period's day-1 invoice, which billed the 4900c, is not changed, whatever its
// state: paid, its charge in flight, or a draft. Nothing is credited.
//
// Fixture: a monthly plan, 4900c base billed in advance, usage at 1c a unit.
// Period [2026-06-01, 2026-07-01), 30 days. The usage, 3000 units, is on
// 2026-06-03, and the cancel lands on 2026-06-16. The final invoice bills the
// 3000c of usage: the in-advance base is not billed again. The immediate
// Cancel runs, wired as internal/api/router.go wires it.

const (
	prepaidBaseCents  = 4900
	prepaidUsageCents = 3000
)

var (
	prepaidPeriodStart = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	prepaidPeriodEnd   = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	prepaidCancelAt    = time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)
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

// day1State is what the day-1 invoice is when the cancel arrives.
type day1State int

const (
	day1Paid     day1State = iota // paid at the period's start
	day1Unpaid                    // finalized and owed in full
	day1InFlight                  // its charge is still running at Stripe
	day1Draft                     // a draft: tax pending, the provider down
)

type prepaidCancelRig struct {
	ctx        context.Context
	db         *postgres.DB
	tenantID   string
	customerID string
	subID      string
	day1ID     string
	invStore   *invoice.PostgresStore
	invSvc     *invoice.Service
	credit     *credit.Service
	cn         *creditnote.Service
	engine     *billing.Engine
	subSvc     *subscription.Service
	charger    *invoiceCharger
	noPM       *testNoPMNotifier
	cancelAt   time.Time
	// taxOutage is the tax provider, down, of a day1Draft rig; nil for the
	// other states.
	taxOutage *outageTax
}

// prepaidRigOpts shapes one rig.
type prepaidRigOpts struct {
	card       bool  // a card on file
	usageUnits int64 // usage on 2026-06-03, at 1c a unit
	day1       day1State
	// taxRate, when set, is the tenant's manual tax rate, in percent.
	taxRate float64
}

// newPrepaidCancelRig seeds one tenant: the plan, an active subscription in
// its 2026-06 period with its day-1 invoice in o.day1's state, and the usage
// on 2026-06-03.
func newPrepaidCancelRig(t *testing.T, db *postgres.DB, name string, o prepaidRigOpts) *prepaidCancelRig {
	t.Helper()
	if o.day1 != day1Paid && o.card {
		t.Fatal("rig: a card on file would collect the day-1 invoice; the other day-1 states need card=false")
	}
	if o.day1 == day1Draft && o.taxRate > 0 {
		t.Fatal("rig: a draft day-1 invoice comes from a tax outage, which computes no tax rate")
	}
	ctx := postgres.WithLivemode(context.Background(), false)
	tenantID := testutil.CreateTestTenant(t, db, name)

	pricingStore := pricing.NewPostgresStore(db)
	pricingSvc := pricing.NewService(pricingStore)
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
		ExternalID: "cus_prepaid", DisplayName: "Prepaid", Email: "prepaid@example.test",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	meter, err := pricingSvc.CreateMeter(ctx, tenantID, pricing.CreateMeterInput{
		EventName: "calls", Name: "Calls", Unit: "calls", Aggregation: "sum",
	})
	if err != nil {
		t.Fatalf("create meter: %v", err)
	}
	plan, _, err := pricingSvc.CreatePlan(ctx, tenantID, pricing.CreatePlanInput{
		Code: "pro-adv-usage", Name: "Pro", Currency: "USD", BillingInterval: domain.BillingMonthly,
		BaseAmountCents: prepaidBaseCents, BaseBillTiming: domain.BillInAdvance, Prices: []pricing.PriceInput{{MeterID: meter.ID, PriceShape: domain.PriceShape{Mode: domain.PricingPerUnit, UnitAmountCents: decimal.NewFromInt(1)}}},
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}

	var payments billing.PaymentReadiness = testPaymentSetupsNoPM{}
	if o.card {
		payments = testPaymentSetupsReady{}
	}
	charger := &invoiceCharger{}
	noPM := &testNoPMNotifier{}
	e := billing.NewEngine(
		&subStoreAdapter{subStore}, &usageStoreAdapter{usageStore},
		&pricingStoreAdapter{pricingStore}, &invoiceStoreAdapter{invStore},
		creditSvc, settings, payments, charger, clock.NewFake(prepaidPeriodStart.Add(time.Hour)),
	)
	e.SetIntervalReader(subStore)
	var taxOutage *outageTax
	if o.day1 == day1Draft {
		taxOutage = &outageTax{Provider: tax.NewNoneProvider()}
		taxOutage.down.Store(true)
		e.SetTaxProviderResolver(fixedTaxResolver{taxOutage})
	} else {
		e.SetTaxProviderResolver(tax.NewResolver(nil))
	}
	e.SetNoPaymentMethodNotifier(noPM)
	e.SetDunningStarter(testDunningStarter{})
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(&testInvoiceEmailer{})
	e.SetDunningResolver(&testDunningResolver{})

	periodStart, periodEnd := prepaidPeriodStart, prepaidPeriodEnd
	sub, err := subStore.Create(ctx, tenantID, domain.Subscription{
		Code: "sub-prepaid", DisplayName: "Prepaid", CustomerID: cust.ID,
		Items:  []domain.SubscriptionItem{{PlanID: plan.ID, Quantity: 1}},
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt:                 &periodStart,
		CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: &periodEnd,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, tenantID, sub.ID, periodStart, periodEnd, periodEnd, 0)
	subSvc := subscription.NewService(subStore, clock.NewFake(prepaidCancelAt))
	subSvc.SetBiller(e)
	if sub, err = subStore.Get(ctx, tenantID, sub.ID); err != nil {
		t.Fatalf("re-read subscription: %v", err)
	}

	day1, err := e.BillOnCreate(ctx, sub)
	if err != nil || day1.SubtotalCents != prepaidBaseCents {
		t.Fatalf("day-1 invoice: %v subtotal=%dc, want %dc", err, day1.SubtotalCents, prepaidBaseCents)
	}
	switch o.day1 {
	case day1Paid:
		if _, err := invStore.MarkPaid(ctx, tenantID, day1.ID, "pi_day1", periodStart); err != nil {
			t.Fatalf("pay day-1 invoice: %v", err)
		}
	case day1InFlight:
		cur, err := invStore.Get(ctx, tenantID, day1.ID)
		if err != nil {
			t.Fatalf("read day-1 invoice: %v", err)
		}
		if _, applied, err := invStore.StampChargeOutcome(ctx, tenantID, day1.ID, cur.ChargeAttemptSeq, domain.PaymentProcessing, "pi_day1_processing", ""); err != nil || !applied {
			t.Fatalf("stamp the day-1 charge in flight: applied=%v err=%v", applied, err)
		}
	}

	if _, err := usage.NewService(usageStore).Ingest(ctx, tenantID, usage.IngestInput{
		CustomerID: cust.ID, MeterID: meter.ID, Quantity: decimal.NewFromInt(o.usageUnits), Timestamp: ptrTime(periodStart.AddDate(0, 0, 2)),
	}); err != nil {
		t.Fatalf("ingest usage: %v", err)
	}

	invSvc := invoice.NewService(invStore, clock.Real(), settings)
	invSvc.SetTaxRetrier(e)
	return &prepaidCancelRig{
		ctx: ctx, db: db, tenantID: tenantID, customerID: cust.ID, subID: sub.ID, day1ID: day1.ID,
		invStore: invStore, invSvc: invSvc, credit: creditSvc, cn: cnSvc,
		engine: e, subSvc: subSvc, charger: charger, noPM: noPM, cancelAt: prepaidCancelAt,
		taxOutage: taxOutage,
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

// cancel is the operator's or API's immediate cancel at cancelAt, unchecked,
// bound to that instant as the API binds a request's.
func (r *prepaidCancelRig) cancel() (domain.Subscription, error) {
	return r.subSvc.Cancel(clock.WithEffectiveNow(r.ctx, r.cancelAt), r.tenantID, r.subID)
}

// cancelImmediately is cancel, checked.
func (r *prepaidCancelRig) cancelImmediately(t *testing.T) {
	t.Helper()
	canceled, err := r.cancel()
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if canceled.Status != domain.SubscriptionCanceled || canceled.CanceledAt == nil || !canceled.CanceledAt.Equal(r.cancelAt) {
		t.Fatalf("cancel: status=%s canceled_at=%v, want canceled at %v", canceled.Status, canceled.CanceledAt, r.cancelAt)
	}
}

func (r *prepaidCancelRig) finalInvoice(t *testing.T) domain.Invoice {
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

func (r *prepaidCancelRig) invoice(t *testing.T, id string) domain.Invoice {
	t.Helper()
	inv, err := r.invStore.Get(r.ctx, r.tenantID, id)
	if err != nil {
		t.Fatalf("get invoice %s: %v", id, err)
	}
	return inv
}

func (r *prepaidCancelRig) balance(t *testing.T) int64 {
	t.Helper()
	bal, err := testutil.BalanceUSD(r.credit.GetBalance(r.ctx, r.tenantID, r.customerID))
	if err != nil {
		t.Fatalf("credit balance: %v", err)
	}
	return bal.BalanceCents
}

func (r *prepaidCancelRig) noPMNotified(invoiceID string) []int64 {
	var out []int64
	for _, inv := range r.noPM.got {
		if inv.ID == invoiceID {
			out = append(out, inv.AmountDueCents)
		}
	}
	return out
}

// requireDay1Unchanged: the day-1 invoice is as it was before the cancel, and
// no credit note is on it.
func (r *prepaidCancelRig) requireDay1Unchanged(t *testing.T, before domain.Invoice) {
	t.Helper()
	after := r.invoice(t, r.day1ID)
	if after.Status != before.Status || after.PaymentStatus != before.PaymentStatus || after.TotalAmountCents != before.TotalAmountCents ||
		after.AmountDueCents != before.AmountDueCents || after.AmountPaidCents != before.AmountPaidCents ||
		after.CreditsAppliedCents != before.CreditsAppliedCents || after.StripePaymentIntentID != before.StripePaymentIntentID {
		t.Errorf("day-1 invoice changed: status %s→%s payment %s→%s total %d→%d due %d→%d paid %d→%d credits %d→%d pi %q→%q; want it unchanged",
			before.Status, after.Status, before.PaymentStatus, after.PaymentStatus, before.TotalAmountCents, after.TotalAmountCents,
			before.AmountDueCents, after.AmountDueCents, before.AmountPaidCents, after.AmountPaidCents,
			before.CreditsAppliedCents, after.CreditsAppliedCents, before.StripePaymentIntentID, after.StripePaymentIntentID)
	}
	if notes := creditNotesOn(t, r.ctx, r.db, r.tenantID, r.day1ID); len(notes) != 0 {
		t.Errorf("%d credit notes on the day-1 invoice, want none", len(notes))
	}
}

// The day-1 invoice paid the 4900c. The cancel credits nothing: the balance
// stays 0 and no note is written. The final invoice bills the 3000c of usage
// and is collected in full: with a card, one charge of 3000c; with none, one
// no-card email for 3000c.
//
// Mutation seam: in subscription.Service.cancelOnce, drop the
// collectFinalInvoice call → no charge and no email.
func TestCancel_PaidPrepaidFee_NothingCredited_FinalInvoiceChargedInFull(t *testing.T) {
	db := testutil.SetupTestDB(t)
	for _, card := range []bool{true, false} {
		t.Run(fmt.Sprintf("card=%v", card), func(t *testing.T) {
			r := newPrepaidCancelRig(t, db, fmt.Sprintf("R1 paid card=%v", card), prepaidRigOpts{card: card, usageUnits: prepaidUsageCents})
			before := r.invoice(t, r.day1ID)
			if before.Status != domain.InvoicePaid || before.AmountPaidCents != prepaidBaseCents {
				t.Fatalf("fixture: day-1 invoice status=%s amount_paid=%dc, want paid at %dc", before.Status, before.AmountPaidCents, prepaidBaseCents)
			}
			r.cancelImmediately(t)

			r.requireDay1Unchanged(t, before)
			if bal := r.balance(t); bal != 0 {
				t.Errorf("credit balance = %dc, want 0: a cancel credits nothing", bal)
			}
			final := r.finalInvoice(t)
			if final.TotalAmountCents != prepaidUsageCents || final.CreditsAppliedCents != 0 || final.AmountDueCents != prepaidUsageCents {
				t.Fatalf("final invoice total=%dc credits_applied=%dc amount_due=%dc, want %dc of usage owed in full",
					final.TotalAmountCents, final.CreditsAppliedCents, final.AmountDueCents, prepaidUsageCents)
			}
			charges, notified := r.charger.charges(final.ID), r.noPMNotified(final.ID)
			if card {
				if len(charges) != 1 || charges[0] != prepaidUsageCents {
					t.Errorf("card on file: final invoice charges = %v, want one charge of %dc", charges, prepaidUsageCents)
				}
			} else {
				if len(charges) != 0 {
					t.Errorf("no card: final invoice charges = %v, want none", charges)
				}
				if len(notified) != 1 || notified[0] != prepaidUsageCents {
					t.Errorf("no card: no-card email for the final invoice = %v, want one, for %dc", notified, prepaidUsageCents)
				}
			}
		})
	}
}

// The day-1 invoice's 4900c charge is still running at Stripe. The cancel
// goes through and leaves that invoice as it is: finalized, processing, 4900c
// due, its PaymentIntent on it, no note. The final invoice bills the 3000c of
// usage and is collected.
func TestCancel_PrepaidFeeChargeInFlight_InvoiceUnchanged(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newPrepaidCancelRig(t, db, "R1 charge in flight", prepaidRigOpts{usageUnits: prepaidUsageCents, day1: day1InFlight})
	before := r.invoice(t, r.day1ID)
	if before.PaymentStatus != domain.PaymentProcessing || before.AmountDueCents != prepaidBaseCents {
		t.Fatalf("fixture: day-1 invoice payment=%s amount_due=%dc, want processing with %dc due", before.PaymentStatus, before.AmountDueCents, prepaidBaseCents)
	}
	r.cancelImmediately(t)

	r.requireDay1Unchanged(t, before)
	final := r.finalInvoice(t)
	if final.TotalAmountCents != prepaidUsageCents || final.AmountDueCents != prepaidUsageCents {
		t.Errorf("final invoice total=%dc amount_due=%dc, want %dc of usage owed in full", final.TotalAmountCents, final.AmountDueCents, prepaidUsageCents)
	}
	if notified := r.noPMNotified(final.ID); len(notified) != 1 || notified[0] != prepaidUsageCents {
		t.Errorf("no-card email for the final invoice = %v, want one, for %dc: it is collected", notified, prepaidUsageCents)
	}
	if bal := r.balance(t); bal != 0 {
		t.Errorf("credit balance = %dc, want 0", bal)
	}
}

// Tax is pending (the provider is down), so the day-1 invoice is a draft of
// 4900c. The cancel leaves it a draft of 4900c with no note, and the final
// invoice, 3000c, is a draft with its tax pending too and not collected. Once
// the provider is back, the tax retry finalizes the day-1 invoice as usual,
// and it asks for its whole 4900c.
func TestCancel_PrepaidFeeOnADraft_StaysADraftUntilFinalized(t *testing.T) {
	db := testutil.SetupTestDB(t)
	r := newPrepaidCancelRig(t, db, "R1 draft", prepaidRigOpts{usageUnits: prepaidUsageCents, day1: day1Draft})
	before := r.invoice(t, r.day1ID)
	if before.Status != domain.InvoiceDraft || before.TaxStatus != domain.InvoiceTaxPending || before.TotalAmountCents != prepaidBaseCents {
		t.Fatalf("fixture: day-1 invoice status=%s tax=%s total=%dc, want a draft of %dc with tax pending",
			before.Status, before.TaxStatus, before.TotalAmountCents, prepaidBaseCents)
	}
	r.cancelImmediately(t)

	r.requireDay1Unchanged(t, before)
	final := r.finalInvoice(t)
	if final.Status != domain.InvoiceDraft || final.TaxStatus != domain.InvoiceTaxPending || final.TotalAmountCents != prepaidUsageCents {
		t.Errorf("final invoice status=%s tax=%s total=%dc, want a draft of %dc: its tax is pending",
			final.Status, final.TaxStatus, final.TotalAmountCents, prepaidUsageCents)
	}
	if charges, notified := r.charger.charges(final.ID), r.noPMNotified(final.ID); len(charges) != 0 || len(notified) != 0 {
		t.Errorf("final invoice charges=%v no-card emails=%v, want none: a draft is not collected", charges, notified)
	}

	r.taxOutage.down.Store(false)
	finalized, err := r.invSvc.RetryTax(clock.WithEffectiveNow(r.ctx, r.cancelAt.Add(time.Hour)), r.tenantID, r.day1ID)
	if err != nil {
		t.Fatalf("retry the day-1 invoice's tax: %v", err)
	}
	if finalized.Status != domain.InvoiceFinalized || finalized.TotalAmountCents != prepaidBaseCents || finalized.AmountDueCents != prepaidBaseCents {
		t.Errorf("day-1 invoice after finalize: status=%s total=%dc amount_due=%dc, want finalized asking for %dc",
			finalized.Status, finalized.TotalAmountCents, finalized.AmountDueCents, prepaidBaseCents)
	}
	if bal := r.balance(t); bal != 0 {
		t.Errorf("credit balance = %dc, want 0", bal)
	}
}
