import { formatTaxRate, type LineItem } from './api'

// taxRowsByPlaceAndRate adds up the tax of the lines, with a row for each place
// and rate, in the order of the lines. The PDF does the same
// (aggregateTaxByJurisdiction in internal/invoice/pdf.go). Negative tax counts
// too, so that the rows add up to the invoice's tax.
export function taxRowsByPlaceAndRate(
  items: Pick<LineItem, 'tax_jurisdiction' | 'tax_rate' | 'tax_amount_cents'>[],
): { label: string; amount: number }[] {
  const totals = new Map<string, number>()
  for (const { tax_jurisdiction: place, tax_rate: rate = 0, tax_amount_cents: amount } of items) {
    if (!amount || !place) continue
    const label = rate > 0 ? `${place} (${formatTaxRate(rate)}%)` : place
    totals.set(label, (totals.get(label) ?? 0) + amount)
  }
  return [...totals].map(([label, amount]) => ({ label, amount }))
}
