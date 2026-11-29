package invoice_test

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
)

// TestListInvoices_AttentionFilter: the invoice list's attention filter keeps
// the paid top-ups that need one kind of action, and its total is what Home
// counts. dispute_open: a chargeback held on the top-up's own payment, not an
// inquiry, not an ordinary invoice. outside_return_unrecorded: a refund made
// in Stripe flagged credit_note_not_written, or a lost dispute record-loss can
// still write; not one whose note is written or whose payment is already
// returned in full.
func TestListInvoices_AttentionFilter(t *testing.T) {
	r := newOutsideRig(t, "Attention Filter")
	open, openPI := r.topup(t, 9000, 10000, 0)
	r.dispute(t, "du_af_open", openPI, domain.DisputeNeedsResponse, 9000, "usd")
	_, inquiryPI := r.topup(t, 9000, 10000, 0)
	r.dispute(t, "du_af_inquiry", inquiryPI, domain.DisputeWarningNeedsResponse, 9000, "usd")
	r.n++
	ordinary := r.h.seedPayable(t, r.ctx, r.h.custID, 9000, 970)
	payByCard(t, r.h, r.ctx, ordinary, "pi_af_ordinary")
	r.dispute(t, "du_af_ordinary", "pi_af_ordinary", domain.DisputeNeedsResponse, 9000, "usd")

	flagged, flaggedPI := r.topup(t, 9000, 10000, 0)
	unrecorded, unrecordedPI := r.topup(t, 9000, 10000, 0)
	full, fullPI := r.topup(t, 9000, 10000, 0)
	r.refund(t, full.ID, fullPI, 9000, domain.StripeRefundSucceeded)
	r.unbilled.fail.Store(true)
	r.refund(t, flagged.ID, flaggedPI, 4500, domain.StripeRefundSucceeded)
	r.dispute(t, "du_af_unrecorded", unrecordedPI, domain.DisputeLost, 3000, "usd")
	r.dispute(t, "du_af_full", fullPI, domain.DisputeLost, 9000, "usd")
	r.unbilled.fail.Store(false)
	_, recordedPI := r.topup(t, 9000, 10000, 0)
	r.dispute(t, "du_af_recorded", recordedPI, domain.DisputeLost, 3000, "usd")

	for _, tc := range []struct {
		attention string
		want      []string
	}{
		{invoice.AttentionDisputeOpen, []string{open.ID}},
		{invoice.AttentionOutsideReturnUnrecorded, []string{flagged.ID, unrecorded.ID}},
	} {
		got, total, err := r.h.invSvc.List(r.ctx, invoice.ListFilter{TenantID: r.h.tenantID, Attention: tc.attention, Limit: 50})
		if err != nil {
			t.Fatalf("%s: %v", tc.attention, err)
		}
		ids := map[string]bool{}
		for _, inv := range got {
			ids[inv.ID] = true
		}
		ok := total == len(tc.want) && len(got) == len(tc.want)
		for _, id := range tc.want {
			ok = ok && ids[id]
		}
		if !ok {
			t.Errorf("%s: total %d, invoices %v; want exactly %v", tc.attention, total, ids, tc.want)
		}
		if _, one, err := r.h.invSvc.List(r.ctx, invoice.ListFilter{TenantID: r.h.tenantID, Attention: tc.attention, Limit: 1}); err != nil || one != len(tc.want) {
			t.Errorf("%s with limit=1: total %d, %v; want %d", tc.attention, one, err, len(tc.want))
		}
	}
}
