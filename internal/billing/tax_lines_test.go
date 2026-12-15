package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/tax"
)

// TestTaxRequestLines_OneLinePerLineInOrder: each line becomes one request
// line in its own position, a zero line included, so the provider's result
// lines map back by position.
func TestTaxRequestLines_OneLinePerLineInOrder(t *testing.T) {
	lines := []domain.InvoiceLineItem{
		{AmountCents: 1000, Quantity: 1, TaxCode: "txcd_a"},
		{AmountCents: 0, Quantity: 2},
		{AmountCents: 2500, Quantity: 1},
	}
	req, err := taxRequestLines(lines)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(req) != len(lines) {
		t.Fatalf("got %d request lines, want %d", len(req), len(lines))
	}
	for i, li := range lines {
		want := tax.RequestLine{Ref: fmt.Sprintf("line_%d", i), AmountCents: li.AmountCents, Quantity: li.Quantity, TaxCode: li.TaxCode}
		if req[i] != want {
			t.Errorf("request line %d = %+v, want %+v", i, req[i], want)
		}
	}
}

// countingProvider is stubProvider, counting the calculations it is asked
// for.
type countingProvider struct {
	stubProvider
	calls int
}

func (p *countingProvider) Calculate(ctx context.Context, req tax.Request) (*tax.Result, error) {
	p.calls++
	return p.stubProvider.Calculate(ctx, req)
}

// TestApplyTax_LineBelowZeroRefusedBeforeTheProvider: a line below zero is a
// 409 naming it, with what the operator can do, and no provider is asked.
// The lines are a proration pair as old proration drafts store it.
func TestApplyTax_LineBelowZeroRefusedBeforeTheProvider(t *testing.T) {
	provider := &countingProvider{stubProvider: stubProvider{result: &tax.Result{Provider: "stub"}}}
	e := &Engine{
		settings:     &taxSettings{provider: "stripe_tax", rateBP: 1000, name: "Sales Tax"},
		taxProviders: stubResolver(provider),
	}
	lines := []domain.InvoiceLineItem{
		{Description: "Unused time on Starter", AmountCents: -1200, Quantity: 1},
		{Description: "Remaining time on Pro", AmountCents: 3000, Quantity: 1},
	}

	_, err := e.taxLines(context.Background(), "t1", "cus_1", "USD", 1800, lines)
	if !errors.Is(err, errs.ErrInvalidState) || !strings.Contains(err.Error(), `Line 1 of this invoice ("Unused time on Starter") is below zero`) {
		t.Fatalf("err = %v, want an invalid-state error naming line 1", err)
	}
	if provider.calls != 0 {
		t.Errorf("the provider was asked %d times, want none", provider.calls)
	}
}

// TestRecomputeTax_TotalBelowZeroRefused: a total below zero is refused and
// the invoice is not written. Only a provider's wrong answer gives one, as here: a
// tax of -2000 on a 1000 line.
func TestRecomputeTax_TotalBelowZeroRefused(t *testing.T) {
	invoices := &mockInvoices{
		invoices: []domain.Invoice{{
			ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", Currency: "USD",
			Status: domain.InvoiceDraft, BillingReason: domain.BillingReasonManual,
			SubtotalCents: 1000, TotalAmountCents: 1000, AmountDueCents: 1000,
		}},
		lineItems: []domain.InvoiceLineItem{{ID: "li_1", InvoiceID: "inv_1", AmountCents: 1000, Quantity: 1, TotalAmountCents: 1000}},
	}
	e := &Engine{
		settings: &taxSettings{provider: "stripe_tax", name: "Sales Tax"},
		taxProviders: stubResolver(&stubProvider{result: &tax.Result{
			Provider: "stub", TotalTaxCents: -2000,
			Lines: []tax.ResultLine{{Ref: "line_0", NetAmountCents: 1000, TaxAmountCents: -2000}},
		}}),
		invoices: invoices,
	}

	_, err := e.ComputeTaxForInvoice(context.Background(), "t1", "inv_1")
	if !errors.Is(err, errTotalBelowZero) {
		t.Fatalf("err = %v, want the total below zero refused", err)
	}
	if got := invoices.invoices[0]; got.TotalAmountCents != 1000 || got.TaxAmountCents != 0 {
		t.Errorf("invoice written: total=%d tax=%d, want 1000 and 0 as they were", got.TotalAmountCents, got.TaxAmountCents)
	}
}

// A finalize writes its tax_calculations row for its invoice, both when the
// provider answers and when the tax is deferred. The commit's expiry check
// reads a calculated row by invoice (LookupCalculationUsableUntil).
func TestComputeTaxForInvoice_RecordsItsInvoice(t *testing.T) {
	for name, prov := range map[string]*stubProvider{
		"calculated": {result: &tax.Result{Provider: "stub", Lines: []tax.ResultLine{{Ref: "line_0", NetAmountCents: 1000}}}},
		"deferred":   {err: errors.New("stripe tax: 503 service unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			calcs := &recordingCalcs{}
			e := &Engine{
				settings:     &taxSettings{provider: "stripe_tax"},
				taxProviders: stubResolver(prov),
				taxCalcStore: calcs,
				invoices: &mockInvoices{
					invoices: []domain.Invoice{{
						ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", Currency: "USD",
						Status: domain.InvoiceDraft, BillingReason: domain.BillingReasonManual,
						SubtotalCents: 1000, TotalAmountCents: 1000, AmountDueCents: 1000,
					}},
					lineItems: []domain.InvoiceLineItem{{ID: "li_1", InvoiceID: "inv_1", AmountCents: 1000, Quantity: 1, TotalAmountCents: 1000}},
				},
			}
			if _, err := e.ComputeTaxForInvoice(context.Background(), "t1", "inv_1"); err != nil {
				t.Fatalf("ComputeTaxForInvoice: %v", err)
			}
			if !slices.Equal(calcs.invoiceIDs, []string{"inv_1"}) {
				t.Errorf("rows written for %q, want one for inv_1", calcs.invoiceIDs)
			}
		})
	}
}

// TestApplyTax_LineWithNoResultLeftUntouched: result lines map back by
// position, and a line the provider returned no result for, or one with an
// empty Ref, keeps its amounts.
func TestApplyTax_LineWithNoResultLeftUntouched(t *testing.T) {
	e := &Engine{
		settings: &taxSettings{provider: "stripe_tax", rateBP: 1000, name: "Sales Tax"},
		taxProviders: stubResolver(&stubProvider{result: &tax.Result{
			Provider: "stub", TotalTaxCents: 100,
			Lines: []tax.ResultLine{{Ref: "line_0", NetAmountCents: 1000, TaxAmountCents: 100}, {}},
		}}),
	}
	lines := []domain.InvoiceLineItem{
		{AmountCents: 1000, Quantity: 1, TotalAmountCents: 1000},
		{AmountCents: 2000, Quantity: 1, TotalAmountCents: 2000},
		{AmountCents: 3000, Quantity: 1, TotalAmountCents: 3000},
	}

	if _, err := e.taxLines(context.Background(), "t1", "cus_1", "USD", 6000, lines); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if lines[0].TaxAmountCents != 100 || lines[0].TotalAmountCents != 1100 {
		t.Errorf("line 0: tax=%d total=%d, want 100 and 1100", lines[0].TaxAmountCents, lines[0].TotalAmountCents)
	}
	for i, want := range []int64{2000, 3000} {
		if li := lines[i+1]; li.AmountCents != want || li.TaxAmountCents != 0 || li.TotalAmountCents != want {
			t.Errorf("line %d: amount=%d tax=%d total=%d, want it untouched at %d", i+1, li.AmountCents, li.TaxAmountCents, li.TotalAmountCents, want)
		}
	}
}
