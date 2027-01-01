// What the invoice page offers for a refund that was made in Stripe and is not
// recorded here (ADR-134). tests/stripeRefunds.test.ts checks the rules.
//
// The buttons come from GET /v1/invoices/{id}/stripe-refunds and not from the
// notice. The notice names at most one refund, and none if it is about a
// problem with the payment. It only decides which button comes first
// (primaryRefundId).

// The fields of such a refund that are needed here.
export interface StripeRefundRow {
  stripe_refund_id: string
  amount_cents: number
  currency: string
  status: string
  outcome: string
  review_reason?: string
}

// The fields of a credit note that are needed here.
export interface StripeRefundNote {
  id: string
  credit_note_number: string
  status: string
  refund_status: string
  refund_amount_cents: number
}

export interface StripeRefundChoices {
  // Credit notes whose own refund failed and had the same amount. This refund
  // can take its place. Only for the reason credit_note_refund_failed.
  attachTo: StripeRefundNote[]
  // Make a new credit note for it.
  record: boolean
  // Say that it was handled elsewhere. Always possible.
  dismiss: boolean
}

// flaggedStripeRefunds returns the refunds that wait for the operator, the
// oldest first. One without a credit note yet (credit_note_not_written) comes
// before all others, as in the notice. The credit that it paid for has not been
// taken back.
export function flaggedStripeRefunds<T extends StripeRefundRow>(refunds: readonly T[] | undefined): T[] {
  const flagged = (refunds ?? []).filter(r => r.outcome === 'needs_review')
  const unwritten = (r: T) => r.review_reason === 'credit_note_not_written'
  return [...flagged.filter(unwritten), ...flagged.filter(r => !unwritten(r))]
}

// primaryRefundId is the refund whose button is the main one: the one that the
// notice names, or else the first.
export function primaryRefundId(
  flagged: readonly StripeRefundRow[],
  noticeActions: readonly { code: string; target_id?: string }[],
): string | undefined {
  const named = noticeActions.find(a => a.code === 'record_stripe_refund')?.target_id
  return flagged.find(r => r.stripe_refund_id === named)?.stripe_refund_id ?? flagged[0]?.stripe_refund_id
}

// The reasons for which a credit note can be made. The server refuses the
// others: exceeds_creditable is more than is left on the invoice, and
// currency_mismatch is in another currency. The operator handles those in
// Stripe and dismisses them here.
//
// credit_note_not_written is a refund for which Hardcount has not made the note
// yet. Recording it makes the note, and for a top-up takes back the credit.
const RECORDABLE_REASONS = new Set(['seen_late', 'invoice_not_paid', 'credit_note_refund_failed', 'credit_note_not_written'])

// stripeRefundChoices returns what is offered for one refund. It checks the
// same as the server, so that no button leads to a refusal. To be recorded, the
// refund must have succeeded at Stripe and the invoice must be paid. One with
// the reason invoice_not_paid can be recorded once the invoice is paid.
export function stripeRefundChoices(
  refund: StripeRefundRow,
  invoice: { status: string; payment_status: string },
  creditNotes: readonly StripeRefundNote[],
): StripeRefundChoices {
  if (refund.outcome !== 'needs_review') return { attachTo: [], record: false, dismiss: false }
  const succeeded = refund.status === 'succeeded'
  const paid = invoice.status === 'paid' && invoice.payment_status === 'succeeded'
  const attachTo = succeeded && refund.review_reason === 'credit_note_refund_failed'
    ? creditNotes.filter(n =>
      n.status === 'issued' && n.refund_status === 'failed' && n.refund_amount_cents === refund.amount_cents)
    : []
  return {
    attachTo,
    record: succeeded && paid && RECORDABLE_REASONS.has(refund.review_reason ?? ''),
    dismiss: true,
  }
}

// recordConsequences says what recording will do. The customer gets no second
// refund, for a top-up the credit is taken back, and the credit note cannot be
// undone.
export function recordConsequences(billingReason: string | undefined): string[] {
  const lines = ['The customer is not refunded again.']
  if (billingReason === 'topup') lines.push('On this top-up it also removes the unused credit this refund paid for.')
  lines.push('The credit note is issued at once and can\u2019t be undone.')
  return lines
}

// dismissConsequences says that dismissing takes back no credit. Do not say
// that the customer keeps it, because a part may be used already.
export function dismissConsequences(billingReason: string | undefined): string[] {
  return billingReason === 'topup' ? ['Hardcount does not remove the credit this refund paid for.'] : []
}

// The most characters that the server takes.
const DISMISS_NOTE_MAX = 1000

// dismissNoteError is the error for the note, or ''. It counts as the server
// does: without spaces at the ends, and an emoji as one character.
export function dismissNoteError(note: string): string {
  const n = note.trim()
  if (!n) return 'Say how you handled this refund.'
  if ([...n].length > DISMISS_NOTE_MAX) return `Keep it to ${DISMISS_NOTE_MAX} characters or fewer.`
  return ''
}
