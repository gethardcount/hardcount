package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/tax"
)

// A top-up's purchase carries the tax: its one line is taxed on the price
// paid, never as tax-included, and a provider that cannot answer refuses the
// create (ADR-078's 2026-12-09 amendment). These tests pin TaxTopup.

// recordingProvider records each request it is asked to tax and delegates
// the arithmetic to the manual provider, so the tests assert what the engine
// SENDS, not provider math.
type recordingProvider struct {
	inner tax.Provider
	reqs  []tax.Request
}

func (*recordingProvider) Name() string { return "manual" }
func (p *recordingProvider) Calculate(ctx context.Context, req tax.Request) (*tax.Result, error) {
	p.reqs = append(p.reqs, req)
	return p.inner.Calculate(ctx, req)
}
func (*recordingProvider) Commit(_ context.Context, _, _ string) (tax.CommitResult, error) {
	return tax.CommitResult{}, nil
}
func (*recordingProvider) Reverse(_ context.Context, _ tax.ReversalRequest) (*tax.ReversalResult, error) {
	return &tax.ReversalResult{}, nil
}

func newRecordingEngine(rateBP int64, inclusive bool) (*Engine, *recordingProvider) {
	prov := &recordingProvider{inner: tax.NewManualProvider(float64(rateBP)/100, "VAT")}
	return wireBaseTax(&Engine{
		settings:     &taxSettings{provider: "manual", rateBP: rateBP, name: "VAT", inclusive: inclusive},
		taxProviders: stubResolver(prov),
	}), prov
}

func commitLine(amountCents, grantCents int64) domain.InvoiceLineItem {
	return domain.InvoiceLineItem{
		Description: "Prepaid commit", LineType: domain.LineTypeAddOn,
		Quantity: 1, AmountCents: amountCents, CommitGrantedCents: &grantCents,
	}
}

// recordingCalcs keeps the invoice each calculation row was written for, and
// names each row.
type recordingCalcs struct{ invoiceIDs []string }

func (c *recordingCalcs) Record(_ context.Context, _, invoiceID string, _ tax.Request, _ *tax.Result) (string, error) {
	c.invoiceIDs = append(c.invoiceIDs, invoiceID)
	return "taxcalc_1", nil
}
func (*recordingCalcs) LookupCalculationUsableUntil(context.Context, string, string, string) (time.Time, error) {
	return time.Time{}, errs.ErrNotFound
}

// Pay 90, get 100, on an account whose prices include tax: the provider taxes
// the 90 paid, with the tax on top, and the credit stays 100.
func TestTaxTopup_TaxesThePricePaid(t *testing.T) {
	e, prov := newRecordingEngine(2000, true)
	e.taxCalcStore = &recordingCalcs{}

	got, err := e.TaxTopup(context.Background(), "t1", "cus_1", "USD", commitLine(9000, 10000))
	if err != nil {
		t.Fatalf("tax top-up: %v", err)
	}
	if len(prov.reqs) != 1 || prov.reqs[0].TaxInclusive || len(prov.reqs[0].LineItems) != 1 || prov.reqs[0].LineItems[0].AmountCents != 9000 {
		t.Fatalf("provider requests = %+v, want one line of 9000, tax on top", prov.reqs)
	}
	li := got.Line
	if li.AmountCents != 9000 || li.TaxAmountCents != 1800 || li.TotalAmountCents != 10800 || *li.CommitGrantedCents != 10000 {
		t.Errorf("line amount/tax/total/credit = %d/%d/%d/%d, want 9000/1800/10800/10000", li.AmountCents, li.TaxAmountCents, li.TotalAmountCents, *li.CommitGrantedCents)
	}
	if got.SubtotalCents != 9000 || got.TaxAmountCents != 1800 || got.CalculationRecordID != "taxcalc_1" {
		t.Errorf("subtotal/tax/record = %d/%d/%q, want 9000/1800/taxcalc_1", got.SubtotalCents, got.TaxAmountCents, got.CalculationRecordID)
	}
}

// An exempt or reverse-charge customer's top-up carries no tax and says why,
// so its document prints the legend.
func TestTaxTopup_CarriesTheCustomersTreatment(t *testing.T) {
	for _, tc := range []struct {
		status        domain.CustomerTaxStatus
		wantReverse   bool
		wantExemptWhy string
	}{
		{domain.TaxStatusExempt, false, "Charity"},
		{domain.TaxStatusReverseCharge, true, ""},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			e := newManualEngine(2000, "VAT", map[string]domain.CustomerBillingProfile{
				"cus_1": {CustomerID: "cus_1", Country: "DE", TaxStatus: tc.status, TaxExemptReason: tc.wantExemptWhy},
			})
			got, err := e.TaxTopup(context.Background(), "t1", "cus_1", "EUR", commitLine(10000, 10000))
			if err != nil {
				t.Fatalf("tax top-up: %v", err)
			}
			if got.TaxAmountCents != 0 || got.Line.TotalAmountCents != 10000 {
				t.Errorf("tax/line total = %d/%d, want 0/10000", got.TaxAmountCents, got.Line.TotalAmountCents)
			}
			if got.TaxReverseCharge != tc.wantReverse || got.TaxExemptReason != tc.wantExemptWhy {
				t.Errorf("reverse charge/exempt reason = %v/%q, want %v/%q", got.TaxReverseCharge, got.TaxExemptReason, tc.wantReverse, tc.wantExemptWhy)
			}
		})
	}
}

// A provider that cannot answer refuses the top-up and nothing is written:
// 422 when it refused the customer's details or where they are, each saying
// what to fix, and 503 to send again otherwise.
func TestTaxTopup_RefusesWhenTheProviderCannotAnswer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantKind error
		wantCode string
		says     string
	}{
		{"customer details", errors.New("customer_details[address][postal_code] is invalid"), errs.ErrValidation, "tax_customer_data_invalid", "Fix the customer's billing details"},
		{"jurisdiction", errors.New("stripe tax: no tax registration in this location"), errs.ErrValidation, "tax_jurisdiction_unsupported", "Add a tax registration for it in Stripe"},
		{"outage", errors.New("stripe tax: 503 service unavailable"), errs.ErrUnavailable, "tax_provider_outage", "Try again"},
		{"no Stripe key in this mode", errors.New("stripe tax: no Stripe credentials connected for livemode=false"), errs.ErrUnavailable, "tax_provider_not_configured", "Connect it in Settings"},
		{"Stripe's sentence ends in a full stop", errors.New(`stripe tax: {"message":"The customer's location isn't recognized. Set a valid address."}`), errs.ErrValidation, "tax_customer_data_invalid", "Set a valid address. Fix the customer's billing details"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calcs := &recordingCalcs{}
			e := wireBaseTax(&Engine{
				settings:     &taxSettings{provider: "stripe_tax"},
				taxProviders: stubResolver(&stubProvider{err: tc.err}),
				taxCalcStore: calcs,
			})
			_, err := e.TaxTopup(context.Background(), "t1", "cus_1", "USD", commitLine(10000, 10000))
			if !errors.Is(err, tc.wantKind) || errs.Code(err) != tc.wantCode || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("err = %v (code %q), want kind %v code %q saying %q", err, errs.Code(err), tc.wantKind, tc.wantCode, tc.says)
			}
			if len(calcs.invoiceIDs) != 0 {
				t.Errorf("a refusal wrote %d tax_calculations rows, want 0", len(calcs.invoiceIDs))
			}
		})
	}
}

// failingCalcs fails every calculation write.
type failingCalcs struct{ recordingCalcs }

func (*failingCalcs) Record(context.Context, string, string, tax.Request, *tax.Result) (string, error) {
	return "", errors.New("connection reset")
}

// A top-up stands with the calculation its tax came from, so a row that
// can't be written refuses the create (503), even under the manual provider,
// whose answer has no calculation id to commit. A finalize shares this step
// (applyTax).
func TestTaxTopup_RefusesWhenItsCalculationIsNotSaved(t *testing.T) {
	e, _ := newRecordingEngine(2000, false)
	e.taxCalcStore = &failingCalcs{}
	if _, err := e.TaxTopup(context.Background(), "t1", "cus_1", "USD", commitLine(10000, 10000)); !errors.Is(err, errs.ErrUnavailable) || errs.Code(err) != "tax_unavailable" {
		t.Fatalf("err = %v (code %q), want 503 tax_unavailable", err, errs.Code(err))
	}
}

// A top-up whose total with tax is below zero is refused before its
// calculation row is written. Only a provider's tax below zero gives one, as
// here, -2000 on a 1000 line.
func TestTaxTopup_TotalBelowZeroRefused(t *testing.T) {
	calcs := &recordingCalcs{}
	e := wireBaseTax(&Engine{
		settings: &taxSettings{provider: "stripe_tax"},
		taxProviders: stubResolver(&stubProvider{result: &tax.Result{
			Provider: "stub", TotalTaxCents: -2000,
			Lines: []tax.ResultLine{{Ref: "line_0", NetAmountCents: 1000, TaxAmountCents: -2000}},
		}}),
		taxCalcStore: calcs,
	})
	if _, err := e.TaxTopup(context.Background(), "t1", "cus_1", "USD", commitLine(1000, 1000)); !errors.Is(err, errTotalBelowZero) || errs.Code(err) != "tax_unavailable" {
		t.Fatalf("err = %v (code %q), want the total below zero refused as 503 tax_unavailable", err, errs.Code(err))
	}
	if len(calcs.invoiceIDs) != 0 {
		t.Errorf("a refused answer wrote %d tax_calculations rows, want 0", len(calcs.invoiceIDs))
	}
}

// A usage line carries no tax. It names why only on an account with a tax
// provider; under none no tax was ever due, and the line says nothing.
func TestUntaxedUsage_NamesWhyOnlyWhenTheAccountTaxes(t *testing.T) {
	for provider, want := range map[string]string{"manual": domain.TaxReasonPaidFromCredit, "stripe_tax": domain.TaxReasonPaidFromCredit, "none": ""} {
		e := wireBaseTax(&Engine{settings: &taxSettings{provider: provider, rateBP: 2000}})
		lines := []domain.InvoiceLineItem{{Quantity: 1, AmountCents: 1000, TaxRate: 20, TaxAmountCents: 200}}
		if err := e.untaxedUsage(context.Background(), "t1", lines); err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		li := lines[0]
		if li.TaxabilityReason != want || li.TaxAmountCents != 0 || li.TaxRate != 0 || li.TotalAmountCents != 1000 {
			t.Errorf("%s: line reason/tax/rate/total = %q/%d/%v/%d, want %q/0/0/1000",
				provider, li.TaxabilityReason, li.TaxAmountCents, li.TaxRate, li.TotalAmountCents, want)
		}
	}
}
