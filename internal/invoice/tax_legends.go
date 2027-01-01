package invoice

import (
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// What the PDF prints on a usage invoice that credit does not cover yet
// (domain.Invoice.AwaitingCredit): its line about tax, and the status in its
// footer in place of a due date. The hosted page uses the same status
// (web-v2/src/lib/hostedInvoice.ts).
const (
	awaitingCreditTaxLegend = "Any tax is charged when the credit that pays this invoice is bought."
	awaitingCreditStatus    = "Your prepaid credit does not cover this invoice yet. Your next credit purchase pays it first."
)

// exemptionLegend returns the lines of text that say why some of an invoice's
// lines have no tax, or "". Each reason gets its own line, always in this
// order: the customer is exempt, the product is exempt, the usage is paid from
// credit, the credit was sold without tax.
//
// The last two are not exemptions. Usage has no tax because the credit that
// pays for it was taxed when it was bought. Credit sold by an older release
// has none because its usage was taxed instead (ADR-078). The text says so, or
// the missing tax would look like a mistake.
//
// With awaitingCredit, credit does not pay the invoice yet, so the line only
// says where the tax is charged.
//
// The line about reverse charge is separate and can appear too. There the
// buyer reports the tax; an exempt customer has a certificate.
func exemptionLegend(lineItems []domain.InvoiceLineItem, awaitingCredit bool) string {
	var hasCustomerExempt, hasProductExempt, hasPaidFromCredit, hasPrepaidCredit bool
	for _, li := range lineItems {
		switch strings.TrimSpace(li.TaxabilityReason) {
		case "customer_exempt":
			hasCustomerExempt = true
		case "product_exempt":
			hasProductExempt = true
		case domain.TaxReasonPaidFromCredit:
			hasPaidFromCredit = true
		case domain.TaxReasonPrepaidCreditPurchase:
			hasPrepaidCredit = true
		}
	}
	var parts []string
	if hasCustomerExempt {
		parts = append(parts, "One or more lines are exempt from tax based on the customer's exemption certificate.")
	}
	if hasProductExempt {
		parts = append(parts, "One or more lines are exempt from tax in this jurisdiction by product category.")
	}
	switch {
	case hasPaidFromCredit && awaitingCredit:
		parts = append(parts, awaitingCreditTaxLegend)
	case hasPaidFromCredit:
		parts = append(parts, "Paid from prepaid credit. Any tax was charged when the credit was bought.")
	}
	if hasPrepaidCredit {
		parts = append(parts, "Prepaid credit is not taxed when bought; any tax is charged on the usage it pays for.")
	}
	return strings.Join(parts, "\n")
}
