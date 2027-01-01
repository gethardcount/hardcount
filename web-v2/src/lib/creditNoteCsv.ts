// The file of credit notes. Each row has its currency, because the amounts
// alone would not say which it is.

export interface CreditNoteCsvInput {
  credit_note_number: string
  status: string
  currency: string
  refund_amount_cents: number
  refund_status?: string | null
  credit_amount_cents: number
  out_of_band_amount_cents?: number | null
  reason: string
  total_cents: number
  issued_at?: string | null
  created_at: string
}

export const CREDIT_NOTE_CSV_HEADERS = ['Number', 'Customer', 'Invoice', 'Status', 'Refund', 'Refund status', 'Credit', 'Returned another way', 'Reason', 'Amount', 'Currency', 'Date']

// creditNoteMatchesSearch looks for the text in the note's number and reason,
// the customer's name and the invoice's number. Capitals make no difference.
export function creditNoteMatchesSearch(
  n: Pick<CreditNoteCsvInput, 'credit_note_number' | 'reason'>, search: string, customerName?: string, invoiceNumber?: string,
): boolean {
  const q = search.toLowerCase()
  return [n.credit_note_number, n.reason, customerName, invoiceNumber].some(s => s?.toLowerCase().includes(q))
}

const amount = (cents: number) => (cents / 100).toFixed(2)

export function creditNoteCsvRow(n: CreditNoteCsvInput, customerName: string, invoiceNumber: string): string[] {
  return [
    n.credit_note_number,
    customerName,
    invoiceNumber,
    n.status,
    amount(n.refund_amount_cents),
    // Without this, a refund that failed would look like money that was paid
    // back.
    n.refund_amount_cents > 0 ? (n.refund_status || '') : '',
    amount(n.credit_amount_cents),
    amount(n.out_of_band_amount_cents ?? 0),
    n.reason,
    amount(n.total_cents),
    n.currency,
    n.issued_at || n.created_at,
  ]
}
