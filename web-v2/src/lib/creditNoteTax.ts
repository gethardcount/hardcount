// The sub-fact under a credit note on the invoice page: the note's tax and
// how it reaches Stripe Tax (ADR-143).
import { formatCents } from './money'

export interface TaxNote {
  tax_amount_cents?: number
  tax_transaction_id?: string
  tax_reversal_mode: 'lines' | 'flat' | 'none'
  tax_reversal_error?: string
}

// taxReversalText says the note's tax and whether Stripe Tax has recorded
// it: the reversal's id is stored when Stripe records it. A flat refund also
// says that Stripe works out its own split, which can differ only when the
// invoice carries tax (invoiceTaxed). A note still waiting for its reversal
// adds why the last try failed, when one did. A note that owes no reversal
// shows its tax alone, or nothing when it has none.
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
