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
// provider is asked, with a sentence that names it and says what to do. Both
// providers refuse such a line too (Stripe Tax answers 400 on
// line_items[].amount, and tax.ManualProvider refuses it), which would leave
// the invoice waiting for tax behind an error the operator cannot act on.
//
// No invoice that reaches the tax step has such a line: a top-up has one
// positive line, a usage invoice is not taxed, and a line added to an
// invoice you make is above zero (invoice.buildLineItem, in every release
// since v0.1.0). Releases before v0.11.0 stored proration invoices with a
// negative credit line, and migration 00299 took every usage draft off
// waiting for tax.
func taxRequestLines(lineItems []domain.InvoiceLineItem) ([]tax.RequestLine, error) {
	reqLines := make([]tax.RequestLine, len(lineItems))
	for i, li := range lineItems {
		if li.AmountCents < 0 {
			return nil, errs.InvalidState(fmt.Sprintf("Line %d of this invoice (%q) is below zero, and a tax provider cannot tax a line below zero. Void the invoice and make it again with lines above zero.", i+1, li.Description))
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

// storedTaxBasis is what a recomputation of a stored invoice's tax asks the
// provider to tax: each line's price, and their sum as the subtotal. It
// returns copies; the stored lines are not changed. The invoice's own
// TaxInclusive decides how its lines are read, never the tenant's setting
// now: the invoice was priced in those terms.
//
//   - An invoice priced before tax: the price is the stored amount, which
//     tax never changes, and the subtotal is the stored header's.
//   - An invoice priced with tax included, an operator's
//     (inv.OperatorComposed): the price is the stored amount, which is what
//     was entered. No tax write changes it (keepEnteredAmounts). The line
//     total is not used: an earlier version rounded a line's net apart from
//     its tax, so the total it stored can be a cent off the price.
//   - An invoice priced with tax included, made by billing for a
//     subscription: the price is the line total. A taxed line stores the
//     price less its tax in the amount, and the price in the total. An
//     untaxed line stores its price in both.
//
// With tax included, the stored header subtotal is the net after any
// successful calculation. So the subtotal returned is the sum of the line
// prices. Taxing the stored net would take the tax out a second time, and
// the invoice total would fall by the tax.
func storedTaxBasis(inv domain.Invoice, items []domain.InvoiceLineItem) ([]domain.InvoiceLineItem, int64, error) {
	basis := slices.Clone(items)
	if !inv.TaxInclusive {
		return basis, inv.SubtotalCents, nil
	}
	var subtotal int64
	for i := range basis {
		if !inv.OperatorComposed() {
			basis[i].AmountCents = basis[i].TotalAmountCents
		}
		var err error
		if subtotal, err = addCents(subtotal, basis[i].AmountCents); err != nil {
			return nil, 0, fmt.Errorf("invoice line prices sum: %w", err)
		}
	}
	return basis, subtotal, nil
}

// keepEnteredAmounts sets the amount each recomputed line is saved with. Who
// made the invoice decides it, not the line's numbers:
//
//   - Billing (a subscription's draft): the net the calculation returned,
//     which computed already holds. A build saves its lines that way, so
//     every line's amount, tax and total add up, also after a rate change
//     or on a line that had no tax before.
//   - An operator (inv.OperatorComposed): the amount entered, which is the
//     price. The subtotal of a line added later sums these amounts
//     (AddLineItemAtomicAudited), and commitInvoiceSubtotal and
//     storedTaxBasis read them.
//
// In tax-exclusive mode the calculation returns every amount as stored, so
// both give the stored amount there.
func keepEnteredAmounts(inv domain.Invoice, computed, stored []domain.InvoiceLineItem) {
	if !inv.OperatorComposed() {
		return
	}
	for i := range computed {
		computed[i].AmountCents = stored[i].AmountCents
	}
}
