// The invoice page shows at most one notice above the invoice, and the
// written-off notice says whether the subscription still bills.
import { test } from 'vitest'
import assert from 'node:assert/strict'
import {
  dueByShown,
  finalizeConfirmLines,
  genericActions,
  messageLines,
  pickInvoiceNotice,
  stripePaymentUrl,
  sendConfirm,
  writtenOffPlanLine,
} from '../src/lib/invoiceNotice.ts'

const att = { severity: 'warning' }

test('a healthy invoice shows no notice', () => {
  assert.equal(pickInvoiceNotice({ status: 'finalized', attention: null }), null)
  assert.equal(pickInvoiceNotice({ status: 'paid' }), null)
})

test('an open invoice with attention shows the attention notice', () => {
  assert.equal(pickInvoiceNotice({ status: 'finalized', attention: att }), 'attention')
})

test('a written-off invoice without attention shows the written-off notice', () => {
  assert.equal(pickInvoiceNotice({ status: 'uncollectible', attention: null }), 'written_off')
  assert.equal(pickInvoiceNotice({ status: 'uncollectible' }), 'written_off')
})

test('on a written-off invoice, attention outranks the written-off notice (one notice, never two)', () => {
  // Anomaly, prepaid credit at risk, or a payment still being confirmed.
  for (const severity of ['critical', 'warning', 'info']) {
    assert.equal(pickInvoiceNotice({ status: 'uncollectible', attention: { severity } }), 'attention')
  }
})

test('written-off line: a plan still billing offers Open customer', () => {
  const line = writtenOffPlanLine({ status: 'active' })
  assert.deepEqual(line, { text: "The customer's plan is still billing.", openCustomer: true })
})

test('written-off line: an ended plan says ended, with no button', () => {
  const line = writtenOffPlanLine({ status: 'canceled' })
  assert.deepEqual(line, { text: 'The plan it billed has ended.', openCustomer: false })
})

test('written-off line: a one-off invoice (no plan) has no line', () => {
  assert.equal(writtenOffPlanLine(undefined), null)
  assert.equal(writtenOffPlanLine(null), null)
})

test('the never-true "remains active" wording is gone', () => {
  for (const sub of [
    { status: 'active' as const },
    { status: 'canceled' as const },
  ]) {
    assert.doesNotMatch(writtenOffPlanLine(sub)?.text ?? '', /remains active/)
  }
})

test('message lines: one sentence, or a sentence and a second line', () => {
  assert.deepEqual(messageLines('One sentence.'), ['One sentence.'])
  assert.deepEqual(messageLines('First.\nSecond.'), ['First.', 'Second.'])
  assert.deepEqual(messageLines('First.\n\n'), ['First.'])
  assert.deepEqual(messageLines(undefined), [])
})

test('Open in Stripe goes to the payment, under /test/ in test mode', () => {
  assert.equal(stripePaymentUrl('pi_123', true), 'https://dashboard.stripe.com/payments/pi_123')
  assert.equal(stripePaymentUrl('pi_123', false), 'https://dashboard.stripe.com/test/payments/pi_123')
})

// #1109: Finalize asks first, and says what it will do for this customer.
test('the finalize confirmation says what finalizing does', () => {
  const card = finalizeConfirmLines({ stripeConnected: true, hasCard: true, hasEmail: true, canSendEmail: true, taxAtFinalize: false })
  assert.match(card[0], /can't edit it afterwards/)
  assert.match(card[0], /void/)
  assert.equal(card.length, 2)
  // Credit pays only a usage invoice, so the line promises none here.
  assert.doesNotMatch(card[1], /credit/)
  assert.match(card[1], /charges their card on file/)
  assert.doesNotMatch(card[1], /emails/)

  const noCard = finalizeConfirmLines({ stripeConnected: true, hasCard: false, hasEmail: true, canSendEmail: true, taxAtFinalize: false })
  assert.match(noCard[1], /no card on file/)
  assert.match(noCard[1], /emails them the invoice/)
  assert.doesNotMatch(noCard[1], /charges/)

  const nowhere = finalizeConfirmLines({ stripeConnected: true, hasCard: false, hasEmail: false, canSendEmail: true, taxAtFinalize: false })
  assert.match(nowhere[1], /nothing is charged/)
  assert.doesNotMatch(nowhere[1], /emails/)

  const unknown = finalizeConfirmLines({ stripeConnected: true, hasCard: undefined, hasEmail: true, canSendEmail: true, taxAtFinalize: false })
  assert.match(unknown[1], /charges their card on file, or emails them the invoice/)

  // A manual invoice gets its tax at finalize.
  const manual = finalizeConfirmLines({ stripeConnected: true, hasCard: true, hasEmail: true, canSendEmail: true, taxAtFinalize: true })
  assert.equal(manual.length, 3)
  assert.match(manual[1], /Tax is worked out now/)
})

// A usage invoice is paid from credit only: the confirmation promises no card
// charge, and the invoice email only when it can be sent.
test('the finalize confirmation of a usage invoice promises no card charge', () => {
  for (const hasCard of [true, false, undefined]) {
    const lines = finalizeConfirmLines({ stripeConnected: true, hasCard, hasEmail: true, canSendEmail: true, taxAtFinalize: false, paidFromCredit: true })
    assert.equal(lines.length, 2)
    assert.match(lines[1], /No card is charged for a usage invoice/)
    assert.match(lines[1], /taken from their next credit purchase, and Hardcount emails them the invoice\./)
  }
  const noSmtp = finalizeConfirmLines({ stripeConnected: true, hasCard: true, hasEmail: true, canSendEmail: false, taxAtFinalize: false, paidFromCredit: true })
  assert.doesNotMatch(noSmtp[1], /emails/)
})

// A server without SMTP sends no invoice email, so the confirmation must not
// promise one (whoami.smtp_configured).
test('the finalize confirmation does not promise an email the server cannot send', () => {
  for (const canSendEmail of [false, undefined]) {
    const noCard = finalizeConfirmLines({ stripeConnected: true, hasCard: false, hasEmail: true, canSendEmail, taxAtFinalize: false })
    assert.doesNotMatch(noCard[1], /emails/)
    assert.match(noCard[1], /can't send email/)

    const unknown = finalizeConfirmLines({ stripeConnected: true, hasCard: undefined, hasEmail: true, canSendEmail, taxAtFinalize: false })
    assert.doesNotMatch(unknown[1], /emails/)
    assert.match(unknown[1], /charges their card on file if they have one/)
  }
})

// With Stripe not connected in this mode, no card can be charged and the
// customer can't add one online (the setup-link request answers 409
// stripe_not_connected). The confirmation promises neither, whatever else is
// true.
test('the finalize confirmation promises no charge and no link while Stripe is not connected', () => {
  for (const hasCard of [true, false, undefined]) {
    for (const canSendEmail of [true, false, undefined]) {
      for (const hasEmail of [true, false]) {
        const lines = finalizeConfirmLines({ stripeConnected: false, hasCard, hasEmail, canSendEmail, taxAtFinalize: false })
        assert.equal(lines.length, 2)
        assert.match(lines[1], /Stripe isn't connected in this mode, so no card can be charged or added online/)
        assert.match(lines[1], /Connect Stripe under Settings/)
        assert.doesNotMatch(lines[1], /charges their card|emails/)
      }
    }
  }
})

// While the Stripe connection is not known (not loaded, or the read failed),
// the confirmation says what happens only if Stripe is connected.
test('the finalize confirmation hedges a charge while the Stripe connection is unknown', () => {
  for (const hasCard of [true, false, undefined]) {
    const lines = finalizeConfirmLines({ stripeConnected: undefined, hasCard, hasEmail: true, canSendEmail: true, taxAtFinalize: false })
    assert.match(lines[1], /if Stripe is connected/)
    assert.doesNotMatch(lines[1], /emails/)
  }
})

// The record actions name a refund or a dispute the notice's own buttons act
// on; the generic row leaves them out, so no button shows twice or disabled.
test('the generic action row leaves out the record actions', () => {
  const actions = [{ code: 'record_stripe_refund', target_id: 're_1' }, { code: 'retry_payment' }, { code: 'record_dispute_loss', target_id: 'hc_dsp_1' }]
  assert.deepEqual(genericActions(actions), [{ code: 'retry_payment' }])
  assert.deepEqual(genericActions(undefined), [])
})

// An open chargeback's message names the date to respond by, so the notice
// draws no second "Due by" line.
test('the due-by line is left out where the message names the date', () => {
  assert.equal(dueByShown({ reason: 'dispute_open', due_by: '2026-12-01T00:00:00Z' }), false)
  assert.equal(dueByShown({ reason: 'awaiting_payment', due_by: '2026-12-01T00:00:00Z' }), true)
  assert.equal(dueByShown({ reason: 'awaiting_payment' }), false)
})

test('Save & send promises an email only when one can be sent, and says why not once', () => {
  const card = { stripeConnected: true, hasCard: true }
  const sends = sendConfirm({ email: 'ap@globex.test', canSendEmail: true, ...card })
  assert.deepEqual([sends.button, sends.title, sends.action], ['Save & send', 'Finalize and send this invoice?', 'Finalize and send'])
  assert.equal(sends.lines.at(-1), 'Then the invoice is emailed to ap@globex.test.')

  const off = sendConfirm({ email: 'ap@globex.test', canSendEmail: false, ...card })
  assert.deepEqual([off.button, off.title, off.action], ['Save & finalize', 'Finalize this invoice without emailing it?', 'Finalize'])
  assert.equal(off.lines.at(-1), "Email isn't set up on this server, so the invoice is not emailed.")

  const noAddress = sendConfirm({ email: '', canSendEmail: true, ...card })
  assert.equal(noAddress.button, 'Save & finalize')
  assert.equal(noAddress.lines.at(-1), 'The customer has no email address, so the invoice is not emailed.')

  // A card-less customer with Stripe connected: the collect line already says
  // the server can't send email.
  const noCard = sendConfirm({ email: 'ap@globex.test', canSendEmail: false, stripeConnected: true, hasCard: false })
  assert.equal(noCard.lines.filter(l => /send email|Email isn't set up/.test(l)).length, 1)
})
