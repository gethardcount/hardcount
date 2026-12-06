package billing_test

import (
	"context"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/dunning"
	"github.com/gethardcount/hardcount/internal/email"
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
	"github.com/shopspring/decimal"
)

// A credit note that leaves a dunned invoice with nothing due marks it paid in
// its own transaction, unless a charge hold is set (G3, loops review
// 2026-10-19). This test runs it against dunning's final action, on real
// Postgres with the cancel wired as internal/api/router.go wires it: a policy
// that cancels the subscription and writes the invoice off when retries run
// out. The hold check itself is pinned by
// TestIssue_ToZeroUnderStaleHold_IssuesWithoutSettling in internal/creditnote.

// An operator waives the invoice of a run whose final action failed and is due
// to be tried again. Before, the note left the invoice open at $0, the next
// tick's exhaust-on-entry fired the final action anyway (its hold claim has no
// amount condition), and the customer's subscription was canceled over an
// invoice that owed nothing. A cancel cannot be undone.
func TestExhaustOnEntry_AfterCreditNoteToZero_NoFinalAction(t *testing.T) {
	r := newZeroDueFinalActionRig(t, "Zero Due Exhaust On Entry")
	runID := r.dueRun(domain.ResolutionActionFailed)

	cn, err := r.cnSvc.Create(r.ctx, r.tenantID, creditnote.CreateInput{
		InvoiceID: r.unpaid.ID, Reason: "waived",
		Lines: []creditnote.CreditLineInput{{Description: "waive the invoice", Quantity: 1, UnitAmountCents: r.unpaid.AmountDueCents}},
	})
	if err != nil {
		t.Fatalf("create credit note: %v", err)
	}
	if _, err := r.cnSvc.Issue(r.ctx, r.tenantID, cn.ID); err != nil {
		t.Fatalf("issue credit note: %v", err)
	}
	r.tick()

	if got := r.subscription(); got.Status != domain.SubscriptionActive {
		t.Errorf("subscription %s, want active: the final action ran on an invoice that owed nothing", got.Status)
	}
	if n := r.outboxEvents(domain.EventSubscriptionCanceled, "subscription_id", r.sub.ID); n != 0 {
		t.Errorf("%d subscription.canceled events queued, want none", n)
	}
	if got := r.invoice(); got.Status != domain.InvoicePaid {
		t.Errorf("invoice %s/%s with %d due, want paid (not written off)", got.Status, got.PaymentStatus, got.AmountDueCents)
	}
	if got := r.run(runID); got.State != domain.DunningResolved || got.Resolution != domain.ResolutionPaymentRecovered {
		t.Errorf("run %s/%q, want resolved as payment_recovered", got.State, got.Resolution)
	}
}

type zeroDueFinalActionRig struct {
	t         *testing.T
	ctx       context.Context
	db        *postgres.DB
	tenantID  string
	cust      domain.Customer
	sub       domain.Subscription
	unpaid    domain.Invoice
	subStore  *subscription.PostgresStore
	invStore  *invoice.PostgresStore
	creditSvc *credit.Service
	cnSvc     *creditnote.Service
	dstore    *dunning.PostgresStore
	dsvc      *dunning.Service
	policy    domain.DunningPolicy
}

// newZeroDueFinalActionRig is a subscription whose period began 15 days ago,
// the unpaid 49.00 invoice of its last period, and dunning with a policy of
// one retry, then cancel and write off. Events go to the real outboxes.
func newZeroDueFinalActionRig(t *testing.T, name string) *zeroDueFinalActionRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := leadertest.Token(t, testutil.AdminPool(t), postgres.WithLivemode(context.Background(), false), leader.RoleDunning)
	r := &zeroDueFinalActionRig{t: t, ctx: ctx, db: db, tenantID: testutil.CreateTestTenant(t, db, name)}

	outbox := webhook.NewOutboxStore(db)
	pricingStore := pricing.NewPostgresStore(db)
	r.subStore = subscription.NewPostgresStore(db)
	r.subStore.SetOutboxEnqueuer(outbox)
	r.invStore = invoice.NewPostgresStore(db)
	r.invStore.SetOutboxEnqueuer(outbox)
	settings := tenant.NewSettingsStore(db)
	r.creditSvc = credit.NewService(credit.NewPostgresStore(db))
	r.cnSvc = creditnote.NewService(creditnote.NewPostgresStore(db), r.invStore, nil, &cnGrantAdapter{r.creditSvc})
	r.cnSvc.SetNumberGenerator(settings)

	customers := customer.NewPostgresStore(db)
	var err error
	r.cust, err = customers.Create(ctx, r.tenantID, domain.Customer{
		ExternalID: "cus_zero_due", DisplayName: "Zero Due", Email: "ap@zero-due.test",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	plan, meter := meteredPlan(t, ctx, pricing.NewService(pricingStore), r.tenantID, "pro-usage")

	// The period began 15 days ago and has not ended, so a final action's
	// cancel would take effect now.
	periodStart := time.Now().UTC().AddDate(0, 0, -15).Truncate(time.Second)
	lastStart := periodStart.AddDate(0, -1, 0)
	clk := clock.NewFake(periodStart.Add(time.Minute))
	usageStore := usage.NewPostgresStore(db)
	e := billing.NewEngine(
		&subStoreAdapter{r.subStore}, &usageStoreAdapter{usageStore},
		&pricingStoreAdapter{pricingStore}, &invoiceStoreAdapter{r.invStore},
		r.creditSvc, settings, testPaymentSetupsNoPM{}, testChargerSentinel{}, clk,
	)
	e.SetIntervalReader(r.subStore)
	e.SetTaxProviderResolver(tax.NewResolver(nil))
	e.SetNoPaymentMethodNotifier(&testNoPMNotifier{})
	e.SetDunningStarter(testDunningStarter{})
	e.SetStripeReadiness(testStripeConnected{})
	e.SetInvoiceEmailer(&testInvoiceEmailer{})
	e.SetDunningResolver(&testDunningResolver{})

	r.sub, err = r.subStore.Create(ctx, r.tenantID, domain.Subscription{
		Code: "sub-zero-due", DisplayName: "Zero Due", CustomerID: r.cust.ID,
		PlanID: plan.ID,
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt: &lastStart, CurrentBillingPeriodStart: &lastStart, CurrentBillingPeriodEnd: &periodStart,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, r.tenantID, r.sub.ID, lastStart, periodStart, periodStart, 0)
	if _, err := usage.NewService(usageStore).Ingest(ctx, r.tenantID, usage.IngestInput{
		CustomerID: r.cust.ID, MeterID: meter.ID, Quantity: decimal.NewFromInt(lastPeriodCents), Timestamp: ptrTime(lastStart.AddDate(0, 0, 2)),
	}); err != nil {
		t.Fatalf("ingest usage: %v", err)
	}
	r.unpaid = closeLastPeriod(t, ctx, e, r.invStore, r.tenantID, r.sub.ID, periodStart.Add(time.Minute))
	if r.unpaid.Status != domain.InvoiceFinalized || r.unpaid.PaymentStatus == domain.PaymentSucceeded || r.unpaid.AmountDueCents != lastPeriodCents {
		t.Fatalf("last period's invoice: status=%s payment=%s due=%d, want finalized and unpaid with %d due", r.unpaid.Status, r.unpaid.PaymentStatus, r.unpaid.AmountDueCents, lastPeriodCents)
	}
	if r.sub, err = r.subStore.Get(ctx, r.tenantID, r.sub.ID); err != nil {
		t.Fatalf("re-read subscription: %v", err)
	}
	clk.Set(time.Now())

	subSvc := subscription.NewService(r.subStore, clock.Real())
	subSvc.SetBiller(e)
	invSvc := invoice.NewService(r.invStore, clock.Real(), settings)

	r.dstore = dunning.NewPostgresStore(db)
	r.dsvc = dunning.NewService(r.dstore, nil, clock.Real())
	movers := finalActionMovers{svc: subSvc}
	r.dsvc.SetInvoiceGetter(r.invStore)
	r.dsvc.SetSubscriptionCanceler(movers)
	r.dsvc.SetSubscriptionStateReader(movers)
	r.dsvc.SetInvoiceUncollectibleMarker(finalActionWriteOff{svc: invSvc})
	r.dsvc.SetChargeHoldClaimer(r.invStore)
	r.dsvc.SetEmailNotifier(email.NewOutboxSender(email.NewOutboxStore(db)))
	r.dsvc.SetCustomerEmailFetcher(customerEmails{customers})
	r.policy, err = r.dsvc.PutPolicy(ctx, r.tenantID, domain.DunningPolicy{
		Enabled: true, RetryDays: []int{3},
		FinalSubscriptionAction: domain.SubActionCancel, FinalInvoiceAction: domain.InvActionMarkUncollectible,
	})
	if err != nil {
		t.Fatalf("upsert policy: %v", err)
	}
	return r
}

// dueRun is the unpaid invoice's dunning run with its one retry used and due
// now, so the next tick exhausts it. resolution is its last outcome
// (action_failed for a final action being tried again), or "" for none.
func (r *zeroDueFinalActionRig) dueRun(resolution domain.DunningResolution) string {
	r.t.Helper()
	runID := "run_" + r.unpaid.ID
	now := time.Now().UTC()
	r.exec(`
		INSERT INTO invoice_dunning_runs (id, tenant_id, invoice_id, customer_id, state, reason, resolution,
			attempt_count, last_attempt_at, next_action_at, paused, created_at, updated_at, livemode)
		VALUES ($1, $2, $3, $4, 'active', 'payment_failed', NULLIF($5, ''), 1, $6, $7, false, $8, $8, false)`,
		runID, r.tenantID, r.unpaid.ID, r.cust.ID, string(resolution), now.Add(-30*time.Minute), now.Add(-10*time.Minute), now.Add(-time.Hour))
	return runID
}

func (r *zeroDueFinalActionRig) tick() {
	r.t.Helper()
	if _, errs := r.dsvc.ProcessDueRuns(r.ctx, r.tenantID, 50); len(errs) != 0 {
		r.t.Fatalf("dunning tick: %v", errs)
	}
}

func (r *zeroDueFinalActionRig) subscription() domain.Subscription {
	r.t.Helper()
	sub, err := r.subStore.Get(r.ctx, r.tenantID, r.sub.ID)
	if err != nil {
		r.t.Fatalf("read subscription: %v", err)
	}
	return sub
}

func (r *zeroDueFinalActionRig) invoice() domain.Invoice {
	r.t.Helper()
	inv, err := r.invStore.Get(r.ctx, r.tenantID, r.unpaid.ID)
	if err != nil {
		r.t.Fatalf("read invoice: %v", err)
	}
	return inv
}

func (r *zeroDueFinalActionRig) run(id string) domain.InvoiceDunningRun {
	r.t.Helper()
	run, err := r.dstore.GetRun(r.ctx, r.tenantID, id)
	if err != nil {
		r.t.Fatalf("read run: %v", err)
	}
	return run
}

// outboxEvents counts the queued webhook events of one type whose payload
// names the entity.
func (r *zeroDueFinalActionRig) outboxEvents(eventType, key, id string) int {
	r.t.Helper()
	return r.count(`SELECT count(*) FROM webhook_outbox WHERE tenant_id = $1 AND event_type = $2 AND payload->>($3::text) = $4`,
		r.tenantID, eventType, key, id)
}

func (r *zeroDueFinalActionRig) exec(query string, args ...any) {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(r.ctx, `SELECT set_config('app.livemode', 'off', true)`); err != nil {
		r.t.Fatalf("pin livemode GUC: %v", err)
	}
	if _, err := tx.ExecContext(r.ctx, query, args...); err != nil {
		r.t.Fatalf("exec: %v", err)
	}
	if err := tx.Commit(); err != nil {
		r.t.Fatalf("commit: %v", err)
	}
}

func (r *zeroDueFinalActionRig) count(query string, args ...any) int {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var n int
	if err := tx.QueryRowContext(r.ctx, query, args...).Scan(&n); err != nil {
		r.t.Fatalf("count: %v", err)
	}
	return n
}

// customerEmails is dunning's customer email reader, as
// internal/api/adapters.go's customerEmailFetcherAdapter gives it.
type customerEmails struct{ store *customer.PostgresStore }

func (c customerEmails) GetCustomerEmail(ctx context.Context, tenantID, customerID string) (string, string, []string, error) {
	cust, err := c.store.Get(ctx, tenantID, customerID)
	if err != nil {
		return "", "", nil, err
	}
	return cust.Email, cust.DisplayName, cust.AdditionalEmails, nil
}
