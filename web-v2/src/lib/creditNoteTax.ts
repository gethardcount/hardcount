// The line about tax under a credit note on the invoice page (ADR-143).
import { formatCents } from './money'

export interface TaxNote {
  tax_amount_cents?: number
  tax_transaction_id?: string
  tax_reversal_mode: 'lines' | 'flat' | 'none'
  tax_reversal_error?: string
}

// taxReversalText says how much tax the note has, and whether Stripe Tax has
// recorded it. If not, it says why the last try failed. For a 'flat' note of an
// invoice with tax, it adds that Stripe splits the amount in its own way. A
// note that Stripe does not need to hear about shows only its tax, or nothing
// if it has none.
export function taxReversalText(cn: TaxNote, currency: string, invoiceTaxed: boolean): string | null {
  const text = reversalText(cn, currency, invoiceTaxed)
  if (text && !cn.tax_transaction_id && cn.tax_reversal_error) {
    return `${text} The last try failed: ${cn.tax_reversal_error}`
  }
  return text
}

function reversalText(cn: TaxNote, currency: string, invoiceTaxed: boolean): string | null {
  const cents = cn.tax_amount_cents ?? 0
  const tax = cents > 0 ? `Tax ${formatCents(cents, currency)}` : 'No tax on this note'
  const recorded = !!cn.tax_transaction_id
  switch (cn.tax_reversal_mode) {
    case 'lines':
      return recorded ? `↳ ${tax}, recorded in Stripe Tax.` : `↳ ${tax}, not yet recorded in Stripe Tax.`
    case 'flat':
      if (recorded) {
        const split = invoiceTaxed ? ' Stripe worked out its own split, so its figure can differ by a few cents.' : ''
        return `↳ ${tax}, recorded in Stripe Tax as a flat refund.${split}`
      }
      return `↳ ${tax}, not yet recorded in Stripe Tax. It goes as a flat refund` +
        (invoiceTaxed ? ", and Stripe's own split can differ by a few cents." : '.')
    default:
      return cents > 0 ? `↳ ${tax}` : null
  }
}
