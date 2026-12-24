package invoice_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/testutil"

	"github.com/gethardcount/hardcount/internal/credit"
	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/tenant"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// TestUnusedCreditRefundPreview_IsWhatTheRefundDoes: the refund's preview is
// worked out by the refund's own steps, so the refund, sent the preview's own
// destination (paid_out_of_band), does what it said:
// the same refusal with the same code and sentence, or a note of its
// refund_cents taking the credit asked for, or all the unused credit when it
// said takes_all. takes_all is said on a refusal too: the part that returns
// the last of the payment is refused, and all_unused_credit takes it all.
func TestUnusedCreditRefundPreview_IsWhatTheRefundDoes(t *testing.T) {
	all := creditnote.UnusedCreditRefundInput{AllUnusedCredit: true}
	part := func(c int64) creditnote.UnusedCreditRefundInput {
		return creditnote.UnusedCreditRefundInput{CreditCents: c}
	}
	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T, r *outsideRig) string // returns the top-up's id
		ask      creditnote.UnusedCreditRefundInput
		code     string // the refusal's code, "" when the refund issues
		takesAll bool
		returned int64 // already_returned_cents; 0 too when refused before the room was read
	}{
		{"all of it, by card", func(t *testing.T, r *outsideRig) string {
			inv, _ := r.topup(t, 9000, 10000, 4000)
			return inv.ID
		}, all, "", false, 0},
		{"part of it", func(t *testing.T, r *outsideRig) string {
			inv, _ := r.topup(t, 9000, 10000, 0)
			return inv.ID
		}, part(3000), "", false, 0},
		// Usage not invoiced yet counts as used: 30.00 of it leaves 70.00 of
		// the 100.00 unused.
		{"usage not invoiced yet", func(t *testing.T, r *outsideRig) string {
			inv, _ := r.topup(t, 9000, 10000, 0)
			r.unbilled.usd.Store(3000)
			return inv.ID
		}, all, "", false, 0},
		{"paid outside Stripe", func(t *testing.T, r *outsideRig) string {
			inv := r.h.createTopup(t, r.ctx, "USD", 9000, 10000)
			payOffline(t, r.h, r.ctx, inv.ID)
			return inv.ID
		}, all, "", true, 0},
		{"after part of the payment was lost: the card takes nothing", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.dispute(t, "du_pv_part", pi, domain.DisputeLost, 3000, "usd")
			return inv.ID
		}, all, "", true, 3000},
		// The reviewer's case of TestUnusedCreditRefund_BoundedByTheDocumentCap:
		// 40.00 left to return and 80.00 unused; 44.44 of credit cost 40.00, so
		// it returns the last of the payment.
		{"part of it that returns the last of the payment", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.n++
			usage := r.h.seedUsage(t, r.ctx, r.h.custID, 8000, 900+r.n)
			if _, err := credit.NewPostgresStore(r.h.db).ApplyToInvoiceAtomic(r.ctx, r.h.tenantID, r.h.custID, usage, "usage", 8000, time.Now().UTC()); err != nil {
				t.Fatalf("draw: %v", err)
			}
			r.refund(t, inv.ID, pi, 5000, domain.StripeRefundSucceeded)
			if _, err := r.h.invSvc.Void(r.ctx, r.h.tenantID, usage); err != nil {
				t.Fatalf("void: %v", err)
			}
			return inv.ID
		}, part(4444), "validation_error", true, 5000},
		{"more than is unused", func(t *testing.T, r *outsideRig) string {
			inv, _ := r.topup(t, 9000, 10000, 8000)
			return inv.ID
		}, part(3000), "validation_error", false, 0},
		{"an open dispute", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.dispute(t, "du_pv_open", pi, domain.DisputeNeedsResponse, 9000, "usd")
			return inv.ID
		}, all, "payment_disputed", false, 0},
		{"an invoice still to draw on the credit", func(t *testing.T, r *outsideRig) string {
			now := time.Now().UTC()
			if _, err := testutil.CreateInvoice(r.ctx, r.h.invStore, r.h.tenantID, domain.Invoice{
				CustomerID: r.h.custID, InvoiceNumber: "HC-QUEUED-PV", BillingReason: domain.BillingReasonSubscriptionCycle,
				Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentPending, IssuedAt: &now,
				Currency: "USD", SubtotalCents: 1000, TotalAmountCents: 1000, AmountDueCents: 1000,
				BillingPeriodStart: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), BillingPeriodEnd: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
			}, nil); err != nil {
				t.Fatalf("issued period invoice: %v", err)
			}
			inv, _ := r.topup(t, 9000, 10000, 0)
			return inv.ID
		}, all, "invalid_state", false, 0},
		{"a refund made in Stripe not settled", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.lateRefund(t, inv.ID, pi, 2000)
			return inv.ID
		}, all, "stripe_refund_unresolved", false, 0},
		{"nothing unused", func(t *testing.T, r *outsideRig) string {
			inv, _ := r.topup(t, 9000, 10000, 10000)
			return inv.ID
		}, all, "invalid_state", false, 0},
		{"returned in full", func(t *testing.T, r *outsideRig) string {
			inv, pi := r.topup(t, 9000, 10000, 0)
			r.dispute(t, "du_pv_full", pi, domain.DisputeLost, 9000, "usd")
			return inv.ID
		}, all, "invalid_state", false, 9000},
		{"not paid", func(t *testing.T, r *outsideRig) string {
			return r.h.createTopup(t, r.ctx, "USD", 9000, 10000).ID
		}, all, "invalid_state", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOutsideRig(t, "Preview "+tc.name)
			id := tc.setup(t, r)
			tc.ask.InvoiceID = id
			pv, err := r.svc.PreviewUnusedCreditRefund(r.ctx, r.h.tenantID, tc.ask)
			if err != nil {
				t.Fatalf("preview: %v", err)
			}
			if pv.TakesAll != tc.takesAll {
				t.Errorf("preview %+v, want takes_all %v", pv, tc.takesAll)
			}
			if pv.AlreadyReturnedCents != tc.returned {
				t.Errorf("already returned %d, want %d", pv.AlreadyReturnedCents, tc.returned)
			}
			cn, err := r.refundUnusedCredit(creditnote.UnusedCreditRefundInput{InvoiceID: id, AllUnusedCredit: tc.ask.AllUnusedCredit, CreditCents: tc.ask.CreditCents,
				PaidOutOfBand: pv.PaidOutOfBand})
			if tc.code != "" {
				var de *errs.DomainError
				if pv.Refused == nil || pv.Refused.Code != tc.code || err == nil || !errors.As(err, &de) || de.Message != pv.Refused.Message {
					t.Fatalf("preview refused %+v; refund %v; want both to refuse with %s and one sentence", pv.Refused, err, tc.code)
				}
				// The dashboard shows a part's refusal under its amount box,
				// so the sentence names no API field.
				if !tc.ask.AllUnusedCredit && !tc.takesAll && (strings.Contains(pv.Refused.Message, "credit_cents") || strings.Contains(pv.Refused.Message, "all_unused_credit")) {
					t.Errorf("a part's refusal names an API field: %q", pv.Refused.Message)
				}
				return
			}
			if pv.Refused != nil || err != nil {
				t.Fatalf("preview refused %+v; refund %v; want both to go ahead", pv.Refused, err)
			}
			taken := tc.ask.CreditCents
			if tc.ask.AllUnusedCredit || pv.TakesAll {
				taken = pv.UnusedCreditCents
			}
			card := pv.RefundCents
			if pv.PaidOutOfBand {
				card = 0
			}
			if cn.TotalCents != pv.RefundCents || cn.RevokedCreditCents != taken || cn.RefundAmountCents != card || cn.OutOfBandAmountCents != pv.RefundCents-card {
				t.Errorf("refund %+v; preview %+v; want a note of refund_cents taking %d, all of it to the card or all of it another way", cn, pv, taken)
			}
			if want := tc.name == "paid outside Stripe" || strings.Contains(tc.name, "lost"); pv.PaidOutOfBand != want {
				t.Errorf("preview proposes paid_out_of_band %v, want %v", pv.PaidOutOfBand, want)
			}
		})
	}
}

// readOnlyProbe is the credit-note store, noting whether the transaction
// the notes are listed on is read-only.
type readOnlyProbe struct {
	*creditnote.PostgresStore
	readOnly string
}

func (p *readOnlyProbe) ListByInvoiceTx(ctx context.Context, tx *sql.Tx, invoiceID string) ([]domain.CreditNote, error) {
	if err := tx.QueryRowContext(ctx, `SHOW transaction_read_only`).Scan(&p.readOnly); err != nil {
		return nil, err
	}
	return p.PostgresStore.ListByInvoiceTx(ctx, tx, invoiceID)
}

// TestUnusedCreditRefundPreview_ReadsOnAReadOnlyTransaction: the preview runs
// the refund's steps on a read-only transaction, so Postgres refuses any
// write or row lock one of them might take.
func TestUnusedCreditRefundPreview_ReadsOnAReadOnlyTransaction(t *testing.T) {
	r := newOutsideRig(t, "Preview Read Only")
	inv, _ := r.topup(t, 9000, 10000, 0)
	probe := &readOnlyProbe{PostgresStore: creditnote.NewPostgresStore(r.h.db)}
	svc := testparts.Fill(creditnote.NewService(probe, r.h.invStore, r.cards, r.h.creditSvc))
	svc.SetNumberGenerator(tenant.NewSettingsStore(r.h.db))
	svc.SetUnbilledUsageReader(r.unbilled)
	if _, err := svc.PreviewUnusedCreditRefund(r.ctx, r.h.tenantID, creditnote.UnusedCreditRefundInput{InvoiceID: inv.ID, AllUnusedCredit: true}); err != nil {
		t.Fatalf("preview: %v", err)
	}
	if probe.readOnly != "on" {
		t.Errorf("transaction_read_only = %q, want on", probe.readOnly)
	}
}
