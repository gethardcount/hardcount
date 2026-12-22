// No raw codes on screen. The invoice notice showed "payment_anomaly" as its
// label and "payment.no_payment_method" in grey under the buttons; the
// invoice list's hover showed "no_payment_method — <whole paragraph>"; the
// list filter chip read "payment: unknown".
import { test } from 'vitest'
import assert from 'node:assert/strict'
import { attentionFilterLabel, attentionReasonLabel, supportCodeLine } from '../src/lib/attentionLabels.ts'
import { paymentStatusLabel } from '../src/lib/status.ts'

test('payment_anomaly has a label', () => {
  assert.equal(attentionReasonLabel('payment_anomaly'), 'Payment needs review')
})

test('a refund made in Stripe that is not recorded has a label', () => {
  assert.equal(attentionReasonLabel('refunded_in_stripe', 'payment.refunded_in_stripe.seen_late'), 'Refunded in Stripe')
})

test('the dispute notices have labels', () => {
  assert.equal(attentionReasonLabel('dispute_open', 'payment.dispute_open'), 'Payment disputed')
  assert.equal(attentionReasonLabel('dispute_lost', 'payment.dispute_lost'), 'Dispute lost')
})

test('a usage invoice credit does not cover yet has a label', () => {
  assert.equal(attentionReasonLabel('paid_from_credit', 'payment.paid_from_credit'), 'Awaiting credit')
})

test('a charge being confirmed has a label', () => {
  assert.equal(attentionReasonLabel('payment_unconfirmed', 'payment.unconfirmed'), 'Confirming payment')
})

test('the payment_processing cases are told apart by code', () => {
  assert.equal(attentionReasonLabel('payment_processing', 'payment.page_open'), 'Customer is paying')
  assert.equal(attentionReasonLabel('payment_processing', 'payment.charge_held'), 'Confirming payment')
  assert.equal(attentionReasonLabel('payment_scheduled', 'payment.scheduled'), 'Payment scheduled')
})

test('a queued charge with no usable Stripe key is titled by its cause, not Payment scheduled', () => {
  assert.equal(attentionReasonLabel('payment_scheduled', 'payment.stripe_not_connected'), 'Stripe not connected')
  assert.equal(attentionReasonLabel('payment_scheduled', 'payment.stripe_key_refused'), 'Stripe key refused')
})

test('a payment the customer must confirm is told apart from a decline by its code', () => {
  assert.equal(attentionReasonLabel('payment_failed', 'payment.authentication_required'), 'Customer must confirm payment')
  assert.equal(attentionReasonLabel('payment_failed', 'payment.declined'), 'Payment failed')
})

test('an unmapped reason never shows the raw code', () => {
  const label = attentionReasonLabel('brand_new_reason')
  assert.equal(label, 'Needs attention')
  assert.doesNotMatch(label, /_/)
})

test('the support code moves into Details with a label', () => {
  assert.equal(supportCodeLine('payment.no_payment_method'), 'Support code: payment.no_payment_method')
  assert.equal(supportCodeLine(undefined), null)
})

test('payment status filter chip reads in words', () => {
  assert.equal(paymentStatusLabel('unknown'), 'Payment status unknown')
  assert.equal(paymentStatusLabel('failed'), 'Payment failed')
  assert.equal(paymentStatusLabel('succeeded'), 'Paid')
  assert.equal(paymentStatusLabel('requires_action'), 'Payment requires action')
})

test('a top-up past the days it can be paid says so', () => {
  assert.equal(attentionReasonLabel('topup_awaiting_payment', 'topup.offer_expired'), 'Offer expired')
  assert.equal(attentionReasonLabel('topup_awaiting_payment', 'topup.awaiting_payment'), 'Awaiting payment')
})

// The invoice list's chip when Home opens it filtered to a kind of attention.
test('the invoice list names its attention filter', () => {
  assert.equal(attentionFilterLabel('dispute_open'), 'Top-up payment disputed')
  assert.equal(attentionFilterLabel('outside_return_unrecorded'), 'Refund made in Stripe not recorded')
  assert.equal(attentionFilterLabel('payment_to_refund'), 'Payment to refund in Stripe')
  assert.equal(attentionFilterLabel('something_else'), null)
})
