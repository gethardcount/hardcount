// The card refund of a credit note: which buttons it has, and how it is
// described. The list of credit notes and the invoice page both use it.
import type { Outcome } from './actionOutcomes'
import { formatCents } from './money'

// The fields of a credit note that are needed here.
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

// refundUnconfirmed is true if the result of a card refund is still not known
// an hour after the note was issued. The write after Stripe's answer may have
// failed. The server waits an hour too
// (domain.CreditNoteRefundNeedsAttentionSQL), because the refund may still be
// on its way. Retry refund finds out the result, because the server first looks
// for the refund at Stripe. Without the current time this returns false.
export function refundUnconfirmed(note: RefundNote, nowMs: number | undefined): boolean {
  if (nowMs === undefined || note.status !== 'issued' || note.refund_amount_cents <= 0) return false
  if (note.refund_status !== 'none') return false
  const issued = Date.parse(note.issued_at || note.created_at)
  return Number.isFinite(issued) && nowMs - issued > 60 * 60 * 1000
}

// retryRefundShown says whether to offer Retry refund: always until the refund
// has succeeded. The server asks Stripe before it sends another.
export function retryRefundShown(note: RefundNote, nowMs: number | undefined): boolean {
  if (note.status !== 'issued' || note.refund_amount_cents <= 0) return false
  return note.refund_status === 'failed' || note.refund_status === 'pending' || note.refund_status === 'unknown' || refundUnconfirmed(note, nowMs)
}

// canMarkReturnedAnotherWay is true only for a refund that failed. The server
// allows no other.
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

// cardRefundWords says how the card refund stands, for every message about it:
// a title and, if that is not enough, a sentence. card is the amount as text.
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

// retryRefundOutcome is the message after Retry refund, for the note that came
// back.
export function retryRefundOutcome(cn: Pick<RefundNote, 'currency' | 'refund_amount_cents' | 'refund_status'>): Outcome {
  const { tone, title, line } = cardRefundWords(cn.refund_status, formatCents(cn.refund_amount_cents, cn.currency))
  return line ? { tone, title, description: line } : { tone, title }
}

// markOutcome is the message after marking a refund as returned another way. It
// names the amount of the failed refund, as the question before it does. The
// note may have returned more in other ways.
export function markOutcome(note: Pick<RefundNote, 'credit_note_number' | 'currency' | 'refund_amount_cents'>): Outcome {
  return {
    tone: 'success',
    title: 'Marked as returned another way',
    description: `${note.credit_note_number} records ${formatCents(note.refund_amount_cents, note.currency)} as returned another way.`,
  }
}

// returnedAnotherWayBadge is the badge for a note that was marked so, or null.
export function returnedAnotherWayBadge(note: { returned_another_way_at?: string | null }): string | null {
  return note.returned_another_way_at ? 'returned another way' : null
}

// outOfBandWords says who returned the money that did not go to the card: the
// customer's bank after a dispute, or the operator.
function outOfBandWords(note: Pick<RefundNote, 'returned_by_bank'>): string {
  return note.returned_by_bank ? "returned by the customer's bank" : 'returned another way'
}

// creditNoteChannelLabel says where the money went. If all three parts are 0,
// the note lowered an unpaid invoice.
export function creditNoteChannelLabel(note: Pick<RefundNote, 'refund_amount_cents' | 'credit_amount_cents' | 'out_of_band_amount_cents' | 'returned_by_bank'>): string {
  const channels: string[] = []
  if (note.refund_amount_cents > 0) channels.push('refund')
  if (note.credit_amount_cents > 0) channels.push('credit')
  if ((note.out_of_band_amount_cents ?? 0) > 0) channels.push(outOfBandWords(note))
  return channels.length === 0 ? 'applied to invoice' : channels.join(' + ')
}

// channelDescription is creditNoteChannelLabel with the amounts. It also says
// how the card refund stands, because the note is listed for its other parts
// too.
export function channelDescription(note: RefundNote, nowMs: number | undefined): string {
  const amount = (cents: number) => formatCents(cents, note.currency)
  const parts: string[] = []
  if (note.refund_amount_cents > 0) parts.push(`${amount(note.refund_amount_cents)} → card${cardPartState(note, nowMs)}`)
  if (note.credit_amount_cents > 0) parts.push(`${amount(note.credit_amount_cents)} → credit`)
  const outOfBand = note.out_of_band_amount_cents ?? 0
  if (outOfBand > 0) parts.push(`${amount(outOfBand)} ${outOfBandWords(note)}`)
  return parts.join(' · ')
}

// adjustmentNotes returns the notes that a paid invoice lists: those of which a
// part is done, and those whose card refund has a button. Messages send the
// operator to these buttons, so they must be there. Credit and money returned
// another way are done at once.
export function adjustmentNotes<T extends RefundNote>(notes: readonly T[], nowMs: number | undefined): T[] {
  return notes.filter(cn =>
    cn.credit_amount_cents > 0 ||
    (cn.out_of_band_amount_cents ?? 0) > 0 ||
    (cn.refund_amount_cents > 0 && cn.refund_status === 'succeeded') ||
    retryRefundShown(cn, nowMs))
}

// cardPartState says how the card refund stands, and is empty once it has
// succeeded.
export function cardPartState(cn: RefundNote, nowMs: number | undefined): string {
  if (cn.refund_status === 'succeeded') return ''
  if (cn.refund_status === 'failed') return ' (refund failed)'
  if (cn.refund_status === 'unknown' || refundUnconfirmed(cn, nowMs)) return ' (refund not confirmed)'
  return ' (refund pending)'
}
