// The public invoice page speaks to the customer: no server messages, no
// repeated totals, and an honest line when online payment isn't set up.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  creditNoteBackText, hostedHasPdf, hostedHeading, hostedSubject, hostedTotalRows, loadErrorCopy, offerSentence, partyHeading,
  payErrorCopy, paymentCheckCopy, paymentCheckState, payUnavailableCopy, testModeNotice, withdrawnSentence,
} from '../src/lib/hostedInvoice.ts'

const base = { status: 'finalized', subtotal_cents: 56600, discount_cents: 0, tax_amount_cents: 0, total_amount_cents: 56600, credits_applied_cents: 0, amount_paid_cents: 0 }

test('a plain invoice shows only the amount due, not three equal rows', () => {
  assert.deepEqual(hostedTotalRows(base), [])
})

test('tax or a discount brings back subtotal and total', () => {
  assert.deepEqual(hostedTotalRows({ ...base, tax_amount_cents: 1000, total_amount_cents: 57600 }), ['subtotal', 'tax', 'total'])
  assert.deepEqual(hostedTotalRows({ ...base, discount_cents: 600, total_amount_cents: 56000 }), ['subtotal', 'discount', 'total'])
})

test('credits or a payment show the total they come off', () => {
  assert.deepEqual(hostedTotalRows({ ...base, credits_applied_cents: 50000 }), ['total', 'credits'])
  assert.deepEqual(hostedTotalRows({ ...base, status: 'paid', amount_paid_cents: 56600 }), ['total', 'paid'])
})

test('pay errors never echo the server message', () => {
  assert.match(payErrorCopy('stripe_error', 'Acme', 502), /couldn.t start the payment\. Nothing was charged/)
  assert.match(payErrorCopy('online_payment_unavailable', 'Acme', 409), /Contact Acme to pay another way/)
  assert.match(payErrorCopy('online_payment_unavailable', '', 409), /Contact the sender of this invoice/)
  assert.match(payErrorCopy('payment_in_flight', 'Acme', 409), /already being processed/)
  assert.match(payErrorCopy('not_payable', 'Acme', 409), /can no longer be paid online/)
  assert.match(payErrorCopy(undefined, 'Acme'), /try again in a few minutes/)
})

test('an amount below the card minimum says so, not "already being processed" or "try again"', () => {
  const copy = payErrorCopy('amount_below_minimum', 'Acme', 409)
  assert.equal(copy, 'This amount is below the minimum for a card payment, so it can’t be paid online. Contact Acme to pay another way.')
})

test('no Stripe keys: the page names who to contact', () => {
  assert.equal(payUnavailableCopy('Acme'), "Online payment isn't set up for this invoice. Contact Acme to arrange payment.")
  assert.equal(payUnavailableCopy('Acme', 'online_payment_unavailable'), "Online payment isn't set up for this invoice. Contact Acme to arrange payment.")
})

test('a usage invoice: the line in place of Pay says the next credit purchase pays it', () => {
  assert.equal(payUnavailableCopy('Acme', 'paid_from_credit'), 'Your prepaid credit does not cover this invoice yet. Your next credit purchase pays the amount due.')
})

test('below the card minimum: the line in place of Pay says so, and who to contact', () => {
  assert.equal(payUnavailableCopy('Acme', 'amount_below_minimum'), payErrorCopy('amount_below_minimum', 'Acme', 409))
  assert.match(payUnavailableCopy('', 'amount_below_minimum'), /Contact the sender of this invoice to pay another way/)
})

test('a bad link reads as an invalid link, not "invoice not found"', () => {
  assert.equal(loadErrorCopy(404).title, 'This link isn’t valid')
  assert.equal(loadErrorCopy(500).title, 'We couldn’t load this invoice')
})

// A credit note issued before payment comes off the total, so the total shows
// and the rows add up to the amount due (M-04).
test('a credit note before payment brings back the total it comes off', () => {
  const cn = { number: 'CN-1', amount_cents: 6600, before_payment: true }
  assert.deepEqual(hostedTotalRows(base, [cn]), ['total'])
  // One issued after payment is listed below the amount, not in the column.
  assert.deepEqual(hostedTotalRows(base, [{ ...cn, before_payment: false, credited_cents: 6600 }]), [])
})

test('an after-payment credit note says where the money went', () => {
  const money = (c: number) => `$${(c / 100).toFixed(2)}`
  assert.equal(
    creditNoteBackText({ number: 'CN-2', amount_cents: 2900, before_payment: false, refunded_cents: 2000, credited_cents: 500, settled_outside_cents: 400 }, money),
    '$20.00 refunded to your card · $5.00 added to your account credit · $4.00 returned to you another way',
  )
  assert.equal(creditNoteBackText({ number: 'CN-3', amount_cents: 500, before_payment: false, credited_cents: 500 }, money), '$5.00 added to your account credit')
  assert.equal(
    creditNoteBackText({ number: 'CN-4', amount_cents: 9000, before_payment: false, returned_by_bank_cents: 9000 }, money),
    '$90.00 returned to you by your bank in a dispute',
  )
})

// A top-up read as its customer reads it, in each state: what they buy, what
// it costs and nothing about an invoice until there is one.
test('a top-up page in each state: offer, paid (an invoice), withdrawn', () => {
  const rows: [status: string, heading: string, party: string, pdf: boolean][] = [
    ['draft', 'Buy prepaid credit', 'For', false],
    ['paid', 'Invoice INV-0042', 'Bill to', true],
    ['voided', 'Prepaid credit', 'For', false],
  ]
  for (const [status, heading, party, pdf] of rows) {
    const subject = hostedSubject(status, true)
    const number = status === 'paid' ? 'INV-0042' : ''
    assert.equal(hostedHeading(subject, number), heading, status)
    assert.equal(partyHeading(subject), party, status)
    assert.equal(hostedHasPdf(subject), pdf, status)
  }
  assert.equal(offerSentence('$90.00', '$100.00'), 'You pay $90.00. You get $100.00 of credit, added to your account as soon as your payment goes through.')
  assert.equal(offerSentence('$108.00', '$100.00', { net: '$90.00', amount: '$18.00', name: 'VAT' }),
    'You pay $108.00 ($90.00 plus $18.00 VAT). You get $100.00 of credit, added to your account as soon as your payment goes through.')
  assert.equal(withdrawnSentence('Acme'), 'This offer was withdrawn by Acme.')
  assert.equal(withdrawnSentence(''), 'This offer was withdrawn by the seller.')
  // An invoice keeps its words.
  assert.equal(hostedSubject('voided', false), 'invoice')
  assert.equal(hostedHeading('invoice', 'INV-7'), 'Invoice INV-7')
})

test('an unpaid top-up\u2019s notices say "offer", never "invoice"', () => {
  const offer = hostedSubject('draft', true)
  const lines = [
    testModeNotice(offer),
    payErrorCopy('not_payable', 'Acme', 409, offer),
    payErrorCopy('online_payment_unavailable', '', 409, offer),
    payErrorCopy('payment_in_flight', 'Acme', 409, offer),
    payUnavailableCopy('', undefined, offer),
    paymentCheckCopy('processing', offer).title,
    paymentCheckCopy('unknown', offer).title,
  ]
  for (const line of lines) assert.doesNotMatch(line, /invoice/i, line)
  assert.equal(testModeNotice(offer), 'Test mode — this offer is a test and no real payment will be collected.')
  assert.equal(payUnavailableCopy('', undefined, offer), "Online payment isn't set up for this offer. Contact the sender of this offer to arrange payment.")
  assert.equal(testModeNotice('invoice'), 'Test mode — this invoice is a test and no real payment will be collected.')
})

test('an unresolved payment is named on an open invoice, never on a voided one', () => {
  assert.equal(paymentCheckState({ status: 'finalized', payment_status: 'unknown' }), 'unknown')
  assert.equal(paymentCheckState({ status: 'finalized', payment_status: 'processing' }), 'processing')
  assert.equal(paymentCheckState({ status: 'finalized', payment_status: 'pending' }), null)
  // A charge left unclear when the invoice was voided: refunded if it went
  // through, so "nothing further is needed" would be wrong.
  assert.equal(paymentCheckState({ status: 'voided', payment_status: 'unknown' }), null)
})
