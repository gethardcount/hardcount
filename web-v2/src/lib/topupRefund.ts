// What the "Refund unused credit" dialog on a paid top-up says and sends.
// Every figure comes from the server: the preview
// (GET /v1/invoices/{id}/unused-credit) works out the unused credit, the
// refund and its split with relief's own steps, and the toast reads the
// credit note relief answers with. Nothing here computes money.
import type { CreateCreditNoteBody } from './gen/schemas/createCreditNoteBody'
import type { TopupRefundPreview } from './gen/schemas/topupRefundPreview'
import { issueCreditFailure, type IssueCreditFailure, type Outcome } from './actionOutcomes'
import { cardRefundWords } from './creditNoteRefunds'
import { formatCents } from './money'
import type { RetryKeys } from './retryKeys'

export type RefundChoice = 'all' | 'part'

// The unused credit already counts the usage not invoiced yet as used.
export const KEPT_BACK_LINE = 'Usage so far this period is kept back.'

export function unusedCreditLine(customer: string, p: TopupRefundPreview): string {
  return `${customer} can still spend ${formatCents(p.unused_credit_cents, p.currency)} of the credit this top-up bought.`
}

// refundLine is the cash and, when it differs, the credit it takes back: all
// the unused credit, or the part asked for unless that part takes it all.
// They differ for a top-up sold at a discount, or when the payment has
// already returned money, so the line names no cause.
export function refundLine(p: TopupRefundPreview, choice: RefundChoice, partCents: number): string {
  const credit = choice === 'all' || p.takes_all ? p.unused_credit_cents : partCents
  const cash = formatCents(p.refund_cents, p.currency)
  return p.refund_cents === credit ? `Refund: ${cash}` : `Refund: ${cash} for ${formatCents(credit, p.currency)} of credit.`
}

export function refundButtonLabel(p: TopupRefundPreview): string {
  return `Refund ${formatCents(p.refund_cents, p.currency)}`
}

// whereItGoes says where the refund goes, from the preview's split, and
// what earlier documents already returned on the payment. The part returned
// another way is recorded by the refund itself, so the operator is told to
// pay it, not to record it.
export function whereItGoes(p: TopupRefundPreview): string[] {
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
// instead of showing the server's refusal, which asks for retire_all.
export function movesToAll(p: TopupRefundPreview, choice: RefundChoice): boolean {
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
  | { type: 'partPreview'; preview: TopupRefundPreview }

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

export function takesAllLine(p: TopupRefundPreview): string {
  return `This refund returns the last of the payment, so it takes all ${formatCents(p.unused_credit_cents, p.currency)} of unused credit.`
}

// previewRefusal is where a refusal relief would answer is shown, with the
// server's sentence: a refusal of the whole refund fills the dialog (its only
// button is Close), and a refusal of a part goes under the amount, which the
// operator can change. null when nothing is refused, or the dialog moves to
// All of it instead.
export function previewRefusal(p: TopupRefundPreview, choice: RefundChoice): { place: 'dialog' | 'field'; message: string } | null {
  if (!p.refused || movesToAll(p, choice)) return null
  return { place: choice === 'all' ? 'dialog' : 'field', message: p.refused.message }
}

// reliefRequest is relief as the preview worked it out: the same credit and
// the preview's own split between the card and money returned another way.
export function reliefRequest(invoiceId: string, choice: RefundChoice, partCents: number, p: TopupRefundPreview): CreateCreditNoteBody {
  return {
    invoice_id: invoiceId,
    commit_relief: {
      ...(choice === 'all' ? { retire_all: true } : { retire_cents: partCents }),
      refund_amount_cents: p.refund_amount_cents,
      out_of_band_amount_cents: p.out_of_band_amount_cents,
    },
  }
}

// The fields of relief's credit note the toast reads.
interface ReliefNote {
  credit_note_number: string
  currency: string
  refund_amount_cents: number
  out_of_band_amount_cents: number
  refund_status: string
  commit_retired_cents?: number
}

// refundOutcome is the toast, read from the credit note relief wrote: what
// went to the card and how that refund stands, and what was recorded as
// returned another way.
export function refundOutcome(cn: ReliefNote): Outcome {
  const fmt = (cents: number) => formatCents(cents, cn.currency)
  const taken = `${fmt(cn.commit_retired_cents ?? 0)} of credit taken back on ${cn.credit_note_number}.`
  if (cn.refund_amount_cents === 0) {
    return {
      tone: 'success',
      title: 'Refund recorded',
      description: `${cn.credit_note_number} records ${fmt(cn.out_of_band_amount_cents)} as returned another way and takes back ${fmt(cn.commit_retired_cents ?? 0)} of credit.`,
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

// REFUND_RUNNING: a try under the kept key has not finished yet (409
// conflict_idempotency), and the key is kept.
export const REFUND_RUNNING = "The first try hasn't finished yet. Refund again in a moment: that can't refund twice, and says what the first try did."

// refundFailure reads a failed relief with Issue credit note's key rules
// (issueCreditFailure), in a refund's words: a result unknown, or a try still
// running, keeps the invoice's key, so a later try gets the first try's note
// back; a refusal is the server's sentence.
export function refundFailure(err: unknown, earlierUnknown: boolean): IssueCreditFailure {
  const f = issueCreditFailure(err, earlierUnknown)
  const code = typeof err === 'object' && err !== null ? (err as { code?: unknown }).code : undefined
  if (code === 'conflict_idempotency') return { ...f, message: REFUND_RUNNING }
  if (f.unknown) return { ...f, message: f.settles ? REFUND_ENDED : REFUND_UNKNOWN }
  return code === 'idempotency_error' ? { ...f, message: REFUND_VALUES_DIFFER } : f
}

// keepRefundKey applies a failed try to the invoice's kept key, as Issue
// credit note does: an answer that settles drops it, and a result unknown
// marks it, so a later try still reads as unknown.
export function keepRefundKey(keys: RetryKeys, invoiceId: string, f: IssueCreditFailure): void {
  if (f.settles) keys.settle(invoiceId)
  else if (f.unknown) keys.markUnknown(invoiceId)
}
