package billing_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/billing"
	"github.com/gethardcount/hardcount/internal/doctor"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/tax"
	"github.com/gethardcount/hardcount/internal/testutil"
	"github.com/gethardcount/hardcount/internal/usage"
)

// ADR-115 collision tests: the threshold fire and the cycle close (and the
// cancel) are period writers that used to have disjoint
// idempotency seams and no shared row lock. Every schedule below is driven
// deterministically through the concurrent-resolver hooks on the
// failableSubAdapter (playbook test 3) — the competing writer commits between
// the engine's read and its write — except the barrier test, which races for
// real. Time is bound per writer with clock.WithEffectiveNow on the ctx (the
// engine's Real clock and every store's clock.Now read it): the fire runs
// at t1 inside the period, the operator close at P1+1ns.
//
// Fixture geometry (newThresholdFixture): period [P0, P1) = [now-72h, +30d),
// 1c/call, no base fee, 100 usage events at P0+i minutes (i < 100) × qty 10
// = 1000c. t1 = P0+30min splits them: 300c before the fire, 700c after.

// periodWriter is one engine over the fixture's stores with its own
// fault/hook adapters, so the fire and the close (or a cancel) can carry
// independent hooks.
type periodWriter struct {
	engine *billing.Engine
	subs   *failableSubAdapter
	invs   *failableInvoiceAdapter
}

func newPeriodWriter(f *thresholdFixture) *periodWriter {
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
	f      *thresholdFixture
	base   context.Context // livemode-bound, 120 s timeout
	t1     time.Time       // the fire's instant: P0+30min (300c of usage before it)
	tc     time.Time       // a mid-period cancel instant: P0+40min (400c before it)
	close  time.Time       // the operator close's instant: P1+1ns
	fire   *periodWriter
	closer *periodWriter
}

func newS1Rig(t *testing.T, name string, amountGTE int64) *s1Rig {
	t.Helper()
	f := newThresholdFixture(t, name)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 120*time.Second)
	t.Cleanup(cancel)
	f.ingestUsage(t, ctx, 100, 10)
	if _, err := f.subSvc.SetBillingThresholds(ctx, f.tenantID, f.subID, subscription.BillingThresholdsInput{
		AmountGTE: amountGTE,
	}); err != nil {
		t.Fatalf("set threshold: %v", err)
	}
	return &s1Rig{
		f: f, base: ctx,
		t1:    f.cycleStart.Add(30 * time.Minute),
		tc:    f.cycleStart.Add(40 * time.Minute),
		close: f.cycleEnd.Add(time.Nanosecond),
		fire:  newPeriodWriter(f), closer: newPeriodWriter(f),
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

func (r *s1Rig) runFire(t *testing.T) int {
	t.Helper()
	fired, errs := r.fire.engine.ScanThresholds(r.at(r.t1), 50)
	if len(errs) != 0 {
		t.Fatalf("threshold scan: %v", errs)
	}
	return fired
}

// liveInvoices returns the tenant's non-voided invoices split by reason.
func (r *s1Rig) liveInvoices(t *testing.T) (cycle, threshold, other []domain.Invoice) {
	t.Helper()
	for _, inv := range r.f.listInvoices(t, r.base) {
		if inv.Status == domain.InvoiceVoided {
			continue
		}
		switch inv.BillingReason {
		case domain.BillingReasonSubscriptionCycle:
			cycle = append(cycle, inv)
		case domain.BillingReasonThreshold:
			threshold = append(threshold, inv)
		default:
			other = append(other, inv)
		}
	}
	return cycle, threshold, other
}

// usageLines returns an invoice's usage lines.
func (r *s1Rig) usageLines(t *testing.T, invID string) []domain.InvoiceLineItem {
	t.Helper()
	lines, err := r.f.invStore.ListLineItems(r.base, r.f.tenantID, invID)
	if err != nil {
		t.Fatalf("list lines %s: %v", invID, err)
	}
	var out []domain.InvoiceLineItem
	for _, li := range lines {
		if li.LineType == domain.LineTypeUsage {
			out = append(out, li)
		}
	}
	return out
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
// T2b — barrier form: both writers finish pre-tx work, then race for real.
// ---------------------------------------------------------------------------

// TestCloseVsThresholdFire_BothOrders_BillsUsageOnce races the fire and the
// operator close from a rendezvous inside both WithTenantTx wrappers, 20
// iterations on fresh fixtures, with a per-iteration bias so BOTH lock orders
// are observed. Close first: the fire's verify-only CAS loses and the close's
// one invoice bills all 1000c. Fire first: the fire bills [P0, t1) (300c),
// the close's CAS passes (the period did not move), its in-tx watermark
// re-read sees the fire, and its retry bills [t1, P1) (700c). Either way no
// usage instant is billed twice and the period ends at [P1, P2).
//
// Mutation-verify: WHERE id-only CAS → in the close-first order the fire
// lands after the close and bills [P0, t1) again (doctor overlap).
func TestCloseVsThresholdFire_BothOrders_BillsUsageOnce(t *testing.T) {
	const iterations = 20
	var fireWon, closeWon int
	for i := range iterations {
		r := newS1Rig(t, fmt.Sprintf("S1 barrier %d", i), 200)

		var arrive sync.WaitGroup
		arrive.Add(2)
		// Once per writer: when the fire wins, the close's re-plan opens a
		// second transaction, which must not rendezvous again.
		rendezvous := func(delay bool) func() {
			var once sync.Once
			return func() {
				once.Do(func() {
					arrive.Done()
					arrive.Wait() // both writers are past their reads, tax and line build
					if delay {
						time.Sleep(3 * time.Millisecond) // bias the lock order this iteration
					}
				})
			}
		}
		r.fire.subs.beforeTx = rendezvous(i%2 == 0)
		r.closer.subs.beforeTx = rendezvous(i%2 == 1)

		var fired, closeGen int
		var wg sync.WaitGroup
		wg.Go(func() { fired = r.runFire(t) })
		wg.Go(func() { closeGen = r.runClose(t) })
		wg.Wait()

		cycle, threshold, other := r.liveInvoices(t)
		total := len(cycle) + len(threshold) + len(other)
		switch {
		case fired == 1 && closeGen == 1 && len(threshold) == 1 && len(cycle) == 1 && total == 2:
			fireWon++
		case fired == 0 && closeGen == 1 && len(cycle) == 1 && total == 1:
			closeWon++
		default:
			t.Fatalf("iteration %d: fired=%d closeGen=%d cycle=%d threshold=%d other=%d — want the close's invoice, plus the fire's when the fire took the lock first", i, fired, closeGen, len(cycle), len(threshold), len(other))
		}
		r.assertPeriod(t, r.f.cycleEnd, nil)
		var usageCents int64
		for _, inv := range append(cycle, threshold...) {
			for _, li := range r.usageLines(t, inv.ID) {
				usageCents += li.AmountCents
			}
		}
		if usageCents != 1000 {
			t.Fatalf("iteration %d: usage billed = %dc, want 1000 (every usage instant once)", i, usageCents)
		}
		assertUsageBilledOnce(t, r.base)
	}
	t.Logf("lock orders observed: fire-first=%d close-first=%d", fireWon, closeWon)
	if fireWon == 0 || closeWon == 0 {
		t.Fatalf("both lock orders must be observed: fire-first=%d close-first=%d", fireWon, closeWon)
	}
}

// ---------------------------------------------------------------------------
// T4a — S1-C: the fire commits while the close is in flight.
// ---------------------------------------------------------------------------

// TestThresholdFire_vs_Close_ResetFalse_FireFirst: the fire does NOT move
// the period, so the close's CAS passes — the in-tx watermark
// re-read is what catches it: the close built its lines against "no fire",
// the tx now sees T through t1, so it rolls back; the retry rebuilds with the
// watermark and bills only the residual [t1, P1).
//
// Mutation-verify: `sameInstant(current, builtAgainst) || true` in
// commitPeriodClose → the close commits its full-period lines: the usage
// line starts at P0 and 1300c is billed for 1000c of usage.
func TestThresholdFire_vs_Close_ResetFalse_FireFirst(t *testing.T) {
	r := newS1Rig(t, "S1 fire-first keep-anchor", 200)

	r.closer.subs.beforeTx = func() {
		r.closer.subs.beforeTx = nil
		if fired := r.runFire(t); fired != 1 {
			t.Fatalf("fire reported %d, want 1", fired)
		}
	}
	if gen := r.runClose(t); gen != 1 {
		t.Fatalf("close generated %d, want 1 (the residual)", gen)
	}

	cycle, threshold, other := r.liveInvoices(t)
	if len(cycle) != 1 || len(threshold) != 1 || len(other) != 0 {
		t.Fatalf("invoices: cycle=%d threshold=%d other=%d, want one of each", len(cycle), len(threshold), len(other))
	}
	if !cycle[0].BillingPeriodStart.Equal(r.f.cycleStart) || !cycle[0].BillingPeriodEnd.Equal(r.f.cycleEnd) {
		t.Fatalf("cycle invoice header [%v, %v), want [P0, P1)", cycle[0].BillingPeriodStart, cycle[0].BillingPeriodEnd)
	}
	lines := r.usageLines(t, cycle[0].ID)
	if len(lines) != 1 || lines[0].BillingPeriodStart == nil || !lines[0].BillingPeriodStart.Equal(r.t1) || lines[0].AmountCents != 700 {
		t.Fatalf("cycle usage lines = %+v, want one residual line [t1, P1) = 700c", lines)
	}
	if threshold[0].SubtotalCents != 300 {
		t.Fatalf("threshold invoice = %dc, want 300", threshold[0].SubtotalCents)
	}
	r.assertPeriod(t, r.f.cycleEnd, nil)
	assertUsageBilledOnce(t, r.base)
}

// ---------------------------------------------------------------------------
// T4b — S1-C, close first: the verify-only CAS of the fire.
// ---------------------------------------------------------------------------

// TestThresholdFire_vs_Close_ResetFalse_CloseFirst: the fire writes the row
// verify-only (same values) — that UPDATE is what takes the lock and proves
// the snapshot. The operator close commits first; the fire's verify-only CAS
// finds next = P2 → nothing written. Pre-fix the fire never touched the row
// and T [P0, t1) landed after I1 [P0, P1).
//
// Mutation-verify: ignore the verify-only CAS result in fireThreshold
// (`err != nil && false`) → T lands after I1.
func TestThresholdFire_vs_Close_ResetFalse_CloseFirst(t *testing.T) {
	r := newS1Rig(t, "S1 close-first keep-anchor", 200)

	r.fire.subs.beforeTx = func() {
		r.fire.subs.beforeTx = nil
		if gen := r.runClose(t); gen != 1 {
			t.Fatalf("operator close generated %d, want 1", gen)
		}
	}
	if fired := r.runFire(t); fired != 0 {
		t.Fatalf("fire reported %d after the close, want 0", fired)
	}

	cycle, threshold, other := r.liveInvoices(t)
	if len(cycle) != 1 || len(threshold) != 0 || len(other) != 0 {
		t.Fatalf("invoices: cycle=%d threshold=%d other=%d, want only the full cycle invoice", len(cycle), len(threshold), len(other))
	}
	if cycle[0].SubtotalCents != 1000 {
		t.Fatalf("cycle invoice = %dc, want 1000", cycle[0].SubtotalCents)
	}
	r.assertPeriod(t, r.f.cycleEnd, nil)
	assertUsageBilledOnce(t, r.base)
}

// ---------------------------------------------------------------------------
// T5 — S3: immediate cancel holds the row while the fire arrives.
// ---------------------------------------------------------------------------

// TestImmediateCancel_vs_ThresholdFire_Concurrent: the cancel's compare-and-set
// X-locks the row from its first statement; the fire's CAS blocks behind it,
// then re-evaluates against the committed row (status=canceled) → 0 rows. The
// final-on-cancel invoice F bills [P0, tc); no T; the canceled sub keeps its
// ORIGINAL period (the fire used to land T beside F).
//
// Mutation-verify: `status = $6 OR TRUE` → T lands on F.
func TestImmediateCancel_vs_ThresholdFire_Concurrent(t *testing.T) {
	r := newS1Rig(t, "S1 cancel-vs-fire", 200)
	admin := testutil.AdminPool(t)

	type fireOut struct {
		fired int
		errs  []error
	}
	done := make(chan fireOut, 1)
	ctxCancel := r.at(r.tc)
	if _, err := r.f.subStore.CancelAtomicWithBill(ctxCancel, r.f.tenantID, r.f.subID, subscription.SnapshotOf(r.sub(t)), r.tc, func(tx *sql.Tx, canceled domain.Subscription) error {
		go func() {
			fired, errs := r.fire.engine.ScanThresholds(r.at(r.t1), 50)
			done <- fireOut{fired, errs}
		}()
		// The fire's CAS blocked behind the cancel's row lock.
		testutil.WaitForLockWaiter(t, r.base, admin, "UPDATE subscriptions")
		_, _, _, err := r.closer.engine.BillCancelOnTx(ctxCancel, tx, canceled)
		return err
	}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	out := <-done
	if out.fired != 0 || len(out.errs) != 0 {
		t.Fatalf("fire after the cancel committed: fired=%d errs=%v, want 0 and no error", out.fired, out.errs)
	}

	cycle, threshold, other := r.liveInvoices(t)
	if len(other) != 1 || other[0].BillingReason != domain.BillingReasonSubscriptionCancel || len(threshold) != 0 || len(cycle) != 0 {
		t.Fatalf("invoices: cycle=%d threshold=%d other=%d (%v), want only the final-on-cancel invoice", len(cycle), len(threshold), len(other), other)
	}
	if other[0].SubtotalCents != 400 {
		t.Fatalf("final invoice = %dc, want 400 (usage before the cancel instant)", other[0].SubtotalCents)
	}
	sub := r.sub(t)
	if sub.Status != domain.SubscriptionCanceled || !sub.CurrentBillingPeriodStart.Equal(r.f.cycleStart) || sub.NextBillingAt == nil || !sub.NextBillingAt.Equal(r.f.cycleEnd) {
		t.Fatalf("canceled sub period must be untouched: status=%s [%v, next %v)", sub.Status, sub.CurrentBillingPeriodStart, sub.NextBillingAt)
	}
	assertUsageBilledOnce(t, r.base)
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
	r := newS1Rig(t, "S1 cancel-vs-close", 200)

	r.closer.subs.beforeTx = func() {
		r.closer.subs.beforeTx = nil
		ctxCancel := r.at(r.tc)
		if _, err := r.f.subStore.CancelAtomicWithBill(ctxCancel, r.f.tenantID, r.f.subID, subscription.SnapshotOf(r.sub(t)), r.tc, func(tx *sql.Tx, canceled domain.Subscription) error {
			_, _, _, err := r.fire.engine.BillCancelOnTx(ctxCancel, tx, canceled)
			return err
		}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
	}
	if gen := r.runClose(t); gen != 0 {
		t.Fatalf("close generated %d on a sub canceled under it, want 0", gen)
	}

	cycle, threshold, other := r.liveInvoices(t)
	if len(other) != 1 || other[0].BillingReason != domain.BillingReasonSubscriptionCancel || len(cycle) != 0 || len(threshold) != 0 {
		t.Fatalf("invoices: cycle=%d threshold=%d other=%d, want only the final-on-cancel invoice", len(cycle), len(threshold), len(other))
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
	r := newS1Rig(t, "S1 close share-fate", 200)
	seqBefore := nextInvoiceSeq(t, r)

	r.closer.invs.createTxErr = errors.New("injected: invoice insert failed inside the closer tx")
	gen, failures := r.closer.engine.RunCycleForTenant(r.at(r.close), r.f.tenantID, 50)
	if gen != 0 || len(failures) != 1 || !strings.Contains(failures[0].Err.Error(), "injected") {
		t.Fatalf("failed close reported gen=%d failures=%v, want 0 and the injected error", gen, failures)
	}
	if cycle, threshold, other := r.liveInvoices(t); len(cycle)+len(threshold)+len(other) != 0 {
		t.Fatalf("an invoice survived the rolled-back close: cycle=%d threshold=%d other=%d", len(cycle), len(threshold), len(other))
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
	cycle, _, _ := r.liveInvoices(t)
	if len(cycle) != 1 || cycle[0].SubtotalCents != 1000 {
		t.Fatalf("retry: cycle invoices = %d (subtotal %d), want one full invoice", len(cycle), cycle[0].SubtotalCents)
	}
	r.assertPeriod(t, r.f.cycleEnd, nil)
	assertUsageBilledOnce(t, r.base)
}

// TestThresholdFire_InvoiceNumberCollision_ReportsError: a fire whose invoice
// number is taken (the counter set back out of band) is an error, reported by
// the scan, with no invoice. Before, it was read as "a sibling fire already
// wrote this cycle's threshold invoice" and logged at INFO. Once the counter is
// repaired the next scan fires once.
//
// Mutation: thresholdSlotTaken back to the bare kind, and the scan reports
// nothing.
func TestThresholdFire_InvoiceNumberCollision_ReportsError(t *testing.T) {
	r := newS1Rig(t, "S1 fire number collision", 200)
	repair := takeNextInvoiceNumber(t, r.base, r.f.db, r.f.invStore, r.f.tenantID, r.f.customerID)

	fired, scanErrs := r.fire.engine.ScanThresholds(r.at(r.t1), 50)
	if fired != 0 || len(scanErrs) != 1 || errs.Code(scanErrs[0]) != "invoice_number_taken" {
		t.Fatalf("scan = %d fired, errors %v; want 0 and one with code invoice_number_taken", fired, scanErrs)
	}
	if _, threshold, _ := r.liveInvoices(t); len(threshold) != 0 {
		t.Fatalf("threshold invoices = %d, want 0", len(threshold))
	}

	repair()
	if fired := r.runFire(t); fired != 1 {
		t.Fatalf("scan after the repair fired %d, want 1", fired)
	}
}

// TestThresholdFire_SiblingFireAtTheInsert_Skips: two fires of one cycle both
// pass the probe, and the second lands on a slot index at its insert. That is
// the one unique violation a fire reads as "already done": it returns no
// error and fires nothing, and the cycle keeps one threshold invoice.
//
// Mutation: thresholdSlotTaken drops the code Postgres names here, and the
// outer fire reports an error.
func TestThresholdFire_SiblingFireAtTheInsert_Skips(t *testing.T) {
	r := newS1Rig(t, "S1 sibling fire at the insert", 200)
	r.fire.subs.beforeTx = func() {
		r.fire.subs.beforeTx = nil
		if fired, scanErrs := r.closer.engine.ScanThresholds(r.at(r.t1), 50); fired != 1 || len(scanErrs) != 0 {
			t.Errorf("sibling fire = %d, errors %v; want 1, none", fired, scanErrs)
		}
	}

	fired, scanErrs := r.fire.engine.ScanThresholds(r.at(r.t1), 50)
	if fired != 0 || len(scanErrs) != 0 {
		t.Fatalf("outer fire = %d, errors %v; want 0 and none (a sibling wrote the slot)", fired, scanErrs)
	}
	if _, threshold, _ := r.liveInvoices(t); len(threshold) != 1 {
		t.Fatalf("threshold invoices = %d, want 1", len(threshold))
	}
	if n := r.fire.invs.alreadyExists.Load(); n != 1 {
		t.Errorf("outer fire's slot collisions = %d, want 1: it must reach the insert", n)
	}
}
