// A credit note's card refund, as the Credit notes page row and the invoice
// page's Post-payment adjustments show it: which buttons it offers, what
// "Mark as returned another way" asks and says, and how a note reads.
import type { Outcome } from './actionOutcomes'
import { formatCents } from './money'

// The fields of a credit note these rules read.
export interface RefundNote {
  status: string
  credit_note_number: string
  currency: string
  refund_amount_cents: number
  credit_amount_cents: number
  out_of_band_amount_cents?: number | null
  refund_status: string
  issued_at?: string | null
  created_at: string
  returned_another_way_at?: string | null
  returned_by_bank?: boolean
}

// refundUnconfirmed: an issued note with a card refund whose result was
// never recorded (refund_status none: a failed write after Stripe answered,
// or a crash in that window) an hour after it was issued. The backend's
// needs-attention filter (domain.CreditNoteRefundNeedsAttentionSQL) waits
// the same hour, so a refund still being sent is not flagged. Retry refund
// recovers it: the server looks for the Stripe refund before sending one.
// While now is not known (undefined), no refund reads as unconfirmed.
export function refundUnconfirmed(note: RefundNote, nowMs: number | undefined): boolean {
  if (nowMs === undefined || note.status !== 'issued' || note.refund_amount_cents <= 0) return false
  if (note.refund_status !== 'none') return false
  const issued = Date.parse(note.issued_at || note.created_at)
  return Number.isFinite(issued) && nowMs - issued > 60 * 60 * 1000
}

// retryRefundShown: Retry refund is offered while the card refund has not
// succeeded: failed, pending, unknown (the server checks Stripe before it
// sends a new one) or never confirmed.
export function retryRefundShown(note: RefundNote, nowMs: number | undefined): boolean {
  if (note.status !== 'issued' || note.refund_amount_cents <= 0) return false
  return note.refund_status === 'failed' || note.refund_status === 'pending' || note.refund_status === 'unknown' || refundUnconfirmed(note, nowMs)
}

// canMarkReturnedAnotherWay: the server marks only a failed card refund.
export function canMarkReturnedAnotherWay(note: RefundNote): boolean {
  return note.status === 'issued' && note.refund_status === 'failed' && note.refund_amount_cents > 0
}

export function markConfirm(note: RefundNote): { title: string; lines: string[]; action: string } {
  const amount = formatCents(note.refund_amount_cents, note.currency)
  return {
    title: `Mark ${amount} as returned another way?`,
    lines: [
      "Use this once you have paid the customer back outside Stripe, or once the customer's bank returned the money in a dispute you lost.",
      `Hardcount stops trying the card and records ${amount} as returned another way on ${note.credit_note_number}.`,
      "This can't be undone.",
    ],
    action: 'Mark as returned another way',
  }
}

// cardRefundWords is how a note's card refund of card (formatted) stands, in
// the words the refund's toasts share: a title and, unless the title says it
// all, a sentence.
export function cardRefundWords(refundStatus: string, card: string): { tone: Outcome['tone']; title: string; line?: string } {
  switch (refundStatus) {
    case 'succeeded':
      return { tone: 'success', title: `Refunded ${card}` }
    case 'pending':
      return { tone: 'info', title: 'Refund on its way', line: `The card refund of ${card} is with Stripe.` }
    case 'failed':
      return { tone: 'warning', title: 'Card refund failed', line: `The card refund of ${card} failed: retry it, or mark it as returned another way, on the credit note.` }
    default:
      return {
        tone: 'warning',
        title: 'Card refund not confirmed',
        line: `Hardcount couldn't confirm the card refund of ${card} with Stripe; Retry refund on the credit note checks Stripe first.`,
      }
  }
}

// retryRefundOutcome is Retry refund's toast, read from the note it answers
// with.
export function retryRefundOutcome(cn: Pick<RefundNote, 'currency' | 'refund_amount_cents' | 'refund_status'>): Outcome {
  const { tone, title, line } = cardRefundWords(cn.refund_status, formatCents(cn.refund_amount_cents, cn.currency))
  return line ? { tone, title, description: line } : { tone, title }
}

// markOutcome names the amount the mark moved: the failed card refund, the
// figure the confirm names (the server moves exactly that or refuses). The
// note's whole returned-another-way amount can be more.
export function markOutcome(note: Pick<RefundNote, 'credit_note_number' | 'currency' | 'refund_amount_cents'>): Outcome {
  return {
    tone: 'success',
    title: 'Marked as returned another way',
    description: `${note.credit_note_number} records ${formatCents(note.refund_amount_cents, note.currency)} as returned another way.`,
  }
}

// returnedAnotherWayBadge is the badge of a note whose failed card refund
// was marked as returned another way.
export function returnedAnotherWayBadge(note: { returned_another_way_at?: string | null }): string | null {
  return note.returned_another_way_at ? 'returned another way' : null
}

// outOfBandWords says who returned a note's money that did not go to the card:
// the customer's bank, in a dispute it won, or the operator.
function outOfBandWords(note: Pick<RefundNote, 'returned_by_bank'>): string {
  return note.returned_by_bank ? "returned by the customer's bank" : 'returned another way'
}

// creditNoteChannelLabel names where a note's total went. All three parts
// zero is a note that took money off an unpaid invoice.
export function creditNoteChannelLabel(note: Pick<RefundNote, 'refund_amount_cents' | 'credit_amount_cents' | 'out_of_band_amount_cents' | 'returned_by_bank'>): string {
  const channels: string[] = []
  if (note.refund_amount_cents > 0) channels.push('refund')
  if (note.credit_amount_cents > 0) channels.push('credit')
  if ((note.out_of_band_amount_cents ?? 0) > 0) channels.push(outOfBandWords(note))
  return channels.length === 0 ? 'applied to invoice' : channels.join(' + ')
}

// channelDescription is creditNoteChannelLabel with each part's amount, for a
// note under Post-payment adjustments. The card part says its state, since a
// note with other money in it is listed whatever its card refund did.
export function channelDescription(note: RefundNote, nowMs: number | undefined): string {
  const amount = (cents: number) => formatCents(cents, note.currency)
  const parts: string[] = []
  if (note.refund_amount_cents > 0) parts.push(`${amount(note.refund_amount_cents)} → card${cardPartState(note, nowMs)}`)
  if (note.credit_amount_cents > 0) parts.push(`${amount(note.credit_amount_cents)} → credit`)
  const outOfBand = note.out_of_band_amount_cents ?? 0
  if (outOfBand > 0) parts.push(`${amount(outOfBand)} ${outOfBandWords(note)}`)
  return parts.join(' · ')
}

// adjustmentNotes are the notes a paid invoice lists under Post-payment
// adjustments: each that settled a part (credit and money returned another
// way settle at once, a card refund when it succeeds), and each whose card
// refund has a button (retryRefundShown, canMarkReturnedAnotherWay), so the
// buttons the toasts point to are there.
export function adjustmentNotes<T extends RefundNote>(notes: readonly T[], nowMs: number | undefined): T[] {
  return notes.filter(cn =>
    cn.credit_amount_cents > 0 ||
    (cn.out_of_band_amount_cents ?? 0) > 0 ||
    (cn.refund_amount_cents > 0 && cn.refund_status === 'succeeded') ||
    retryRefundShown(cn, nowMs))
}

// cardPartState is what follows a note's card part on the invoice page: ''
// once the refund succeeded, otherwise how it stands.
export function cardPartState(cn: RefundNote, nowMs: number | undefined): string {
  if (cn.refund_status === 'succeeded') return ''
  if (cn.refund_status === 'failed') return ' (refund failed)'
  if (cn.refund_status === 'unknown' || refundUnconfirmed(cn, nowMs)) return ' (refund not confirmed)'
  return ' (refund pending)'
}
