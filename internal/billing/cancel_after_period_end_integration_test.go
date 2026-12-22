package billing_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/shopspring/decimal"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/pricing"
	"github.com/gethardcount/hardcount/internal/subscription"
	"github.com/gethardcount/hardcount/internal/usage"
)

// Issue #991: an immediate cancel whose canceled_at was at or after
// current_billing_period_end wrote no final invoice, and the cycle close then
// skipped the subscription because it was not active. The ended period was
// never invoiced.
//
// The fix has two parts, and the tests below name which one they pin:
//   - the pre-step: Service.EndPlan closes every ended period through the
//     billing run's own attempt (BillDueNow) before it cancels;
//   - the refusal: the cancel's final-invoice step answers unbilled_period
//     and rolls the cancel back when a period is still ended and unbilled.
//
// Fixture (newMeteredFixture + a true one-month period): monthly plan,
// 1c/call usage; period [P0, P0+1 month);
// 100 usage events at P0+i minutes × qty 10 = 1000c. Time is bound per call with clock.WithEffectiveNow, as in
// period_closer_integration_test.go. The cancel goes through the real
// subscription.Service.EndPlan with the real engine wired as its biller and
// its due biller, as internal/api/router.go wires them.

type cancelRig struct {
	f      *meteredFixture
	base   context.Context
	credit *credit.Service
}

func newCancelRig(t *testing.T, name string) *cancelRig {
	t.Helper()
	f := newMeteredFixture(t, name)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 120*time.Second)
	t.Cleanup(cancel)
	r := &cancelRig{f: f, base: ctx, credit: credit.NewService(credit.NewPostgresStore(f.db))}

	// The shared fixture's period is 30 days; make it exactly one month, as
	// a monthly plan's period is.
	f.cycleEnd = f.cycleStart.AddDate(0, 1, 0)
	r.exec(t, `UPDATE subscriptions SET current_billing_period_end = $1 WHERE id = $2`, f.cycleEnd, f.subID)

	f.ingestUsage(t, ctx, 100, 10)

	// The cancel's collaborators, as internal/api/router.go wires them.
	f.subSvc.SetBiller(f.engine)
	f.subSvc.SetDueBiller(f.engine)
	f.subSvc.SetPlanReader(pricing.NewPostgresStore(f.db))
	f.subSvc.SetCustomerReader(customer.NewPostgresStore(f.db))
	return r
}

// endPlan ends the fixture customer's plan on ctx's instant and answers the
// record as it is after.
func (r *cancelRig) endPlan(t *testing.T, ctx context.Context) (domain.Subscription, error) {
	t.Helper()
	if _, err := r.f.subSvc.EndPlan(ctx, r.f.tenantID, r.f.customerID); err != nil {
		return domain.Subscription{}, err
	}
	return r.sub(t), nil
}

// exec runs one statement that must touch exactly one row.
func (r *cancelRig) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	tx, err := r.f.db.BeginTx(r.base, postgres.TxTenant, r.f.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	res, err := tx.ExecContext(r.base, query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("%s touched %d rows, want 1", query, n)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func (r *cancelRig) sub(t *testing.T) domain.Subscription {
	t.Helper()
	sub, err := r.f.subStore.Get(r.base, r.f.tenantID, r.f.subID)
	if err != nil {
		t.Fatalf("get subscription: %v", err)
	}
	return sub
}

// ingestAt adds count events of qty each, one a minute from start.
func (r *cancelRig) ingestAt(t *testing.T, start time.Time, count int, qty int64) {
	t.Helper()
	ctx := r.at(start.Add(time.Duration(count+1) * time.Minute))
	for i := 0; i < count; i++ {
		ts := start.Add(time.Duration(i) * time.Minute)
		if _, err := r.f.usageSvc.Ingest(ctx, r.f.tenantID, usage.IngestInput{
			CustomerID: r.f.customerID, MeterID: r.f.meterID, Quantity: decimal.NewFromInt(qty), Timestamp: &ts,
		}); err != nil {
			t.Fatalf("ingest %d: %v", i, err)
		}
	}
}

// runWritesNothing is the billing run after a cancel: it must bill nothing.
func (r *cancelRig) runWritesNothing(t *testing.T, at time.Time) {
	t.Helper()
	before := len(r.f.listInvoices(t, r.base))
	if gen, failures := r.f.engine.RunCycleForTenant(r.at(at), r.f.tenantID, 50); gen != 0 || len(failures) != 0 {
		t.Errorf("billing run after the cancel: generated=%d failures=%v, want 0 and none", gen, failures)
	}
	if after := len(r.f.listInvoices(t, r.base)); after != before {
		t.Errorf("billing run after the cancel wrote %d invoice(s), want 0", after-before)
	}
}

// invoiceFor returns the one live invoice headed [start, end).
func invoiceFor(t *testing.T, invs []domain.Invoice, start, end time.Time) domain.Invoice {
	t.Helper()
	var found []domain.Invoice
	for _, inv := range invs {
		if inv.BillingPeriodStart.Equal(start) && inv.BillingPeriodEnd.Equal(end) {
			found = append(found, inv)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d live invoices headed [%v, %v), want exactly 1 (of %d live)", len(found), start, end, len(invs))
	}
	return found[0]
}

func wantUnbilledPeriod(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("cancel succeeded with an ended period still unbilled; want it refused with unbilled_period")
	}
	if !errors.Is(err, errs.ErrInvalidState) || errs.Code(err) != "unbilled_period" {
		t.Fatalf("cancel error = %v (code %q), want an invalid-state error with code unbilled_period", err, errs.Code(err))
	}
}

func (r *cancelRig) at(t time.Time) context.Context { return clock.WithEffectiveNow(r.base, t) }

// liveInvoices returns the tenant's non-voided invoices with their lines.
func (r *cancelRig) liveInvoices(t *testing.T) ([]domain.Invoice, map[string][]domain.InvoiceLineItem) {
	t.Helper()
	var out []domain.Invoice
	lines := map[string][]domain.InvoiceLineItem{}
	for _, inv := range r.f.listInvoices(t, r.base) {
		if inv.Status == domain.InvoiceVoided {
			continue
		}
		li, err := r.f.invStore.ListLineItems(r.base, r.f.tenantID, inv.ID)
		if err != nil {
			t.Fatalf("list lines %s: %v", inv.ID, err)
		}
		out = append(out, inv)
		lines[inv.ID] = li
	}
	return out, lines
}

// requireUsageOnly fails unless inv bills usage cents of usage and nothing
// else.
func requireUsageOnly(t *testing.T, name string, inv domain.Invoice, lines []domain.InvoiceLineItem, usage int64) {
	t.Helper()
	var got, other int64
	for _, li := range lines {
		if li.LineType == domain.LineTypeUsage {
			got += li.AmountCents
		} else {
			other += li.AmountCents
		}
	}
	if got != usage || other != 0 || inv.SubtotalCents != usage {
		t.Errorf("%s: usage=%dc other=%dc subtotal=%dc, want %dc of usage and nothing else", name, got, other, inv.SubtotalCents, usage)
	}
}

// TestImmediateCancel_AfterPeriodEnd_EndedPeriodIsInvoiced: the period ended
// an hour ago and the billing run has not invoiced it yet. The operator
// cancels immediately; then the billing run goes. The ended period [P0, P1)
// must be invoiced exactly once, with its 1000c of usage. The hour past the
// boundary has no usage, so the cancel itself writes no second invoice.
//
// Mutation seam: remove the BillDueNow pre-step from Service.EndPlan → the
// cancel answers unbilled_period. Also turn the refusal back into a silent
// return → the cancel succeeds and no invoice exists.
func TestImmediateCancel_AfterPeriodEnd_EndedPeriodIsInvoiced(t *testing.T) {
	r := newCancelRig(t, "991 cancel after period end")
	cancelAt := r.f.cycleEnd.Add(time.Hour)

	canceled, err := r.endPlan(t, r.at(cancelAt))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if canceled.Status != domain.SubscriptionCanceled || canceled.CanceledAt == nil || !canceled.CanceledAt.Equal(cancelAt) {
		t.Fatalf("cancel: status=%s canceled_at=%v, want canceled at %v", canceled.Status, canceled.CanceledAt, cancelAt)
	}
	// The cancel closed [P0, P1) first, so it landed inside the next period.
	if canceled.CurrentBillingPeriodStart == nil || !canceled.CurrentBillingPeriodStart.Equal(r.f.cycleEnd) ||
		canceled.CurrentBillingPeriodEnd == nil || !canceled.CanceledAt.Before(*canceled.CurrentBillingPeriodEnd) {
		t.Errorf("canceled row's period = [%v, %v), want it to start at %v and end after canceled_at %v",
			canceled.CurrentBillingPeriodStart, canceled.CurrentBillingPeriodEnd, r.f.cycleEnd, cancelAt)
	}

	gen, failures := r.f.engine.RunCycleForTenant(r.at(cancelAt.Add(time.Hour)), r.f.tenantID, 50)
	if len(failures) != 0 {
		t.Fatalf("billing run: %v", failures)
	}
	t.Logf("billing run after the cancel generated %d invoice(s)", gen)

	invs, lines := r.liveInvoices(t)
	if len(invs) != 1 {
		t.Fatalf("live invoices = %d, want exactly 1 for the ended period [%v, %v) — its 1000c of usage was never invoiced",
			len(invs), r.f.cycleStart, r.f.cycleEnd)
	}
	inv := invs[0]
	if !inv.BillingPeriodStart.Equal(r.f.cycleStart) || !inv.BillingPeriodEnd.Equal(r.f.cycleEnd) {
		t.Errorf("invoice period [%v, %v), want the whole ended period [%v, %v)", inv.BillingPeriodStart, inv.BillingPeriodEnd, r.f.cycleStart, r.f.cycleEnd)
	}
	requireUsageOnly(t, "ended period", inv, lines[inv.ID], 1000)
	assertUsageBilledOnce(t, r.base)

	// A second run must not bill it again.
	if gen, failures := r.f.engine.RunCycleForTenant(r.at(cancelAt.Add(2*time.Hour)), r.f.tenantID, 50); gen != 0 || len(failures) != 0 {
		t.Errorf("second billing run: generated=%d failures=%v, want 0 and none", gen, failures)
	}
	if again, _ := r.liveInvoices(t); len(again) != 1 {
		t.Errorf("live invoices after a second run = %d, want 1", len(again))
	}
}

// TestImmediateCancel_MidPeriod_FinalInvoice_Control: the same setup cancelled
// 15 days into the one-month period. The cancel writes the final invoice for
// [P0, tc), with its 1000c of usage. Nothing is due, so the pre-step does not
// run and nothing changes.
func TestImmediateCancel_MidPeriod_FinalInvoice_Control(t *testing.T) {
	r := newCancelRig(t, "991 cancel mid period control")
	cancelAt := r.f.cycleStart.Add(15 * 24 * time.Hour)

	if _, err := r.endPlan(t, r.at(cancelAt)); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if gen, failures := r.f.engine.RunCycleForTenant(r.at(r.f.cycleEnd.Add(time.Hour)), r.f.tenantID, 50); gen != 0 || len(failures) != 0 {
		t.Fatalf("billing run after a mid-period cancel: generated=%d failures=%v, want 0 and none", gen, failures)
	}

	invs, lines := r.liveInvoices(t)
	if len(invs) != 1 {
		t.Fatalf("live invoices = %d, want exactly the final-on-cancel invoice", len(invs))
	}
	inv := invs[0]
	if inv.BillingReason != domain.BillingReasonSubscriptionCancel {
		t.Errorf("billing reason = %s, want %s", inv.BillingReason, domain.BillingReasonSubscriptionCancel)
	}
	if !inv.BillingPeriodStart.Equal(r.f.cycleStart) || !inv.BillingPeriodEnd.Equal(cancelAt) {
		t.Errorf("invoice period [%v, %v), want [%v, %v)", inv.BillingPeriodStart, inv.BillingPeriodEnd, r.f.cycleStart, cancelAt)
	}
	requireUsageOnly(t, "final invoice", inv, lines[inv.ID], 1000)
	assertUsageBilledOnce(t, r.base)
}

// TestImmediateCancel_TwoPeriodsBehind_EachPeriodInvoicedOnce: the billing run
// is two periods behind when the operator cancels, ten days into the third.
// The pre-step closes [P0, P1) and [P1, P2) as two cycle invoices, each with
// its own usage; the cancel then bills [P2, tc) itself.
func TestImmediateCancel_TwoPeriodsBehind_EachPeriodInvoicedOnce(t *testing.T) {
	r := newCancelRig(t, "991 cancel two periods behind")
	p0, p1 := r.f.cycleStart, r.f.cycleEnd
	// P2 is the first of the month after P1, so ten days past it is inside
	// the third period whatever day the test runs on.
	cancelAt := domain.NextBillingPeriodEnd(p1, time.UTC).AddDate(0, 0, 10)
	r.ingestAt(t, p1.Add(time.Hour), 50, 4)           // 200c in [P1, P2)
	r.ingestAt(t, cancelAt.Add(-48*time.Hour), 30, 1) // 30c in [P2, tc)
	canceled, err := r.endPlan(t, r.at(cancelAt))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if canceled.Status != domain.SubscriptionCanceled || canceled.CanceledAt == nil || !canceled.CanceledAt.Equal(cancelAt) {
		t.Fatalf("cancel: status=%s canceled_at=%v, want canceled at %v", canceled.Status, canceled.CanceledAt, cancelAt)
	}
	p2, p3 := *canceled.CurrentBillingPeriodStart, *canceled.CurrentBillingPeriodEnd
	if !p2.After(p1) || !p2.Before(cancelAt) || !p3.After(cancelAt) {
		t.Fatalf("canceled row's period = [%v, %v), want the third period around %v", p2, p3, cancelAt)
	}
	r.runWritesNothing(t, cancelAt.Add(time.Hour))

	invs, lines := r.liveInvoices(t)
	if len(invs) != 3 {
		t.Fatalf("live invoices = %d, want 3: two ended periods and the final partial one", len(invs))
	}
	for _, c := range []struct {
		name       string
		start, end time.Time
		usage      int64
	}{{"[P0, P1)", p0, p1, 1000}, {"[P1, P2)", p1, p2, 200}} {
		inv := invoiceFor(t, invs, c.start, c.end)
		if inv.BillingReason != domain.BillingReasonSubscriptionCycle {
			t.Errorf("%s: reason=%s, want a cycle invoice", c.name, inv.BillingReason)
		}
		requireUsageOnly(t, c.name, inv, lines[inv.ID], c.usage)
		// Each close is stamped at its own boundary, not at the cancel.
		if inv.IssuedAt == nil || !inv.IssuedAt.Equal(c.end) {
			t.Errorf("%s: issued at %v, want its boundary %v", c.name, inv.IssuedAt, c.end)
		}
	}
	final := invoiceFor(t, invs, p2, cancelAt)
	if final.BillingReason != domain.BillingReasonSubscriptionCancel {
		t.Errorf("final invoice: reason=%s, want a cancel invoice", final.BillingReason)
	}
	requireUsageOnly(t, "final invoice", final, lines[final.ID], 30)
	assertUsageBilledOnce(t, r.base)
}

// endPlanHTTP calls DELETE /customers/{id}/plan on the real handler at the
// given instant.
func (r *cancelRig) endPlanHTTP(t *testing.T, at time.Time) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "/customers/"+r.f.customerID+"/plan", nil)
	req = req.WithContext(auth.WithCaller(r.at(at), auth.Caller{TenantID: r.f.tenantID, KeyID: "hc_key_cancel_991"}))
	rec := httptest.NewRecorder()
	routes := chi.NewRouter()
	routes.Mount("/customers/{id}/plan", subscription.NewHandler(r.f.subSvc).CustomerPlanRoutes())
	routes.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// TestImmediateCancel_BillingWaitingOrParked_Refused: the ended period could
// not be billed and the subscription carries a billing-failure record
// (ADR-119), waiting for its next attempt or parked. The pre-step attempts
// nothing for it, so the refusal is all that stands between the cancel and a
// lost period: 409 unbilled_period, the subscription stays active, the record
// stays. Once billing is fixed, retry-billing then cancel loses nothing.
//
// Mutation seam: turn the refusal in priceFinalOnCancel back into
// a silent return → the cancel succeeds with no invoice.
func TestImmediateCancel_BillingWaitingOrParked_Refused(t *testing.T) {
	for _, parked := range []bool{false, true} {
		name := "waiting"
		if parked {
			name = "parked"
		}
		t.Run(name, func(t *testing.T) {
			r := newCancelRig(t, "991 cancel while billing "+name)
			p0, p1 := r.f.cycleStart, r.f.cycleEnd
			r.f.invAdapter.createTxErr = errors.New("invoice insert refused (test)")
			now := p1.Add(time.Minute)
			attempts := 1
			if parked {
				attempts = domain.MaxBillingAttempts
			}
			for n := 1; n <= attempts; n++ {
				if gen, failures := r.f.engine.RunCycleForTenant(r.at(now), r.f.tenantID, 50); gen != 0 || len(failures) != 1 {
					t.Fatalf("setup: failing run %d: generated=%d failures=%v, want 0 and 1", n, gen, failures)
				}
				if n < attempts {
					now = now.Add(billLadder[n-1])
				}
			}
			bf := r.sub(t).BillingFailure
			if bf == nil || bf.Attempts != attempts || bf.Parked != parked {
				t.Fatalf("setup: billing failure = %+v, want attempts %d parked %v", bf, attempts, parked)
			}

			// Inside the wait (or parked): refused, over HTTP and from the service.
			now = now.Add(time.Minute)
			code, body := r.endPlanHTTP(t, now)
			if code != http.StatusConflict || !strings.Contains(body, `"unbilled_period"`) ||
				!strings.Contains(body, "retry billing for this subscription, then try again") {
				t.Fatalf("DELETE plan: %d %s, want 409 unbilled_period telling the operator to retry billing", code, body)
			}
			_, err := r.endPlan(t, r.at(now))
			wantUnbilledPeriod(t, err)
			after := r.sub(t)
			if after.Status != domain.SubscriptionActive || after.CanceledAt != nil ||
				!after.CurrentBillingPeriodStart.Equal(p0) || !after.CurrentBillingPeriodEnd.Equal(p1) {
				t.Fatalf("after the refusal: status=%s canceled_at=%v period=[%v, %v), want active and unchanged",
					after.Status, after.CanceledAt, after.CurrentBillingPeriodStart, after.CurrentBillingPeriodEnd)
			}
			if after.BillingFailure == nil || after.BillingFailure.Attempts != attempts || after.BillingFailure.Parked != parked {
				t.Fatalf("after the refusal: billing failure = %+v, want it unchanged at attempts %d parked %v", after.BillingFailure, attempts, parked)
			}
			if n := len(r.f.listInvoices(t, r.base)); n != 0 {
				t.Fatalf("%d invoices after a refused cancel, want 0", n)
			}

			if !parked {
				// The wait is over and billing still fails: the pre-step is a real,
				// counted attempt, and the cancel is still refused.
				now = now.Add(billLadder[0])
				_, err := r.endPlan(t, r.at(now))
				wantUnbilledPeriod(t, err)
				if bf := r.sub(t).BillingFailure; bf == nil || bf.Attempts != 2 || r.sub(t).Status != domain.SubscriptionActive {
					t.Fatalf("after a cancel whose own bill failed: billing failure = %+v status=%s, want attempts 2 and active", bf, r.sub(t).Status)
				}
			}

			// Billing is fixed. Retry billing, then cancel: the period is billed once.
			r.f.invAdapter.createTxErr = nil
			now = now.Add(time.Minute)
			res, err := r.f.subSvc.RetryBilling(r.at(now), r.f.tenantID, r.f.subID)
			if err != nil || res.InvoicesGenerated != 1 {
				t.Fatalf("retry billing: %v, generated=%d, want 1", err, res.InvoicesGenerated)
			}
			canceled, err := r.endPlan(t, r.at(now))
			if err != nil || canceled.Status != domain.SubscriptionCanceled || !canceled.CanceledAt.Equal(now) {
				t.Fatalf("cancel after the retry: %v status=%s canceled_at=%v, want canceled at %v", err, canceled.Status, canceled.CanceledAt, now)
			}
			r.runWritesNothing(t, now.Add(time.Hour))

			invs, lines := r.liveInvoices(t)
			ended := invoiceFor(t, invs, p0, p1)
			requireUsageOnly(t, "ended period", ended, lines[ended.ID], 1000)
			// What ran of the next period before the cancel had no usage, so
			// the cancel wrote no invoice of its own.
			if len(invs) != 1 {
				t.Errorf("live invoices = %d, want 1", len(invs))
			}
			assertUsageBilledOnce(t, r.base)
		})
	}
}

// TestImmediateCancel_ExactlyAtPeriodEnd: canceled_at == period_end is an
// ended period too (the window is half-open). The pre-step closes it, the
// cancel lands on the new period's first instant, and that period, of which
// nothing ran, is not billed.
func TestImmediateCancel_ExactlyAtPeriodEnd(t *testing.T) {
	r := newCancelRig(t, "991 cancel exactly at period end")
	p0, p1 := r.f.cycleStart, r.f.cycleEnd

	canceled, err := r.endPlan(t, r.at(p1))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if canceled.Status != domain.SubscriptionCanceled || !canceled.CanceledAt.Equal(p1) {
		t.Fatalf("cancel: status=%s canceled_at=%v, want canceled at %v", canceled.Status, canceled.CanceledAt, p1)
	}
	r.runWritesNothing(t, p1.Add(time.Hour))

	invs, lines := r.liveInvoices(t)
	if len(invs) != 1 {
		t.Fatalf("live invoices = %d, want exactly 1", len(invs))
	}
	inv := invoiceFor(t, invs, p0, p1)
	requireUsageOnly(t, "ended period", inv, lines[inv.ID], 1000)
	assertUsageBilledOnce(t, r.base)
}

// TestImmediateCancel_AlreadyCanceled_ChangesNothing: a second end of the
// plan, after the period end, of a customer whose record was canceled
// mid-period. The customer has no plan, so it answers no error and writes
// nothing: the first cancel's final invoice and canceled_at stand, and the
// ended period it never billed is not billed by the second.
func TestImmediateCancel_AlreadyCanceled_ChangesNothing(t *testing.T) {
	r := newCancelRig(t, "991 cancel twice")
	first := r.f.cycleStart.Add(15 * 24 * time.Hour)
	if _, err := r.endPlan(t, r.at(first)); err != nil {
		t.Fatalf("first cancel: %v", err)
	}
	before, _ := r.liveInvoices(t)

	if _, err := r.endPlan(t, r.at(r.f.cycleEnd.Add(time.Hour))); err != nil {
		t.Fatalf("second cancel: %v, want none: the customer has no plan", err)
	}
	if sub := r.sub(t); sub.CanceledAt == nil || !sub.CanceledAt.Equal(first) {
		t.Errorf("canceled_at = %v, want the first cancel's %v", sub.CanceledAt, first)
	}
	after, _ := r.liveInvoices(t)
	if len(before) != 1 || len(after) != 1 || after[0].ID != before[0].ID || after[0].SubtotalCents != before[0].SubtotalCents {
		t.Errorf("invoices before=%d after=%d, want the one final invoice unchanged", len(before), len(after))
	}
}
