package migrate

import (
	"context"
	"testing"
)

// removeCancelRefundVersion is 00256_remove_cancel_refund.sql.
const removeCancelRefundVersion = 256

// removeCancelRefundSeed is one account with a customer, a credit grant on its
// ledger and five credit notes. Three are waiting to issue (draft, with
// issue_pending), one on each kind of invoice such a note waited on: a draft
// invoice (collection paused when a cancel credited it), an invoice whose
// charge is in flight, and a paid invoice whose note failed to issue. The
// other two are an issued note and an operator's ordinary draft, which never
// had the flag.
const removeCancelRefundSeed = `
INSERT INTO tenants (id, name) VALUES ('ten_rcr', 'Remove cancel refund');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_rcr', 'ten_rcr', 'rcr', 'RCR');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_period_start, billing_period_end,
		status, payment_status, subtotal_cents, total_amount_cents, amount_due_cents, amount_paid_cents) VALUES
	('inv_draft', 'ten_rcr', 'cus_rcr', 'INV-1', '2026-11-01T00:00:00Z', '2026-12-01T00:00:00Z',
		'draft', 'pending', 3000, 3000, 3000, 0),
	('inv_in_flight', 'ten_rcr', 'cus_rcr', 'INV-2', '2026-11-01T00:00:00Z', '2026-12-01T00:00:00Z',
		'finalized', 'processing', 3000, 3000, 3000, 0),
	('inv_paid', 'ten_rcr', 'cus_rcr', 'INV-3', '2026-11-01T00:00:00Z', '2026-12-01T00:00:00Z',
		'paid', 'succeeded', 3000, 3000, 0, 3000);
INSERT INTO customer_credit_ledger (id, tenant_id, customer_id, entry_type, currency, amount_cents, balance_after, description) VALUES
	('ccl_rcr', 'ten_rcr', 'cus_rcr', 'grant', 'USD', 500, 500, 'Welcome credit');
INSERT INTO credit_notes (id, tenant_id, invoice_id, customer_id, credit_note_number, reason, status,
		subtotal_cents, total_cents, issue_pending, issued_at, updated_at) VALUES
	('cn_on_draft', 'ten_rcr', 'inv_draft', 'cus_rcr', 'CN-1', 'subscription_cancellation', 'draft',
		1500, 1500, true, NULL, '2026-11-15T00:00:00Z'),
	('cn_on_in_flight', 'ten_rcr', 'inv_in_flight', 'cus_rcr', 'CN-2', 'subscription_cancellation', 'draft',
		1500, 1500, true, NULL, '2026-11-15T00:00:00Z'),
	('cn_on_paid', 'ten_rcr', 'inv_paid', 'cus_rcr', 'CN-3', 'subscription_cancellation', 'draft',
		1500, 1500, true, NULL, '2026-11-15T00:00:00Z'),
	('cn_issued', 'ten_rcr', 'inv_paid', 'cus_rcr', 'CN-4', 'subscription_cancellation', 'issued',
		500, 500, false, '2026-11-15T00:00:00Z', '2026-11-15T00:00:00Z'),
	('cn_operator_draft', 'ten_rcr', 'inv_in_flight', 'cus_rcr', 'CN-5', 'order_change', 'draft',
		200, 200, false, NULL, '2026-11-15T00:00:00Z');
`

// TestRemoveCancelRefund_UpAndDown: 00256 voids every credit note still
// waiting to issue, whatever its invoice (a draft, one whose charge is in
// flight, a paid one), stamping voided_at and updated_at, and keeps its
// number and amounts. An issued note and an operator's ordinary draft are
// untouched. Nothing else changes: the invoices' amounts and statuses, the
// credit ledger, and no audit row or event is written. Then the column and
// its index are gone. The Down puts the column back, false on every row,
// with its index; the voided notes stay voided; and Up runs again.
func TestRemoveCancelRefund_UpAndDown(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_remove_cancel_refund")
	ctx := context.Background()
	if err := up(ctx, dsn, filesBefore(t, removeCancelRefundVersion)); err != nil {
		t.Fatalf("Up to before %d: %v", removeCancelRefundVersion, err)
	}
	if err := deadContractExec(ctx, db, removeCancelRefundSeed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const invoices = `SELECT string_agg(concat_ws(' ', id, status, payment_status, subtotal_cents, total_amount_cents,
			amount_due_cents, amount_paid_cents, credits_applied_cents, updated_at), E'\n' ORDER BY id) FROM invoices`
	const ledger = `SELECT string_agg(concat_ws(' ', id, entry_type, amount_cents, balance_after, consumed_cents), E'\n' ORDER BY id)
		FROM customer_credit_ledger`
	const written = `SELECT (SELECT count(*) FROM audit_log) + (SELECT count(*) FROM webhook_outbox)`
	const untouchedNotes = `SELECT string_agg(concat_ws(' ', id, status, issued_at, voided_at, updated_at), E'\n' ORDER BY id)
		FROM credit_notes WHERE id IN ('cn_issued', 'cn_operator_draft')`
	invoicesBefore := noDraftScalar[string](t, db, invoices)
	ledgerBefore := noDraftScalar[string](t, db, ledger)
	writtenBefore := noDraftScalar[int](t, db, written)
	untouchedBefore := noDraftScalar[string](t, db, untouchedNotes)

	if err := up(ctx, dsn, filesBefore(t, removeCancelRefundVersion+1)); err != nil {
		t.Fatalf("Up: %v", err)
	}

	const notes = `SELECT string_agg(concat_ws(' ', id, credit_note_number, status, total_cents,
			(voided_at IS NOT NULL)::text, COALESCE(voided_at = updated_at, false)::text), E'\n' ORDER BY id) FROM credit_notes`
	const wantNotes = `cn_issued CN-4 issued 500 false false
cn_on_draft CN-1 voided 1500 true true
cn_on_in_flight CN-2 voided 1500 true true
cn_on_paid CN-3 voided 1500 true true
cn_operator_draft CN-5 draft 200 false false`
	if got := noDraftScalar[string](t, db, notes); got != wantNotes {
		t.Errorf("after Up, the credit notes are:\n%s\nwant:\n%s", got, wantNotes)
	}
	if got := noDraftScalar[string](t, db, untouchedNotes); got != untouchedBefore {
		t.Errorf("Up changed the issued note or the operator's draft:\nbefore %s\nafter  %s", untouchedBefore, got)
	}
	if got := noDraftScalar[string](t, db, invoices); got != invoicesBefore {
		t.Errorf("Up changed an invoice:\nbefore %s\nafter  %s", invoicesBefore, got)
	}
	if got := noDraftScalar[string](t, db, ledger); got != ledgerBefore {
		t.Errorf("Up changed the credit ledger:\nbefore %s\nafter  %s", ledgerBefore, got)
	}
	if got := noDraftScalar[int](t, db, written); got != writtenBefore {
		t.Errorf("Up wrote %d audit or outbox rows, want none", got-writtenBefore)
	}
	if columnExists(t, db, "credit_notes", "issue_pending") {
		t.Error("after Up, credit_notes.issue_pending still exists")
	}
	if indexExists(t, db, "idx_credit_notes_issue_pending") {
		t.Error("after Up, idx_credit_notes_issue_pending still exists")
	}

	if _, err := down(ctx, dsn, migrationFiles(), removeCancelRefundVersion-1); err != nil {
		t.Fatalf("Down to %d: %v", removeCancelRefundVersion-1, err)
	}
	if !columnExists(t, db, "credit_notes", "issue_pending") || !indexExists(t, db, "idx_credit_notes_issue_pending") {
		t.Fatal("after the Down, credit_notes.issue_pending or its index is missing")
	}
	if n := noDraftScalar[int](t, db, `SELECT count(*) FROM credit_notes WHERE issue_pending`); n != 0 {
		t.Errorf("after the Down, %d credit notes have issue_pending set, want 0: the column comes back false", n)
	}
	if got := noDraftScalar[string](t, db, notes); got != wantNotes {
		t.Errorf("after the Down, the credit notes are not as the Up left them:\n%s", got)
	}

	if err := up(ctx, dsn, migrationFiles()); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
