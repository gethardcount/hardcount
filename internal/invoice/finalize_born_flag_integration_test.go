package invoice

import (
	"encoding/json"
	"testing"

	"github.com/gethardcount/hardcount/internal/audit"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// TestFinalizeAuditRow_ServiceFinalizeIsNotBornFinalized is the negative
// half of P-1 (ADR-128): the finalize audit row of an invoice that was a
// draft first never carries born_finalized. Service.Finalize is that row's
// only writer. The engine's rows for invoices created finalized carry
// the flag (TestActivityDates_BornFinalized in internal/api).
func TestFinalizeAuditRow_ServiceFinalizeIsNotBornFinalized(t *testing.T) {
	r := newSnapRig(t, "Born Finalized Negative Corp")
	r.svc.SetAuditLogger(audit.NewLogger(r.db))

	draft, err := testutil.CreateInvoice(r.ctx, r.store, r.tenantID, r.protoInvoice("P1-DRAFT", domain.InvoiceDraft, domain.BillingReasonManual),
		[]domain.InvoiceLineItem{{LineType: domain.LineTypeAddOn, Description: "Setup", Quantity: 1, UnitAmountCents: 100, AmountCents: 100, TotalAmountCents: 100}})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	if _, err := r.svc.Finalize(r.ctx, r.tenantID, draft.ID); err != nil {
		t.Fatalf("operator finalize: %v", err)
	}

	rows, err := testutil.AdminPool(t).Query(`SELECT metadata FROM audit_log WHERE resource_type = 'invoice' AND resource_id = $1 AND action = $2`, draft.ID, domain.AuditActionFinalize)
	if err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	var metas []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan: %v", err)
		}
		m := map[string]any{}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("metadata %s: %v", raw, err)
		}
		metas = append(metas, m)
	}
	_ = rows.Close()
	if len(metas) != 1 {
		t.Fatalf("%d finalize rows, want 1", len(metas))
	}
	if v, ok := metas[0]["born_finalized"]; ok {
		t.Errorf("finalize row carries born_finalized=%v; the invoice was a draft first", v)
	}
}
