package doctor_test

import (
	"maps"
	"testing"

	"github.com/gethardcount/hardcount/internal/doctor"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// The checks that compare an invoice with its lines, an invoice's credit with
// the ledger, and a credit note with its grant each list the seeded bad row
// and none of the legal ones beside it. The rows are written directly,
// because no writer makes the bad ones.
func TestDoctor_InvoiceLinesCreditAndNoteGrants(t *testing.T) {
	db := testutil.SetupTestDB(t)
	admin := testutil.AdminPool(t)
	tenantID := testutil.CreateTestTenant(t, db, "Doctor Invoice Money")
	seed := func(q string, args ...any) {
		t.Helper()
		tx, err := admin.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatalf("seed begin: %v", err)
		}
		defer postgres.Rollback(tx)
		if _, err := tx.Exec(`SELECT set_config('app.livemode', 'on', true)`); err != nil {
			t.Fatalf("set livemode: %v", err)
		}
		if _, err := tx.Exec(q, append([]any{tenantID}, args...)...); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("seed commit: %v", err)
		}
	}
	seed(`INSERT INTO customers (id, tenant_id, external_id, display_name, email) VALUES ('cus_im', $1, 'im', 'IM', '')`)
	// Each invoice has a subtotal of 5000, one line of `line`, and `applied`
	// in credits.
	invoice := func(id, status string, line, applied int64) {
		t.Helper()
		seed(`INSERT INTO invoices (id, tenant_id, customer_id, invoice_number, status, currency, subtotal_cents,
				total_amount_cents, amount_due_cents, credits_applied_cents, billing_period_start, billing_period_end)
			VALUES ($2, $1, 'cus_im', NULLIF($2, 'im_draft'), $3, 'USD', 5000, 5000, 5000 - $4::bigint, $4, now(), now())`, id, status, applied)
		seed(`INSERT INTO invoice_line_items (tenant_id, invoice_id, line_type, description, amount_cents)
			VALUES ($1, $2, 'usage', 'Calls', $3)`, id, line)
	}
	ledger := func(invoiceID, typ string, amount int64, noteID, voidedID string) {
		t.Helper()
		seed(`INSERT INTO customer_credit_ledger (tenant_id, customer_id, entry_type, amount_cents, balance_after, description,
				currency, invoice_id, source_credit_note_id, source_invoice_reversal_id)
			VALUES ($1, 'cus_im', $2, $3, 0, 'seed', 'USD', $4, NULLIF($5, ''), NULLIF($6, ''))`, typ, amount, invoiceID, noteID, voidedID)
	}
	note := func(id, invoiceID string, credit int64) {
		t.Helper()
		seed(`INSERT INTO credit_notes (id, tenant_id, invoice_id, customer_id, credit_note_number, reason, status, issued_at,
				subtotal_cents, total_cents, credit_amount_cents, currency)
			VALUES ($2, $1, $3, 'cus_im', $2, 'order_change', 'issued', now(), 1000, 1000, $4, 'USD')`, id, invoiceID, credit)
	}

	invoice("im_draft", "draft", 4000, 0) // a draft may still change
	// Tax included: the line keeps the price entered, the subtotal is the net.
	invoice("im_inclusive", "finalized", 5900, 0)
	seed(`UPDATE invoices SET tax_inclusive = true, tax_amount_cents = 900, total_amount_cents = 5900, amount_due_cents = 5900
		WHERE tenant_id = $1 AND id = 'im_inclusive'`)
	invoice("im_bad_lines", "finalized", 4000, 0)
	invoice("im_bad_credit", "finalized", 5000, 2000)
	ledger("im_bad_credit", "usage", -1500, "", "")
	// Voided: the credit went back, and the invoice still says it was applied.
	invoice("im_void", "voided", 5000, 2000)
	ledger("im_void", "usage", -2000, "", "")
	ledger("im_void", "grant", 2000, "", "im_void")
	// A note on an unpaid invoice took 1000 of its credit back off it.
	invoice("im_note_unpaid", "finalized", 5000, 1000)
	note("im_cn_unpaid", "im_note_unpaid", 0)
	ledger("im_note_unpaid", "usage", -2000, "", "")
	ledger("im_note_unpaid", "grant", 1000, "im_cn_unpaid", "")
	// A note on a paid invoice added 1000 to the balance.
	invoice("im_note_paid", "paid", 5000, 2000)
	note("im_cn_paid", "im_note_paid", 1000)
	ledger("im_note_paid", "usage", -2000, "", "")
	ledger("im_note_paid", "grant", 1000, "im_cn_paid", "")
	note("im_cn_bad", "im_note_paid", 1000)

	want := map[string]string{
		"invoice_lines_sum_to_subtotal": "im_bad_lines",
		"invoice_credits_match_ledger":  "im_bad_credit",
		"cn_credit_has_its_grant":       "im_cn_bad",
	}
	res := doctor.Run(t.Context(), admin, doctor.Checks)
	for _, e := range res.Errors {
		t.Errorf("check failed to run: %v", e)
	}
	got := map[string]string{}
	for _, v := range res.Violations {
		if _, ours := want[v.Check.Name]; ours {
			got[v.Check.Name] += v.RowID
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("flagged %v, want %v", got, want)
	}
}
