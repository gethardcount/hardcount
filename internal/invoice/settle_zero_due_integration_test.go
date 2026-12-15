package invoice_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// The zero-due settle's refusals are its contract: one row per reason it does
// not pay, each with the code Collect answers and the engine reads. A
// refused settle writes nothing.
func TestSettleZeroDue_EachRefusalSaysWhy(t *testing.T) {
	db := testutil.SetupTestDB(t)
	for _, tc := range []struct {
		name     string
		set      string // the invoice's state, as SQL SET clauses
		wantCode string // "" for a refusal with no code of its own
	}{
		{"paid", "status = 'paid', payment_status = 'succeeded'", domain.InvoiceAlreadyPaidCode},
		{"a draft", "status = 'draft'", "not_payable"},
		{"voided", "status = 'voided'", "not_payable"},
		{"payment unknown", "payment_status = 'unknown'", "payment_in_flight"},
		{"payment processing", "payment_status = 'processing'", "payment_in_flight"},
		{"something due", "amount_due_cents = 100", ""},
		{"tax not calculated", "tax_status = 'pending'", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOpenAtZeroRig(t, db, "Settle Refuses "+tc.name, domain.PaymentPending, nil)
			setInvoiceState(t, db, r.inv.ID, tc.set)
			before := r.invoice()

			_, err := invoice.NewPostgresStore(db).SettleZeroDue(r.ctx, r.tenantID, r.inv.ID, time.Now().UTC())
			if !errors.Is(err, errs.ErrInvalidState) || errs.Code(err) != tc.wantCode {
				t.Fatalf("settle: %v (code %q), want a refusal with code %q", err, errs.Code(err), tc.wantCode)
			}
			if got := r.invoice(); got.Status != before.Status || got.PaymentStatus != before.PaymentStatus || r.paidEvents() != 0 {
				t.Fatalf("the refused settle wrote: %s/%s, %d invoice.paid rows", got.Status, got.PaymentStatus, r.paidEvents())
			}
		})
	}
}

// setInvoiceState sets the invoice's columns directly (set is SQL SET
// clauses), to reach each refused state in one step; a finalized invoice
// with tax pending is a state no writer reaches.
func setInvoiceState(t *testing.T, db *postgres.DB, invoiceID, set string) {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.Exec(`UPDATE invoices SET `+set+` WHERE id = $1`, invoiceID); err != nil {
		t.Fatalf("set the invoice's state: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}
