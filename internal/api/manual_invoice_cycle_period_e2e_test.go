package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
)

// #1331: a manual invoice (POST /v1/invoices) that names the subscription and
// exactly the window its next cycle invoice will carry must not stand in for
// that cycle invoice. The billing run still bills the period, and the manual
// invoice is left as it was. A draft and a finalized manual invoice are both
// covered; the close's invoice carries the period it closes.
//
// Real server over HTTP, real Postgres; the billing run is POST
// /v1/billing/run.
func TestManualInvoiceWithCycleWindow_CycleStillBills(t *testing.T) {
	for _, tc := range []struct {
		name     string
		finalize bool
	}{
		{"draft manual invoice", false},
		{"finalized manual invoice", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLagRig(t)
			r.ingest(lagP0.AddDate(0, 0, 5), 40)

			at := lagP0.AddDate(0, 0, 10)
			manual := r.must(http.MethodPost, "/v1/invoices", at, map[string]any{
				"customer_id":          r.custID,
				"subscription_id":      r.subID,
				"billing_period_start": lagP0.Format(time.RFC3339),
				"billing_period_end":   lagB.Format(time.RFC3339),
				"line_items":           []map[string]any{{"description": "Onboarding", "quantity": 1, "unit_amount_cents": 500}},
			}, http.StatusCreated)
			manualID := manual["id"].(string)
			wantManualStatus := string(domain.InvoiceDraft)
			if tc.finalize {
				r.must(http.MethodPost, "/v1/invoices/"+manualID+"/finalize", at, nil, http.StatusOK)
				wantManualStatus = string(domain.InvoiceFinalized)
			}

			r.run(lagB.Add(time.Hour))

			invs := r.invoices()
			cycle := r.cycleInvoice(invs, lagP0)
			if !cycle.end.Equal(lagB) {
				t.Errorf("cycle invoice window [%v, %v), want [%v, %v)", cycle.start, cycle.end, lagP0, lagB)
			}
			if cycle.sum("usage") != 40 {
				r.logInvoices(invs)
				t.Errorf("cycle invoice usage=%dc, want April's 40c", cycle.sum("usage"))
			}
			var manualRow *lagInvoice
			for i := range invs {
				if invs[i].id == manualID {
					manualRow = &invs[i]
				}
			}
			if manualRow == nil || manualRow.reason != string(domain.BillingReasonManual) ||
				manualRow.status != wantManualStatus || manualRow.subtotal != 500 {
				r.logInvoices(invs)
				t.Errorf("manual invoice %s = %+v, want it unchanged: manual, %s, 500c", manualID, manualRow, wantManualStatus)
			}
			if s := r.sub(); !s.CurrentBillingPeriodStart.Equal(lagB) {
				t.Errorf("period start after the run = %v, want %v", s.CurrentBillingPeriodStart, lagB)
			}
		})
	}
}
