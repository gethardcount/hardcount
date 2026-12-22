package invoice_test

import (
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
)

// A second payment, or one on a voided invoice, asks for a refund until the
// customer has all of it back. The notice and the invoice list's
// payment_to_refund filter, which Home counts, follow one rule: a partial
// refund keeps both, a refund that fails later brings both back, and a payment
// the bank took back in a lost dispute ends both. An anomaly Hardcount cannot
// see corrected keeps its notice and is not in the list.
func TestPaymentToRefund_NoticeAndListEndWithTheMoneyReturned(t *testing.T) {
	r := newOutsideRig(t, "Payment To Refund")
	flag := func(id, kind, pi string) {
		t.Helper()
		if _, err := r.h.invStore.RecordPaymentAnomaly(r.ctx, r.h.tenantID, id, kind, pi, 9000, nil); err != nil {
			t.Fatalf("flag %s: %v", pi, err)
		}
	}
	// refund records the refund's status now; the same id again is its update.
	refund := func(re, pi string, cents int64, status domain.StripeRefundStatus) {
		t.Helper()
		recordStripeRefund(t, r.ctx, r.svc, r.h.tenantID, re, pi, cents, status, r.next())
	}
	check := func(when, id string, listed bool, reason domain.AttentionReason) {
		t.Helper()
		got, total, err := r.h.invSvc.List(r.ctx, invoice.ListFilter{TenantID: r.h.tenantID, Attention: invoice.AttentionPaymentToRefund, Limit: 50})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		in := false
		for _, inv := range got {
			in = in || inv.ID == id
		}
		if in != listed || total != len(got) {
			t.Errorf("%s: in the list %v (total %d of %d rows), want %v", when, in, total, len(got), listed)
		}
		inv, err := r.h.invSvc.Get(r.ctx, r.h.tenantID, id)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		var shows domain.AttentionReason
		if inv.Attention != nil {
			shows = inv.Attention.Reason
		}
		if shows != reason {
			t.Errorf("%s: notice %q, want %q", when, shows, reason)
		}
	}
	const anomaly = domain.AttentionReasonPaymentAnomaly

	twice, _ := r.topup(t, 9000, 10000, 0)
	flag(twice.ID, domain.EventPaymentDuplicateCharge, "pi_twice")
	check("paid twice", twice.ID, true, anomaly)
	refund("re_part", "pi_twice", 4000, domain.StripeRefundSucceeded)
	check("refunded in part", twice.ID, true, anomaly)
	refund("re_rest", "pi_twice", 5000, domain.StripeRefundPending)
	check("the rest pending", twice.ID, true, anomaly)
	refund("re_rest", "pi_twice", 5000, domain.StripeRefundSucceeded)
	check("refunded in full", twice.ID, false, "")
	refund("re_rest", "pi_twice", 5000, domain.StripeRefundFailed)
	check("the refund failed later", twice.ID, true, anomaly)

	voided := r.h.createTopup(t, r.ctx, "USD", 9000, 10000)
	if _, err := r.h.invSvc.Void(r.ctx, r.h.tenantID, voided.ID); err != nil {
		t.Fatalf("void: %v", err)
	}
	flag(voided.ID, domain.EventPaymentReceivedOnVoidedInvoice, "pi_voided")
	check("paid after the void", voided.ID, true, anomaly)
	refund("re_voided", "pi_voided", 9000, domain.StripeRefundSucceeded)
	check("its payment refunded", voided.ID, false, "")

	disputed, _ := r.topup(t, 9000, 10000, 0)
	flag(disputed.ID, domain.EventPaymentDuplicateCharge, "pi_disputed")
	r.dispute(t, "du_extra", "pi_disputed", domain.DisputeLost, 9000, "usd")
	check("the bank took the extra payment back", disputed.ID, false, domain.AttentionReasonDisputeLost)

	other, otherPI := r.topup(t, 9000, 10000, 0)
	flag(other.ID, domain.EventPaymentAmountMismatch, otherPI)
	check("an amount that differs", other.ID, false, anomaly)
}
