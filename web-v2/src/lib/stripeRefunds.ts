// Refunds made in Stripe outside Hardcount (ADR-134): what the invoice page
// offers for each one Hardcount flagged instead of recording. Pure, so each
// rule is pinned by tests/stripeRefunds.test.ts; the page only renders it.
//
// The rows come from GET /v1/invoices/{id}/stripe-refunds, so every flagged
// refund gets Dismiss (and Attach where it fits), also on a payment anomaly's
// notice, which names a refund but keeps the anomaly's reason. Record follows
// the notice's own action (record_stripe_refund), which names the one refund
// the server can record now.

// The fields of a refund made in Stripe these rules read
// (components["schemas"]["InvoiceStripeRefund"]).
export interface StripeRefundRow {
  stripe_refund_id: string
  amount_cents: number
  currency: string
  status: string
  reason?: string
  outcome: string
  review_reason?: string
}

// The fields of a credit note on the invoice these rules read.
export interface StripeRefundNote {
  id: string
  credit_note_number: string
  status: string
  refund_status: string
  refund_amount_cents: number
}

export interface StripeRefundChoices {
  // Credit notes whose own card refund failed and whose refund amount is this
  // refund's: the refund can become their card refund. Offered only for the
  // review reason credit_note_refund_failed, the case the server flags it for.
  attachTo: StripeRefundNote[]
  // Record it as a new credit note linked to the refund.
  record: boolean
  // Mark it handled outside Hardcount. Always offered for a flagged refund.
  dismiss: boolean
}

// Refunds the operator still has to act on, oldest first as the API sends
// them, except that one whose credit note is not written yet comes first:
// its customer can still spend the credit it paid for, and the notice shows
// it before a newer refund flagged for another reason.
export function flaggedStripeRefunds<T extends StripeRefundRow>(refunds: readonly T[] | undefined): T[] {
  const flagged = (refunds ?? []).filter(r => r.outcome === 'needs_review')
  const unwritten = (r: T) => r.review_reason === 'credit_note_not_written'
  return [...flagged.filter(unwritten), ...flagged.filter(r => !unwritten(r))]
}

// stripeRefundChoices is what the notice offers for one flagged refund. Record
// is offered when the notice's action names this refund, and Attach follows
// the server's own checks, so a button is never offered for a request it
// refuses: the refund succeeded at Stripe, and Record needs a paid invoice.
export function stripeRefundChoices(
  refund: StripeRefundRow,
  invoice: { status: string; payment_status: string },
  creditNotes: readonly StripeRefundNote[],
  noticeActions: readonly { code: string; target_id?: string }[],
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
    record: succeeded && paid && noticeActions.some(a => a.code === 'record_stripe_refund' && a.target_id === refund.stripe_refund_id),
    dismiss: true,
  }
}

// recordConsequences is what the Record dialog says follows: the customer is
// not refunded again, on a top-up the note takes back the credit the refund
// paid for, and the note is final.
export function recordConsequences(billingReason: string | undefined): string[] {
  const lines = ['The customer is not refunded again.']
  if (billingReason === 'topup') lines.push('On this top-up it also takes back the unused credit this refund paid for.')
  lines.push('The credit note is issued at once and can\u2019t be undone.')
  return lines
}

// dismissConsequences is what the Dismiss dialog adds on a top-up: no note
// takes back the credit the refund paid for.
export function dismissConsequences(billingReason: string | undefined): string[] {
  return billingReason === 'topup' ? ['The customer keeps the credit this refund paid for.'] : []
}

// The reason a recorded note carries, as the webhook path writes it
// (creditnote.stripeRefundCreditNoteReason), so a note recorded from the
// dashboard reads like one Hardcount recorded itself, and searching the
// credit notes for "Refunded in Stripe" finds both.
export function stripeRefundNoteReason(stripeReason: string | undefined): string {
  const r = (stripeReason ?? '').replace(/_/g, ' ').trim()
  return r ? `Refunded in Stripe: ${r}` : 'Refunded in Stripe'
}

// recordStripeRefundRequest is the POST /v1/credit-notes body that records a
// refund made in Stripe: one line for the refund's amount, all of it the card
// refund, which is that refund (stripe_refund_id), issued at once, nothing to
// the credit balance. The server reads the refund from Stripe and refuses any
// other amount. Same line as the webhook path writes.
export function recordStripeRefundRequest(invoiceId: string, refund: StripeRefundRow) {
  return {
    invoice_id: invoiceId,
    reason: stripeRefundNoteReason(refund.reason),
    refund_amount_cents: refund.amount_cents,
    credit_amount_cents: 0,
    out_of_band_amount_cents: 0,
    auto_issue: true,
    stripe_refund_id: refund.stripe_refund_id,
    lines: [{
      description: `Refund made in Stripe (${refund.stripe_refund_id})`,
      quantity: 1,
      unit_amount_cents: refund.amount_cents,
    }],
  }
}

// The most a dismissal note may be, as the server checks it.
const DISMISS_NOTE_MAX = 1000

// dismissNoteError is the line under the dismissal note, or '' when it can
// be sent. The server trims the note and counts characters (code points),
// not UTF-16 units, so an emoji counts once here too.
export function dismissNoteError(note: string): string {
  const n = note.trim()
  if (!n) return 'Say how you handled this refund.'
  if ([...n].length > DISMISS_NOTE_MAX) return `Keep it to ${DISMISS_NOTE_MAX} characters or fewer.`
  return ''
}
