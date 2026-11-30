package api

import (
	"net/http"
	"testing"
	"time"
)

// A written-off (uncollectible) in_advance base invoice is billed but unpaid.
// A plan change, which charges nothing until the period's end, is not refused
// over it.
//
// Fixture (lagRig): plan A 3000c, monthly, in advance, period [Apr 1, May 1).
// No card, so the first invoice stays unpaid until it is written off.

// writeOff marks the invoice uncollectible.
func (r *lagRig) writeOff(invID string, at time.Time) {
	r.t.Helper()
	r.must(http.MethodPost, "/v1/invoices/"+invID+"/mark-uncollectible", at, nil, http.StatusOK)
}

// TestE2E_WrittenOffBase_ScheduledPlanChangeGoesAhead: a plan change
// scheduled for the period's end over a written-off base goes ahead. Nothing
// is charged for the rest of April, so nothing is refused, and no invoice is
// written.
func TestE2E_WrittenOffBase_ScheduledPlanChangeGoesAhead(t *testing.T) {
	r := newLagRig(t, "in_advance")
	r.writeOff(r.firstInvoiceID(), lagP0.Add(time.Hour))
	r.must(http.MethodPost, "/v1/subscriptions/"+r.subID+"/schedule-plan-change", lagP0.AddDate(0, 0, 15),
		map[string]any{"plan_id": r.planB}, http.StatusOK)
	if s := r.sub(); s.PlanID != r.planA || s.PendingPlanID != r.planB {
		t.Errorf("after the scheduled change: plan %s, pending %s, want plan A now with plan B pending", s.PlanID, s.PendingPlanID)
	}
	if invs := r.invoices(); len(invs) != 1 {
		r.logInvoices(invs)
		t.Errorf("%d invoices after the scheduled change, want only the first", len(invs))
	}
}
