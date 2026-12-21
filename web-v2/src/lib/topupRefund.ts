// What the "Refund unused credit" dialog on a paid top-up says and sends.
// Every figure comes from the server: the preview
// (GET /v1/invoices/{id}/unused-credit) works out the unused credit, the
// refund and its split with the refund's own steps, and the toast reads the
// credit note the refund answers with. Nothing here computes money.
import type { RefundInvoiceUnusedCreditBody } from './gen/schemas/refundInvoiceUnusedCreditBody'
import type { UnusedCreditRefundPreview } from './gen/schemas/unusedCreditRefundPreview'
import type { Outcome } from './actionOutcomes'
import { cardRefundWords } from './creditNoteRefunds'
import { formatCents } from './money'
import { errorSentence, outcomeUnknown } from './errorCopy'
import type { RetryKeys } from './retryKeys'

export type RefundChoice = 'all' | 'part'

// canRefundUnusedCredit: a paid top-up offers "Refund unused credit".
// Unpaid, it is a draft that granted nothing.
export function canRefundUnusedCredit(inv: { status: string; billing_reason?: string }): boolean {
  return inv.billing_reason === 'topup' && inv.status === 'paid'
}

// The unused credit already counts the usage not invoiced yet as used.
export const KEPT_BACK_LINE = 'Usage so far this period is kept back.'

export function unusedCreditLine(customer: string, p: UnusedCreditRefundPreview): string {
  return `${customer} can still spend ${formatCents(p.unused_credit_cents, p.currency)} of the credit this top-up bought.`
}

// refundLine is the cash and, when it differs, the credit it takes back: all
// the unused credit, or the part asked for unless that part takes it all.
// They differ for a top-up sold at a discount, or when the payment has
// already returned money, so the line names no cause.
export function refundLine(p: UnusedCreditRefundPreview, choice: RefundChoice, partCents: number): string {
  const credit = choice === 'all' || p.takes_all ? p.unused_credit_cents : partCents
  const cash = formatCents(p.refund_cents, p.currency)
  return p.refund_cents === credit ? `Refund: ${cash}` : `Refund: ${cash} for ${formatCents(credit, p.currency)} of credit.`
}

export function refundButtonLabel(p: UnusedCreditRefundPreview): string {
  return `Refund ${formatCents(p.refund_cents, p.currency)}`
}

// whereItGoes says where the refund goes, from the preview's split, and
// what earlier documents already returned on the payment. The part returned
// another way is recorded by the refund itself, so the operator is told to
// pay it, not to record it.
export function whereItGoes(p: UnusedCreditRefundPreview): string[] {
  const fmt = (cents: number) => formatCents(cents, p.currency)
  const card = p.refund_amount_cents
  const other = p.out_of_band_amount_cents
  let where: string
  if (!p.paid_by_card) {
    where = `This top-up was paid outside Stripe, so pay the customer back yourself. Hardcount records ${fmt(other)} as returned another way.`
  } else if (other === 0) {
    where = `To the customer's card: ${fmt(card)}.`
  } else if (card === 0) {
    // After a lost dispute, nothing more can go back to the card.
    where = `The card can't take any more, so pay the customer back yourself. Hardcount records ${fmt(other)} as returned another way.`
  } else {
    where = `To the customer's card: ${fmt(card)}. Pay the other ${fmt(other)} back yourself: Hardcount records it as returned another way.`
  }
  return p.already_returned_cents > 0 ? [where, `Already returned on this payment: ${fmt(p.already_returned_cents)}.`] : [where]
}

// movesToAll: a part that returns the last of the payment takes all the
// unused credit, so the dialog moves to All of it (and says takesAllLine)
// instead of showing the server's refusal, which asks for all_unused_credit.
export function movesToAll(p: UnusedCreditRefundPreview, choice: RefundChoice): boolean {
  return choice === 'part' && p.takes_all
}

// RefundChoiceState is the dialog's choice: all the unused credit or a part,
// the amount typed for the part, and whether the dialog moved to All of it
// (it then says why, until a new amount is typed).
export interface RefundChoiceState {
  choice: RefundChoice
  partInput: string
  movedToAll: boolean
}

export type RefundChoiceEvent =
  | { type: 'choose'; choice: RefundChoice }
  | { type: 'type'; partInput: string }
  | { type: 'partPreview'; preview: UnusedCreditRefundPreview }

// refundChoiceStep is the choice after an event. A part preview that takes
// all moves to All of it and clears the amount, so choosing Part again starts
// from an empty field instead of moving back at once.
export function refundChoiceStep(s: RefundChoiceState, e: RefundChoiceEvent): RefundChoiceState {
  switch (e.type) {
    case 'choose':
      return { ...s, choice: e.choice }
    case 'type':
      return { ...s, partInput: e.partInput, movedToAll: false }
    case 'partPreview':
      return movesToAll(e.preview, s.choice) ? { choice: 'all', partInput: '', movedToAll: true } : s
  }
}

// partAmountSettled: the figures follow the typed part after a pause, so
// Refund waits until they are for the amount the field shows.
export function partAmountSettled(choice: RefundChoice, partInput: string, partText: string): boolean {
  return choice === 'all' || partInput.trim() === partText
}

export function takesAllLine(p: UnusedCreditRefundPreview): string {
  return `This refund returns the last of the payment, so it takes all ${formatCents(p.unused_credit_cents, p.currency)} of unused credit.`
}

// previewRefusal is where a refusal the refund would answer is shown, with the
// server's sentence: a refusal of the whole refund fills the dialog (its only
// button is Close), and a refusal of a part goes under the amount, which the
// operator can change. null when nothing is refused, or the dialog moves to
// All of it instead.
export function previewRefusal(p: UnusedCreditRefundPreview, choice: RefundChoice): { place: 'dialog' | 'field'; message: string } | null {
  if (!p.refused || movesToAll(p, choice)) return null
  return { place: choice === 'all' ? 'dialog' : 'field', message: p.refused.message }
}

// unusedCreditRefundRequest is the refund as the preview worked it out: the
// same credit and the preview's own split between the card and money
// returned another way.
// The top-up goes in the route's path, not the body.
export function unusedCreditRefundRequest(choice: RefundChoice, partCents: number, p: UnusedCreditRefundPreview): RefundInvoiceUnusedCreditBody {
  return {
    ...(choice === 'all' ? { all_unused_credit: true } : { credit_cents: partCents }),
    refund_amount_cents: p.refund_amount_cents,
    out_of_band_amount_cents: p.out_of_band_amount_cents,
  }
}

// The fields of the refund's credit note the toast reads.
interface UnusedCreditRefundNote {
  credit_note_number: string
  currency: string
  refund_amount_cents: number
  out_of_band_amount_cents: number
  refund_status: string
  credit_taken_back_cents?: number
}

// refundOutcome is the toast, read from the credit note the refund wrote: what
// went to the card and how that refund stands, and what was recorded as
// returned another way.
export function refundOutcome(cn: UnusedCreditRefundNote): Outcome {
  const fmt = (cents: number) => formatCents(cents, cn.currency)
  const taken = `${fmt(cn.credit_taken_back_cents ?? 0)} of credit taken back on ${cn.credit_note_number}.`
  if (cn.refund_amount_cents === 0) {
    return {
      tone: 'success',
      title: 'Refund recorded',
      description: `${cn.credit_note_number} records ${fmt(cn.out_of_band_amount_cents)} as returned another way and takes back ${fmt(cn.credit_taken_back_cents ?? 0)} of credit.`,
    }
  }
  const { tone, title, line } = cardRefundWords(cn.refund_status, fmt(cn.refund_amount_cents))
  const other = cn.out_of_band_amount_cents > 0 ? `${fmt(cn.out_of_band_amount_cents)} is recorded as returned another way.` : ''
  return { tone, title, description: [taken, line, other].filter(Boolean).join(' ') }
}

export const REFUND_UNKNOWN = "We didn't hear back. Check the credit notes before trying again: the refund may have gone through."

// REFUND_ENDED: the try under the kept key ended without saying what it did,
// and the key is dropped.
export const REFUND_ENDED = "We didn't hear back, and the first try has ended. Check the credit notes before trying again: the next try is a new refund."

// REFUND_VALUES_DIFFER: the server refused a try under the kept key whose
// request differs from the first. The operator changed nothing: the
// preview's figures did.
export const REFUND_VALUES_DIFFER = 'The figures changed since the first try. Check the credit notes: if the first refund is there, close this; if not, refund again.'

// REFUND_UNANSWERED: a try under the kept key has not finished yet (409
// conflict_idempotency), and the key is kept.
export const REFUND_UNANSWERED = "The first try hasn't answered yet. Refund again in a moment: that can't refund twice."

// keepRefundKey applies a failed try to the invoice's kept key: an answer
// that settles drops it, and a result unknown marks it, so a later try still
// reads as unknown.
export function keepRefundKey(keys: RetryKeys, invoiceId: string, f: RefundFailure): void {
  if (f.settles) keys.settle(invoiceId)
  else if (f.unknown) keys.markUnknown(invoiceId)
}

export interface RefundFailure {
  // true: the refund may have been made, by this try or an earlier one under
  // the invoice's key. Drawn as uncertain, not as an error.
  unknown: boolean
  // true: the answer says what became of the tries under the key. The key
  // is dropped, and the next try is a new refund.
  settles: boolean
  message: string
}

// refundFailure says what a failed refund means: whether the refund may have
// been made, whether the invoice's Idempotency-Key (lib/retryKeys) is kept
// for the next try, and the words for it. While a try under the key may have
// made the refund, the key is kept, so the next try gets that refund back
// from the server instead of making a second one. A refusal is the server's
// sentence.
export function refundFailure(err: unknown, earlierUnknown: boolean): RefundFailure {
  const { code } = typeof err === 'object' && err !== null ? (err as { code?: unknown }) : {}
  const { unknown, settles } = refundTryOutcome(err, earlierUnknown)
  let message: string
  if (code === 'conflict_idempotency') message = REFUND_UNANSWERED
  else if (unknown) message = settles ? REFUND_ENDED : REFUND_UNKNOWN
  else if (code === 'idempotency_error') message = REFUND_VALUES_DIFFER
  else message = errorSentence(err)
  return { unknown, settles, message }
}

// The statuses the credit-note handler refuses a request with. A 409 or 422
// from the idempotency layer has its own code, read before these.
const HANDLER_REFUSALS = new Set([400, 404, 409, 412, 422])

// refundTryOutcome reads the answer to a try, in this order:
//   - No answer from the API: status 0, or an error that is not the API's.
//     The request may have been sent. Unknown; keep the key.
//   - conflict_idempotency_unresolved (the try under the key died without an
//     answer), or a stored answer sent again (Idempotent-Replayed) that is a
//     bare 5xx (lib/errorCopy outcomeUnknown): the earlier try has ended
//     without saying what it did. Unknown; settle.
//   - Any other stored answer says what happened. Settle.
//   - A bare 5xx. Unknown; keep the key.
//   - conflict_idempotency: a try under the key has not answered. Unknown
//     until it ends; keep the key.
//   - idempotency_error: other values under a key the server has seen.
//     Nothing was made; settle.
//   - A refusal from the handler (HANDLER_REFUSALS), or a 5xx with its own
//     code such as provider_error: settle. The handler runs only for a key
//     with no stored answer, so no earlier try under the key made a refund.
//   - Anything else: an answer given before the server reads the key: the
//     session check (401), the cross-site check (403), the rate limit (429)
//     or a service that is unavailable (503). It says nothing about an
//     earlier try under the key, so the key is kept, and after an earlier try
//     whose result is unknown it still reads as unknown.
function refundTryOutcome(err: unknown, earlierUnknown: boolean): { unknown: boolean; settles: boolean } {
  const { status, code, replayed } = typeof err === 'object' && err !== null
    ? (err as { status?: unknown; code?: unknown; replayed?: unknown })
    : {}
  const keep = { unknown: true, settles: false }
  if (typeof status !== 'number' || status === 0) return keep
  if (code === 'conflict_idempotency_unresolved' || (replayed === true && outcomeUnknown(err))) return { unknown: true, settles: true }
  if (replayed === true) return { unknown: false, settles: true }
  if (outcomeUnknown(err)) return keep
  if (code === 'conflict_idempotency') return keep
  if (code === 'idempotency_error') return { unknown: false, settles: true }
  if (HANDLER_REFUSALS.has(status) || (status >= 500 && status !== 503)) return { unknown: false, settles: true }
  return earlierUnknown ? keep : { unknown: false, settles: false }
}
