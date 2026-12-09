package invoice

import (
	"strings"

	"github.com/gethardcount/hardcount/internal/domain"
)

// exemptionLegend returns lines of legend text triggered by per-line
// taxability_reason values, or "" if nothing applies. Order: customer_exempt,
// product_exempt, a usage invoice paid from credit, an untaxed credit
// purchase.
//
// Decoupled from the existing reverse-charge legend (driven by the calc-level
// TaxReverseCharge boolean) — the two coexist on the PDF when both apply,
// because they disclose materially different tax treatments. customer_exempt
// is "this customer holds an exemption certificate" while reverse_charge is
// "the recipient self-accounts for VAT/GST". Don't conflate them.
//
// Neither of Hardcount's own reasons is an exemption. A usage line carries no
// tax because the credit that pays it was taxed when it was bought (ADR-078's
// 2026-12-09 amendment). A top-up line stored before that change carries no
// tax because buying credit was untaxed then, and the usage was taxed
// (the 2026-10-19 amendment). Each legend says so, so the missing tax does
// not read as a mistake.
//
// Pure helper — no PDF state, fully unit-testable.
func exemptionLegend(lineItems []domain.InvoiceLineItem) string {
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
	if hasPaidFromCredit {
		parts = append(parts, "Paid from prepaid credit. Any tax was charged when the credit was bought.")
	}
	if hasPrepaidCredit {
		parts = append(parts, "Prepaid credit is not taxed when bought; any tax is charged on the usage it pays for.")
	}
	return strings.Join(parts, "\n")
}
