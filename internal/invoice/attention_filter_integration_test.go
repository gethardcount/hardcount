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
// in Stripe flagged for review, whatever the reason, or a lost dispute
// record-loss can still write; not one whose note is written or whose payment
// is already returned in full. Each invoice is in a filter exactly when its
// notice says so: dispute_open, or the Critical refunded_in_stripe or
// dispute_lost. A credit_note_not_written refund stays the notice's when a
// newer flagged refund of another reason arrives.
func TestListInvoices_AttentionFilter(t *testing.T) {
	r := newOutsideRig(t, "Attention Filter")
	r.h.invSvc.SetTopupCreditReader(r.svc)
	open, openPI := r.topup(t, 9000, 10000, 0)
	r.dispute(t, "du_af_open", openPI, domain.DisputeNeedsResponse, 9000, "usd")
	inquiry, inquiryPI := r.topup(t, 9000, 10000, 0)
	r.dispute(t, "du_af_inquiry", inquiryPI, domain.DisputeWarningNeedsResponse, 9000, "usd")
	r.n++
	ordinary := r.h.seedPayable(t, r.ctx, r.h.custID, 9000, 970)
	payByCard(t, r.h, r.ctx, ordinary, "pi_af_ordinary")
	r.dispute(t, "du_af_ordinary", "pi_af_ordinary", domain.DisputeNeedsResponse, 9000, "usd")

	flagged, flaggedPI := r.topup(t, 9000, 10000, 0)
	unrecorded, unrecordedPI := r.topup(t, 9000, 10000, 0)
	full, fullPI := r.topup(t, 9000, 10000, 0)
	r.refund(t, full.ID, fullPI, 9000, domain.StripeRefundSucceeded)
	mixed, mixedPI := r.topup(t, 9000, 10000, 0)
	r.unbilled.fail.Store(true)
	r.refund(t, flagged.ID, flaggedPI, 4500, domain.StripeRefundSucceeded)
	r.refund(t, mixed.ID, mixedPI, 4500, domain.StripeRefundSucceeded)
	r.dispute(t, "du_af_unrecorded", unrecordedPI, domain.DisputeLost, 3000, "usd")
	r.dispute(t, "du_af_full", fullPI, domain.DisputeLost, 9000, "usd")
	r.unbilled.fail.Store(false)
	// More than the payment has left after the 45.00 no note holds: flagged
	// for another reason, and newer.
	if row := r.refund(t, mixed.ID, mixedPI, 6000, domain.StripeRefundSucceeded); row.ReviewReason == domain.StripeRefundReviewCreditNoteNotWritten || row.Outcome != domain.StripeRefundNeedsReview {
		t.Fatalf("second refund: %s (%s), want flagged for another reason", row.Outcome, row.ReviewReason)
	}
	recorded, recordedPI := r.topup(t, 9000, 10000, 0)
	r.dispute(t, "du_af_recorded", recordedPI, domain.DisputeLost, 3000, "usd")
	late, latePI := r.topup(t, 9000, 10000, 0)
	r.lateRefund(t, late.ID, latePI, 4500)

	all := []string{open.ID, inquiry.ID, ordinary, flagged.ID, mixed.ID, unrecorded.ID, full.ID, recorded.ID, late.ID}
	for _, tc := range []struct {
		attention string
		want      []string
		notice    func(*domain.Attention) bool // the notice of an invoice the filter keeps
	}{
		{invoice.AttentionDisputeOpen, []string{open.ID}, func(a *domain.Attention) bool {
			return a.Reason == domain.AttentionReasonDisputeOpen
		}},
		{invoice.AttentionOutsideReturnUnrecorded, []string{flagged.ID, mixed.ID, unrecorded.ID, late.ID}, func(a *domain.Attention) bool {
			return a.Severity == domain.AttentionSeverityCritical &&
				(a.Reason == domain.AttentionReasonRefundedInStripe || a.Reason == domain.AttentionReasonDisputeLost)
		}},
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
		for _, id := range all {
			inv, err := r.h.invSvc.Get(r.ctx, r.h.tenantID, id)
			if err != nil {
				t.Fatalf("get %s: %v", id, err)
			}
			if says := inv.Attention != nil && tc.notice(inv.Attention); says != ids[id] {
				t.Errorf("%s: invoice %s in the filter %v, its notice %+v says %v", tc.attention, id, ids[id], inv.Attention, says)
			}
		}
	}
}
