package billing

import (
	"slices"
	"testing"
	"time"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/platform/postgres"
	"github.com/gethardcount/hardcount/internal/tax"
)

// With tax-inclusive prices, the price a customer is charged already holds
// the tax, and tax is carved out of it. A recomputation of an operator's
// draft (the finalize-time compute) reads the stored invoice back, so it
// must tax the price the customer is charged, not the stored net subtotal.
// Taxed from the net, the tax was carved out a second time and the invoice
// total fell by the tax. Each line keeps the amount entered.
//
// The fake is Stripe Tax over HTTP (stripeTaxFake), so the real provider
// reads the inclusive response. A line priced 12000, tax-inclusive at 20%,
// is 10000 net and 2000 tax; at 25%, 9600 and 2400.

const linePrice = 12000

func newStripeTaxEngine(fake *stripeTaxFake, inclusive bool) *Engine {
	return &Engine{
		settings:     &taxSettings{provider: "stripe_tax", name: "VAT", inclusive: inclusive},
		taxProviders: stubResolver(tax.NewStripeTaxProvider(fake)),
		taxCalcStore: &guardCalcStore{createdAt: time.Now().UTC()},
		profiles: &taxProfiles{profiles: map[string]domain.CustomerBillingProfile{
			"cus_1": {CustomerID: "cus_1", Country: "GB", PostalCode: "SW1A 1AA"},
		}},
	}
}

func grossLine(id string, cents int64) domain.InvoiceLineItem {
	return domain.InvoiceLineItem{
		ID: id, InvoiceID: "inv_1", Description: "Pro - base fee", LineType: domain.LineTypeBaseFee,
		Quantity: 1, UnitAmountCents: cents, AmountCents: cents, TotalAmountCents: cents,
	}
}

// lineWant is one stored line: amount, tax and total.
type lineWant struct{ amount, tax, total int64 }

// draftBuild stores the draft a test then retries.
type draftBuild func(t *testing.T, e *Engine, fake *stripeTaxFake)

func sumAmounts(lines []domain.InvoiceLineItem) int64 {
	var sum int64
	for _, li := range lines {
		sum += li.AmountCents
	}
	return sum
}

// pendingDraft is an operator's draft whose finalize found the provider
// down: it waits for tax with its lines at their price.
func pendingDraft(lines ...domain.InvoiceLineItem) draftBuild {
	return func(t *testing.T, e *Engine, fake *stripeTaxFake) {
		t.Helper()
		fake.FailNext()
		operatorDraft(lines...)(t, e, fake)
		if got := e.invoices.(*mockInvoices).invoices[0].TaxStatus; got != domain.InvoiceTaxPending {
			t.Fatalf("tax_status after the failed finalize = %s, want pending", got)
		}
	}
}

// operatorDraft is a draft an operator composed, taxed once by a finalize
// that then did not complete. Its lines keep what was entered.
func operatorDraft(lines ...domain.InvoiceLineItem) draftBuild {
	return func(t *testing.T, e *Engine, fake *stripeTaxFake) {
		t.Helper()
		lines := slices.Clone(lines)
		subtotal := sumAmounts(lines)
		e.invoices = &mockInvoices{
			invoices: []domain.Invoice{{
				ID: "inv_1", TenantID: "t1", CustomerID: "cus_1", Currency: "USD",
				Status: domain.InvoiceDraft, BillingReason: domain.BillingReasonManual,
				SubtotalCents: subtotal, TotalAmountCents: subtotal, AmountDueCents: subtotal,
				TaxFacts: domain.TaxFacts{TaxStatus: domain.InvoiceTaxOK},
				// What the create stamps: the tenant's setting at that moment.
				TaxInclusive: e.settings.(*taxSettings).inclusive,
			}},
			lineItems: lines,
		}
		if _, err := e.ComputeTaxForInvoice(postgres.WithLivemode(t.Context(), false), "t1", "inv_1"); err != nil {
			t.Fatalf("finalize-time tax: %v", err)
		}
		if len(fake.Requests()) != 1 {
			t.Fatalf("finalize-time calculations = %d, want 1", len(fake.Requests()))
		}
	}
}

// operatorDraftWithLaterLine is operatorDraft(first) plus a line an operator
// added after that finalize, on a release that allowed it. In the header
// that release wrote, the subtotal is the sum of the line
// amounts, and the total that sum plus the stored tax.
func operatorDraftWithLaterLine(first, later domain.InvoiceLineItem) draftBuild {
	build := operatorDraft(first)
	return func(t *testing.T, e *Engine, fake *stripeTaxFake) {
		t.Helper()
		build(t, e, fake)
		m := e.invoices.(*mockInvoices)
		m.lineItems = append(m.lineItems, later)
		inv := &m.invoices[0]
		inv.SubtotalCents = sumAmounts(m.lineItems)
		inv.TotalAmountCents = inv.SubtotalCents + inv.TaxAmountCents - inv.DiscountCents
		inv.AmountDueCents = inv.TotalAmountCents
	}
}

func rateTo(bp int64) func(*stripeTaxFake) {
	return func(f *stripeTaxFake) { f.SetRate(bp) }
}

// The finalize-time compute runs computeAndPersistInvoiceTax with no
// tax_status check.
func TestRecomputeTax_TaxInclusiveDraft_TaxesTheGross(t *testing.T) {
	for _, tc := range []struct {
		name      string
		inclusive bool
		build     draftBuild
		change    func(*stripeTaxFake) // between the build and the retry

		wantRequest  []int64 // the line amounts the retry asks Stripe to tax
		wantStatus   domain.InvoiceTaxStatus
		wantSubtotal int64
		wantTax      int64
		wantTotal    int64
		wantLines    []lineWant
	}{
		{
			name: "operator draft taxed at a failed finalize, rate now 25%", inclusive: true,
			build: operatorDraft(grossLine("li_fee", linePrice)), change: rateTo(2500),
			wantRequest: []int64{linePrice}, wantStatus: domain.InvoiceTaxOK,
			wantSubtotal: 9600, wantTax: 2400, wantTotal: linePrice,
			wantLines: []lineWant{{linePrice, 2400, linePrice}},
		},
		{
			name: "operator draft pending since a failed finalize", inclusive: true,
			build:       pendingDraft(grossLine("li_fee", linePrice)),
			wantRequest: []int64{linePrice}, wantStatus: domain.InvoiceTaxOK,
			wantSubtotal: 10000, wantTax: 2000, wantTotal: linePrice,
			wantLines: []lineWant{{linePrice, 2000, linePrice}},
		},
		{
			// The second line came after the failed finalize, untaxed. Both
			// keep the amount entered.
			name: "operator draft, a line added after a failed finalize, rate now 25%", inclusive: true,
			build:       operatorDraftWithLaterLine(grossLine("li_fee", linePrice), grossLine("li_extra", 6000)),
			change:      rateTo(2500),
			wantRequest: []int64{linePrice, 6000}, wantStatus: domain.InvoiceTaxOK,
			wantSubtotal: 14400, wantTax: 3600, wantTotal: 18000,
			wantLines: []lineWant{{linePrice, 2400, linePrice}, {6000, 1200, 6000}},
		},
		// Unchanged behavior: a tax-exclusive line amount is before tax.
		{
			name: "tax-exclusive operator draft", inclusive: false,
			build:       operatorDraft(grossLine("li_fee", linePrice)),
			wantRequest: []int64{linePrice}, wantStatus: domain.InvoiceTaxOK,
			wantSubtotal: linePrice, wantTax: 2400, wantTotal: 14400,
			wantLines: []lineWant{{linePrice, 2400, 14400}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newStripeTaxFake(t, 2000)
			e := newStripeTaxEngine(fake, tc.inclusive)
			tc.build(t, e, fake)
			if tc.change != nil {
				tc.change(fake)
			}

			inv, err := e.ComputeTaxForInvoice(postgres.WithLivemode(t.Context(), false), "t1", "inv_1")
			if err != nil {
				t.Fatalf("recompute tax: %v", err)
			}

			reqs := fake.Requests()
			if len(reqs) != 2 {
				t.Fatalf("calculations = %d, want 2 (the first one and the recompute)", len(reqs))
			}
			if got := reqs[1]; !slices.Equal(got.Amounts, tc.wantRequest) || got.Inclusive != tc.inclusive {
				t.Errorf("recompute asked Stripe to tax %v (inclusive=%v), want %v (inclusive=%v): the line prices", got.Amounts, got.Inclusive, tc.wantRequest, tc.inclusive)
			}
			if inv.TaxStatus != tc.wantStatus {
				t.Errorf("tax_status = %s, want %s", inv.TaxStatus, tc.wantStatus)
			}
			assertTaxedDraft(t, e, inv, tc.wantSubtotal, tc.wantTax, tc.wantTotal, tc.wantLines)
		})
	}
}

// assertTaxedDraft checks the invoice the compute returned (header) and the
// lines it stored, in order.
func assertTaxedDraft(t *testing.T, e *Engine, inv domain.Invoice, wantSubtotal, wantTax, wantTotal int64, wantLines []lineWant) {
	t.Helper()
	if inv.TotalAmountCents != wantTotal || inv.AmountDueCents != wantTotal {
		t.Errorf("total/due = %d/%d, want %d/%d", inv.TotalAmountCents, inv.AmountDueCents, wantTotal, wantTotal)
	}
	if inv.SubtotalCents != wantSubtotal || inv.DiscountCents != 0 || inv.TaxAmountCents != wantTax {
		t.Errorf("subtotal/discount/tax = %d/%d/%d, want %d/0/%d", inv.SubtotalCents, inv.DiscountCents, inv.TaxAmountCents, wantSubtotal, wantTax)
	}
	stored, err := e.invoices.ListLineItems(t.Context(), "t1", "inv_1")
	if err != nil || len(stored) != len(wantLines) {
		t.Fatalf("stored lines = %+v, %v; want %d", stored, err, len(wantLines))
	}
	for i, want := range wantLines {
		got := lineWant{stored[i].AmountCents, stored[i].TaxAmountCents, stored[i].TotalAmountCents}
		if got != want {
			t.Errorf("line %d (%s) amount/tax/total = %d/%d/%d, want %d/%d/%d", i, stored[i].ID, got.amount, got.tax, got.total, want.amount, want.tax, want.total)
		}
	}
}
