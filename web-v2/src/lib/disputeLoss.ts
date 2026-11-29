// "Record the loss": the button on a top-up's lost dispute whose credit note
// is not written yet (the notice's record_dispute_loss action). It asks
// first, and its toast reads the credit note the server wrote.
import type { Outcome } from './actionOutcomes'
import { formatCents } from './money'

export function recordLossConfirm(dispute: { amount_cents: number; currency: string }): { title: string; body: string; action: string } {
  const amount = formatCents(dispute.amount_cents, dispute.currency)
  return {
    title: `Record the loss of ${amount}?`,
    body: `Hardcount writes a credit note for ${amount} as returned by the customer's bank, and takes back the unused credit that money paid for. Nothing is sent to the card.`,
    action: 'Record the loss',
  }
}

export function recordLossOutcome(cn: { credit_note_number: string; total_cents: number; currency: string }): Outcome {
  return {
    tone: 'success',
    title: 'Loss recorded',
    description: `${cn.credit_note_number} records ${formatCents(cn.total_cents, cn.currency)} as returned by the customer's bank.`,
  }
}
