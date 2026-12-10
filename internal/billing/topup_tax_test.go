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
	return &Engine{
		settings:     &taxSettings{provider: "manual", rateBP: rateBP, name: "VAT", inclusive: inclusive},
		taxProviders: stubResolver(prov),
	}, prov
}

func commitLine(amountCents, grantCents int64) domain.InvoiceLineItem {
	return domain.InvoiceLineItem{
		Description: "Prepaid commit", LineType: domain.LineTypeAddOn,
		Quantity: 1, AmountCents: amountCents, CommitGrantedCents: &grantCents,
	}
}

// recordingCalcs counts the calculations written and names each row.
type recordingCalcs struct{ records int }

func (c *recordingCalcs) Record(context.Context, string, string, tax.Request, *tax.Result) (string, error) {
	c.records++
	return "taxcalc_1", nil
}
func (*recordingCalcs) LookupCalculationUsableUntil(context.Context, string, string, string) (time.Time, error) {
	return time.Time{}, errs.ErrNotFound
}
func (*recordingCalcs) LinkInvoice(context.Context, string, string, string) error { return nil }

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
	if got.SubtotalCents != 9000 || got.TaxAmountCents != 1800 || got.TaxStatus != domain.InvoiceTaxOK || got.CalculationRecordID != "taxcalc_1" {
		t.Errorf("subtotal/tax/status/record = %d/%d/%s/%q, want 9000/1800/ok/taxcalc_1", got.SubtotalCents, got.TaxAmountCents, got.TaxStatus, got.CalculationRecordID)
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			calcs := &recordingCalcs{}
			e := &Engine{
				settings:     &taxSettings{provider: "stripe_tax"},
				taxProviders: stubResolver(&stubProvider{err: tc.err}),
				taxCalcStore: calcs,
			}
			_, err := e.TaxTopup(context.Background(), "t1", "cus_1", "USD", commitLine(10000, 10000))
			if !errors.Is(err, tc.wantKind) || errs.Code(err) != tc.wantCode || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("err = %v (code %q), want kind %v code %q saying %q", err, errs.Code(err), tc.wantKind, tc.wantCode, tc.says)
			}
			if calcs.records != 0 {
				t.Errorf("a refusal wrote %d tax_calculations rows, want 0", calcs.records)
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
// whose answer has no calculation id to commit.
func TestTaxTopup_RefusesWhenItsCalculationIsNotSaved(t *testing.T) {
	e, _ := newRecordingEngine(2000, false)
	e.taxCalcStore = &failingCalcs{}
	if _, err := e.TaxTopup(context.Background(), "t1", "cus_1", "USD", commitLine(10000, 10000)); !errors.Is(err, errs.ErrUnavailable) || errs.Code(err) != "tax_unavailable" {
		t.Fatalf("err = %v (code %q), want 503 tax_unavailable", err, errs.Code(err))
	}
}

// A usage line carries no tax. It names why only on an account with a tax
// provider; under none no tax was ever due, and the line says nothing.
func TestUntaxedUsage_NamesWhyOnlyWhenTheAccountTaxes(t *testing.T) {
	for provider, want := range map[string]string{"manual": domain.TaxReasonPaidFromCredit, "stripe_tax": domain.TaxReasonPaidFromCredit, "none": ""} {
		e := &Engine{settings: &taxSettings{provider: provider, rateBP: 2000}}
		lines := []domain.InvoiceLineItem{{Quantity: 1, AmountCents: 1000, TaxRate: 20, TaxAmountCents: 200}}
		app, err := e.untaxedUsage(context.Background(), "t1", 1000, lines)
		if err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		li := lines[0]
		if li.TaxabilityReason != want || li.TaxAmountCents != 0 || li.TaxRate != 0 || li.TotalAmountCents != 1000 || app.TaxAmountCents != 0 || app.TaxStatus != domain.InvoiceTaxOK {
			t.Errorf("%s: line reason/tax/rate/total = %q/%d/%v/%d, invoice tax/status = %d/%s; want %q/0/0/1000, 0/ok",
				provider, li.TaxabilityReason, li.TaxAmountCents, li.TaxRate, li.TotalAmountCents, app.TaxAmountCents, app.TaxStatus, want)
		}
	}
}
