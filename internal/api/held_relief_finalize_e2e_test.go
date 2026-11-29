package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// TestE2E_HeldReliefIssuesAtFinalize: a relief note on a draft invoice is held
// until the invoice is finalized (creditnote issueHeld), and finalizing the
// draft issues it on the finalize transaction, so the invoice owes the rest
// the moment it is finalized, and that is what a charge takes.
//
// Collection is paused with keep_as_draft, so the Oct 1 renewal ($50.00 for
// 5 seats) stays a draft. A cancel on Oct 21 owes 11 of October's 31 days:
// $17.74 (5 x $10 x 11/31).
func TestE2E_HeldReliefIssuesAtFinalize(t *testing.T) {
	r := newSeatRig(t, ocP0, 5)
	r.pay(r.baseID, ocP0.Add(time.Hour))
	r.must(http.MethodPut, "/v1/subscriptions/"+r.subID+"/pause-collection", ocP0.AddDate(0, 0, 1),
		map[string]any{"behavior": "keep_as_draft"}, http.StatusOK)
	oct1 := ocP0.AddDate(0, 1, 0)
	r.run(oct1.Add(time.Minute))
	renewal := r.cycleInvoice(r.invoices(), oct1)
	if renewal.status != string(domain.InvoiceDraft) {
		t.Fatalf("renewal status = %s, want draft", renewal.status)
	}
	r.cancelNow(oct1.AddDate(0, 0, 20))
	if due := flowInt(r.invoice(renewal.id), "amount_due_cents"); due != 5000 {
		t.Fatalf("draft has %dc due before finalize, want 5000c (the note is held)", due)
	}
	if bal := r.creditBalance(); bal != 0 {
		t.Fatalf("balance = %dc before finalize, want 0c (the note is held)", bal)
	}

	r.must(http.MethodPost, "/v1/invoices/"+renewal.id+"/finalize", oct1.AddDate(0, 0, 21), nil, http.StatusOK)

	inv := r.invoice(renewal.id)
	if st := flowStr(inv, "status"); st != string(domain.InvoiceFinalized) {
		t.Fatalf("status = %s, want finalized", st)
	}
	if due := flowInt(inv, "amount_due_cents"); due != 3226 {
		t.Errorf("finalized invoice owes %dc, want 3226c (5000 - the 1774 relief)", due)
	}
	if got := r.issuedCreditNoteCentsOn(renewal.id); got != 1774 {
		t.Errorf("issued credit notes on the invoice = %dc, want 1774c", got)
	}
	if bal := r.creditBalance(); bal != 0 {
		t.Errorf("balance = %dc, want 0c (the relief came off the invoice, not to credit)", bal)
	}
}

// issuedCreditNoteCentsOn sums the invoice's issued credit notes.
func (r *seatRig) issuedCreditNoteCentsOn(invID string) int64 {
	r.t.Helper()
	tx, err := r.db.BeginTx(context.Background(), postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)
	var sum int64
	if err := tx.QueryRowContext(context.Background(),
		`SELECT COALESCE(SUM(total_cents), 0) FROM credit_notes WHERE invoice_id = $1 AND status = 'issued'`, invID).Scan(&sum); err != nil {
		r.t.Fatalf("sum issued credit notes: %v", err)
	}
	return sum
}
