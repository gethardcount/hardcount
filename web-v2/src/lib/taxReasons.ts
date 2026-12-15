// taxReasonLabel maps Stripe's canonical per-line `taxability_reason` values
// (see https://stripe.com/docs/api/tax/calculations/object#tax_calculation_object-line_items-tax_breakdown-taxability_reason)
// to human-readable casing for the dashboard badge.
//
// We deliberately render only non-trivial reasons. `standard_rated` (the
// default sales-tax path) and `''` (non-Stripe providers / pre-#4 invoices)
// would just add noise to the line item table — the operator already sees
// the Tax column for that case. Reasons not in the map fall back to the raw
// string so a future Stripe addition still surfaces, just without polished
// casing. Keep this file small and copy the wording verbatim from Stripe's
// docs where reasonable so the operator can grep their docs and find a hit.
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
  // Hardcount's own reasons, not Stripe's. A usage line is paid from prepaid
  // credit, whose purchase carried the tax (ADR-078 amendment 2026-12-09).
  // Credit bought on v0.12.0 or earlier was untaxed; its lines keep the old one.
  paid_from_prepaid_credit: 'Paid from prepaid credit',
  prepaid_credit_purchase: 'Prepaid credit, not taxed',
}

// taxReasonLabel returns the human-readable label for a Stripe taxability
// reason, or null when the reason is trivial (empty, standard_rated) and
// should not render a badge. A usage line of an invoice that credit does not
// cover yet (awaitingCredit, invoiceTerminal.ts) is not paid from credit yet.
export function taxReasonLabel(reason: string | undefined | null, awaitingCredit = false): string | null {
  if (!reason || reason === 'standard_rated') return null
  if (reason === 'paid_from_prepaid_credit' && awaitingCredit) return 'Not covered by credit yet'
  return NON_TRIVIAL_LABELS[reason] ?? reason
}

// ownReasonLegends is the PDF's legend for Hardcount's own reasons, in its
// words (internal/invoice/tax_legends.go): one sentence per reason found on
// the invoice's lines, so a line with no tax does not read as a mistake. On an
// invoice that credit does not cover yet, the PDF's footer status, the hosted
// page's sentence, comes first: this page has no status line.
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
