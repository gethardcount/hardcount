package billing_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/doctor"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// ADR-115 collision tests: the cycle close and the cancel are period writers
// that share one row lock and one compare-and-set. Every schedule below is
// driven deterministically through the concurrent-resolver hooks on the
// failableSubAdapter (playbook test 3): the competing writer commits between
// the engine's read and its write. Time is bound per writer with
// clock.WithEffectiveNow on the ctx (the engine's Real clock and every
// store's clock.Now read it): the cancel runs at tc inside the period, the
// operator close at P1+1ns.
//
// Fixture geometry (newMeteredFixture): period [P0, P1) = [now-72h, +30d),
// 1c/call, no base fee, 100 usage events at P0+i minutes (i < 100) × qty 10
// = 1000c. tc = P0+40min: 400c before it.

// periodWriter is one engine over the fixture's stores with its own
// fault/hook adapters, so the close and a cancel can carry independent
// hooks.
type periodWriter struct {
	engine *billing.Engine
	subs   *failableSubAdapter
	invs   *failableInvoiceAdapter
}

func newPeriodWriter(f *meteredFixture) *periodWriter {
	subs := &failableSubAdapter{subStoreAdapter: &subStoreAdapter{f.subStore}}
	invs := &failableInvoiceAdapter{invoiceStoreAdapter: &invoiceStoreAdapter{f.invStore}}
	engine := billing.NewEngine(
		subs,
		&usageStoreAdapter{usage.NewPostgresStore(f.db)},
		&pricingStoreAdapter{pricing.NewPostgresStore(f.db)},
		invs,
		nil, f.settings, testPaymentSetupsNoPM{}, testChargerSentinel{}, nil,
	)
	engine.SetIntervalReader(f.subStore)
	engine.SetTaxProviderResolver(tax.NewResolver(nil))
	engine.SetNoPaymentMethodNotifier(&testNoPMNotifier{})
	engine.SetDunningStarter(testDunningStarter{})
	engine.SetStripeReadiness(testStripeConnected{})
	engine.SetInvoiceEmailer(&testInvoiceEmailer{})
	return &periodWriter{engine: engine, subs: subs, invs: invs}
}

// s1Rig is a fixture plus the instants and writers every ADR-115 test uses.
type s1Rig struct {
	f        *meteredFixture
	base     context.Context // livemode-bound, 120 s timeout
	tc       time.Time       // a mid-period cancel instant: P0+40min (400c before it)
	close    time.Time       // the operator close's instant: P1+1ns
	canceler *periodWriter
	closer   *periodWriter
}

func newS1Rig(t *testing.T, name string) *s1Rig {
	t.Helper()
	f := newMeteredFixture(t, name)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 120*time.Second)
	t.Cleanup(cancel)
	f.ingestUsage(t, ctx, 100, 10)
	return &s1Rig{
		f: f, base: ctx,
		tc:       f.cycleStart.Add(40 * time.Minute),
		close:    f.cycleEnd.Add(time.Nanosecond),
		canceler: newPeriodWriter(f), closer: newPeriodWriter(f),
	}
}

func (r *s1Rig) at(t time.Time) context.Context { return clock.WithEffectiveNow(r.base, t) }

// runClose is the operator path: POST /v1/billing/run's engine call, unfenced
// (ADR-114 §97), synchronous, drains the tenant.
func (r *s1Rig) runClose(t *testing.T) int {
	t.Helper()
	gen, failures := r.closer.engine.RunCycleForTenant(r.at(r.close), r.f.tenantID, 50)
	if len(failures) != 0 {
		t.Fatalf("operator close: %v", failures)
	}
	return gen
}

// liveInvoices returns the tenant's non-voided invoices split by reason.
func (r *s1Rig) liveInvoices(t *testing.T) (cycle, other []domain.Invoice) {
	t.Helper()
	for _, inv := range r.f.listInvoices(t, r.base) {
		if inv.Status == domain.InvoiceVoided {
			continue
		}
		if inv.BillingReason == domain.BillingReasonSubscriptionCycle {
			cycle = append(cycle, inv)
		} else {
			other = append(other, inv)
		}
	}
	return cycle, other
}

func (r *s1Rig) sub(t *testing.T) domain.Subscription {
	t.Helper()
	sub, err := r.f.subStore.Get(r.base, r.f.tenantID, r.f.subID)
	if err != nil {
		t.Fatalf("get sub: %v", err)
	}
	return sub
}

// assertPeriod checks the sub's period start and that next_billing_at ==
// current_billing_period_end (the live-sub invariant the doctor also holds).
func (r *s1Rig) assertPeriod(t *testing.T, wantStart time.Time, wantNext *time.Time) domain.Subscription {
	t.Helper()
	sub := r.sub(t)
	if sub.CurrentBillingPeriodStart == nil || !sub.CurrentBillingPeriodStart.Equal(wantStart) {
		t.Fatalf("period start = %v, want %v", sub.CurrentBillingPeriodStart, wantStart)
	}
	if sub.NextBillingAt == nil || sub.CurrentBillingPeriodEnd == nil || !sub.NextBillingAt.Equal(*sub.CurrentBillingPeriodEnd) {
		t.Fatalf("next_billing_at %v != period end %v", sub.NextBillingAt, sub.CurrentBillingPeriodEnd)
	}
	if wantNext != nil && !sub.NextBillingAt.Equal(*wantNext) {
		t.Fatalf("next_billing_at = %v, want %v", sub.NextBillingAt, *wantNext)
	}
	return sub
}

// assertDoctorClean runs the read-side twin of the CAS: no usage instant of
// one (customer, meter, bucket) on two live invoices.
func assertUsageBilledOnce(t *testing.T, ctx context.Context) {
	t.Helper()
	res := doctor.Run(ctx, testutil.AdminPool(t), doctor.Checks)
	for _, e := range res.Errors {
		t.Errorf("doctor check failed to run: %v", e)
	}
	for _, v := range res.Violations {
		if v.Check.Name == "usage_billed_once_per_customer_meter_window" {
			t.Errorf("doctor: usage billed twice: %s %s", v.RowID, v.Detail)
		}
	}
}

// ---------------------------------------------------------------------------
// T7 — S9b: immediate cancel commits while the boundary close is in flight.
// ---------------------------------------------------------------------------

// TestImmediateCancel_vs_BoundaryClose_NoDoubleBill: the close read an active
// sub and built [P0, P1); before its tx opens an immediate cancel commits with
// canceled_at = tc < P1 (F bills [P0, tc)). The close's CAS carries `status =
// $7`: the canceled row misses it, nothing is written, the retry sees a
// canceled sub and skips. (Reachable on main only with divergent replica
// clocks — the status predicate closes it regardless.)
//
// Mutation-verify: `status = $6 OR TRUE` → the period is unchanged by the
// cancel, so the CAS passes and I1 [P0, P1) lands beside F.
func TestImmediateCancel_vs_BoundaryClose_NoDoubleBill(t *testing.T) {
	r := newS1Rig(t, "S1 cancel-vs-close")

	r.closer.subs.beforeTx = func() {
		r.closer.subs.beforeTx = nil
		ctxCancel := r.at(r.tc)
		if _, err := r.f.subStore.CancelAtomicWithBill(ctxCancel, r.f.tenantID, r.f.subID, subscription.SnapshotOf(r.sub(t)), r.tc, func(tx *sql.Tx, canceled domain.Subscription) error {
			_, _, err := r.canceler.engine.BillCancelOnTx(ctxCancel, tx, canceled)
			return err
		}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
	}
	if gen := r.runClose(t); gen != 0 {
		t.Fatalf("close generated %d on a sub canceled under it, want 0", gen)
	}

	cycle, other := r.liveInvoices(t)
	if len(other) != 1 || other[0].BillingReason != domain.BillingReasonSubscriptionCancel || len(cycle) != 0 {
		t.Fatalf("invoices: cycle=%d other=%d, want only the final-on-cancel invoice", len(cycle), len(other))
	}
	if other[0].SubtotalCents != 400 {
		t.Fatalf("final invoice = %dc, want 400", other[0].SubtotalCents)
	}
	sub := r.sub(t)
	if sub.Status != domain.SubscriptionCanceled || !sub.CurrentBillingPeriodStart.Equal(r.f.cycleStart) {
		t.Fatalf("sub = %s [%v, ...), want canceled with its original period", sub.Status, sub.CurrentBillingPeriodStart)
	}
	assertUsageBilledOnce(t, r.base)
}

// ---------------------------------------------------------------------------
// T8 — crash window: the invoice and the advance share fate.
// ---------------------------------------------------------------------------

// nextInvoiceSeq reads the tenant's test-mode invoice sequence (1 when the
// settings row does not exist yet).
func nextInvoiceSeq(t *testing.T, r *s1Rig) int {
	t.Helper()
	tx, err := r.f.db.BeginTx(r.base, postgres.TxTenant, r.f.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var seq int
	if err := tx.QueryRowContext(r.base, `SELECT COALESCE((SELECT invoice_next_seq_test FROM tenant_settings WHERE tenant_id = $1), 1)`, r.f.tenantID).Scan(&seq); err != nil {
		t.Fatalf("read invoice seq: %v", err)
	}
	return seq
}

// TestCycleClose_InvoiceAndAdvance_ShareFate: the closer's tx fails AFTER the
// period CAS, on the invoice insert. Nothing may survive: no invoice, the
// period unchanged, no invoice number consumed; the next run bills once. The
// pre-fix shape committed the invoice first and advanced in a second tx (or,
// in this direction, could advance without the invoice).
//
// Mutation-verify: run the CAS in its own tx (`e.subs.ClosePeriod` in place of
// `e.subs.ClosePeriodTx(ctx, tx, …)` inside commitPeriodClose) → the period
// advances although the invoice failed.
func TestCycleClose_InvoiceAndAdvance_ShareFate(t *testing.T) {
	r := newS1Rig(t, "S1 close share-fate")
	seqBefore := nextInvoiceSeq(t, r)

	r.closer.invs.createTxErr = errors.New("injected: invoice insert failed inside the closer tx")
	gen, failures := r.closer.engine.RunCycleForTenant(r.at(r.close), r.f.tenantID, 50)
	if gen != 0 || len(failures) != 1 || !strings.Contains(failures[0].Err.Error(), "injected") {
		t.Fatalf("failed close reported gen=%d failures=%v, want 0 and the injected error", gen, failures)
	}
	if cycle, other := r.liveInvoices(t); len(cycle)+len(other) != 0 {
		t.Fatalf("an invoice survived the rolled-back close: cycle=%d other=%d", len(cycle), len(other))
	}
	r.assertPeriod(t, r.f.cycleStart, &r.f.cycleEnd) // [P0, P1): the CAS rolled back with the insert
	if got := nextInvoiceSeq(t, r); got != seqBefore {
		t.Fatalf("invoice sequence moved %d → %d on a rolled-back close (a number was burned)", seqBefore, got)
	}

	// The failed close was saved as a billing failure (ADR-119), so a run at
	// the same instant skips the sub; the retry comes once the first rung of
	// the ladder (15 minutes) has passed.
	r.closer.invs.createTxErr = nil
	if gen := r.runClose(t); gen != 0 {
		t.Fatalf("a run inside the wait generated %d, want 0", gen)
	}
	gen, failures = r.closer.engine.RunCycleForTenant(r.at(r.close.Add(15*time.Minute)), r.f.tenantID, 50)
	if gen != 1 || len(failures) != 0 {
		t.Fatalf("retry after the wait: generated %d failures %v, want 1 and none", gen, failures)
	}
	cycle, _ := r.liveInvoices(t)
	if len(cycle) != 1 || cycle[0].SubtotalCents != 1000 {
		t.Fatalf("retry: cycle invoices = %d (subtotal %d), want one full invoice", len(cycle), cycle[0].SubtotalCents)
	}
	r.assertPeriod(t, r.f.cycleEnd, nil)
	assertUsageBilledOnce(t, r.base)
}
