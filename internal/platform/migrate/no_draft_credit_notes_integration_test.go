package migrate

import (
	"context"
	"strings"
	"testing"
)

// noDraftNotesVersion is 00281_no_draft_credit_notes.sql.
const noDraftNotesVersion = 281

// The upgrade stops while a draft credit note exists, names each draft, says
// which one's card refund already went out, and changes nothing; the note's
// query lists the same drafts. Once the operator has issued or voided them,
// it runs. Down changes nothing and Up runs again.
func TestNoDraftCreditNotes_StopsWhileADraftExists(t *testing.T) {
	dsn, db := scratchDB(t, "hardcount_test_no_draft_credit_notes")
	ctx := context.Background()
	files := filesBefore(t, noDraftNotesVersion+1)
	if err := up(ctx, dsn, filesBefore(t, noDraftNotesVersion)); err != nil {
		t.Fatalf("Up to the file before: %v", err)
	}
	execBypass(t, db, `
INSERT INTO tenants (id, name, status) VALUES ('ten_n', 'Notes', 'active');
INSERT INTO customers (id, tenant_id, external_id, display_name) VALUES ('cus_n', 'ten_n', 'nina', 'Nina');
INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, billing_reason, status, payment_status, currency,
                      subtotal_cents, total_amount_cents, amount_due_cents, billing_period_start, billing_period_end, issued_at) VALUES
 ('inv_n', 'ten_n', 'cus_n', 'N-1', 'manual', 'paid', 'succeeded', 'USD', 5000, 5000, 0, '2026-11-01Z', '2026-11-01Z', '2026-11-01Z');
INSERT INTO credit_notes (id, tenant_id, invoice_id, customer_id, credit_note_number, status, reason, total_cents,
                          refund_amount_cents, refund_status, stripe_refund_id) VALUES
 ('cn_draft', 'ten_n', 'inv_n', 'cus_n', 'CN-1', 'draft', 'goodwill', 1000, 0, 'none', NULL),
 ('cn_refunded', 'ten_n', 'inv_n', 'cus_n', 'CN-2', 'draft', 'refund', 2000, 2000, 'succeeded', 're_out'),
 ('cn_issued', 'ten_n', 'inv_n', 'cus_n', 'CN-3', 'issued', 'refund', 500, 500, 'succeeded', 're_done'),
 ('cn_voided', 'ten_n', 'inv_n', 'cus_n', 'CN-4', 'voided', 'mistake', 500, 0, 'none', NULL);`)

	listed := noteBlock(t, "00281", "**Before you upgrade, run this query,**")
	if got := onePlanScalar[string](t, db, `SELECT string_agg(credit_note_number, ' ' ORDER BY credit_note_number) FROM (`+listed+`) n`); got != "CN-1 CN-2" {
		t.Errorf("the note's query lists %q, want CN-1 CN-2", got)
	}

	err := up(ctx, dsn, files)
	if err == nil {
		t.Fatal("Up ran with two draft credit notes")
	}
	for _, want := range []string{"credit note CN-1 (cn_draft) on invoice N-1, 1000 cents USD\n", "credit note CN-2 (cn_refunded) on invoice N-1, 2000 cents USD, its card refund already went out: issue it"} {
		if !strings.Contains(err.Error()+"\n", want) {
			t.Errorf("Up's error does not name %q:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "CN-3") || strings.Contains(err.Error(), "CN-4") {
		t.Errorf("Up's error names a note that is not a draft:\n%v", err)
	}

	// The operator issues one draft and voids the other, as on v0.12.0.
	execBypass(t, db, `UPDATE credit_notes SET status = 'issued', issued_at = now() WHERE id = 'cn_refunded';
UPDATE credit_notes SET status = 'voided', voided_at = now() WHERE id = 'cn_draft';`)
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up with no draft: %v", err)
	}
	if _, err := down(ctx, dsn, files, noDraftNotesVersion-1); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if err := up(ctx, dsn, files); err != nil {
		t.Fatalf("Up again: %v", err)
	}
}
