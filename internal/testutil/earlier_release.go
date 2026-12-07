package testutil

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// Releases before migration 00254 could move a subscription to another plan
// at once, in the middle of a period. A period holding such a change is
// still closed and read after an upgrade: its billing intervals hold one row
// per plan, one after the other. EarlierReleasePlanChange writes the rows
// that change left, so the readers can be tested on them. No production
// code writes them.

// EarlierReleasePlanChange moves subscription subID to planID at `at`: it
// closes the subscription's open billing interval there and opens the next
// one, with the source "plan" the earlier release wrote. A change at the
// instant the open interval starts leaves it zero-width, as the earlier
// release did.
func EarlierReleasePlanChange(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, subID string, at time.Time, planID string) {
	t.Helper()
	earlierReleaseWrite(t, ctx, db, tenantID, func(exec execFunc) {
		exec(`UPDATE subscriptions SET plan_id = $1, updated_at = $2 WHERE id = $3`, planID, at, subID)
		exec(`UPDATE billing_intervals SET ends_at = $1
		      WHERE subscription_id = $2 AND ends_at IS NULL AND starts_at <= $1`,
			at, subID)
		exec(`INSERT INTO billing_intervals (tenant_id, subscription_id, plan_id, starts_at, source)
		      SELECT tenant_id, id, $1, $2, 'plan' FROM subscriptions WHERE id = $3`,
			planID, at, subID)
	})
}

type execFunc func(query string, args ...any)

// earlierReleaseWrite runs write's statements in one tenant transaction.
// Each statement must change at least one row.
func earlierReleaseWrite(t *testing.T, ctx context.Context, db *postgres.DB, tenantID string, write func(exec execFunc)) {
	t.Helper()
	tx, err := db.BeginTx(ctx, postgres.TxTenant, tenantID)
	if err != nil {
		t.Fatalf("earlier-release write: begin: %v", err)
	}
	defer postgres.Rollback(tx)
	write(func(query string, args ...any) {
		t.Helper()
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatalf("earlier-release write: %v", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			t.Fatalf("earlier-release write changed no row: %s", query)
		}
	})
	if err := tx.Commit(); err != nil {
		t.Fatalf("earlier-release write: commit: %v", err)
	}
}

// Releases before migration 00281 let an operator write a credit note by hand
// on any invoice: one that lowered what an unpaid invoice asked for, or one
// that refunded a paid invoice's card. Those notes are still read, and a card
// refund of one that failed can still be retried or marked as returned
// another way. EarlierReleaseCreditNote and EarlierReleaseRefundNote write
// such notes, so those paths can be tested on them. No production code
// writes one.

// EarlierReleaseCreditNote writes an issued credit note numbered number that
// lowered finalized invoice invoiceID's amount due by cents: one line of
// cents, no refund. A note that left nothing due settled the invoice, paid
// with no money, as the earlier release did. It returns the note's id.
func EarlierReleaseCreditNote(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, invoiceID, number string, cents int64) string {
	t.Helper()
	id := "hc_cn_earlier_" + strings.ToLower(number)
	at := clock.Now(ctx)
	earlierReleaseWrite(t, ctx, db, tenantID, func(exec execFunc) {
		earlierReleaseNote(exec, id, invoiceID, number, cents, 0, domain.RefundNone, "", at)
		exec(`UPDATE invoices SET amount_due_cents = amount_due_cents - $1,
		             status = CASE WHEN amount_due_cents = $1 THEN 'paid' ELSE status END,
		             payment_status = CASE WHEN amount_due_cents = $1 THEN 'succeeded' ELSE payment_status END,
		             paid_at = CASE WHEN amount_due_cents = $1 THEN $2 ELSE paid_at END,
		             updated_at = $2
		      WHERE id = $3 AND status = 'finalized' AND amount_due_cents >= $1`,
			cents, at, invoiceID)
	})
	return id
}

// EarlierReleaseRefundNote writes an issued credit note numbered number on
// paid invoice invoiceID: one line of cents, all of it a card refund in
// refundStatus, with stripeRefundID when Stripe made the refund. It returns
// the note's id.
func EarlierReleaseRefundNote(t *testing.T, ctx context.Context, db *postgres.DB, tenantID, invoiceID, number string, cents int64, refundStatus domain.RefundStatus, stripeRefundID string) string {
	t.Helper()
	id := "hc_cn_earlier_" + strings.ToLower(number)
	earlierReleaseWrite(t, ctx, db, tenantID, func(exec execFunc) {
		earlierReleaseNote(exec, id, invoiceID, number, cents, cents, refundStatus, stripeRefundID, clock.Now(ctx))
	})
	return id
}

// earlierReleaseNote inserts an issued note of cents on invoiceID, refundCents
// of it a card refund, and its one line.
func earlierReleaseNote(exec execFunc, id, invoiceID, number string, cents, refundCents int64, refundStatus domain.RefundStatus, stripeRefundID string, issuedAt time.Time) {
	exec(`INSERT INTO credit_notes (id, tenant_id, invoice_id, customer_id, credit_note_number, status, reason,
	                               subtotal_cents, total_cents, refund_amount_cents, currency, issued_at,
	                               refund_status, stripe_refund_id, livemode)
	      SELECT $1, tenant_id, id, customer_id, $2, 'issued', 'requested_by_customer',
	             $3, $3, $4, currency, $5, $6, NULLIF($7, ''), livemode
	        FROM invoices WHERE id = $8`,
		id, number, cents, refundCents, issuedAt, string(refundStatus), stripeRefundID, invoiceID)
	exec(`INSERT INTO credit_note_line_items (credit_note_id, tenant_id, description, quantity, unit_amount_cents, amount_cents, livemode)
	      SELECT id, tenant_id, CASE WHEN refund_amount_cents > 0 THEN 'Refund' ELSE 'Credit' END, 1, total_cents, total_cents, livemode
	        FROM credit_notes WHERE id = $1`, id)
}
