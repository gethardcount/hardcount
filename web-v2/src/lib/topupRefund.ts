// What the dialog "Refund unused credit" says and sends. Every amount comes
// from the server: before the refund from GET /v1/invoices/{id}/unused-credit,
// and after it from the credit note. Never work out an amount here.
import type { RefundInvoiceUnusedCreditBody } from './gen/schemas/refundInvoiceUnusedCreditBody'
import type { UnusedCreditRefundPreview } from './gen/schemas/unusedCreditRefundPreview'
import type { Outcome } from './actionOutcomes'
import { cardRefundWords } from './creditNoteRefunds'
import { formatCents } from './money'
import { errorSentence, outcomeUnknown } from './errorCopy'
import type { RetryKeys } from './retryKeys'

export type RefundChoice = 'all' | 'part'

// canRefundUnusedCredit is true for a paid top-up. An unpaid one has given no
// credit.
export function canRefundUnusedCredit(inv: { status: string; billing_reason?: string }): boolean {
  return inv.billing_reason === 'topup' && inv.status === 'paid'
}

// Usage that is not invoiced yet already counts as used.
export const KEPT_BACK_LINE = 'Usage so far this period is kept back.'

export function unusedCreditLine(customer: string, p: UnusedCreditRefundPreview): string {
  return `${customer} can still spend ${formatCents(p.unused_credit_cents, p.currency)} of the credit this top-up bought.`
}

// refundLine says what is paid back and, if it differs, how much credit is
// taken back for it. They differ after a discount, or if a part of the payment
// was returned before. So do not name a reason.
export function refundLine(p: UnusedCreditRefundPreview, choice: RefundChoice, partCents: number): string {
  const credit = choice === 'all' || p.takes_all ? p.unused_credit_cents : partCents
  const cash = formatCents(p.refund_cents, p.currency)
  return p.refund_cents === credit ? `Refund: ${cash}` : `Refund: ${cash} for ${formatCents(credit, p.currency)} of credit.`
}

export function refundButtonLabel(p: UnusedCreditRefundPreview): string {
  return `Refund ${formatCents(p.refund_cents, p.currency)}`
}

// whereItGoes says where the money goes: all of it to the card, or all of it
// another way. It also says what was returned before. If it goes another way,
// the refund records that itself, so tell the operator to pay it and not to
// record it.
export function whereItGoes(p: UnusedCreditRefundPreview): string[] {
  const fmt = (cents: number) => formatCents(cents, p.currency)
  const cash = fmt(p.refund_cents)
  let where: string
  if (!p.paid_by_card) {
    where = `This top-up was paid outside Stripe, so pay the customer back yourself. Hardcount records ${cash} as returned another way.`
  } else if (p.paid_out_of_band) {
    // After a lost dispute, the card can get nothing more.
    where = `The card can't take any more, so pay the customer back yourself. Hardcount records ${cash} as returned another way.`
  } else {
    where = `To the customer's card: ${cash}.`
  }
  return p.already_returned_cents > 0 ? [where, `Already returned on this payment: ${fmt(p.already_returned_cents)}.`] : [where]
}

// movesToAll says whether the dialog has to change to All of it. That is so if
// the part would return the last of the payment, because then all unused credit
// is taken back. The server would refuse the part.
export function movesToAll(p: UnusedCreditRefundPreview, choice: RefundChoice): boolean {
  return choice === 'part' && p.takes_all
}

// What is chosen in the dialog: all or a part, and the amount for the part.
// moved says that the dialog has changed to All of it, and it shows why until
// another amount is typed.
export interface RefundChoiceState {
  choice: RefundChoice
  partInput: string
  movedToAll: boolean
}

export type RefundChoiceEvent =
  | { type: 'choose'; choice: RefundChoice }
  | { type: 'type'; partInput: string }
  | { type: 'partPreview'; preview: UnusedCreditRefundPreview }

// refundChoiceStep returns the choice after an event. When it changes to All of
// it, it also clears the amount. Otherwise choosing Part again would change
// back at once.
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

// partAmountSettled says whether the figures belong to the amount in the box.
// They come a moment after typing, and until then Refund is disabled.
export function partAmountSettled(choice: RefundChoice, partInput: string, partText: string): boolean {
  return choice === 'all' || partInput.trim() === partText
}

export function takesAllLine(p: UnusedCreditRefundPreview): string {
  return `This refund returns the last of the payment, so it takes all ${formatCents(p.unused_credit_cents, p.currency)} of unused credit.`
}

// previewRefusal says where to show the server's refusal. If it refuses the
// whole refund, the sentence fills the dialog, and only Close is left. If it
// refuses a part, the sentence is below the amount, which can be changed. It is
// null if nothing is refused, or if the dialog changes to All of it.
export function previewRefusal(p: UnusedCreditRefundPreview, choice: RefundChoice): { place: 'dialog' | 'field'; message: string } | null {
  if (!p.refused || movesToAll(p, choice)) return null
  return { place: choice === 'all' ? 'dialog' : 'field', message: p.refused.message }
}

// unusedCreditRefundRequest is the body of the request: the same credit and the
// same place as in the preview. The top-up is in the address.
export function unusedCreditRefundRequest(choice: RefundChoice, partCents: number, p: UnusedCreditRefundPreview): RefundInvoiceUnusedCreditBody {
  return {
    ...(choice === 'all' ? { all_unused_credit: true } : { credit_cents: partCents }),
    paid_out_of_band: p.paid_out_of_band,
  }
}

// The fields of the credit note that are needed here.
interface UnusedCreditRefundNote {
  credit_note_number: string
  currency: string
  refund_amount_cents: number
  out_of_band_amount_cents: number
  refund_status: string
  revoked_credit_cents?: number
}

// refundOutcome is the message after the refund, from its credit note: what
// goes to the card and how that stands, or what was recorded as returned
// another way.
export function refundOutcome(cn: UnusedCreditRefundNote): Outcome {
  const fmt = (cents: number) => formatCents(cents, cn.currency)
  const taken = `${fmt(cn.revoked_credit_cents ?? 0)} of credit removed on ${cn.credit_note_number}.`
  if (cn.refund_amount_cents === 0) {
    return {
      tone: 'success',
      title: 'Refund recorded',
      description: `${cn.credit_note_number} records ${fmt(cn.out_of_band_amount_cents)} as returned another way and removes ${fmt(cn.revoked_credit_cents ?? 0)} of credit.`,
    }
  }
  const { tone, title, line } = cardRefundWords(cn.refund_status, fmt(cn.refund_amount_cents))
  return { tone, title, description: [taken, line].filter(Boolean).join(' ') }
}

export const REFUND_UNKNOWN = "We didn't hear back. Check the credit notes before trying again: the refund may have gone through."

// The earlier try with this key has ended and did not say what it did. The next
// try has a new key.
export const REFUND_ENDED = "We didn't hear back, and the first try has ended. Check the credit notes before trying again: the next try is a new refund."

// The request differs from the first one with this key. The operator has
// changed nothing. The figures in the preview have changed.
export const REFUND_VALUES_DIFFER = 'The figures changed since the first try. Check the credit notes: if the first refund is there, close this; if not, refund again.'

// The first try is still running (409 conflict_idempotency). The key stays.
export const REFUND_UNANSWERED = "The first try hasn't answered yet. Refund again in a moment: that can't refund twice."

// keepRefundKey does to the key what the answer asks for: remove it, or note
// that the result is unknown. Then a later try still says so.
export function keepRefundKey(keys: RetryKeys, invoiceId: string, f: RefundFailure): void {
  if (f.settles) keys.settle(invoiceId)
  else if (f.unknown) keys.markUnknown(invoiceId)
}

export interface RefundFailure {
  // The refund may have been made, by this try or an earlier one. Show that as
  // unsure and not as an error.
  unknown: boolean
  // It is clear what the tries with this key did, or they have ended. Remove
  // the key. The next try is a new refund.
  settles: boolean
  message: string
}

// refundFailure says what a failed try means: whether the refund may have been
// made, whether the key stays (lib/retryKeys), and the words. As long as a
// running try may have made the refund, the key stays. The next try then gets
// that refund from the server and does not make a second one.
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

// The statuses with which the server refuses a credit note. A 409 or 422 about
// the key itself has a code of its own, which is checked first.
const HANDLER_REFUSALS = new Set([400, 404, 409, 412, 422])

// refundTryOutcome reads an error, in this order:
//
// - No answer from the API. The request may have arrived. Unknown, and the key
//   stays.
// - The earlier try ended without an answer (conflict_idempotency_unresolved),
//   or its stored answer is a 5xx without a code. It did not say what it did.
//   Unknown, and the key goes.
// - Any other stored answer says what happened. The key goes.
// - A 5xx without a code. Unknown, and the key stays.
// - An earlier try is still running (conflict_idempotency). Unknown, and the
//   key stays.
// - The key was used with other values (idempotency_error). This try did
//   nothing, and the key goes.
// - A refusal (HANDLER_REFUSALS), or a 5xx with a code such as provider_error.
//   The key goes. The server got this far only because it had no answer for the
//   key, so no earlier try made a refund.
// - Anything else was decided before the server read the key: no session (401),
//   another site (403), too many requests (429) or not available (503). It says
//   nothing about an earlier try. So the key stays, and if that try was
//   unknown, it still is.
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
