package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// TestE2E_PendingTaxInvoice_FinalizedOnceAtFinalize (#1279): a draft whose
// finalize found its tax pending sends no invoice.finalized and writes no
// finalize audit row. Once its tax is retried and it is finalized, it has
// exactly one of each, from that finalize.
func TestE2E_PendingTaxInvoice_FinalizedOnceAtFinalize(t *testing.T) {
	r := newTaxFlagRig(t, false)
	id, resolver := r.pendingManualInvoice()
	if n := r.finalizedEvents(id); n != 0 {
		t.Errorf("refused finalize: %d invoice.finalized events, want 0", n)
	}
	if n := r.finalizeRows(id); n != 0 {
		t.Errorf("refused finalize: %d finalize audit rows, want 0", n)
	}

	resolver.refuse = false
	r.must(http.MethodPost, "/v1/invoices/"+id+"/retry-tax", lagP0, nil, http.StatusOK)
	r.must(http.MethodPost, "/v1/invoices/"+id+"/finalize", lagP0, nil, http.StatusOK)
	r.wantFinalizedOnce(id)
}

func (r *lagRig) finalizedEvents(invoiceID string) int {
	r.t.Helper()
	return flowCount(r.t, r.db, `SELECT count(*) FROM webhook_outbox WHERE event_type = 'invoice.finalized' AND payload->'invoice'->>'id' = $1`, invoiceID)
}

func (r *lagRig) finalizeRows(invoiceID string) int {
	r.t.Helper()
	return flowCount(r.t, r.db, `SELECT count(*) FROM audit_log WHERE action = 'finalize' AND resource_type = 'invoice' AND resource_id = $1`, invoiceID)
}

// wantFinalizedOnce checks that invoiceID has exactly one invoice.finalized
// event carrying the invoice's own facts, and exactly one finalize audit row.
func (r *lagRig) wantFinalizedOnce(invoiceID string) {
	r.t.Helper()
	if n := r.finalizedEvents(invoiceID); n != 1 {
		r.t.Errorf("invoice %s: %d invoice.finalized events, want 1", invoiceID, n)
	}
	if n := r.finalizeRows(invoiceID); n != 1 {
		r.t.Errorf("invoice %s: %d finalize audit rows, want 1", invoiceID, n)
	}

	ctx := context.Background()
	tx, err := r.db.BeginTx(ctx, postgres.TxBypass, "")
	if err != nil {
		r.t.Fatalf("begin: %v", err)
	}
	defer postgres.Rollback(tx)

	var number, customerID, currency string
	var total, due, credited int64
	if err := tx.QueryRowContext(ctx, `SELECT invoice_number, customer_id, currency, total_amount_cents, amount_due_cents, credits_applied_cents
		FROM invoices WHERE id = $1`, invoiceID).Scan(&number, &customerID, &currency, &total, &due, &credited); err != nil {
		r.t.Fatalf("read invoice %s: %v", invoiceID, err)
	}

	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT payload FROM webhook_outbox
		WHERE event_type = 'invoice.finalized' AND payload->'invoice'->>'id' = $1 ORDER BY created_at LIMIT 1`, invoiceID).Scan(&raw)
	if err == nil {
		var p map[string]any
		if err := json.Unmarshal(raw, &p); err != nil {
			r.t.Fatalf("decode payload: %v", err)
		}
		// The event carries the invoice and nothing beside it (ADR-131).
		if err := domain.CheckWebhookData(domain.EventInvoiceFinalized, p); err != nil {
			r.t.Errorf("invoice.finalized payload: %v (payload %s)", err, raw)
		}
		got, _ := p[domain.WebhookResourceInvoice].(map[string]any)
		want := map[string]any{
			"id": invoiceID, "invoice_number": number, "customer_id": customerID,
			"status": "finalized", "payment_status": "pending",
			"total_amount_cents": float64(total), "amount_due_cents": float64(due),
			"credits_applied_cents": float64(credited), "currency": currency,
		}
		for k, v := range want {
			if got[k] != v {
				r.t.Errorf("invoice.finalized invoice %s = %v, want %v (payload %s)", k, got[k], v, raw)
			}
		}
	}

}
