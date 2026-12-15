// Pins which message an operator sees for which real outcome. Each of these
// was a message that claimed something the code had not done: "Payment
// initiated" for an invoice credit settled with no charge, "Draft saved" for a
// finalized invoice, and a spinner that never stopped after a failed load.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  attachStripeRefundOutcome,
  collectOutcome,
  emailActionState,
  emailStepAfterFinalize,
  isEmailNotConfigured,
  invoicePageOutcome,
  isStripeRefundUnresolved,
  marginCardView,
  newInvoiceOutcome,
  recordStripeRefundOutcome,
} from '../src/lib/actionOutcomes.ts'

const inv = (status: string, payment_status: string, amount_paid_cents = 0, stripe_payment_intent_id?: string) => ({
  invoice_number: 'INV-1', status, payment_status, amount_paid_cents, stripe_payment_intent_id,
})

test('charge now: a card charge Stripe confirmed in the request reads as paid', () => {
  const o = collectOutcome(inv('paid', 'succeeded', 1200, 'pi_1'))
  assert.equal(o.tone, 'success')
  assert.equal(o.title, 'INV-1 paid')
  assert.equal(o.description, undefined)
})

test('charge now: a credit-covered invoice says no card was charged', () => {
  const o = collectOutcome(inv('paid', 'succeeded', 0))
  assert.equal(o.title, 'INV-1 paid')
  assert.match(o.description ?? '', /credit balance/)
  assert.match(o.description ?? '', /No card was charged/)
})

test('charge now: a card charge returned before amount_paid was re-read never claims credit covered it', () => {
  // Stripe confirmed the charge, the re-read failed, and the API returned the
  // pre-charge copy: paid, amount_paid still 0, PaymentIntent set.
  const o = collectOutcome(inv('paid', 'succeeded', 0, 'pi_1'))
  assert.equal(o.tone, 'success')
  assert.equal(o.title, 'INV-1 paid')
  assert.equal(o.description, undefined)
})

test('charge now: a charge still confirming is "started", not paid', () => {
  const o = collectOutcome(inv('finalized', 'processing'))
  assert.equal(o.tone, 'info')
  assert.equal(o.title, 'Payment started')
})

test('charge now: a failure recorded during the call is an error', () => {
  const o = collectOutcome(inv('finalized', 'failed'))
  assert.equal(o.tone, 'error')
  assert.equal(o.title, 'INV-1 payment failed')
})

test('charge now: an unknown outcome is a warning', () => {
  const o = collectOutcome(inv('finalized', 'unknown'))
  assert.equal(o.tone, 'warning')
  assert.equal(o.title, 'Payment status unknown')
})

test('charge now: nothing ever reads "Payment initiated"', () => {
  for (const [s, p] of [['paid', 'succeeded'], ['finalized', 'processing'], ['finalized', 'failed'], ['finalized', 'unknown'], ['finalized', 'pending']]) {
    const o = collectOutcome(inv(s, p))
    assert.notEqual(o.title, 'Payment initiated')
    if (p !== 'succeeded') assert.notEqual(o.tone, 'success', `${p} must not read as success`)
  }
})

// A top-up is not an invoice until its payment issues it: no message reads
// "Invoice Prepaid credit sent" or "Prepaid credit paid".
test('charge now: a top-up is named as one', () => {
  const topup = (status: string, payment_status: string) => ({ ...inv(status, payment_status), invoice_number: '', billing_reason: 'topup' })
  assert.deepEqual(collectOutcome({ ...topup('paid', 'succeeded'), invoice_number: 'INV-7', amount_paid_cents: 9000, stripe_payment_intent_id: 'pi_1' }),
    { tone: 'success', title: 'Top-up paid', description: "Its credit is on the customer's balance." })
  assert.equal(collectOutcome(topup('draft', 'failed')).title, 'Top-up payment failed')
  assert.equal(collectOutcome(topup('draft', 'failed')).description, 'The reason is shown on this top-up.')
  assert.equal(collectOutcome(topup('draft', 'pending')).title, 'Top-up not charged')
})

test('invoice page: an unpaid top-up is withdrawn, paid and sent as a top-up', () => {
  const topup = { status: 'draft', billing_reason: 'topup', invoice_number: '' }
  const invoice = { status: 'finalized', billing_reason: 'manual', invoice_number: 'INV-1' }
  assert.equal(invoicePageOutcome('voided', topup).title, 'Top-up withdrawn')
  assert.equal(invoicePageOutcome('voided', invoice).title, 'Invoice INV-1 voided')
  assert.deepEqual(invoicePageOutcome('payment_recorded', topup),
    { tone: 'success', title: 'Top-up paid', description: "Payment recorded. Its credit is on the customer's balance." })
  assert.equal(invoicePageOutcome('payment_recorded', invoice).title, 'Payment recorded — INV-1 marked paid')
  assert.equal(invoicePageOutcome('email_sent', topup).title, 'Top-up link sent')
  assert.equal(invoicePageOutcome('email_sent', invoice).title, 'Invoice email sent')
  for (const a of ['voided', 'payment_recorded', 'email_sent'] as const) {
    assert.doesNotMatch(invoicePageOutcome(a, topup).title, /Invoice|Prepaid credit/)
  }
})

test('new invoice: each result gets its own single message', () => {
  assert.equal(newInvoiceOutcome('INV-9', { kind: 'draft' }).title, 'Draft INV-9 saved')
  assert.equal(newInvoiceOutcome('INV-9', { kind: 'sent' }).title, 'Invoice INV-9 sent')

  const failed = newInvoiceOutcome('INV-9', { kind: 'email_failed', recipient: 'a@b.co' })
  assert.equal(failed.tone, 'warning')
  assert.equal(failed.title, 'Invoice INV-9 finalized, email not sent')
  assert.match(failed.description ?? '', /a@b\.co/)

  const noEmail = newInvoiceOutcome('INV-9', { kind: 'no_email' })
  assert.equal(noEmail.tone, 'warning')
  assert.match(noEmail.description ?? '', /no email address/)
})

test('new invoice: Save & send on a server without email says the invoice was finalized and not emailed', () => {
  const o = newInvoiceOutcome('INV-9', { kind: 'email_not_configured' })
  assert.equal(o.tone, 'warning')
  assert.equal(o.title, 'Invoice INV-9 finalized, email not sent')
  assert.equal(o.description, "Email isn't set up on this server, so nothing was sent.")
  assert.doesNotMatch(o.description ?? '', /Send it from the invoice page/)
})

test('email not configured: recognised by its code', () => {
  assert.equal(isEmailNotConfigured({ code: 'email_not_configured', status: 409 }), true)
  assert.equal(isEmailNotConfigured({ code: 'invoice_not_sendable', status: 409 }), false)
  assert.equal(isEmailNotConfigured(new Error('x')), false)
  assert.equal(isEmailNotConfigured(null), false)
})

test('new invoice: a finalized invoice is never called a draft', () => {
  for (const r of [{ kind: 'email_failed', recipient: 'x@y.z' }, { kind: 'no_email' }, { kind: 'email_not_configured' }] as const) {
    assert.doesNotMatch(newInvoiceOutcome('INV-9', r).title, /Draft/)
  }
})

test('margin card: an error stops the spinner', () => {
  assert.equal(marginCardView({ hasWindow: true, isError: true, hasData: false }), 'error')
})

test('margin card: a custom range missing a date asks for it instead of spinning', () => {
  assert.equal(marginCardView({ hasWindow: false, isError: false, hasData: false }), 'pick-dates')
})

test('margin card: loading only while a request can still answer', () => {
  assert.equal(marginCardView({ hasWindow: true, isError: false, hasData: false }), 'loading')
  assert.equal(marginCardView({ hasWindow: true, isError: false, hasData: true }), 'ready')
})

// Without Stripe, finalizing already emails a card-less customer the invoice
// (invoice_emailed_at on the finalize response), so Save & send must not send
// it again: the customer would get it twice.
test('Save & send: an invoice the finalize already emailed is not sent again', () => {
  assert.equal(emailStepAfterFinalize({ invoice_emailed_at: '2026-10-30T10:00:00Z' }, 'ap@acme.test'), 'already_emailed')
  assert.equal(emailStepAfterFinalize({}, 'ap@acme.test'), 'send')
  assert.equal(emailStepAfterFinalize({}, undefined), 'no_email')
  assert.equal(emailStepAfterFinalize({}, ''), 'no_email')
})

test('record a refund made in Stripe: an issued note says nothing was refunded again', () => {
  const o = recordStripeRefundOutcome({ credit_note_number: 'CN-0003' })
  assert.equal(o.tone, 'success')
  assert.equal(o.title, 'Recorded as CN-0003')
  assert.match(o.description ?? '', /Nothing was refunded again/)
})

test('attach a refund made in Stripe: success only when the note now shows the refund succeeded', () => {
  assert.equal(attachStripeRefundOutcome({ credit_note_number: 'CN-0001', refund_status: 'succeeded' }).title, 'Refund attached to CN-0001')
  assert.equal(attachStripeRefundOutcome({ credit_note_number: 'CN-0001', refund_status: 'failed' }).tone, 'warning')
})

test('Retry refund refused over an unrecorded refund made in Stripe is told apart by its code', () => {
  assert.equal(isStripeRefundUnresolved({ code: 'stripe_refund_unresolved' }), true)
  assert.equal(isStripeRefundUnresolved({ code: 'invalid_state' }), false)
  assert.equal(isStripeRefundUnresolved(null), false)
})


test('an email action is shown unavailable, with the reason, while email is off', () => {
  assert.deepEqual(emailActionState(false), { disabled: true, note: "Email isn't set up on this server." })
  assert.deepEqual(emailActionState(true), { disabled: false })
  assert.deepEqual(emailActionState(undefined), { disabled: false })
})
