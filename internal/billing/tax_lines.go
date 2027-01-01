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

// taxRequestLines returns the lines to send to the tax provider, one for each
// invoice line in the same order, because its results are matched by position.
//
// It refuses a line below zero, with an error that names the line. Providers
// differ on such a line, so it is refused here, the same for all. No invoice
// that is taxed should have one.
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

// checkLineAmountsFit returns ErrAmountOverflow when the line amounts, each
// taken as positive, add up to more than an int64 holds. When they fit, so
// does every sum of these lines, whatever their signs.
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

// addCentsSigned returns a + b, or false when it does not fit.
func addCentsSigned(a, b int64) (int64, bool) {
	return money.Add(a, b)
}

// commitInvoiceSubtotal returns the subtotal to work out an invoice's tax
// from. When the invoice has a commit line, one that buys prepaid credit, it
// is the sum of the lines. Otherwise it is subtotal.
//
// The lines always hold the price that was entered (keepEnteredAmounts). The
// stored subtotal of an old draft with a commit line can be too low: tax was
// once taken out of it. Taxed from that, the customer would pay less than the
// price and still get the full credit.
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

// storedTaxBasis returns what to tax on an operator's draft: copies of its
// lines, for the calculation to change, and a subtotal. The invoice's own
// TaxInclusive decides the subtotal, not the tenant's setting now:
//
//   - prices before tax: the stored subtotal;
//   - prices with tax: the sum of the lines. The stored subtotal may already
//     have had its tax taken out, and would lose it twice.
//
// It does not read a line's stored total, which on old invoices can be a cent
// off.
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

// keepEnteredAmounts puts back each line's amount as the operator entered it.
// When prices include tax, the calculation replaced it with the amount before
// tax. The next calculation must start from the entered price.
func keepEnteredAmounts(computed, stored []domain.InvoiceLineItem) {
	for i := range computed {
		computed[i].AmountCents = stored[i].AmountCents
	}
}
