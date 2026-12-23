package api

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// INVOICE_GRACE_PERIOD over HTTP (ADR-120), on the close-lag rig: the real
// server with every collaborator wired as in production, the billing run
// being POST /v1/billing/run. The fixture is a 1c/call sum meter on plan A
// (monthly); April is P0 = [Apr 1, May 1) and B = May 1.

const e2eGrace = time.Hour

// ingestAt posts one usage event stamped ts that reaches Hardcount at arrival.
func (r *lagRig) ingestAt(ts, arrival time.Time, qty int64) {
	r.t.Helper()
	r.eventSeq++
	r.must(http.MethodPost, "/v1/usage-events", arrival, map[string]any{
		"external_customer_id": r.custExt, "event_name": "calls", "quantity": qty,
		"timestamp": ts.Format(time.RFC3339), "idempotency_key": fmt.Sprintf("grace-%d", r.eventSeq),
	}, http.StatusCreated)
}

// usageBilled sums the usage lines of every live invoice of the subscription.
func usageBilled(invs []lagInvoice) int64 {
	var n int64
	for _, i := range invs {
		n += i.sum("usage")
	}
	return n
}

// TestInvoiceGrace_LateUsageInsideTheGraceIsBilled is the policy's headline:
// an event stamped in April that reaches Hardcount 30 minutes after April ended
// is on April's invoice, because the invoice is built an hour after the
// period end. POST /v1/billing/run waits for the grace like the scheduler: a
// run at B+30m closes nothing and saves no failure. Once the invoice is
// built it does not change: an April event arriving after it is stored and
// billed nowhere.
//
// Mutation check: scan with the real now in RunCycleForTenant (no grace) →
// the scan admits April at B+30m, the engine declines it inside its grace,
// and the run answers 206 with the subscription saved as failing.
func TestInvoiceGrace_LateUsageInsideTheGraceIsBilled(t *testing.T) {
	r := newLagRigWith(t, WithInvoiceGrace(e2eGrace))
	r.ingest(lagP0.AddDate(0, 0, 19), 100)
	r.ingestAt(lagB.Add(-10*time.Minute), lagB.Add(30*time.Minute), 40)

	if n := r.run(lagB.Add(30 * time.Minute)); n != 0 {
		t.Fatalf("POST /v1/billing/run at B+30m generated %d invoices, want 0: April is inside its grace", n)
	}
	if s := r.sub(); s.BillingFailure != nil || !s.CurrentBillingPeriodStart.Equal(lagP0) {
		t.Fatalf("after the run inside the grace: failure=%+v period start=%v, want no failure and April still open", s.BillingFailure, s.CurrentBillingPeriodStart)
	}

	if n := r.run(lagB.Add(e2eGrace + 5*time.Minute)); n != 1 {
		t.Fatalf("POST /v1/billing/run at B+1h05m generated %d invoices, want April's", n)
	}
	apr := r.cycleInvoice(r.invoices(), lagP0)
	if apr.sum("usage") != 140 {
		r.logInvoices(r.invoices())
		t.Fatalf("April usage billed = %dc, want 140c: the 40 calls that arrived inside the grace belong on it", apr.sum("usage"))
	}

	// After the invoice is built: accepted, stored, billed nowhere.
	r.ingestAt(lagB.Add(-5*time.Minute), lagB.Add(2*time.Hour), 25)
	r.run(lagB.Add(3 * time.Hour))
	invs := r.invoices()
	if got := r.cycleInvoice(invs, lagP0).sum("usage"); got != 140 {
		t.Errorf("April usage after a later event = %dc, want 140c: a built invoice does not change", got)
	}
	if got := usageBilled(invs); got != 140 {
		t.Errorf("usage billed on all invoices = %dc, want 140c: late usage is not moved onto another invoice", got)
	}
}

// TestInvoiceGrace_ZeroKeepsTheOldTiming is the control: with
// INVOICE_GRACE_PERIOD=0 the run a minute after B closes April, and the event
// arriving at B+30m misses it.
func TestInvoiceGrace_ZeroKeepsTheOldTiming(t *testing.T) {
	r := newLagRigWith(t, WithInvoiceGrace(0))
	r.ingest(lagP0.AddDate(0, 0, 19), 100)
	if n := r.run(lagB.Add(time.Minute)); n != 1 {
		t.Fatalf("run at B+1m with no grace generated %d invoices, want April's", n)
	}
	r.ingestAt(lagB.Add(-10*time.Minute), lagB.Add(30*time.Minute), 40)
	r.run(lagB.Add(2 * time.Hour))
	if got := r.cycleInvoice(r.invoices(), lagP0).sum("usage"); got != 100 {
		t.Errorf("April usage = %dc, want 100c: with no grace the 40 late calls missed the invoice", got)
	}
}

// TestInvoiceGrace_ImmediateCancelClosesTheEndedPeriodNow: an immediate
// cancel inside the grace does not wait and is not refused. It closes April
// first, as the operator acted on the subscription now.
//
// Mutation check: make EndPlan's pre-close honour the grace → the cancel is
// refused with 409 unbilled_period.
func TestInvoiceGrace_ImmediateCancelClosesTheEndedPeriodNow(t *testing.T) {
	r := newLagRigWith(t, WithInvoiceGrace(e2eGrace))
	r.ingest(lagP0.AddDate(0, 0, 19), 100)

	r.must(http.MethodDelete, "/v1/customers/"+r.custID+"/plan", lagB.Add(30*time.Minute), nil, http.StatusOK)
	if s := r.sub(); s.Status != domain.SubscriptionCanceled {
		t.Fatalf("status = %s, want canceled", s.Status)
	}
	if got := r.cycleInvoice(r.invoices(), lagP0).sum("usage"); got != 100 {
		t.Errorf("April usage = %dc, want 100c", got)
	}
}

// TestInvoiceGrace_MoveAfterAFailureIsFixed: April's close fails inside the
// grace (a cancel tried it first and the tenant's net terms are invalid), and
// the failure is saved. Once the cause is fixed, a move to another plan closes
// April and moves the customer at once, still inside the grace, with no
// billing run in between.
func TestInvoiceGrace_MoveAfterAFailureIsFixed(t *testing.T) {
	// April's calls make an invoice, and an invoice with negative net terms
	// fails.
	r := newLagRigWith(t, WithInvoiceGrace(e2eGrace))
	r.ingest(lagP0.AddDate(0, 0, 19), 100)
	// The settings row may not exist yet: nothing has numbered an invoice.
	r.exec(`INSERT INTO tenant_settings (tenant_id, net_payment_terms) SELECT tenant_id, -1 FROM subscriptions WHERE id = $1
		ON CONFLICT (tenant_id) DO UPDATE SET net_payment_terms = -1`, r.subID)

	code, raw := r.do(http.MethodDelete, "/v1/customers/"+r.custID+"/plan", lagB.Add(10*time.Minute), nil)
	wantAPIError(t, code, raw, http.StatusConflict, "unbilled_period", "not invoiced yet")
	if s := r.sub(); s.BillingFailure == nil {
		t.Fatalf("no billing failure saved: the cancel did not attempt April inside the grace")
	}

	r.exec(`UPDATE tenant_settings SET net_payment_terms = 30 WHERE tenant_id = (SELECT tenant_id FROM subscriptions WHERE id = $1)`, r.subID)
	r.must(http.MethodPost, "/v1/customers/"+r.custID+"/plan", lagB.Add(20*time.Minute), map[string]any{"plan_id": r.planB}, http.StatusOK)
	if got := r.cycleInvoice(r.invoices(), lagP0).sum("usage"); got != 100 {
		t.Errorf("April usage = %dc, want 100c", got)
	}
	if s := r.sub(); s.Status != domain.SubscriptionCanceled || s.BillingFailure != nil {
		t.Errorf("the old plan's record after the move: status=%s failure=%+v, want canceled and none", s.Status, s.BillingFailure)
	}
}

// TestInvoiceGrace_CatchUpOverHTTP: after downtime, POST /v1/billing/run
// inside May's grace bills April at once and leaves May for a run after its
// grace.
func TestInvoiceGrace_CatchUpOverHTTP(t *testing.T) {
	r := newLagRigWith(t, WithInvoiceGrace(e2eGrace))
	r.ingest(lagP0.AddDate(0, 0, 19), 100)
	r.ingest(lagB.AddDate(0, 0, 9), 30)
	if n := r.run(lagP2.Add(30 * time.Minute)); n != 1 {
		t.Fatalf("run at Jun 1 + 30m generated %d invoices, want April's only", n)
	}
	if s := r.sub(); s.BillingFailure != nil || !s.CurrentBillingPeriodStart.Equal(lagB) {
		t.Fatalf("failure=%+v period start=%v, want no failure and May still open", s.BillingFailure, s.CurrentBillingPeriodStart)
	}
	if n := r.run(lagP2.Add(e2eGrace)); n != 1 {
		t.Fatalf("run at Jun 1 + 1h generated %d invoices, want May's", n)
	}
}
