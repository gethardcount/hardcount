// The texts of the customer's invoice page. They say what happened and what the
// customer can do. Never show a message or a code from the server.

import { invoicePaymentInFlight } from './invoiceTerminal'

export interface HostedTotalsInput {
  status: string
  subtotal_cents: number
  discount_cents: number
  tax_amount_cents: number
  total_amount_cents: number
  credits_applied_cents: number
  amount_paid_cents: number
}

// A credit note as the server sends it (hostedinvoice.viewCreditNote).
export interface HostedCreditNote {
  number: string
  amount_cents: number
  before_payment: boolean
  refunded_cents?: number
  credited_cents?: number
  settled_outside_cents?: number
  returned_by_bank_cents?: number
}

export type HostedTotalRow = 'subtotal' | 'discount' | 'tax' | 'total' | 'credits' | 'paid'

// hostedTotalRows returns the rows above the last amount. A row is there only
// if it says something new. Without tax, discount, credit or payment, the
// subtotal, the total and the amount due would all be the same. A credit note
// from before the payment lowers the amount due, so then the total is shown.
export function hostedTotalRows(inv: HostedTotalsInput, creditNotes: readonly HostedCreditNote[] = []): HostedTotalRow[] {
  const adjusted = inv.discount_cents > 0 || inv.tax_amount_cents > 0
  const settled = inv.credits_applied_cents > 0 || inv.amount_paid_cents > 0 || creditNotes.some(cn => cn.before_payment)
  const rows: HostedTotalRow[] = []
  if (adjusted) {
    rows.push('subtotal')
    if (inv.discount_cents > 0) rows.push('discount')
    if (inv.tax_amount_cents > 0) rows.push('tax')
  }
  if (adjusted || settled) rows.push('total')
  if (inv.credits_applied_cents > 0) rows.push('credits')
  if (inv.amount_paid_cents > 0) rows.push('paid')
  return rows
}

// creditNoteBackText says where the money of a credit note went: "$20.00
// refunded to your card · $5.00 added to your account credit". The server sends
// only the parts that are done. After a dispute that the customer's bank won,
// it says that the bank returned it.
export function creditNoteBackText(cn: HostedCreditNote, money: (cents: number) => string): string {
  const parts: string[] = []
  if (cn.refunded_cents) parts.push(`${money(cn.refunded_cents)} refunded to your card`)
  if (cn.credited_cents) parts.push(`${money(cn.credited_cents)} added to your account credit`)
  if (cn.settled_outside_cents) parts.push(`${money(cn.settled_outside_cents)} returned to you another way`)
  if (cn.returned_by_bank_cents) parts.push(`${money(cn.returned_by_bank_cents)} returned to you by your bank in a dispute`)
  return parts.join(' · ')
}

// What the page is about. A top-up is an offer until it is paid, and then an
// invoice. Withdrawn, it stays an offer, and nothing is owed.
export type HostedSubject = 'invoice' | 'offer' | 'withdrawn_offer'

export function hostedSubject(status: string, isTopup: boolean): HostedSubject {
  if (!isTopup || status === 'paid') return 'invoice'
  return status === 'voided' ? 'withdrawn_offer' : 'offer'
}

// thing is the word inside a sentence: "this invoice" or "this offer".
function thing(subject: HostedSubject): string {
  return subject === 'invoice' ? 'invoice' : 'offer'
}

// hostedHeading is the heading and the title of the page. An offer has no
// number, so it must not say "Invoice".
export function hostedHeading(subject: HostedSubject, invoiceNumber: string): string {
  switch (subject) {
    case 'offer': return 'Buy prepaid credit'
    case 'withdrawn_offer': return 'Prepaid credit'
    default: return `Invoice ${invoiceNumber}`.trim()
  }
}

// offerSentence says what the customer pays and gets, with the tax if there is
// some: "You pay $120.00 ($100.00 plus $20.00 VAT)."
export function offerSentence(pay: string, credit: string, tax?: { net: string, amount: string, name: string }): string {
  const price = tax ? `${pay} (${tax.net} plus ${tax.amount} ${tax.name})` : pay
  return `You pay ${price}. You get ${credit} of credit, added to your account as soon as your payment goes through.`
}

// withdrawnSentence is all there is to say about an offer that was withdrawn.
export function withdrawnSentence(seller: string): string {
  return `This offer was withdrawn by ${seller || 'the seller'}.`
}

// testModeNotice says that no real money is taken.
export function testModeNotice(subject: HostedSubject): string {
  return `Test mode — this ${thing(subject)} is a test and no real payment will be collected.`
}

// partyHeading is the heading over the customer's name. An offer is not a bill.
export function partyHeading(subject: HostedSubject): string {
  return subject === 'invoice' ? 'Bill to' : 'For'
}

// hostedHasPdf is false for a top-up until it is paid. The server refuses its
// PDF too.
export function hostedHasPdf(subject: HostedSubject): boolean {
  return subject === 'invoice'
}

// showsPaymentCheck says whether to tell the customer that a payment is still
// being checked. Not on a voided invoice. Nothing is owed on it, and a payment
// that works after all is refunded.
export function showsPaymentCheck(inv: { status?: string | null; payment_status?: string }): boolean {
  return inv.status !== 'voided' && invoicePaymentInFlight({ ...inv, amount_due_cents: 0, currency: '' })
}

// paymentCheckCopy is the text in place of the Pay button while a payment is
// being checked.
export function paymentCheckCopy(subject: HostedSubject = 'invoice'): { title: string; body: string } {
  return {
    title: `We're checking a recent payment for this ${thing(subject)}`,
    body: "Payment is paused here so you can't be charged twice while we confirm it with our payment provider. If you've already been charged, nothing further is needed.",
  }
}

// payErrorCopy is the text when Pay fails. seller is empty if there is no
// company name. Any other 409 means that the invoice has changed or is being
// paid, so do not ask the customer to pay again.
export function payErrorCopy(code: string | undefined, seller: string, status = 0, subject: HostedSubject = 'invoice'): string {
  const it = thing(subject)
  const who = seller || `the sender of this ${it}`
  const inFlight = `A payment for this ${it} is already being processed, so you can\u2019t pay twice. Refresh the page in a minute.`
  if (status === 409 && code !== 'not_payable' && code !== 'online_payment_unavailable' && code !== 'amount_below_minimum' && code !== 'topup_too_old') {
    return inFlight
  }
  switch (code) {
    case 'online_payment_unavailable':
      return `Online payment isn't available for this ${it}. Contact ${who} to pay another way.`
    case 'not_payable':
      return `This ${it} can no longer be paid online. Refresh the page to see its current status.`
    // Stripe takes no amount this small, so trying again does not help.
    case 'amount_below_minimum':
      return `This amount is below the minimum for a card payment, so it can\u2019t be paid online. Contact ${who} to pay another way.`
    // The page was open when the offer expired, after 60 days.
    case 'topup_too_old':
      return expiredCopy(who)
    case 'invalid_state':
      return inFlight
    default:
      return 'We couldn’t start the payment. Nothing was charged. Please try again in a few minutes.'
  }
}

// payUnavailableCopy is the text in place of the Pay button for an invoice that
// is owed but cannot be paid here: credit pays it, the offer is older than 60
// days, or something is not set up on the seller's side. In the last case do
// not say what, because the customer cannot change it.
export function payUnavailableCopy(seller: string, reason?: string, subject: HostedSubject = 'invoice'): string {
  const it = thing(subject)
  const who = seller || `the sender of this ${it}`
  if (reason === 'paid_from_credit') return 'Your prepaid credit does not cover this invoice yet. Your next credit purchase pays it first.'
  if (reason === 'topup_too_old') return expiredCopy(who)
  return `Online payment isn't set up for this ${it}. Contact ${who} to arrange payment.`
}

function expiredCopy(who: string): string {
  return `This offer has expired, so it can\u2019t be paid. Contact ${who} for a new one.`
}

// loadErrorCopy is the text when the page cannot be shown. A 404 means a wrong
// or replaced link. For anything else, the customer can try again.
export function loadErrorCopy(status: number): { title: string; body: string } {
  if (status === 404) {
    return {
      title: 'This link isn’t valid',
      body: 'It may have been mistyped, or replaced with a newer link. Ask the sender for the current link to this invoice.',
    }
  }
  return {
    title: 'We couldn’t load this invoice',
    body: 'Please try again in a few minutes.',
  }
}
