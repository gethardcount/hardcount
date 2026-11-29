package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// TestE2E_DraftCycleInvoice_FinalizedOnceAtFinalize (#1279): an invoice born
// a draft (its tax pending) sends no invoice.finalized and writes no finalize
// audit row until it is finalized; then it gets exactly one of each, from the
// finalize itself. An engine draft is finalized by the tax retry that
// resolves its tax.
//
// The subscription's first invoice (born finalized) is the control: the same
// queries find its event and its row, so a zero for the draft is the missing
// effect, not a wrong query.
func TestE2E_DraftCycleInvoice_FinalizedOnceAtFinalize(t *testing.T) {
	r := newLagRig(t, "in_advance", false)
	first := r.checkFirstInvoice()
	r.must(http.MethodPost, "/v1/invoices/"+first+"/record-payment", lagP0.Add(time.Hour), map[string]any{"note": "fixture"}, http.StatusOK)
	resolver := &refusingTaxResolver{inner: tax.NewResolver(nil), refuse: true}
	r.srv.BillingEngine.SetTaxProviderResolver(resolver)
	r.run(lagB.Add(time.Hour))
	draft := r.cycleInvoice(r.invoices(), lagB)
	if draft.status != string(domain.InvoiceDraft) {
		t.Fatalf("cycle invoice status = %s, want draft (tax pending)", draft.status)
	}
	if n := r.finalizedEvents(draft.id); n != 0 {
		t.Errorf("draft cycle invoice: %d invoice.finalized events, want 0", n)
	}
	if n := r.finalizeRows(draft.id); n != 0 {
		t.Errorf("draft cycle invoice: %d finalize audit rows, want 0", n)
	}

	resolver.refuse = false
	r.must(http.MethodPost, "/v1/invoices/"+draft.id+"/retry-tax", lagB.Add(2*time.Hour), nil, http.StatusOK)
	if got := flowStr(r.invoice(draft.id), "status"); got != string(domain.InvoiceFinalized) {
		t.Fatalf("cycle invoice status = %s after its tax resolved, want finalized", got)
	}
	if n := r.finalizedEvents(draft.id); n != 1 {
		t.Errorf("after finalize: %d invoice.finalized events, want 1", n)
	}
	if n := r.finalizeRows(draft.id); n != 1 {
		t.Errorf("after finalize: %d finalize audit rows, want 1", n)
	}
}

// checkFirstInvoice checks the control: the subscription's first invoice,
// born finalized by the engine, has its one event and one row. It returns the
// invoice's ID.
func (r *lagRig) checkFirstInvoice() string {
	r.t.Helper()
	var id string
	for _, i := range r.invoices() {
		if i.reason == string(domain.BillingReasonSubscriptionCreate) {
			if id != "" {
				r.t.Fatalf("two subscription_create invoices")
			}
			id = i.id
		}
	}
	if id == "" {
		r.logInvoices(r.invoices())
		r.t.Fatalf("no subscription_create invoice")
	}
	r.wantFinalizedOnce(id, domain.BillingReasonSubscriptionCreate)
	return id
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
// event carrying the invoice's own facts, and exactly one finalize audit row
// naming the billing reason that created it.
func (r *lagRig) wantFinalizedOnce(invoiceID string, reason domain.InvoiceBillingReason) {
	r.t.Helper()
	if n := r.finalizedEvents(invoiceID); n != 1 {
		r.t.Errorf("%s invoice %s: %d invoice.finalized events, want 1", reason, invoiceID, n)
	}
	if n := r.finalizeRows(invoiceID); n != 1 {
		r.t.Errorf("%s invoice %s: %d finalize audit rows, want 1", reason, invoiceID, n)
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
			r.t.Errorf("%s invoice.finalized payload: %v (payload %s)", reason, err, raw)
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
				r.t.Errorf("%s invoice.finalized invoice %s = %v, want %v (payload %s)", reason, k, got[k], v, raw)
			}
		}
	}

	var triggeredBy string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(metadata->>'triggered_by', '') FROM audit_log
		WHERE action = 'finalize' AND resource_type = 'invoice' AND resource_id = $1 ORDER BY created_at LIMIT 1`, invoiceID).Scan(&triggeredBy)
	if err == nil && triggeredBy != string(reason) {
		r.t.Errorf("finalize audit row for %s: triggered_by = %q, want %q", invoiceID, triggeredBy, reason)
	}
}
