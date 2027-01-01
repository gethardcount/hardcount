// Words for the reason why a line has the tax it has, Stripe's
// taxability_reason:
// https://stripe.com/docs/api/tax/calculations/object#tax_calculation_object-line_items-tax_breakdown-taxability_reason
//
// The usual "standard_rated" has none, and neither has an empty one, because
// the Tax column says enough. An unknown reason is shown as it is. Keep
// Stripe's words, so that an operator finds them in Stripe's docs.
const NON_TRIVIAL_LABELS: Record<string, string> = {
  reverse_charge: 'Reverse charge',
  not_collecting: 'Not collecting in this jurisdiction',
  product_exempt: 'Product exempt',
  customer_exempt: 'Customer exempt',
  excluded_territory: 'Excluded territory',
  jurisdiction_unsupported: 'Jurisdiction unsupported',
  not_subject_to_tax: 'Not subject to tax',
  reduced_rated: 'Reduced rate',
  zero_rated: 'Zero rated',
  // Hardcount's own reasons. Usage is paid from credit, and the tax was in the
  // purchase of that credit (ADR-078). Credit that was bought in v0.12.0 or
  // earlier had no tax, and those lines have the second reason.
  paid_from_prepaid_credit: 'Paid from prepaid credit',
  prepaid_credit_purchase: 'Prepaid credit, not taxed',
}

// taxReasonLabel returns the words for the badge, or null if there is nothing
// to say. With awaitingCredit, credit does not cover the invoice yet, so its
// usage is not paid from credit yet.
export function taxReasonLabel(reason: string | undefined | null, awaitingCredit = false): string | null {
  if (!reason || reason === 'standard_rated') return null
  if (reason === 'paid_from_prepaid_credit' && awaitingCredit) return 'Not covered by credit yet'
  return NON_TRIVIAL_LABELS[reason] ?? reason
}

// ownReasonLegends returns a sentence for each of Hardcount's own reasons on
// the invoice, so that a line without tax does not look like a mistake. The PDF
// has the same words (internal/invoice/tax_legends.go). If credit does not
// cover the invoice yet, a sentence about that comes first. The PDF says it at
// the bottom.
export function ownReasonLegends(reasons: (string | undefined | null)[], awaitingCredit = false): string[] {
  const legends: string[] = []
  if (reasons.includes('paid_from_prepaid_credit')) {
    legends.push(...(awaitingCredit
      ? ['Your prepaid credit does not cover this invoice yet. Your next credit purchase pays it first.',
          'Any tax is charged when the credit that pays this invoice is bought.']
      : ['Paid from prepaid credit. Any tax was charged when the credit was bought.']))
  }
  if (reasons.includes('prepaid_credit_purchase')) {
    legends.push('Prepaid credit is not taxed when bought; any tax is charged on the usage it pays for.')
  }
  return legends
}
