package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// downTaxProvider serves the tenant's tax provider, whose calculations fail
// while down is set.
type downTaxProvider struct {
	inner *tax.Resolver
	tax.Provider
	down bool
}

func (p *downTaxProvider) Resolve(ctx context.Context, ts domain.TenantSettings) (tax.Provider, error) {
	var err error
	p.Provider, err = p.inner.Resolve(ctx, ts)
	return p, err
}

func (p *downTaxProvider) Calculate(ctx context.Context, req tax.Request) (*tax.Result, error) {
	if p.down {
		return nil, errors.New("tax provider: 503 service unavailable")
	}
	return p.Provider.Calculate(ctx, req)
}

// A finalize whose tax provider is down answers 503 with the reason, and
// leaves no invoice.finalized event and no finalize audit row. Sent again once
// the provider is back, it issues the invoice, with exactly one of each.
func TestE2E_FinalizeWithTheTaxProviderDown(t *testing.T) {
	r := newTaxFlagRig(t, false)
	provider := &downTaxProvider{inner: tax.NewResolver(nil), down: true}
	r.srv.BillingEngine.SetTaxProviderResolver(provider)
	inv := r.must(http.MethodPost, "/v1/invoices", lagP0, map[string]any{
		"customer_id": r.custID,
		"line_items":  []map[string]any{{"description": "setup", "quantity": 1, "unit_amount_cents": 3000}},
	}, http.StatusCreated)
	id := inv["id"].(string)
	refused := r.must(http.MethodPost, "/v1/invoices/"+id+"/finalize", lagP0, nil, http.StatusServiceUnavailable)
	if e, _ := refused["error"].(map[string]any); e["code"] != "tax_provider_outage" {
		t.Errorf("finalize refused with %v, want code tax_provider_outage", refused["error"])
	}
	if got := r.invoice(id)["status"]; got != string(domain.InvoiceDraft) {
		t.Errorf("status %v after the refusal, want draft", got)
	}
	if n, m := r.finalizedEvents(id), r.finalizeRows(id); n != 0 || m != 0 {
		t.Errorf("refused finalize: %d invoice.finalized events and %d audit rows, want none", n, m)
	}

	provider.down = false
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
