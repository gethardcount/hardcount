package invoice_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/creditnote"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Every writer of a refund made in Stripe's row, but the operator's Dismiss,
// waits for the refund's invoice row and reads the refund's row after that
// lock (the rule at the top of creditnote/service_stripe_refund.go). Each
// case runs as the dispute's writers do in
// TestDisputeWriters_WaitForTheInvoiceRowFirst: the test holds the invoice
// row FOR SHARE, the writer must be found waiting for it, and the test then
// changes the refund's row and commits. The writer must act on the changed
// row: a writer that read the row before the lock acts on the old one.
//
// Mutation-verify: in RecordStripeRefund, createAndIssueLinked or
// AttachStripeRefund, delete the invoice lock or move the refund row's read
// above it, or weaken invoice.PostgresStore.LockForCreditNoteTx to FOR SHARE
// → that writer's case fails.
func TestStripeRefundWriters_WaitForTheInvoiceRowFirst(t *testing.T) {
	r := newLockRig(t)
	at := time.Now().UTC().Truncate(time.Second)
	var recorded domain.StripeRefundRecordResult // what the last recorder did
	record := func(re, pi string, status domain.StripeRefundStatus, eventAt time.Time) func(context.Context) error {
		return func(ctx context.Context) error {
			var err error
			recorded, err = r.cnSvc.RecordStripeRefund(ctx, r.h.tenantID, domain.StripeRefundSnapshot{
				StripeEventID: "evt_" + re + "_writer", EventAt: eventAt, StripeRefundID: re, StripePaymentIntentID: pi,
				AmountCents: 100, Currency: "usd", Status: status, CreatedAt: eventAt,
			})
			return err
		}
	}
	setEvent := func(re string, eventAt time.Time, set string) func(tx *sql.Tx) error {
		return func(tx *sql.Tx) error {
			_, err := tx.ExecContext(r.ctx, `
				UPDATE invoice_stripe_refunds SET `+set+` last_event_at = $2, last_stripe_event_id = 'evt_held'
				WHERE stripe_refund_id = $1`, re, eventAt)
			return err
		}
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, inv domain.Invoice, pi string) heldWrite
	}{
		{"the recorder on a refund it has not seen", func(t *testing.T, inv domain.Invoice, pi string) heldWrite {
			re := "re_first_" + inv.ID
			return heldWrite{
				// A young refund of the top-up's own payment: with no row, it
				// would be recorded as a note.
				write: record(re, pi, domain.StripeRefundSucceeded, at),
				held:  func(tx *sql.Tx) error { return r.insertFlaggedRefund(tx, inv.ID, pi, re, 100, at) },
				check: func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("record: %v, want it to find the row the test inserted", err)
					}
					if row := r.stripeRefund(t, inv.ID, re); row.Outcome != domain.StripeRefundNeedsReview {
						t.Errorf("row %s, want needs_review", row.Outcome)
					}
					r.noNoteNorEvent(t, inv.ID, re)
				},
			}
		}},
		{"the recorder deciding an awaiting refund", func(t *testing.T, inv domain.Invoice, pi string) heldWrite {
			re := "re_awaiting_" + inv.ID
			recordStripeRefund(t, r.ctx, r.cnSvc, r.h.tenantID, re, pi, 100, domain.StripeRefundPending, at)
			return heldWrite{
				write: record(re, pi, domain.StripeRefundSucceeded, at.Add(time.Minute)),
				// The test decides the refund first, from a newer event.
				held: setEvent(re, at.Add(2*time.Minute), `status = 'succeeded', outcome = 'needs_review', review_reason = 'seen_late',`),
				check: func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("record: %v", err)
					}
					if row := r.stripeRefund(t, inv.ID, re); row.Outcome != domain.StripeRefundNeedsReview || row.LastStripeEventID != "evt_held" {
						t.Errorf("row %s from %s, want needs_review from evt_held: the test decided it first", row.Outcome, row.LastStripeEventID)
					}
					r.noNoteNorEvent(t, inv.ID, re)
				},
			}
		}},
		{"the recorder on a newer snapshot", func(t *testing.T, inv domain.Invoice, pi string) heldWrite {
			re := r.flaggedRefund(t, pi)
			return heldWrite{
				write: record(re, pi, domain.StripeRefundSucceeded, at.Add(time.Minute)),
				held:  setEvent(re, at.Add(2*time.Minute), ""),
				check: func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("record: %v", err)
					}
					if row := r.stripeRefund(t, inv.ID, re); recorded.Applied || row.LastStripeEventID != "evt_held" {
						t.Errorf("applied %v, row from %s; want nothing written: the row holds a newer event", recorded.Applied, row.LastStripeEventID)
					}
				},
			}
		}},
		{"the linked create", func(t *testing.T, inv domain.Invoice, pi string) heldWrite {
			re := "re_linked_" + inv.ID
			return heldWrite{
				write: r.linked(r.cnSvc, inv, pi, re),
				held:  func(tx *sql.Tx) error { return r.insertFlaggedRefund(tx, inv.ID, pi, re, 100, at) },
				check: func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("linked create: %v", err)
					}
					var note string
					for _, cn := range unusedCreditRefundNotes(t, r.ctx, r.cnSvc, r.h.tenantID, inv.ID) {
						if cn.StripeRefundID == re {
							note = cn.ID
						}
					}
					if row := r.stripeRefund(t, inv.ID, re); row.Outcome != domain.StripeRefundRecordedAsCreditNote || note == "" || row.CreditNoteID != note {
						t.Errorf("row %s naming note %q, want credit_note naming the new note %q", row.Outcome, row.CreditNoteID, note)
					}
				},
			}
		}},
		{"attach", func(t *testing.T, inv domain.Invoice, pi string) heldWrite {
			r.refunds.refuseNext("charge_disputed")
			failed, err := r.cnSvc.RefundUnusedCredit(r.ctx, r.h.tenantID, creditnote.UnusedCreditRefundInput{InvoiceID: inv.ID, CreditCents: 1000})
			if err != nil || failed.RefundStatus != domain.RefundFailed {
				t.Fatalf("unused credit refund: refund status %s, err %v; want failed", failed.RefundStatus, err)
			}
			re := "re_attach_" + inv.ID
			r.cnSvc.SetRefundReader(fixedRefund{domain.StripeRefundFacts{ID: re, PaymentIntentID: pi, AmountCents: failed.RefundAmountCents, Currency: "usd", Status: domain.StripeRefundSucceeded}})
			return heldWrite{
				write: func(ctx context.Context) error {
					_, err := r.cnSvc.AttachStripeRefund(ctx, r.h.tenantID, failed.ID, re)
					return err
				},
				held: func(tx *sql.Tx) error { return r.insertFlaggedRefund(tx, inv.ID, pi, re, failed.RefundAmountCents, at) },
				check: func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("attach: %v", err)
					}
					if row := r.stripeRefund(t, inv.ID, re); row.Outcome != domain.StripeRefundRecordedAsCreditNote || row.CreditNoteID != failed.ID {
						t.Errorf("row %s naming note %q, want credit_note naming %s", row.Outcome, row.CreditNoteID, failed.ID)
					}
				},
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv, pi := r.paidTopup(t)
			r.runHeld(t, inv.ID, "invoice_stripe_refunds", tc.setup(t, inv, pi))
		})
	}
}

// The conditions that decide where the invoice lock orders nothing: the link
// after a Dismiss, which takes no invoice lock, and the two conditional
// updates a correct writer reaches only with a row it may change. A second
// Dismiss of a dismissed row answering 409 is in
// TestE2E_StripeRefund_OverCreditedIsFlaggedAndDismissed.
//
// Mutation-verify: narrow LinkStripeRefundTx's condition to needs_review →
// "dismiss, then link" fails; remove DecideStripeRefundTx's or
// LinkStripeRefundTx's condition → its store case fails.
func TestStripeRefundRow_Conditions(t *testing.T) {
	r := newLockRig(t)
	store := creditnote.NewPostgresStore(r.h.db)
	at := time.Now().UTC().Truncate(time.Second)

	t.Run("dismiss, then link", func(t *testing.T) {
		inv, pi := r.paidTopup(t)
		re := r.flaggedRefund(t, pi)
		if _, err := r.cnSvc.DismissStripeRefund(r.ctx, r.h.tenantID, inv.ID, re, "handled by hand"); err != nil {
			t.Fatalf("dismiss: %v", err)
		}
		if err := r.linked(r.cnSvc, inv, pi, re)(r.ctx); err != nil {
			t.Fatalf("link the dismissed refund: %v", err)
		}
		if row := r.stripeRefund(t, inv.ID, re); row.Outcome != domain.StripeRefundRecordedAsCreditNote {
			t.Errorf("row %s, want credit_note", row.Outcome)
		}
	})

	t.Run("store: a decision of a decided row", func(t *testing.T) {
		inv, pi := r.paidTopup(t)
		re := r.flaggedRefund(t, pi)
		before := r.stripeRefund(t, inv.ID, re)
		err := r.onTx(t, func(tx *sql.Tx) error {
			_, err := store.DecideStripeRefundTx(r.ctx, tx, before.ID, domain.StripeRefundSnapshot{
				StripeEventID: "evt_second_decision", EventAt: at.Add(time.Minute), StripeRefundID: re, Status: domain.StripeRefundSucceeded,
			}, domain.StripeRefundNeedsReview, domain.StripeRefundReviewExceedsCardRefundable, "")
			return err
		})
		if err == nil {
			t.Error("deciding a decided row succeeded, want an error")
		}
		if after := r.stripeRefund(t, inv.ID, re); after.LastStripeEventID != before.LastStripeEventID || after.ReviewReason != before.ReviewReason {
			t.Errorf("row now %s from %s, want it left %s from %s", after.ReviewReason, after.LastStripeEventID, before.ReviewReason, before.LastStripeEventID)
		}
	})

	t.Run("store: a link of an awaiting row and of a recorded one", func(t *testing.T) {
		inv, pi := r.paidTopup(t)
		recorded, awaiting := "re_recorded_"+inv.ID, "re_pending_"+inv.ID
		recordStripeRefund(t, r.ctx, r.cnSvc, r.h.tenantID, recorded, pi, 100, domain.StripeRefundSucceeded, at)
		recordStripeRefund(t, r.ctx, r.cnSvc, r.h.tenantID, awaiting, pi, 100, domain.StripeRefundPending, at)
		note := r.stripeRefund(t, inv.ID, recorded).CreditNoteID
		if note == "" {
			t.Fatalf("refund %s was not recorded as a note", recorded)
		}
		for _, re := range []string{awaiting, recorded} {
			row := r.stripeRefund(t, inv.ID, re)
			err := r.onTx(t, func(tx *sql.Tx) error {
				_, err := store.LinkStripeRefundTx(r.ctx, tx, row.ID, note)
				return err
			})
			if !errors.Is(err, errs.ErrInvalidState) {
				t.Errorf("link the %s row: %v, want InvalidState", row.Outcome, err)
			}
		}
	})
}

// insertFlaggedRefund inserts the refund's row on tx as Hardcount records a
// refund it hears of late: succeeded, flagged for review, its last event
// evt_held a minute after at.
func (r *lockRig) insertFlaggedRefund(tx *sql.Tx, invoiceID, pi, re string, cents int64, at time.Time) error {
	_, err := tx.ExecContext(r.ctx, `
		INSERT INTO invoice_stripe_refunds (tenant_id, invoice_id, stripe_refund_id, stripe_payment_intent_id,
			amount_cents, currency, status, outcome, review_reason, refund_created_at, first_event_at,
			last_event_at, last_stripe_event_id)
		VALUES ($1, $2, $3, $4, $5, 'USD', 'succeeded', 'needs_review', 'seen_late', $6, $7, $7, 'evt_held')`,
		r.h.tenantID, invoiceID, re, pi, cents, at.Add(-48*time.Hour), at.Add(time.Minute))
	return err
}

// stripeRefund reads the row of refund re on the invoice.
func (r *lockRig) stripeRefund(t *testing.T, invoiceID, re string) domain.InvoiceStripeRefund {
	t.Helper()
	rows, err := r.cnSvc.ListStripeRefunds(r.ctx, r.h.tenantID, invoiceID)
	if err != nil {
		t.Fatalf("list refunds made in Stripe: %v", err)
	}
	for _, row := range rows {
		if row.StripeRefundID == re {
			return row
		}
	}
	t.Fatalf("no row for refund %s", re)
	return domain.InvoiceStripeRefund{}
}

// noNoteNorEvent fails t when the invoice has a credit note or refund re
// queued a payment.refunded_in_stripe event.
func (r *lockRig) noNoteNorEvent(t *testing.T, invoiceID, re string) {
	t.Helper()
	if n := len(unusedCreditRefundNotes(t, r.ctx, r.cnSvc, r.h.tenantID, invoiceID)); n != 0 {
		t.Errorf("%d credit notes, want none", n)
	}
	var n int
	if err := r.onTx(t, func(tx *sql.Tx) error {
		return tx.QueryRowContext(r.ctx, `
			SELECT COUNT(*) FROM webhook_outbox
			WHERE event_type = $1 AND payload->'refund'->>'stripe_refund_id' = $2`,
			domain.EventPaymentRefundedInStripe, re).Scan(&n)
	}); err != nil {
		t.Fatalf("count %s events: %v", domain.EventPaymentRefundedInStripe, err)
	}
	if n != 0 {
		t.Errorf("%d %s events, want none", n, domain.EventPaymentRefundedInStripe)
	}
}

// onTx runs f on a tenant transaction, committed when f succeeds.
func (r *lockRig) onTx(t *testing.T, f func(*sql.Tx) error) error {
	t.Helper()
	tx, err := r.h.db.BeginTx(r.ctx, postgres.TxTenant, r.h.tenantID)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}
