// Customer-facing copy for the public (hosted) invoice page. The customer is
// not an operator: they never see a server message or an error code, only
// what happened and what they can do.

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

// A credit note as the hosted payload sends it (hostedinvoice.viewCreditNote).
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

// hostedTotalRows lists the rows above the final amount line. A row only
// appears when it says something new: an invoice with no discount, tax,
// credit or payment showed "Subtotal", "Total" and "Amount due" as three
// identical figures.
//
// A credit note issued before payment comes off the total too, so it brings
// the total back (its own row is drawn from the credit notes).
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

// creditNoteBackText says where an after-payment credit note's money went,
// in the customer's words: "$20.00 refunded to your card · $5.00 added to
// your account credit". Only settled parts come from the server. The note of
// a dispute the customer's bank won says the bank returned it.
export function creditNoteBackText(cn: HostedCreditNote, money: (cents: number) => string): string {
  const parts: string[] = []
  if (cn.refunded_cents) parts.push(`${money(cn.refunded_cents)} refunded to your card`)
  if (cn.credited_cents) parts.push(`${money(cn.credited_cents)} added to your account credit`)
  if (cn.settled_outside_cents) parts.push(`${money(cn.settled_outside_cents)} returned to you another way`)
  if (cn.returned_by_bank_cents) parts.push(`${money(cn.returned_by_bank_cents)} returned to you by your bank in a dispute`)
  return parts.join(' · ')
}

// HostedSubject is what the page is about, in the customer's words. A top-up
// is an offer to buy credit until it is paid; paid, it is an invoice; and
// one withdrawn unpaid stays an offer, with no number and nothing owed.
export type HostedSubject = 'invoice' | 'offer' | 'withdrawn_offer'

export function hostedSubject(status: string, isTopup: boolean): HostedSubject {
  if (!isTopup || status === 'paid') return 'invoice'
  return status === 'voided' ? 'withdrawn_offer' : 'offer'
}

// thing is the subject's noun inside a sentence: "this invoice", "this offer".
function thing(subject: HostedSubject): string {
  return subject === 'invoice' ? 'invoice' : 'offer'
}

// hostedHeading is the page's one heading, and its title: nothing about an
// invoice until there is one, and no blank number.
export function hostedHeading(subject: HostedSubject, invoiceNumber: string): string {
  switch (subject) {
    case 'offer': return 'Buy prepaid credit'
    case 'withdrawn_offer': return 'Prepaid credit'
    default: return `Invoice ${invoiceNumber}`.trim()
  }
}

// offerSentence is what the customer buys and pays, on an unpaid top-up, with
// the tax in the price when it has some: "You pay $120.00 ($100.00 plus
// $20.00 VAT)."
export function offerSentence(pay: string, credit: string, tax?: { net: string, amount: string, name: string }): string {
  const price = tax ? `${pay} (${tax.net} plus ${tax.amount} ${tax.name})` : pay
  return `You pay ${price}. You get ${credit} of credit, added to your account as soon as your payment goes through.`
}

// withdrawnSentence is the whole story of a top-up withdrawn unpaid.
export function withdrawnSentence(seller: string): string {
  return `This offer was withdrawn by ${seller || 'the seller'}.`
}

// testModeNotice tells the customer a test-mode page takes no real money.
export function testModeNotice(subject: HostedSubject): string {
  return `Test mode — this ${thing(subject)} is a test and no real payment will be collected.`
}

// partyHeading heads the customer's block: an offer bills no one.
export function partyHeading(subject: HostedSubject): string {
  return subject === 'invoice' ? 'Bill to' : 'For'
}

// hostedHasPdf: a top-up has no document until it is paid (the server
// refuses its PDF too).
export function hostedHasPdf(subject: HostedSubject): boolean {
  return subject === 'invoice'
}

// paymentCheckState is the unresolved payment the page tells the customer
// about, or null. A voided invoice says nothing of one: it is no longer owed,
// and a charge that succeeds on it is refunded, never "nothing further".
export function paymentCheckState(inv: { status?: string | null; payment_status?: string }): 'processing' | 'unknown' | null {
  if (inv.status === 'voided') return null
  return invoicePaymentInFlight({ ...inv, amount_due_cents: 0, currency: '' })
}

// paymentCheckCopy is what the page says in place of Pay while a payment is
// unresolved: being confirmed (processing), or being checked with the
// payment provider (unknown).
export function paymentCheckCopy(state: 'processing' | 'unknown', subject: HostedSubject = 'invoice'): { title: string; body: string } {
  if (state === 'processing') {
    return {
      title: `A payment for this ${thing(subject)} is being confirmed`,
      body: "You don't need to do anything — we'll email a receipt once it completes.",
    }
  }
  return {
    title: `We're checking a recent payment for this ${thing(subject)}`,
    body: "Payment is paused here so you can't be charged twice while we confirm it with our payment provider. If you've already been charged, nothing further is needed.",
  }
}

// payErrorCopy maps a failed "Pay" request to what the customer reads.
// `seller` is the company name, or "" when the tenant has not set one.
// A 409 with any other code means the invoice changed or a payment is
// already in flight: paying again is what the server is protecting against.
export function payErrorCopy(code: string | undefined, seller: string, status = 0, subject: HostedSubject = 'invoice'): string {
  const it = thing(subject)
  const who = seller || `the sender of this ${it}`
  const inFlight = `A payment for this ${it} is already being processed, so you can\u2019t pay twice. Refresh the page in a minute.`
  // The tax was worked out again before the payment, and the total changed.
  // The page loads the new total (HostedInvoice).
  if (code === 'topup_total_changed') {
    return `The tax on this ${it} was worked out again, and its total changed. Nothing was charged. Check the new total, then pay.`
  }
  // The tax provider can't tax the customer's details, such as an address.
  if (status === 422) {
    return `The tax for this ${it} couldn\u2019t be worked out from your details. Nothing was charged. Contact ${who} to fix them.`
  }
  if (status === 409 && code !== 'not_payable' && code !== 'online_payment_unavailable' && code !== 'amount_below_minimum') {
    return inFlight
  }
  switch (code) {
    case 'online_payment_unavailable':
    case 'stripe_unavailable':
      return `Online payment isn't available for this ${it}. Contact ${who} to pay another way.`
    case 'not_payable':
      return `This ${it} can no longer be paid online. Refresh the page to see its current status.`
    // Stripe refused the amount as below its minimum charge: no card can pay
    // it, so "try again" would be false.
    case 'amount_below_minimum':
      return belowMinimumCopy(who)
    case 'invalid_state':
      return inFlight
    default:
      return 'We couldn’t start the payment. Nothing was charged. Please try again in a few minutes.'
  }
}

// payUnavailableCopy is the line shown in place of the Pay button when the
// invoice is owed but can't be paid online: a usage invoice, which the
// customer's prepaid credit pays (the invoice email says the same); the
// amount is below Stripe's minimum charge; or (any other reason) the seller
// has no payment provider connected or the server has no address for Stripe
// to send the customer back to. The copy names no setting: the customer
// can't change one.
export function payUnavailableCopy(seller: string, reason?: string, subject: HostedSubject = 'invoice'): string {
  const it = thing(subject)
  const who = seller || `the sender of this ${it}`
  if (reason === 'paid_from_credit') return 'The amount due is paid from your prepaid credit, and is taken from your next credit purchase.'
  if (reason === 'amount_below_minimum') return belowMinimumCopy(who)
  return `Online payment isn't set up for this ${it}. Contact ${who} to arrange payment.`
}

function belowMinimumCopy(who: string): string {
  return `This amount is below the minimum for a card payment, so it can\u2019t be paid online. Contact ${who} to pay another way.`
}

// loadErrorCopy is the page shown when the link does not resolve. A 404 is
// the common case (a mistyped or rotated link); anything else is a fault on
// our side the customer can retry.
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
