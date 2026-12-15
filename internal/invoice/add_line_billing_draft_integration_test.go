package invoice

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
)

// TestAddLineItem_RefusedOnBillingDraft: POST /v1/invoices/{id}/line-items
// adds lines only to an invoice the operator made. A draft billing made for a
// subscription (one whose tax could not be worked out yet) is finalized with
// the tax billing gave it, so a line added to it went out untaxed: 5000 + 10%
// tax, plus a 2000 line, finalized at tax 500 instead of 700. Now the add
// answers 409 invoice_not_manual and the draft is unchanged; one-off drafts
// still take lines.
//
// Mutation: drop the billing-reason check from AddLineItemAtomicAudited, and
// every billing draft takes the line (201) and its subtotal moves.
func TestAddLineItem_RefusedOnBillingDraft(t *testing.T) {
	r := newSnapRig(t, "Add Line Billing Draft")
	routes := NewHandler(r.svc, r.customers, r.settings, HandlerDeps{}).Routes()
	add := func(t *testing.T, id string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(AddLineItemInput{Description: "Extra seat", Quantity: 1, UnitAmountCents: 2000})
		req := httptest.NewRequest(http.MethodPost, "/"+id+"/line-items", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		ctx := auth.WithTenantID(postgres.WithLivemode(req.Context(), false), r.tenantID)
		rr := httptest.NewRecorder()
		routes.ServeHTTP(rr, req.WithContext(ctx))
		return rr
	}
	draft := func(t *testing.T, num string, reason domain.InvoiceBillingReason) domain.Invoice {
		t.Helper()
		p := r.protoInvoice(num, domain.InvoiceDraft, reason)
		p.TaxRate = 10
		p.TaxAmountCents = 500
		p.TotalAmountCents = 5500
		p.AmountDueCents = 5500
		d, err := r.store.CreateWithLineItems(r.ctx, r.tenantID, p, []domain.InvoiceLineItem{{
			LineType: domain.LineTypeBaseFee, Description: "Pro - base fee", Quantity: 1, UnitAmountCents: 5000,
			AmountCents: 5000, TaxRate: 10, TaxAmountCents: 500, TotalAmountCents: 5500, Currency: "EUR",
		}})
		if err != nil {
			t.Fatalf("create %s draft: %v", reason, err)
		}
		return d
	}

	for _, reason := range []domain.InvoiceBillingReason{
		domain.BillingReasonSubscriptionCycle, domain.BillingReasonSubscriptionCreate,
		domain.BillingReasonSubscriptionUpdate, domain.BillingReasonSubscriptionCancel,
		domain.BillingReasonThreshold,
	} {
		t.Run(string(reason)+" draft: refused", func(t *testing.T) {
			d := draft(t, "ALB-"+string(reason), reason)
			rr := add(t, d.ID)
			if rr.Code != http.StatusConflict {
				t.Fatalf("status = %d, body=%s; want 409", rr.Code, rr.Body.String())
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body.Error.Code != "invoice_not_manual" {
				t.Errorf("error code = %q (decode err %v), body=%s; want invoice_not_manual", body.Error.Code, err, rr.Body.String())
			}
			after, err := r.store.Get(r.ctx, r.tenantID, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			lines, err := r.store.ListLineItems(r.ctx, r.tenantID, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(lines) != 1 || after.SubtotalCents != 5000 || after.TotalAmountCents != 5500 {
				t.Errorf("draft changed: %d lines, subtotal %d, total %d; want 1, 5000, 5500", len(lines), after.SubtotalCents, after.TotalAmountCents)
			}
		})
	}

	for _, reason := range []domain.InvoiceBillingReason{domain.BillingReasonManual, ""} {
		t.Run("one-off draft ("+string(reason)+"): accepted", func(t *testing.T) {
			d := draft(t, "ALB-OK-"+string(reason), reason)
			if rr := add(t, d.ID); rr.Code != http.StatusCreated {
				t.Fatalf("status = %d, body=%s; want 201", rr.Code, rr.Body.String())
			}
			after, err := r.store.Get(r.ctx, r.tenantID, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if after.SubtotalCents != 7000 {
				t.Errorf("subtotal = %d, want 7000", after.SubtotalCents)
			}
		})
	}
}

// A manual draft that sold credit before v0.11.0 (one commit line, reason
// manual) can still be open after an upgrade from v0.10.0. It takes no other
// line: the add is refused and the draft keeps its one line.
//
// Mutation: drop the commit-line EXISTS check from AddLineItemAtomicAudited,
// and the line is added beside the commit line.
func TestAddLineItem_RefusedBesideAnOldCommitLine(t *testing.T) {
	r := newSnapRig(t, "Add Line Old Commit Draft")
	p := r.protoInvoice("", domain.InvoiceDraft, domain.BillingReasonTopup)
	credit := int64(5000)
	d, err := r.store.CreateWithLineItems(r.ctx, r.tenantID, p, []domain.InvoiceLineItem{{
		LineType: domain.LineTypeAddOn, Description: "Prepaid credit", Quantity: 1, UnitAmountCents: 5000,
		AmountCents: 5000, TotalAmountCents: 5000, Currency: "EUR", CommitGrantedCents: &credit,
	}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// Raw SQL: no release since v0.11.0 writes this shape. Before it, credit
	// was sold on a manual draft, numbered at create
	// (invoices_invoice_number_check needs the number).
	tx, err := r.db.BeginTx(r.ctx, postgres.TxTenant, r.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Rollback(tx)
	if _, err := tx.ExecContext(r.ctx, `UPDATE invoices SET billing_reason = 'manual', invoice_number = 'ALB-OLD-1' WHERE id = $1`, d.ID); err != nil {
		t.Fatalf("seed old shape: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	_, _, err = r.store.AddLineItemAtomicAudited(r.ctx, r.tenantID, d.ID, domain.InvoiceLineItem{
		LineType: domain.LineTypeBaseFee, Description: "Extra seat", Quantity: 1, UnitAmountCents: 2000,
		AmountCents: 2000, TotalAmountCents: 2000,
	}, nil)
	if !errors.Is(err, errs.ErrValidation) || errs.Field(err) != "commit_granted_cents" {
		t.Fatalf("add beside the commit line: err %v; want the commit-line-alone refusal", err)
	}
	if lines, err := r.store.ListLineItems(r.ctx, r.tenantID, d.ID); err != nil || len(lines) != 1 {
		t.Errorf("draft has %d lines (err %v), want 1", len(lines), err)
	}
}
