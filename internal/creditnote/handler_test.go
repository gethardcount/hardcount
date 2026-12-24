package creditnote

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gethardcount/hardcount/internal/auth"
	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/testutil/pdftest"
	"github.com/gethardcount/hardcount/internal/testutil/testparts"
)

// A credit note prints its invoice's reverse-charge sentence, decided from the
// invoice's parties and lines, not the note's own: here the note's seller copy
// is Irish, and the invoice's seller, or one of its lines, is Indian.
func TestCreditNotePDF_ReverseChargeInItsInvoicesWords(t *testing.T) {
	const gst = "Tax payable on reverse charge basis: YES — recipient is liable to pay GST under section 9(3)/9(4) of the CGST Act."
	rc := domain.Invoice{InvoiceNumber: "HC-202604-0099", Currency: "INR", TaxFacts: domain.TaxFacts{TaxReverseCharge: true}}
	indianSeller := rc
	indianSeller.SupplierSnapshot = &domain.DocumentSupplier{Name: "Seller India Pvt Ltd", Country: "IN"}
	for _, c := range []struct {
		name     string
		invoices cnStaticInvoices
	}{
		{"the invoice's seller is in India", cnStaticInvoices{inv: indianSeller}},
		{"a line of the invoice was taxed in India", cnStaticInvoices{inv: rc, lines: []domain.InvoiceLineItem{{TaxJurisdiction: "IN-MH"}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := testparts.Fill(NewHandler(nil, HandlerDeps{
				Customers: cnStaticCustomers{cust: domain.Customer{DisplayName: "Acme Corp"}},
				Settings:  cnStaticSettings{ts: domain.TenantSettings{CompanyName: "Seller Ltd", CompanyCountry: "IE"}},
				Invoices:  c.invoices,
			}))
			cn, items := longCreditNote(2, domain.CreditNoteIssued)
			cn.SupplierSnapshot = &domain.DocumentSupplier{Name: "Seller Ltd", Country: "IE"}
			bt, ci, orig, err := h.assemblePDFContext(context.Background(), "t1", cn)
			if err != nil {
				t.Fatalf("assemble: %v", err)
			}
			out, err := RenderPDF(context.Background(), cn, items, orig, bt, ci)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			found := false
			for _, p := range pdftest.Read(t, out) {
				found = found || p.Has(gst)
			}
			if !found {
				t.Errorf("credit note does not print its invoice's GST sentence %q", gst)
			}
		})
	}
}

// A failed read of a credit note's invoice refuses the note's PDF: printed
// without it, the note would carry no invoice date or tax. The download and
// the email answer 500, and nothing is sent.
func TestCreditNotePDF_FailedInvoiceReadIs500(t *testing.T) {
	store := newMemStore()
	cn, err := store.insert(context.Background(), "t1", domain.CreditNote{
		InvoiceID: "inv_1", CustomerID: "cus_1", CreditNoteNumber: "CN-1",
		Status: domain.CreditNoteIssued, Reason: "duplicate", SubtotalCents: 5400,
		TotalCents: 5400, Currency: "USD", RefundStatus: domain.RefundNone,
	})
	if err != nil {
		t.Fatalf("seed CN: %v", err)
	}
	sender := &cnCapturingSender{}
	h := testparts.Fill(NewHandler(testparts.Fill(NewService(store, nil, nil, nil)), HandlerDeps{
		Customers: cnStaticCustomers{cust: domain.Customer{ID: "cus_1", Email: "ap@acme.test"}},
		Invoices:  cnStaticInvoices{err: errors.New("connection reset")},
	}))
	h.SetEmailSender(sender)
	h.SetEmailConfigured(true)

	req := httptest.NewRequest(http.MethodGet, "/v1/credit-notes/"+cn.ID+"/pdf", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", cn.ID)
	req = req.WithContext(context.WithValue(auth.WithTenantID(req.Context(), "t1"), chi.RouteCtxKey, rctx))
	rr := httptest.NewRecorder()
	h.downloadPDF(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("download: status %d, want 500", rr.Code)
	}

	if rr := cnSendReq(t, h, cn.ID, `{"email":"ap@acme.test"}`); rr.Code != http.StatusInternalServerError || sender.called {
		t.Errorf("email: status %d, sent %v; want 500 and nothing sent", rr.Code, sender.called)
	}
}
