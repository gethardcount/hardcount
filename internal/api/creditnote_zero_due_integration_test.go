package api

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/customer"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/platform/clock"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/testutil"
)

// An operator waives an invoice whose card payment failed with a credit note
// for what is due (G3, loops review 2026-10-19). The note marks the invoice
// paid, and the invoice's activity names the credit note on its paid row,
// with the API key that issued it as the actor (review of #1306).
//
// Mutation seam: drop marked_invoice_paid from the credit_note.issued audit
// row → the paid row no longer links the note.
func TestCreditNoteToZero_PaidRowNamesTheNote(t *testing.T) {
	db := testutil.SetupTestDB(t)
	ctx, cancel := context.WithTimeout(postgres.WithLivemode(context.Background(), false), 60*time.Second)
	defer cancel()
	srv := NewServer(db, clock.Real(), nil)
	tenantID := testutil.CreateTestTenant(t, db, "CN Zero Due Activity")
	cust, err := customer.NewPostgresStore(db).Create(ctx, tenantID, domain.Customer{
		ExternalID: "ext_waived", DisplayName: "Waived", Email: "ap@waived.test",
	})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	now := time.Now().UTC()
	inv, err := invoice.NewPostgresStore(db).CreateWithLineItems(ctx, tenantID, domain.Invoice{
		CustomerID: cust.ID, InvoiceNumber: "INV-G3-WAIVED", Status: domain.InvoiceFinalized, PaymentStatus: domain.PaymentFailed,
		Currency: "USD", SubtotalCents: 5000, TotalAmountCents: 5000, AmountDueCents: 5000,
		BillingPeriodStart: now.Add(-30 * 24 * time.Hour), BillingPeriodEnd: now, IssuedAt: &now,
	}, nil)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()
	key := createAPIKeyWithMode(t, db, tenantID, false)
	call := func(method, path string, req flowReq) flowResp {
		t.Helper()
		req.bearer = key
		return flowDo(t, ts, method, path, req)
	}
	cn := call("POST", "/v1/credit-notes", flowReq{body: map[string]any{
		"invoice_id": inv.ID, "reason": "Waived", "auto_issue": true,
		"lines": []map[string]any{{"description": "Waived", "quantity": 1, "unit_amount_cents": inv.AmountDueCents}},
	}}).want(t, 201, "waive the invoice").body
	number := flowStr(cn, "credit_note_number")

	events := flowList(call("GET", "/v1/invoices/"+inv.ID+"/payment-timeline", flowReq{}).want(t, 200, "timeline").body, "events")
	var paid map[string]any
	var kinds []string
	for _, l := range linesOf(t, events) {
		kinds = append(kinds, fmt.Sprint(l["kind"]))
		if l["kind"] == "invoice.paid" {
			paid = l
		}
	}
	if paid == nil {
		t.Fatalf("no invoice.paid row on the waived invoice's activity")
	}
	// One request issues the note and marks the invoice paid, at one instant.
	if n, p := slices.Index(kinds, "credit_note.issued"), slices.Index(kinds, "invoice.paid"); n < 0 || n > p {
		t.Errorf("activity order %v: want the credit note before the paid row it caused", kinds)
	}
	var links []string
	detail, _ := paid["detail"].([]any)
	for _, s := range detail {
		parts, _ := s.([]any)
		for _, p := range parts {
			pm, _ := p.(map[string]any)
			if link, ok := pm["link"].(map[string]any); ok {
				links = append(links, fmt.Sprint(link["label"]))
			}
		}
	}
	if len(links) != 1 || links[0] != number {
		t.Errorf("paid row links %v, want the credit note %s", links, number)
	}
	if a, _ := paid["actor"].(map[string]any); a["kind"] != "api_key" {
		t.Errorf("paid row actor %v, want the API key that issued the note", paid["actor"])
	}
}
