package billing_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/credit"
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

// prebillRig is a flat in_advance subscription (4900c a month) whose period
// began an hour ago, with its unpaid day-1 prebill and a dunning run on it, on
// real Postgres. The engine, the subscription service, the invoice service and
// dunning are wired as internal/api/router.go wires them; only Stripe is a
// recording fake (the collection stopper).
type prebillRig struct {
	t        *testing.T
	ctx      context.Context
	db       *postgres.DB
	tenantID string
	sub      domain.Subscription
	day1     domain.Invoice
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
// session, cancel the PaymentIntent), recorded: nothing here voids, so a call
// is a failure.
type recordingCollectionStopper struct{ stopped []string }

func (r *recordingCollectionStopper) StopCollection(_ context.Context, _ string, inv domain.Invoice) {
	r.stopped = append(r.stopped, inv.ID)
}

// ExpireCheckoutSessions is a write-off's leg.
func (*recordingCollectionStopper) ExpireCheckoutSessions(context.Context, string, domain.Invoice) {}

func newPrebillRig(t *testing.T, name string, policy domain.DunningPolicy) *prebillRig {
	t.Helper()
	db := testutil.SetupTestDB(t)
	ctx := leadertest.Token(t, testutil.AdminPool(t), postgres.WithLivemode(context.Background(), false), leader.RoleDunning)
	r := &prebillRig{t: t, ctx: ctx, db: db, tenantID: testutil.CreateTestTenant(t, db, name)}

	pricingStore := pricing.NewPostgresStore(db)
	r.subStore = subscription.NewPostgresStore(db)
	r.invStore = invoice.NewPostgresStore(db)
	settings := tenant.NewSettingsStore(db)
	creditSvc := credit.NewService(credit.NewPostgresStore(db))

	cust, err := customer.NewPostgresStore(db).Create(ctx, r.tenantID, domain.Customer{
		ExternalID: "cus_prebill_void", DisplayName: "Prebill Void", Email: "ap@prebill-void.test",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	plans := pricing.NewService(pricingStore)
	plan, _, err := plans.CreatePlan(ctx, r.tenantID, pricing.CreatePlanInput{
		Code: "pro-adv", Name: "Pro", Currency: "USD", BillingInterval: domain.BillingMonthly,
		BaseAmountCents: 4900, BaseBillTiming: domain.BillInAdvance,
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	// The period began an hour ago.
	periodStart := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	periodEnd := periodStart.AddDate(0, 1, 0)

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
		&subStoreAdapter{r.subStore}, &usageStoreAdapter{usage.NewPostgresStore(db)},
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
		Code: "sub-prebill-void", DisplayName: "Prebill Void", CustomerID: cust.ID,
		Items:  []domain.SubscriptionItem{{PlanID: plan.ID, Quantity: 1}},
		Status: domain.SubscriptionActive, BillingTime: domain.BillingTimeCalendar,
		StartedAt: &periodStart, CurrentBillingPeriodStart: &periodStart, CurrentBillingPeriodEnd: &periodEnd,
	})
	if err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	subscriptiontest.SetBillingCycle(t, ctx, db, r.tenantID, r.sub.ID, periodStart, periodEnd, periodEnd, 0)
	r.sub.CurrentBillingPeriodStart = &periodStart
	r.sub.CurrentBillingPeriodEnd = &periodEnd
	r.day1, err = e.BillOnCreate(ctx, r.sub)
	if err != nil || r.day1.Status != domain.InvoiceFinalized || r.day1.PaymentStatus == domain.PaymentSucceeded {
		t.Fatalf("day-1 invoice: %v status=%s payment=%s, want finalized and unpaid", err, r.day1.Status, r.day1.PaymentStatus)
	}
	if r.sub, err = r.subStore.Get(ctx, r.tenantID, r.sub.ID); err != nil {
		t.Fatalf("re-read subscription: %v", err)
	}

	r.subSvc = subscription.NewService(r.subStore, clock.Real())
	r.subSvc.SetBiller(e)
	r.subSvc.SetPlanReader(pricingStore)

	movers := finalActionMovers{svc: r.subSvc}
	r.dsvc.SetSubscriptionPauser(movers, r.invStore)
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

// insertRun writes the day-1 invoice's active dunning run. With attempts at
// the policy's maximum it is due now, so the next tick exhausts it; with
// fewer its next retry is 72 hours away, so no tick touches it before then.
func (r *prebillRig) insertRun(attempts int) {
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
		r.runID(), r.tenantID, r.day1.ID, r.sub.CustomerID, attempt, now.Add(-30*time.Minute), next, now.Add(-time.Hour)); err != nil {
		r.t.Fatalf("insert run: %v", err)
	}
	if err := tx.Commit(); err != nil {
		r.t.Fatalf("commit run: %v", err)
	}
}

func (r *prebillRig) runID() string { return "run_" + r.day1.ID }

// invoice reads one of the rig's invoices.
func (r *prebillRig) invoice(id string) domain.Invoice {
	r.t.Helper()
	inv, err := r.invStore.Get(r.ctx, r.tenantID, id)
	if err != nil {
		r.t.Fatalf("read invoice %s: %v", id, err)
	}
	return inv
}

// makeRunDueNow moves the run's next action to a minute ago, so the next tick
// takes it.
func (r *prebillRig) makeRunDueNow() {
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

// dunningEvents counts the queued webhook events of eventType about the run,
// read under the tenant's row-level security.
func (r *prebillRig) dunningEvents(eventType string) int {
	r.t.Helper()
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var n int
	if err := tx.QueryRowContext(r.ctx,
		`SELECT count(*) FROM webhook_outbox WHERE event_type = $1 AND payload->'dunning_run'->>'id' = $2`,
		eventType, r.runID()).Scan(&n); err != nil {
		r.t.Fatalf("count %s outbox rows: %v", eventType, err)
	}
	return n
}

// runEvents counts the run's resolved and escalated timeline rows.
func (r *prebillRig) runEvents() (resolved, escalated int) {
	r.t.Helper()
	evs, err := r.dstore.ListEvents(r.ctx, r.tenantID, r.runID())
	if err != nil {
		r.t.Fatalf("list run events: %v", err)
	}
	for _, e := range evs {
		switch e.EventType {
		case domain.DunningEventResolved:
			resolved++
		case domain.DunningEventEscalated:
			escalated++
		}
	}
	return resolved, escalated
}

// requireNothingVoidedOrCredited: the day-1 prebill was not voided, carries
// no credit note, and collection was never stopped at Stripe.
func (r *prebillRig) requireNothingVoidedOrCredited(inv domain.Invoice) {
	r.t.Helper()
	if inv.Status == domain.InvoiceVoided || inv.VoidedAt != nil {
		r.t.Errorf("day-1 invoice is %s (voided_at %v), want it not voided", inv.Status, inv.VoidedAt)
	}
	if notes := creditNotesOn(r.t, r.ctx, r.db, r.tenantID, r.day1.ID); len(notes) != 0 {
		r.t.Errorf("%d credit notes on the day-1 invoice, want none", len(notes))
	}
	if len(r.stopper.stopped) != 0 {
		r.t.Errorf("StopCollection calls = %v, want none: nothing was voided", r.stopper.stopped)
	}
}

// waitingPolicy retries every 72 hours, three times: a run inserted with one
// attempt is not due for days.
func waitingPolicy() domain.DunningPolicy {
	return domain.DunningPolicy{
		Enabled: true, RetryDays: []int{3, 3, 3},
		FinalSubscriptionAction: domain.SubActionNone, FinalInvoiceAction: domain.InvActionMarkUncollectible,
	}
}

// The operator cancels the same day the day-1 charge failed and a retry run
// started. The prebill stays owed in full, 4900c due, and its run goes on as
// scheduled: active, one attempt, its next retry still 72 hours away. Nothing
// is voided or credited.
func TestCancel_UnpaidPrebillWithARetryRun_StaysOwedAndTheRunGoesOn(t *testing.T) {
	r := newPrebillRig(t, "R1 cancel keeps unpaid prebill", waitingPolicy())
	runBefore, err := r.dstore.GetRun(r.ctx, r.tenantID, r.runID())
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	canceled, err := r.subSvc.Cancel(r.ctx, r.tenantID, r.sub.ID)
	if err != nil || canceled.Status != domain.SubscriptionCanceled {
		t.Fatalf("cancel: %v status=%s, want canceled", err, canceled.Status)
	}

	inv := r.invoice(r.day1.ID)
	if inv.Status != domain.InvoiceFinalized || inv.PaymentStatus == domain.PaymentSucceeded ||
		inv.TotalAmountCents != 4900 || inv.AmountDueCents != 4900 {
		t.Errorf("day-1 invoice status=%s payment=%s total=%dc amount_due=%dc, want finalized, unpaid, 4900c owed in full",
			inv.Status, inv.PaymentStatus, inv.TotalAmountCents, inv.AmountDueCents)
	}
	r.requireNothingVoidedOrCredited(inv)
	run, err := r.dstore.GetRun(r.ctx, r.tenantID, r.runID())
	if err != nil {
		t.Fatalf("read run: %v", err)
	}
	if run.State != domain.DunningActive || run.AttemptCount != runBefore.AttemptCount ||
		run.NextActionAt == nil || runBefore.NextActionAt == nil || !run.NextActionAt.Equal(*runBefore.NextActionAt) {
		t.Errorf("run state=%s attempts=%d next=%v, want active at %d attempts with its next retry still %v",
			run.State, run.AttemptCount, run.NextActionAt, runBefore.AttemptCount, runBefore.NextActionAt)
	}
	if resolved, escalated := r.runEvents(); resolved != 0 || escalated != 0 {
		t.Errorf("run events: %d resolved, %d escalated; want neither", resolved, escalated)
	}
	if n := r.dunningEvents(domain.EventDunningResolved); n != 0 {
		t.Errorf("dunning.resolved sent %d times, want 0", n)
	}
}

// The retry policy's final action cancels the subscription whose unpaid
// day-1 prebill (4900c) it was chasing. The cancel changes nothing on that
// invoice: the policy's invoice action decides it. With mark_uncollectible it
// is written off at its whole 4900c; with none it stays finalized, 4900c due.
// Either way the run escalates once and is not resolved, nothing is voided or
// credited, and the final action's charge hold is released.
func TestDunningFinalCancel_ThePrebillFollowsThePolicysInvoiceAction(t *testing.T) {
	for _, action := range []domain.DunningInvoiceAction{domain.InvActionMarkUncollectible, domain.InvActionNone} {
		t.Run(string(action), func(t *testing.T) {
			r := newPrebillRig(t, "R1 dunning cancel "+string(action), domain.DunningPolicy{
				Enabled: true, RetryDays: []int{3},
				FinalSubscriptionAction: domain.SubActionCancel, FinalInvoiceAction: action,
			})
			if _, errs := r.dsvc.ProcessDueRuns(r.ctx, r.tenantID, 50); len(errs) != 0 {
				t.Fatalf("dunning tick: %v", errs)
			}

			gotSub, err := r.subStore.Get(r.ctx, r.tenantID, r.sub.ID)
			if err != nil {
				t.Fatalf("read subscription: %v", err)
			}
			if gotSub.Status != domain.SubscriptionCanceled {
				t.Errorf("subscription is %s, want canceled by the final action", gotSub.Status)
			}
			inv := r.invoice(r.day1.ID)
			wantStatus := domain.InvoiceUncollectible
			if action == domain.InvActionNone {
				wantStatus = domain.InvoiceFinalized
			}
			if inv.Status != wantStatus || inv.TotalAmountCents != 4900 || inv.AmountDueCents != 4900 || inv.AmountPaidCents != 0 {
				t.Errorf("day-1 invoice status=%s total=%dc amount_due=%dc amount_paid=%dc, want %s with its whole 4900c",
					inv.Status, inv.TotalAmountCents, inv.AmountDueCents, inv.AmountPaidCents, wantStatus)
			}
			r.requireNothingVoidedOrCredited(inv)
			run, err := r.dstore.GetRun(r.ctx, r.tenantID, r.runID())
			if err != nil {
				t.Fatalf("read run: %v", err)
			}
			if run.State != domain.DunningEscalated {
				t.Errorf("run state=%s resolution=%q, want escalated", run.State, run.Resolution)
			}
			if resolved, escalated := r.runEvents(); resolved != 0 || escalated != 1 {
				t.Errorf("run events: %d resolved, %d escalated; want 0 and 1", resolved, escalated)
			}
			if n := r.dunningEvents(domain.EventDunningEscalated); n != 1 {
				t.Errorf("dunning.escalated sent %d times, want 1", n)
			}

			var held bool
			check, err := r.db.BeginTx(r.ctx, postgres.TxBypass, "")
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer postgres.Rollback(check)
			if err := check.QueryRowContext(r.ctx, `SELECT auto_charge_claimed_until IS NOT NULL FROM invoices WHERE id = $1`, r.day1.ID).Scan(&held); err != nil {
				t.Fatalf("read hold: %v", err)
			}
			if held {
				t.Error("the final action's charge hold was left set")
			}
		})
	}
}

// finalActionMovers is dunning's view of the subscription service, as the
// adapters in internal/api/adapters.go give it.
type finalActionMovers struct{ svc *subscription.Service }

func (m finalActionMovers) PauseCollection(ctx context.Context, tenantID, subID, invoiceID string) (bool, error) {
	return m.svc.PauseCollectionForDunning(ctx, tenantID, subID, invoiceID)
}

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
