package billing_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/testutil"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/invoice"
	"github.com/gethardcount/hardcount/internal/tax"
)

// downTax is a tax provider that is down.
type downTax struct{ tax.Provider }

func (downTax) Calculate(context.Context, tax.Request) (*tax.Result, error) {
	return nil, errors.New("tax provider is down")
}

// secondRequestComputer runs second once, right after Finalize's tax is
// saved and before Finalize issues the invoice.
type secondRequestComputer struct {
	invoice.TaxComputer
	second func()
}

func (r *secondRequestComputer) ComputeTaxForInvoice(ctx context.Context, tenantID, invoiceID string) (domain.Invoice, error) {
	inv, err := r.TaxComputer.ComputeTaxForInvoice(ctx, tenantID, invoiceID)
	if f := r.second; f != nil {
		r.second = nil
		f()
	}
	return inv, err
}

func (r *oneTxRig) manualDraft(num string) domain.Invoice {
	r.t.Helper()
	d, err := testutil.CreateInvoice(r.ctx, r.store, r.tenantID, domain.Invoice{
		CustomerID: r.custID, InvoiceNumber: num, Status: domain.InvoiceDraft, PaymentStatus: domain.PaymentPending,
		BillingReason: domain.BillingReasonManual, Currency: "USD", BillingTimezone: "UTC",
		SubtotalCents: 10000, TotalAmountCents: 10000, AmountDueCents: 10000,
		BillingPeriodStart: time.Now().UTC(), BillingPeriodEnd: time.Now().UTC(),
	}, []domain.InvoiceLineItem{{
		LineType: domain.LineTypeAddOn, Description: "Setup", Quantity: 1,
		UnitAmountCents: 10000, AmountCents: 10000, TotalAmountCents: 10000,
	}})
	if err != nil {
		r.t.Fatalf("create draft: %v", err)
	}
	return d
}

// Two finalizes of one manual draft run at once. The first has saved its tax
// when the second's calculation fails and saves pending over it. Both are
// refused and the invoice stays a draft. Finalize sent again, with the
// provider back, finalizes it with its tax.
func TestFinalize_TaxWentPendingDuringIt_StaysADraft(t *testing.T) {
	r := newOneTxRig(t, "Finalize Tax Race")
	inv := r.manualDraft("FIN-TAX-RACE")
	working := r.tax.Provider
	var secondErr error
	r.svc.SetTaxComputer(&secondRequestComputer{TaxComputer: r.engine, second: func() {
		r.tax.Provider = downTax{working}
		_, secondErr = r.svc.Finalize(r.ctx, r.tenantID, inv.ID)
		r.tax.Provider = working
	}})

	_, first := r.svc.Finalize(r.ctx, r.tenantID, inv.ID)
	got, err := r.store.Get(r.ctx, r.tenantID, inv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(secondErr, errs.ErrInvalidState) {
		t.Fatalf("second finalize: %v, want it refused for its pending tax", secondErr)
	}
	if !errors.Is(first, errs.ErrInvalidState) {
		t.Errorf("first finalize: %v, want it refused: its tax was replaced by pending", first)
	}
	if got.Status != domain.InvoiceDraft {
		t.Errorf("the invoice is %s with tax %s, want a draft", got.Status, got.TaxStatus)
	}

	final, err := r.svc.Finalize(r.ctx, r.tenantID, inv.ID)
	if err != nil {
		t.Fatalf("finalize again: %v", err)
	}
	if final.Status != domain.InvoiceFinalized || final.TaxStatus != domain.InvoiceTaxOK || final.TotalAmountCents != 11000 {
		t.Errorf("finalized again: %s, tax %s, total %d; want finalized, ok, 11000 (10000 and 10%% tax)", final.Status, final.TaxStatus, final.TotalAmountCents)
	}
}
