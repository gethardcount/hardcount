package invoice_test

import (
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
)

// TestTopupRefundPreview_IsWhatReliefDoes: the refund's preview is worked
// out by relief's own steps, so for each case relief then does what it said:
// the same refusal with the same code and sentence, or a note of its
// refund_cents, its card part no more than card_cents, taking all the unused
// credit when it said takes_all. takes_all is said on a refusal too: the
// part that returns the last of the payment is refused, and retire_all takes
// it all.
func TestTopupRefundPreview_IsWhatReliefDoes(t *testing.T) {
	all := domain.TopupRefundAsk{RetireAll: true}
	part := func(c int64) domain.TopupRefundAsk { return domain.TopupRefundAsk{RetireCents: c} }
	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T, r *outsideRig) string // returns the top-up's id
		ask      domain.TopupRefundAsk
		code     string // the refusal's code, "" when relief issues
		takesAll bool
	}{
		{"all of it, by card", func(t *testing.T, r *outsideRig) string {
			inv, _ := r.topup(t, 9000, 10000, 4000)
			return inv.ID
		}, all, "", false},
		{"part of it", func(t *testing.T, r *outsideRig) string {
			inv, _ := r.topup(t, 9000, 10000, 0)
			return inv.ID
		}, part(3000), "", false},
		{"paid outside Stripe", func(t *testing.T, r *outsideRig) string {
			inv := r.h.createTopup(t, r.ctx, "USD", 9000, 10000)
			payOffline(t, r.h, r.ctx, inv.ID)
			return inv.ID
		}, all, "", true},
		{"after part of the payment was lost: the card takes nothing", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.dispute(t, "du_pv_part", pi, domain.DisputeLost, 3000, "usd")
			return inv.ID
		}, all, "", true},
		// The reviewer's case of TestCommitRelief_BoundedByTheDocumentCap: 40.00
		// left to return, worth 44.45 of the 80.00 unused; 44.44 of credit
		// returns the last of it.
		{"part of it that returns the last of the payment", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.n++
			usage := r.h.seedPayable(t, r.ctx, r.h.custID, 8000, 900+r.n)
			if _, err := credit.NewPostgresStore(r.h.db).ApplyToInvoiceAtomic(r.ctx, r.h.tenantID, r.h.custID, usage, "usage", 8000, time.Now().UTC()); err != nil {
				t.Fatalf("draw: %v", err)
			}
			r.refund(t, inv.ID, pi, 5000, domain.StripeRefundSucceeded)
			if _, err := r.h.invSvc.Void(r.ctx, r.h.tenantID, usage); err != nil {
				t.Fatalf("void: %v", err)
			}
			return inv.ID
		}, part(4444), "validation_error", true},
		{"more than is unused", func(t *testing.T, r *outsideRig) string {
			inv, _ := r.topup(t, 9000, 10000, 8000)
			return inv.ID
		}, part(3000), "validation_error", false},
		{"an open dispute", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.dispute(t, "du_pv_open", pi, domain.DisputeNeedsResponse, 9000, "usd")
			return inv.ID
		}, all, "payment_disputed", false},
		{"an invoice still to draw on the credit", func(t *testing.T, r *outsideRig) string {
			now := time.Now().UTC()
			if _, err := r.h.invStore.CreateWithLineItems(r.ctx, r.h.tenantID, domain.Invoice{
				CustomerID: r.h.custID, InvoiceNumber: "HC-QUEUED-PV", BillingReason: domain.BillingReasonSubscriptionCycle,
				Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending, IssuedAt: &now,
				Currency: "USD", SubtotalCents: 1000, TotalAmountCents: 1000, AmountDueCents: 1000,
				BillingPeriodStart: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), BillingPeriodEnd: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
			}, nil); err != nil {
				t.Fatalf("issued period invoice: %v", err)
			}
			inv, _ := r.topup(t, 9000, 10000, 0)
			return inv.ID
		}, all, "invalid_state", false},
		{"a refund made in Stripe not settled", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.lateRefund(t, inv.ID, pi, 2000)
			return inv.ID
		}, all, "stripe_refund_unresolved", false},
		{"a lost dispute without its note", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.unbilled.fail.Store(true)
			r.dispute(t, "du_pv_unrecorded", pi, domain.DisputeLost, 3000, "usd")
			r.unbilled.fail.Store(false)
			return inv.ID
		}, all, "dispute_loss_unrecorded", false},
		{"nothing unused", func(t *testing.T, r *outsideRig) string {
			inv, _ := r.topup(t, 9000, 10000, 10000)
			return inv.ID
		}, all, "invalid_state", false},
		{"returned in full", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.dispute(t, "du_pv_full", pi, domain.DisputeLost, 9000, "usd")
			return inv.ID
		}, all, "invalid_state", false},
		{"not paid", func(t *testing.T, r *outsideRig) string {
			return r.h.createTopup(t, r.ctx, "USD", 9000, 10000).ID
		}, all, "invalid_state", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOutsideRig(t, "Preview "+tc.name)
			id := tc.setup(t, r)
			pv, err := r.svc.PreviewCommitRelief(r.ctx, r.h.tenantID, id, tc.ask)
			if err != nil {
				t.Fatalf("preview: %v", err)
			}
			if pv.TakesAll != tc.takesAll {
				t.Errorf("preview %+v, want takes_all %v", pv, tc.takesAll)
			}
			in := creditnote.CommitReliefInput{InvoiceID: id, RetireAll: tc.ask.RetireAll, RetireCents: tc.ask.RetireCents}
			// Send to the card what the preview says it takes, the rest
			// returned another way, as the dashboard will.
			if pv.Refused == nil && pv.PaidByCard {
				card := min(pv.RefundCents, pv.CardCents)
				oob := pv.RefundCents - card
				in.RefundAmountCents, in.OutOfBandAmountCents = &card, &oob
			}
			cn, err := r.relief(in)
			if tc.code != "" {
				var de *errs.DomainError
				if pv.Refused == nil || pv.Refused.Code != tc.code || err == nil || !errors.As(err, &de) || de.Message != pv.Refused.Message {
					t.Fatalf("preview refused %+v; relief %v; want both to refuse with %s and one sentence", pv.Refused, err, tc.code)
				}
				return
			}
			if pv.Refused != nil || err != nil {
				t.Fatalf("preview refused %+v; relief %v; want both to go ahead", pv.Refused, err)
			}
			if cn.TotalCents != pv.RefundCents || cn.RefundAmountCents > pv.CardCents || cn.CommitRetiredCents > pv.UnusedCreditCents {
				t.Errorf("relief %+v; preview %+v", cn, pv)
			}
			if pv.TakesAll && cn.CommitRetiredCents != pv.UnusedCreditCents {
				t.Errorf("preview takes_all, relief took %d of %d", cn.CommitRetiredCents, pv.UnusedCreditCents)
			}
			if pv.RoomCents+pv.AlreadyReturnedCents != 9000 {
				t.Errorf("room %d + already returned %d, want the 90.00 paid", pv.RoomCents, pv.AlreadyReturnedCents)
			}
		})
	}
}
