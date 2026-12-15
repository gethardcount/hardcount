package billing

import (
	"fmt"
	"math"
	"slices"

	"github.com/gethardcount/hardcount/internal/domain"
	"github.com/gethardcount/hardcount/internal/errs"
	"github.com/gethardcount/hardcount/internal/platform/money"
	"github.com/gethardcount/hardcount/internal/tax"
)

// taxRequestLines builds the tax provider request from an invoice's lines:
// one request line per line, in the same order, so the provider's result
// lines map back by position. A line below zero is refused before any
// provider is asked, with a sentence that names it and says what to do.
// Stripe Tax and tax.ManualProvider refuse such a line for a customer they
// tax, and tax.NoneProvider passes it through, so the refusal is here, the
// same for every provider and customer.
//
// No invoice that reaches the tax step has such a line: a top-up has one
// positive line, a usage invoice is not taxed, invoice.buildLineItem keeps
// every line of an invoice an operator makes above zero, and no usage draft
// waits for tax (migration 00299).
func taxRequestLines(lineItems []domain.InvoiceLineItem) ([]tax.RequestLine, error) {
	reqLines := make([]tax.RequestLine, len(lineItems))
	for i, li := range lineItems {
		if li.AmountCents < 0 {
			return nil, errs.InvalidState(fmt.Sprintf("Line %d of this invoice (%q) is below zero, so its tax cannot be worked out. Void the invoice and make a new one with every line at zero or above, taking any credit off the line it reduces.", i+1, li.Description))
		}
		reqLines[i] = tax.RequestLine{
			Ref:         fmt.Sprintf("line_%d", i),
			AmountCents: li.AmountCents,
			Quantity:    li.Quantity,
			TaxCode:     li.TaxCode,
		}
	}
	return reqLines, nil
}

// checkLineAmountsFit returns ErrAmountOverflow when the absolute values of
// the line amounts sum past int64. Each line fits on its own (its writer
// refuses one that does not: rating for usage lines, invoice.Service for an
// operator's line), but two lines can sum past int64.
// When the absolute values fit, every sum of these lines fits, whatever their
// signs.
func checkLineAmountsFit(lineItems []domain.InvoiceLineItem) error {
	var sum int64
	for i, li := range lineItems {
		a := li.AmountCents
		if a == math.MinInt64 {
			return fmt.Errorf("line %d amount: %w", i, domain.ErrAmountOverflow)
		}
		var err error
		if sum, err = domain.AddCents(sum, max(a, -a)); err != nil {
			return fmt.Errorf("invoice lines sum past int64 cents: %w", err)
		}
	}
	return nil
}

// addCentsSigned adds two cent amounts of any sign; ok is false when the sum
// does not fit int64.
func addCentsSigned(a, b int64) (int64, bool) {
	return money.Add(a, b)
}

// commitInvoiceSubtotal is the subtotal to tax an invoice from. For an
// invoice with a commit line (a line that buys prepaid credit) it is the sum
// of the lines, not the stored header. An invoice without a commit line
// keeps the subtotal it was given.
//
// A commit line is on a top-up, or on a manual invoice an earlier version
// made, and those lines always hold what was entered (a tax write keeps their amounts; see
// keepEnteredAmounts), so their sum is what to tax from. The header can be
// wrong. Commit lines were once taxed, and a tax-inclusive draft taxed then
// stored a header with the commit line's tax taken out. Taxed from that
// header, the draft, finalized later, would invoice the line's price less tax
// while granting the full credit.
func commitInvoiceSubtotal(lineItems []domain.InvoiceLineItem, subtotal int64) (int64, error) {
	var sum int64
	hasCommit := false
	for _, li := range lineItems {
		var err error
		if sum, err = addCents(sum, li.AmountCents); err != nil {
			return 0, fmt.Errorf("invoice lines sum: %w", err)
		}
		hasCommit = hasCommit || li.IsCommitLine()
	}
	if !hasCommit {
		return subtotal, nil
	}
	return sum, nil
}

// storedTaxBasis is what a recomputation of an operator's draft asks the
// provider to tax: copies of the lines at their stored amount, the price
// entered (no tax write changes it: keepEnteredAmounts), and a subtotal.
// The copies are what the calculation rewrites. The invoice's own
// TaxInclusive picks the subtotal, never the tenant's setting now:
//
//   - priced before tax: the stored header subtotal;
//   - tax included: the sum of the line amounts. The header holds the net
//     after any earlier calculation, and taxing it would take the tax out
//     twice.
//
// The line total is never read: an earlier version rounded a line's net
// apart from its tax, so its stored total can be a cent off the price.
func storedTaxBasis(inv domain.Invoice, items []domain.InvoiceLineItem) ([]domain.InvoiceLineItem, int64, error) {
	basis := slices.Clone(items)
	if !inv.TaxInclusive {
		return basis, inv.SubtotalCents, nil
	}
	var subtotal int64
	for i := range basis {
		var err error
		if subtotal, err = addCents(subtotal, basis[i].AmountCents); err != nil {
			return nil, 0, fmt.Errorf("invoice line prices sum: %w", err)
		}
	}
	return basis, subtotal, nil
}

// keepEnteredAmounts sets each computed line's amount back to the stored
// one, the price the operator entered: with tax included the calculation
// returned the net there. The
// subtotal of a line added later sums these amounts
// (AddLineItemAtomicAudited), and commitInvoiceSubtotal and storedTaxBasis
// read them. In tax-exclusive mode the calculation returns every amount as
// stored, so nothing changes there.
func keepEnteredAmounts(computed, stored []domain.InvoiceLineItem) {
	for i := range computed {
		computed[i].AmountCents = stored[i].AmountCents
	}
}
